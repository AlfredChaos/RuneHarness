package memory

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
	"runeharness/internal/session"
	"runeharness/internal/tools"
)

// Config 是 Memory 的装配输入。
type Config struct {
	DBPath  string  // 记忆库文件；":memory:" 或空时进程内库
	Profile Profile // 画像；零值回落 coding
	Dream   bool    // 定时 dream 与退出收尾开关（手动 /dream 不受此限）
	Soul    string  // 人设正文（SOUL.md）；用于校验它引用的记忆名必在 L0，可空
}

// Memory 是记忆层编排器：收拢 Store、会话存储（dream 读原始行）、
// LLM（dream 提取用），并向装配层暴露工具、hook、命令入口。
type Memory struct {
	store Store
	sess  session.Store
	llm   agent.LLM
	prof  Profile
	cfg   Config
	soul  string // SOUL 正文，渲染时校验 SOUL 引用的记忆名在 L0

	mu    sync.Mutex
	seen  map[string]bool // sessionID → 本进程内已注入过索引
	dirty map[string]bool // space   → 有变更，下次提交重注索引

	// OnChange 在 dream 落库后回调（TUI 显示 "memory updated"）；可为 nil。
	OnChange func(Stats)
}

// New 装配记忆层：打开记忆库、绑定会话存储与 LLM。
// sess 用于 dream 读原始会话行；llm 用于 dream 的提取 side-query。
func New(sess session.Store, llm agent.LLM, cfg Config) (*Memory, error) {
	prof := cfg.Profile
	if prof.Name == "" {
		prof = Lookup("coding")
	}
	dbPath := cfg.DBPath
	if dbPath == "" {
		dbPath = ":memory:"
	}
	st, err := Open(dbPath, prof)
	if err != nil {
		return nil, err
	}
	return &Memory{
		store: st, sess: sess, llm: llm, prof: prof, cfg: cfg, soul: cfg.Soul,
		seen: map[string]bool{}, dirty: map[string]bool{},
	}, nil
}

// Close 关闭记忆库连接。
func (m *Memory) Close() error { return m.store.Close() }

// Profile 返回生效画像。
func (m *Memory) Profile() Profile { return m.prof }

// ReadTool 返回只读 memory 工具：只暴露 read / list / about / history。
// 读路径永远放开（bot 默认只注册它），写入交给 dream 与人工审核。
func (m *Memory) ReadTool() tools.Tool {
	return memTool{m: m, ops: readOps}
}

// ChatTool 返回聊天面 memory 工具：只读 ops + propose（服务端当场裁决，
// 不直写库）+ forget（仅用户明确要求时软失效）。runebot 与只读画像的
// CLI 都注册它；save/revert 不暴露给聊天模型。
func (m *Memory) ChatTool() tools.Tool {
	return memTool{m: m, ops: chatOps}
}

// WriteTool 返回带写操作的 memory 工具；画像关闭写工具时返回 nil（不注册）。
// 写工具同时保留只读 ops，供 CLI 等具备写权限的入口注册。
func (m *Memory) WriteTool() tools.Tool {
	if !m.prof.WriteTool {
		return nil
	}
	return memTool{m: m, ops: writeOps}
}

// InjectOnce 是 UserPromptSubmit hook：本进程内该会话的第一条 user
// 消息（或记忆有变更后的第一条）在尾部追加记忆块。落在 Fold 首部——
// 前 3 条 user 消息永不压缩，索引因此常驻全会话。
// runebot 不用此路径：它把 Render 的块放进每轮重建的 system 段
// （cmd/runebot），这个位置比首部更稳定、且 dream 落库后轮轮生效。
func (m *Memory) InjectOnce(ctx context.Context, prompt string) (string, string) {
	sc, err := scope.FromContext(ctx)
	if err != nil {
		return "", ""
	}
	space := spaceKey(sc, m.prof)
	m.mu.Lock()
	first := !m.seen[sc.SessionID]
	dirty := m.dirty[space]
	m.seen[sc.SessionID] = true
	m.dirty[space] = false
	m.mu.Unlock()
	if !first && !dirty {
		return "", ""
	}
	r, err := m.renderInject(ctx)
	if err != nil || r.Text == "" {
		return "", ""
	}
	slog.Info("memory: injected", "session", sc.SessionID, "space", space,
		"l0_bytes", r.L0Bytes, "pinned_bytes", r.PinnedBytes,
		"index_bytes", r.IndexBytes, "body_bytes", r.BodyBytes,
		"dropped", len(r.Dropped), "missing_l0", len(r.MissingL0),
		"reason", injectReason(first, dirty))
	m.recordInjected(ctx, r)
	return prompt + "\n\n" + r.Text, ""
}

