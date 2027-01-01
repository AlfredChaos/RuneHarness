package compact

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/config"
	"runeharness/internal/session"
)

// 摘要失败的四类（plan §4.8 + #17 防编造），都计入熔断。
var (
	errSummaryCall     = errors.New("summary_call_error")
	errUnparsable      = errors.New("summary_unparsable")
	errFabricated      = errors.New("summary_fabricated")
	errIneffective     = errors.New("compaction_ineffective")
	errNothingToShrink = fmt.Errorf("%w: middle segment is empty", errIneffective)
)

// summaryTrace 是一次摘要失败现场的发送形态与原始响应，随失败记录落库供回放。
type summaryTrace struct {
	Payload  string
	Response string
}

// summaryError 给摘要失败附带现场；Unwrap 保持 errors.Is 对三类失败可判。
type summaryError struct {
	err   error
	trace summaryTrace
}

func (e *summaryError) Error() string { return e.err.Error() }
func (e *summaryError) Unwrap() error { return e.err }

// 渲染摘要输入时单条内容的上限：工具结果只给预览，摘要不需要全文。
const (
	renderToolChars  = 2_000
	renderShortChars = 300
	renderArgsChars  = 500
)

// summarize 对中段做滚动增量摘要：输入 = 旧摘要 + 新进入中段的消息，
// 输出替换旧摘要。中段超出摘要调用可容纳的量时按时间切块，逐块滚动
// （上一块的产出作为下一块的 EXISTING SUMMARY），不再静默丢头部事件。
// 成功时写 boundary 与 summary 两行，返回 system + 首部 + 摘要 + 尾部 的新视图。
func (c *Compactor) summarize(ctx context.Context, view []agent.Message, seg segments, reason, extra string) ([]agent.Message, error) {
	var oldSummary string
	var events []agent.Message
	for _, j := range seg.middle {
		if view[j].Kind == agent.KindSummary {
			oldSummary = view[j].Content
			continue
		}
		events = append(events, view[j])
	}
	if len(events) == 0 {
		return nil, errNothingToShrink
	}
	// 压缩前 flush 记忆（提案 §2.4 第 2 档）：把即将被摘要折叠的事件先交给
	// 记忆层消化；失败只告警，不阻断压缩。
	if c.cfg.FlushMemory != nil {
		if ferr := c.cfg.FlushMemory(ctx, events); ferr != nil {
			slog.Warn("pre-compaction memory flush failed", "session", sessionOf(ctx), "err", ferr)
		}
	}

	started := time.Now()
	var chunks int
	text := oldSummary
	var last summaryTrace
	for _, chunk := range c.splitEvents(events) {
		input, err := c.renderInput(text, chunk)
		if err != nil {
			return nil, &summaryError{err: err}
		}
		system := c.systemPrompt(extra)
		s, attempt, err := c.summarizeChunk(ctx, system, input, chunk, text)
		if err != nil {
			return nil, err
		}
		last = attempt
		text = capSummary(s, summaryBudget)
		chunks++
	}
	if c.cfg.Reattach != nil {
		if r := c.cfg.Reattach(); r != "" {
			text += "\n\n" + r
		}
	}
	text = capSummary(text, summaryBudget)
	summary := agent.Message{Role: agent.RoleUser, Kind: agent.KindSummary, Content: summaryHeader + text + summaryFooter}

	next := pick(view, seg.system)
	next = append(next, pick(view, seg.head)...)
	next = append(next, summary)
	tailStart := len(next)
	next = append(next, pick(view, seg.tail)...)
	for i := range next {
		next[i].Usage = nil // 锚点对应改写前的视图，作废
	}
	pre, post := Estimate(view, c.cfg.Overhead), Estimate(next, c.cfg.Overhead)
	if post >= c.cfg.CompactLine() {
		return nil, &summaryError{
			err:   fmt.Errorf("%w: %d tokens after compaction, line is %d", errIneffective, post, c.cfg.CompactLine()),
			trace: last,
		}
	}
	midTok := Rough(events)
	tailTok := Rough(pick(view, seg.tail))

	// 摘要行先于 boundary 落库：进程若死在两者之间，留下的只是一条不被
	// 引用的孤儿摘要（fold 无 boundary 时把它当普通行展示），而不是悬空
	// boundary 把中段静默丢掉。
	id, err := c.store.Append(ctx, summary)
	if err != nil {
		return nil, fmt.Errorf("record summary: %w", err)
	}
	meta := session.BoundaryMeta{Reason: reason, PreTokens: pre, PostTokens: post,
		CoversTo: maxID(view), SummaryID: id}
	for _, j := range seg.head {
		meta.HeadIDs = append(meta.HeadIDs, view[j].ID)
	}
	if len(seg.tail) > 0 && view[seg.tail[0]].ID > 0 {
		meta.CoversTo = view[seg.tail[0]].ID - 1
	}
	row, err := session.ControlRow(agent.KindBoundary, meta)
	if err != nil {
		return nil, err
	}
	if _, err := c.store.Append(ctx, row); err != nil {
		return nil, fmt.Errorf("record boundary: %w", err)
	}
	next[tailStart-1].ID = id
	slog.Info("context summarized", "session", sessionOf(ctx),
		"head_tokens", Rough(pick(view, seg.head)), "mid_tokens", midTok,
		"tail_tokens", tailTok, "chunks", chunks,
		"duration_ms", time.Since(started).Milliseconds())
	return next, nil
}

