package compact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"runeharness/internal/agent"
	"runeharness/internal/session"
)

// Store 是压缩器需要的存储面，session.Store 结构满足。目标会话取自 ctx 的 scope。
type Store interface {
	Append(ctx context.Context, msg agent.Message) (int64, error)
	AppendBlob(ctx context.Context, ref, content string) error
	GetState(ctx context.Context) (json.RawMessage, error)
	PutState(ctx context.Context, state json.RawMessage) error
	LogCompactFailure(ctx context.Context, f session.CompactFailure) error
}

// 四段预留（plan §4.4）：从窗口顶部往下依次扣出。
const (
	reserveSummary = 20_000 // 压缩请求输出摘要
	reserveBuffer  = 13_000 // 一轮工具结果的突增缓冲
	reserveUser    = 3_000  // 用户随时插入的指令
	reserveRemind  = 20_000 // 提醒层：留给模型择机压缩
	// MinWindow 是允许的最小窗口：四段预留之外至少还要留出 8K 工作空间。
	MinWindow = reserveSummary + reserveBuffer + reserveUser + reserveRemind + 8_000
)

// 压缩线取值（提案 v2 §2.5 / #17）：窗口的 20%，夹在 150–250K。
// 1M 窗口 → 200,000；提醒线 = 压缩线 − reserveRemind = 180,000。
const (
	compactLinePct = 20
	compactLineMin = 150_000
	compactLineMax = 250_000
)

// Config 是压缩器的运行配置。
type Config struct {
	Window    int  // 模型上下文窗口（RUNE_CONTEXT_TOKENS）
	MaxOutput int  // 端点单次输出上限（RUNE_MAX_OUTPUT_TOKENS），限定摘要调用的 max_tokens
	Auto      bool // 强制压缩开关（RUNE_AUTOCOMPACT）；关闭时提醒、手动与模型入口仍生效
	Overhead  int  // 不在 history 里、但每次请求都发送的 token（工具清单）
	// HeadMessages 是首部钉住的真实用户消息数；0=默认 3，负数=不钉。
	// bot 会话的前 3 条消息可能是半年前的寒暄，钉住没有价值——记忆改由
	// system 段常驻（runebot 路径），不再依赖首部。
	HeadMessages int
	// Prompt 覆盖摘要调用的 system 提示；空值用编码口径（summaryPrompt）。
	// 含 %d 时填入 summaryBudget；陪伴型会话用 CompanionPrompt。
	Prompt string
	// Subagent 为子代理模式：任务消息总是钉进首部（plan §4.9）。
	Subagent bool
	// Reattach 返回摘要后重挂的附件文本（todo 列表当前状态）；可为 nil。
	Reattach func() string
	// ToolBudget 是每轮工具结果总预算（tokens）；0=默认 25K，夹在 20–30K。
	ToolBudget int
	// KeepTurns 是保留工具结果原文的最近用户轮数；0=默认 4，夹在 3–5。
	KeepTurns int
	// FlushMemory 在摘要把中间段折叠前调用（压缩前 flush 记忆）：events 是
	// 即将被摘要的事件，实现方应把其中的持久事实写入记忆。flush 失败只告警，
	// 不阻断压缩；nil 表示未装配记忆层。
	FlushMemory func(ctx context.Context, events []agent.Message) error
	// DroppedMemory 返回本轮 system 注入时因预算被丢弃的记忆名，写进每轮
	// 总账的 dropped 字段；nil 时只记工具结果清除项。
	DroppedMemory func(ctx context.Context) []string
}

// CompactLine 是强制压缩线：窗口的 20%（夹在 150–250K，1M 窗口 = 200,000）。
// 小窗口受四段预留 56K 封顶：compact ≤ W − (summary 20K + buffer 13K + user 3K)
// = W − 36K，于是 ReminderLine = compact − 20K ≤ W − 56K，四段预留完整保留；
// 大窗口（1M 等）20% 线远低于上限，按 20% 走。
func (c Config) CompactLine() int {
	line := c.Window * compactLinePct / 100
	line = min(max(line, compactLineMin), compactLineMax)
	if capLine := c.Window - reserveSummary - reserveBuffer - reserveUser; line > capLine {
		line = capLine
	}
	return line
}