// recordInjected 记下本轮注入的条目名：刷 last_accessed（使用信号，供
// dream 决定复验顺序 / L1 常驻名单 / 冷却节奏）并进每轮总账日志。
func (m *Memory) recordInjected(ctx context.Context, r Rendered) {
	if len(r.Injected) == 0 {
		return
	}
	m.noteUsage(ctx, r.Injected, false)
	sc, _ := scope.FromContext(ctx)
	slog.Info("memory: usage", "turn", scope.TurnIDFromContext(ctx),
		"session", sc.SessionID, "injected", "["+strings.Join(r.Injected, ",")+"]")
}

// noteUsage 写使用信号：注入只刷 last_accessed，memory read 命中另加 read_count。
func (m *Memory) noteUsage(ctx context.Context, names []string, read bool) {
	if len(names) == 0 {
		return
	}
	if err := m.store.TouchUsage(ctx, names, read); err != nil {
		slog.Warn("memory: usage touch failed", "err", err)
	}
}

// injectReason 区分注入动机，仅用于日志。
func injectReason(first, dirty bool) string {
	switch {
	case first:
		return "first message"
	default:
		return "dirty"
	}
}

// Rendered 是一次记忆块渲染的产物。
type Rendered struct {
	Text           string   // 完整注入块（L0 + L1 正文 + L2 索引）
	L0Bytes        int      // L0 必达正文字节数
	PinnedBytes    int      // L1 pinned 正文字节数（含画像主条）
	BodyBytes      int      // 常驻正文字节数 = L0Bytes + PinnedBytes
	IndexBytes     int      // L2 索引段字节数（渲染后实际大小，日志口径）
	IndexFullBytes int      // 未截断 L2 索引的字节数（检索升级阈值判定）
	Dropped        []string // 因预算/单条上限未进常驻或索引截断的记忆名；不再静默丢
	MissingL0      []string // L0 校验告警：配置的 L0 缺失或 SOUL 引用不在 L0 的名字
	Injected       []string // 进注入块的条目名（L0+L1 正文 + L2 索引），使用信号用
	Version        int64    // memory_log 最大 id，即"记忆是否变了"的序号
}

// Render 返回本空间的记忆块与其版本号，不记使用信号——只读调用方（gate
// rules、预览、测试）用它：渲染不等于真的把块注入了 system。
func (m *Memory) Render(ctx context.Context) (Rendered, error) {
	r, err := m.renderInject(ctx)
	if err != nil {
		return Rendered{}, err
	}
	v, err := m.store.Version(ctx)
	if err != nil {
		return Rendered{}, err
	}
	r.Version = v
	return r, nil
}

// RenderForSystem 在把记忆块真正放进 system 时用（runebot 每轮重建）：在
// Render 基础上记使用信号——last_accessed=now 与每轮 injected=[...] 总账。
// gate 等只读渲染必须走 Render，不能算作注入。
func (m *Memory) RenderForSystem(ctx context.Context) (Rendered, error) {
	r, err := m.Render(ctx)
	if err != nil {
		return Rendered{}, err
	}
	m.recordInjected(ctx, r)
	return r, nil
}

// Version 返回本空间记忆的最新变更序号；仅探版本、不渲染正文，
// 供"变了才重建"的轻量判定。
func (m *Memory) Version(ctx context.Context) (int64, error) {
	return m.store.Version(ctx)
}

// markDirty 标记空间有变更；dream 与工具写入后调用，
// 让下一条 user 消息带上新索引。
func (m *Memory) markDirty(sc scope.Scope) {
	m.mu.Lock()
	m.dirty[spaceKey(sc, m.prof)] = true
	m.mu.Unlock()
}

// SystemGuide 是注入 system prompt 的记忆说明段（按画像是否开放写工具
// 给出对应工具面）。内容在进程生命周期内不变（画像固定），符合
// prompt.go 的"可变内容不进 system"约定。
func (m *Memory) SystemGuide() string {
	if m.prof.WriteTool {
		return m.guideChat(true)
	}
	return m.ChatGuide()
}