// summarizeChunk 做一次摘要调用：解析失败或保真校验（防编造）不通过时带
// 纠正指令重试一次（合计最多两次调用）；重试后仍解析失败按 errUnparsable、
// 仍含明确编造（不存在的 blob 引用/路径）按 errFabricated 失败并附现场；
// 只剩 soft 项（引文转述、事实行词面未命中）时接受并告警。
func (c *Compactor) summarizeChunk(ctx context.Context, system, input string, chunk []agent.Message, oldSummary string) (string, summaryTrace, error) {
	raw, err := c.callSummary(ctx, system, input)
	if err != nil {
		return "", summaryTrace{}, err
	}
	attempt := summaryTrace{Payload: requestPayload(system, input), Response: raw}
	s, ok := parseSummary(raw)
	var hard, soft []string
	if ok {
		hard, soft = fidelityProblems(s, chunk, oldSummary)
	}
	if ok && len(hard) == 0 && len(soft) == 0 {
		return s, attempt, nil
	}
	note := retryNote(ok, hard, soft)
	slog.Info("summary retry", "session", sessionOf(ctx), "reason", clip(note, 240))
	retrySystem := system + "\n- " + note
	raw, err = c.callSummary(ctx, retrySystem, input)
	if err != nil {
		return "", summaryTrace{}, err
	}
	attempt = summaryTrace{Payload: requestPayload(retrySystem, input), Response: raw}
	s, ok = parseSummary(raw)
	if !ok {
		return "", attempt, &summaryError{
			err:   fmt.Errorf("%w: reply has no parsable SUMMARY section", errUnparsable),
			trace: attempt,
		}
	}
	hard, soft = fidelityProblems(s, chunk, oldSummary)
	if len(hard) > 0 {
		return "", attempt, &summaryError{
			err:   fmt.Errorf("%w: %s", errFabricated, strings.Join(hard, "; ")),
			trace: attempt,
		}
	}
	if len(soft) > 0 {
		slog.Warn("summary accepted with unverified claims", "session", sessionOf(ctx),
			"claims", soft)
	}
	return s, attempt, nil
}

// retryNote 生成重试的纠正指令：解析失败要字面 SUMMARY: 标题；保真问题
// 列出 hard/soft 项并要求逐字引用或删除无依据内容。
func retryNote(parsed bool, hard, soft []string) string {
	if !parsed {
		// 解析失败：明确要求字面 SUMMARY: 标题。
		return "Your previous reply had no parsable SUMMARY section. " +
			`Output a line starting with "SUMMARY:" followed by the updated summary.`
	}
	all := append(append([]string{}, hard...), soft...)
	return "Your previous summary contained claims not supported by the input: " +
		strings.Join(all, "; ") +
		". Rewrite it: keep only facts present in EXISTING SUMMARY or NEW EVENTS, quote the user verbatim, and remove anything you cannot ground."
}