// ReminderLine 是提醒线：压缩线 − 20K（1M 窗口 = 180,000），提示模型择机压缩。
// 提醒层从压缩线里扣出；小窗口下上限即 W − 56K（四段预留合计）。
func (c Config) ReminderLine() int {
	return c.CompactLine() - reserveRemind
}

// 每轮工具结果治理（提案 v2 §2.4 第 1 档 / #17）：总预算 20–30K tokens，
// 最近 3–5 个用户轮保留原文；超预算的旧结果落 blob + 索引。
const (
	defaultToolBudget = 25_000
	minToolBudget     = 20_000
	maxToolBudget     = 30_000
	defaultKeepTurns  = 4
	minKeepTurns      = 3
	maxKeepTurns      = 5
)

// toolBudget 返回每轮工具结果总预算：0 用默认 25K，夹在 20–30K。
func (c Config) toolBudget() int {
	if c.ToolBudget <= 0 {
		return defaultToolBudget
	}
	return min(max(c.ToolBudget, minToolBudget), maxToolBudget)
}

// keepTurns 返回保留原文的最近用户轮数：0 用默认 4，夹在 3–5。
func (c Config) keepTurns() int {
	if c.KeepTurns <= 0 {
		return defaultKeepTurns
	}
	return min(max(c.KeepTurns, minKeepTurns), maxKeepTurns)
}

// WorstPostTokens 估算压缩后视图的最坏体积：system + 摘要上限 + 尾部预算上限
// + 工具清单。首部不计（bot 传 HeadMessages<0）；有首部时再加 headBudget。
// 它回答"压缩完会不会仍然高于压缩线"——高于则 summarize 判 errIneffective，
// 连续 3 次熔断。systemTokens 是 system 消息的估算 token。
func (c Config) WorstPostTokens(systemTokens int) int {
	n := systemTokens + c.Overhead + summaryBudget + tailBudget
	if c.headLimit() > 0 {
		n += headBudget
	}
	return n
}

// PostBudgetRatio 是 WorstPostTokens 占压缩线的比例；>WarnRatio 表示余量不足。
func (c Config) PostBudgetRatio(systemTokens int) float64 {
	return float64(c.WorstPostTokens(systemTokens)) / float64(c.CompactLine())
}

// WarnRatio 是余量告警阈值：最坏压缩后体积超过压缩线的 80% 就该关注。
const WarnRatio = 0.8

// BlockLine 是阻断线：W − 20K。auto 关闭或熔断时，用量超过它就拒发——
// 再往上，压缩请求连摘要输出都放不下。
func (c Config) BlockLine() int { return c.Window - reserveSummary }

// headLimit 返回首部钉住条数：0 值沿用默认 headMessages，负数表示不钉。
func (c Config) headLimit() int {
	if c.HeadMessages == 0 {
		return headMessages
	}
	return c.HeadMessages
}

// Compactor 实现 agent.Compactor。无内存中的会话状态：熔断计数落 Store，
// 同一个实例可服务 TUI /resume 换绑后的不同会话。
type Compactor struct {
	llm   agent.LLM
	store Store
	cfg   Config
}

// New 创建压缩器。store 不可为 nil：blob、boundary、熔断计数都依赖它。
func New(llm agent.LLM, store Store, cfg Config) (*Compactor, error) {
	if store == nil {
		return nil, errors.New("compact: store is required")
	}
	if cfg.Window < MinWindow {
		return nil, fmt.Errorf("compact: context window %d is below the minimum %d", cfg.Window, MinWindow)
	}
	return &Compactor{llm: llm, store: store, cfg: cfg}, nil
}

// Config 返回压缩器配置（提醒 hook、TUI 用量显示共用同一组阈值）。
func (c *Compactor) Config() Config { return c.cfg }

var _ agent.Compactor = (*Compactor)(nil)