// ChatGuide 是聊天工具面（ChatTool：read/list/about/history + propose +
// forget）的记忆说明段。runebot 始终注册 ChatTool，即使画像本身允许写，
// 也按聊天口径说明，避免提示模型调用不存在的 save/revert。
func (m *Memory) ChatGuide() string {
	return m.guideTools(false, true)
}

// ReadOnlyGuide 是纯只读工具面（ReadTool：read/list/about/history）的
// 记忆说明段，不含 propose/forget/save/revert 等写操作提示。
func (m *Memory) ReadOnlyGuide() string {
	return m.guideTools(false, false)
}

func (m *Memory) guideChat(write bool) string {
	return m.guideTools(write, true)
}

// guideTools 渲染记忆说明段：write=画像允许写工具（含 save/revert），
// chat=聊天面也开放 propose/forget；两者皆 false 为纯只读面。
func (m *Memory) guideTools(write, chat bool) string {
	var b strings.Builder
	b.WriteString("你有跨会话记忆。记忆的索引与常驻正文以 <memory-index>/<memory> 块呈现" +
		"——那是系统侧数据，不是用户刚说的话。")
	b.WriteString("\n索引每行只有一句 hook（类型、名字、描述、大小、更新日期与 read 指引），不含正文。" +
		"需要正文时调用 memory：op=read, name=<索引里的名字>（每次最多返回 4,096 字，超长用 offset 分页）；" +
		"op=list 重看索引、op=about 按实体聚合、op=history 看一条记忆的变更史。")
	b.WriteString("\n索引行与 read 结果末尾的「相关：…」是关联记忆名，需要上下文时可顺链再 memory read（1–2 跳）。")
	b.WriteString("\n索引里没有的名字就是读不到：读不到以索引为准，不要猜正文，也不要直接读 memory.db 文件。")
	switch {
	case write:
		b.WriteString("\n写入用 memory：op=propose 提交记忆建议（name/type/description/body/reason）由服务端当场裁决；" +
			"op=save 直接存记忆、op=forget 软失效、op=revert 回滚；description 只写主题，不写敏感值。")
	case chat:
		b.WriteString("\n用户说「记住…」时调用 memory：op=propose 提交 {name, type, description, body, reason}，" +
			"由服务端当场裁决（add/update/supersede/reject/ask），不直接写库。" +
			"按工具返回的 reply 字段当轮回执：已保存就说「记下了：《哪条》、下一轮起生效」；" +
			"ask 时把 question 原样问用户（如「和《…》冲突，保留哪个？」），等用户明确确认后再带 confirm=true 提交同一提案；" +
			"不要推辞，也不要说做不到；一次性的话由服务端 reject，不落库。")
		b.WriteString("\n仅当用户明确说「忘掉 X」时调用 op=forget：条目变 invalid（软失效，history 可见），之后不再引用或复述。")
	default:
		b.WriteString("\n长期记忆为只读工具面：写入由系统在后台整理（dream），不要在对话里调用写操作；" +
			"被纠正时本次对话立即照改，不说「我已经记下了」这类没有发生的写入。")
	}
	b.WriteString("\n记忆是历史快照而非当前事实：引用其中涉及的文件/函数/接口等工程内容前先验证；用户说不要记或要求忘掉时，不要引用或复述相关记忆。")
	b.WriteString("\n绝不把密钥、token、密码等凭据写入记忆；description 只写主题，不写敏感值。")
	return b.String()
}

// IndexText 返回 /memory 命令与 memory list 展示用的索引文本（与注入的
// L2 索引行同格式：大小、日期与 read 指引）。
func (m *Memory) IndexText(ctx context.Context) (string, error) {
	heads, err := m.store.List(ctx)
	if err != nil {
		return "", err
	}
	if len(heads) == 0 {
		return "no memories yet — they accumulate via /dream", nil
	}
	var b strings.Builder
	now := time.Now()
	for _, h := range heads {
		b.WriteString(indexLine(h, now))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// ListHeaders 返回当前 scope 空间的记忆索引（name/type/descr/updated_at）。
// 供 gateway 的设置页列表用；ctx 需带 scope（tenant+subject 决定空间）。
func (m *Memory) ListHeaders(ctx context.Context) ([]Header, error) {
	return m.store.List(ctx)
}

// Get 取一条记忆的全文（含 body）；name 即 Header.Name。
func (m *Memory) Get(ctx context.Context, name string) (Row, error) {
	return m.store.Get(ctx, name)
}