// capSummary 把摘要正文压到 budget token 以内（摘要产物 ≤8K）：超出时按
// rune 二分裁剪并留省略标记，保证产物上限不被模型忽略。
func capSummary(s string, budget int) string {
	if TextTokens(s) <= budget {
		return s
	}
	const marker = "\n…[summary truncated]"
	limit := max(0, budget-TextTokens(marker))
	r := []rune(s)
	lo, hi := 0, len(r)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if TextTokens(string(r[:mid])) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return string(r[:lo]) + marker
}

// callSummary 发起一次摘要调用；失败时把发送形态随错误带回，供失败留痕。
func (c *Compactor) callSummary(ctx context.Context, system, input string) (string, error) {
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: system},
		{Role: agent.RoleUser, Content: input},
	}
	resp, err := c.llm.Chat(ctx, msgs, nil, nil)
	if err != nil {
		return "", &summaryError{
			err:   fmt.Errorf("%w: %w", errSummaryCall, err),
			trace: summaryTrace{Payload: agent.ViewPayload(msgs)},
		}
	}
	return resp.Message.Content, nil
}

// requestPayload 渲染摘要请求的完整发送形态（system + user）。
func requestPayload(system, input string) string {
	return agent.ViewPayload([]agent.Message{
		{Role: agent.RoleSystem, Content: system},
		{Role: agent.RoleUser, Content: input},
	})
}

// inputLimit 是摘要调用输入的 token 上限：窗口扣掉摘要输出预留、system 提示与余量。
func (c *Compactor) inputLimit() int {
	return c.cfg.Window - reserveSummary - TextTokens(c.systemPrompt("")) - 1_000
}

// renderInput 把旧摘要与一批新事件渲染成摘要调用的输入。超出上限时先把
// 工具结果预览缩到最短；仍超出（旧摘要本身已接近上限、或单条事件过大）
// 就对成品文本做尾部裁剪——裁剪只在兜底路径发生，正常输入不丢内容。
func (c *Compactor) renderInput(oldSummary string, events []agent.Message) (string, error) {
	limit := c.inputLimit()
	for _, toolChars := range []int{renderToolChars, renderShortChars} {
		var b strings.Builder
		b.WriteString("EXISTING SUMMARY:\n")
		if oldSummary == "" {
			b.WriteString("(none)\n")
		} else {
			b.WriteString(oldSummary + "\n")
		}
		b.WriteString("\nNEW EVENTS:\n")
		for _, m := range events {
			renderEvent(&b, m, toolChars)
		}
		if s := b.String(); TextTokens(s) <= limit {
			return s, nil
		} else if toolChars == renderShortChars {
			return clipToTokens(s, limit), nil
		}
	}
	return "", fmt.Errorf("%w: summary input does not fit the context window", errSummaryCall)
}

// splitEvents 把中段事件按输入预算切成有序块：每块连同 EXISTING SUMMARY
// （按 summaryBudget 预留）渲染后不超过 inputLimit。单条超限事件独占一块，
// 由 renderInput 的兜底裁剪处理。
func (c *Compactor) splitEvents(events []agent.Message) [][]agent.Message {
	// 事件按摘要格式渲染后的 token 合计加上 EXISTING SUMMARY 段的开销。
	budget := c.inputLimit() - summaryBudget - 64
	if budget < 1 {
		budget = 1
	}
	var out [][]agent.Message
	var cur []agent.Message
	acc := 0
	for _, m := range events {
		var b strings.Builder
		renderEvent(&b, m, renderToolChars)
		tok := TextTokens(b.String())
		if len(cur) > 0 && acc+tok > budget {
			out = append(out, cur)
			cur, acc = nil, 0
		}
		cur = append(cur, m)
		acc += tok
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// clipToTokens 按 token 预算裁剪文本：保住头部，尾部之外替换为省略标记。
// 只服务 renderInput 的兜底路径。
func clipToTokens(s string, budget int) string {
	if TextTokens(s) <= budget {
		return s
	}
	r := []rune(s)
	cut := len(r)
	for cut > 0 && TextTokens(string(r[:cut])) > budget {
		// 二分之外的最朴素步进：rune 数按预算比例缩放后线性收缩。
		step := max(len(r)/64, 8)
		cut -= step
	}
	if cut < 0 {
		cut = 0
	}
	return string(r[:cut]) + "\n…[truncated to fit window]"
}

func renderEvent(b *strings.Builder, m agent.Message, toolChars int) {
	// 事件头带 [MM-DD HH:MM]：CompanionPrompt 要求摘要写绝对日期，时间只能
	// 取自源消息的落库时刻；CreatedAt 缺省（未落库的合成消息）时不带前缀。
	stamp := ""
	if m.CreatedAt > 0 {
		stamp = "[" + time.UnixMilli(m.CreatedAt).In(config.Location()).Format("01-02 15:04") + "] "
	}
	switch m.Role {
	case agent.RoleUser:
		label := "user"
		if m.Kind == agent.KindInject {
			label = "harness notice"
		}
		fmt.Fprintf(b, "%s[%s]\n%s\n", stamp, label, m.Content)
	case agent.RoleAssistant:
		if m.Content != "" {
			fmt.Fprintf(b, "%s[assistant]\n%s\n", stamp, m.Content)
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(b, "%s[tool call %s %s] %s\n", stamp, tc.Name, tc.ID, clip(string(tc.Arguments), renderArgsChars))
		}
	case agent.RoleTool:
		label := "tool result " + m.ToolCallID
		if m.IsError {
			label += " (error)"
		}
		fmt.Fprintf(b, "%s[%s]\n%s\n", stamp, label, clip(m.Content, toolChars))
	}
	// 附件分片进摘要的形态按 kind 区分：image 只留占位（base64 绝不进摘要
	// 提示词），document 留裁剪后的文字摘录——否则 PDF 一问就被折叠成
	// "这里有个文件"，后续追问失去内容。clip 预算与工具结果共用 toolChars。
	for _, p := range m.Parts {
		name := p.Filename
		if name == "" {
			name = p.MediaType
		}
		fmt.Fprintf(b, "%s[%s: %s]\n", stamp, p.Kind, name)
		if p.Kind == agent.PartDocument && p.Text != "" {
			fmt.Fprintf(b, "%s\n", clip(p.Text, toolChars))
		}
	}
}

// clip 保留头尾，中间以省略标记代替。
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return cutRunes(s, n/2) + "\n…[clipped]…\n" + cutRunesFromEnd(s, n/2)
}

// parseSummary 提取摘要正文：接受 SUMMARY: 的常见格式变体（# SUMMARY 缺冒号、
// ## 标题、**SUMMARY:**、全角冒号、大小写差异）；都没有时回落到行内
// "SUMMARY:" 的旧口径。缺段或为空时 ok 为 false。
func parseSummary(out string) (string, bool) {
	lines := strings.Split(out, "\n")
	matched := false
	for i, line := range lines {
		rest, ok := summaryHeading(line)
		if !ok {
			continue
		}
		matched = true
		var parts []string
		if rest != "" {
			parts = append(parts, rest)
		}
		if i+1 < len(lines) {
			parts = append(parts, strings.Join(lines[i+1:], "\n"))
		}
		if text := strings.TrimSpace(strings.Join(parts, "\n")); text != "" {
			return text, true
		}
	}
	if !matched {
		if i := strings.Index(out, "SUMMARY:"); i >= 0 {
			text := strings.TrimSpace(out[i+len("SUMMARY:"):])
			return text, text != ""
		}
	}
	return "", false
}

// summaryHeading 判断一行是否是 SUMMARY 标题行，返回标题后同行正文。
func summaryHeading(line string) (string, bool) {
	s := strings.TrimLeft(strings.TrimSpace(line), "#> \t")
	s = strings.TrimLeft(s, "*_ \t")
	if len(s) < len("summary") || !strings.EqualFold(s[:len("summary")], "summary") {
		return "", false
	}
	rest := strings.TrimLeft(s[len("summary"):], "*_ \t")
	switch {
	case strings.HasPrefix(rest, ":"):
		return strings.Trim(rest[1:], "*_ \t"), true
	case strings.HasPrefix(rest, "："):
		return strings.Trim(strings.TrimPrefix(rest, "："), "*_ \t"), true
	case strings.Trim(rest, "*_ \t") == "":
		return "", true
	default:
		return "", false
	}
}

// maxID 返回视图中最大的行 id。
func maxID(view []agent.Message) int64 {
	var m int64
	for _, v := range view {
		m = max(m, v.ID)
	}
	return m
}
