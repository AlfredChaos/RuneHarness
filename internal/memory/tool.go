package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	"runeharness/internal/scope"
	"runeharness/internal/tools"
)

// ToolName 是模型侧记忆工具名。
const ToolName = "memory"

// readResultRunes 是 memory read 单次结果的上限（字）；正文超长时用
// offset 分页（偏移按字计，避免切坏 UTF-8）。
const readResultRunes = 4096

// readOps / chatOps / writeOps 是三种工具面的 op 白名单：
//   - readOps：纯只读面（read/list/about/history）
//   - chatOps：聊天面，加 propose（服务端裁决，不直写库）与 forget（仅用户
//     明确要求时软失效）；save/revert 不暴露给聊天模型
//   - writeOps：CLI 等可信入口的读写面
var (
	readOps  = []string{"read", "list", "about", "history"}
	chatOps  = []string{"read", "list", "about", "history", "propose", "forget"}
	writeOps = []string{"read", "list", "about", "history", "propose", "save", "forget", "revert"}
)

// memTool 是 memory 工具的 tools.Tool 适配：参数里永远没有路径/租户，
// 读写目标全部从 ctx scope 与画像推导。ops 决定这个实例暴露哪些 op。
type memTool struct {
	m   *Memory
	ops []string
}

func (t memTool) writable() bool {
	return slices.Contains(t.ops, "save")
}

func (t memTool) canPropose() bool {
	return slices.Contains(t.ops, "propose")
}

func (t memTool) Spec() tools.Spec {
	desc := "Read long-term memory. Ops: read (fetch body by name, at most 4,096 chars per call; " +
		"page with offset when longer; the result ends with 相关：<names> links to related memories, " +
		"follow them with another read, 1-2 hops), list (index), about (memories about an entity), " +
		"history (change log for one memory). On a read miss, trust the index and do not guess. " +
		"Never store secrets, tokens or credentials."
	if t.canPropose() {
		desc = "Read long-term memory and propose new memories. Ops: read (fetch body by name, " +
			"at most 4,096 chars per call; page with offset when longer; the result ends with 相关：" +
			"<names> links to related memories, follow them with another read, 1-2 hops), list (index), about " +
			"(memories about an entity), history (change log for one memory), propose (submit a " +
			"memory for server-side adjudication: add/update/supersede/reject/ask; follow the " +
			"returned reply to the user in the same turn), forget (soft-invalidate a memory; only " +
			"when the user explicitly asks to forget X). On a read miss, trust the index and do " +
			"not guess. Never store secrets, tokens or credentials."
	}
	if t.writable() {
		desc = "Read and write long-term memory. Ops: read (fetch body by name, at most 4,096 chars " +
			"per call; page with offset when longer; the result ends with 相关：<names> links to related " +
			"memories, follow them with another read, 1-2 hops), list (index), about (memories about an " +
			"entity), history (change log for one memory), propose (submit a memory for server-side " +
			"adjudication and receipt), save (store a memory), forget (soft-invalidate a memory), " +
			"revert (undo a change). On a read miss, trust the index and do not guess. " +
			"Never store secrets, tokens or credentials."
	}
	props := map[string]any{
		"op": map[string]any{
			"type": "string",
			"enum": slices.Clone(t.ops),
		},
		"name":   map[string]any{"type": "string", "description": "memory slug, e.g. user-prefers-brief"},
		"entity": map[string]any{"type": "string", "description": "for op=about: entity to aggregate"},
		"offset": map[string]any{"type": "integer", "description": "for op=read: character offset for paging; default 0"},
	}
	if t.canPropose() || t.writable() {
		props["type"] = map[string]any{"type": "string", "description": "memory type per the profile dictionary"}
		props["description"] = map[string]any{"type": "string", "description": "one-line index entry; no sensitive values"}
		props["body"] = map[string]any{"type": "string", "description": "markdown body"}
		props["entities"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
		props["related"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
		props["reason"] = map[string]any{"type": "string", "description": "why the change is made"}
	}
	if t.canPropose() {
		props["confirm"] = map[string]any{"type": "boolean", "description": "for op=propose: set true only after the user explicitly confirms a pending ask"}
	}
	if t.writable() {
		props["log_id"] = map[string]any{"type": "integer", "description": "for op=revert: memory_log id to revert to; 0 = undo latest change"}
	}
	return tools.Spec{
		Name:        ToolName,
		Description: desc,
		Parameters: map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []string{"op"},
		},
	}
}

type toolArgs struct {
	Op       string   `json:"op"`
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Descr    string   `json:"description"`
	Body     string   `json:"body"`
	Entities []string `json:"entities"`
	Related  []string `json:"related"`
	Reason   string   `json:"reason"`
	Entity   string   `json:"entity"`
	Offset   int      `json:"offset"`
	LogID    int64    `json:"log_id"`
	Confirm  bool     `json:"confirm"`
}

func (t memTool) Run(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	var in toolArgs
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	if !slices.Contains(t.ops, in.Op) {
		logMemoryCall(ctx, in.Op, CleanName(in.Name), "", false)
		return "", fmt.Errorf("unknown op %q (want %s)", in.Op, strings.Join(t.ops, "/"))
	}
	name := CleanName(in.Name)
	if name == "" && in.Op == "about" {
		name = CleanName(in.Entity)
	}
	var (
		out  string
		miss bool
		err  error
	)
	switch in.Op {
	case "save":
		out, err = t.save(ctx, in)
	case "propose":
		var v Verdict
		if v, err = t.propose(ctx, in); err == nil {
			out = v.Render()
			miss = v.Decision == DecisionReject
		}
	case "forget":
		out, miss, err = t.forget(ctx, in)
	case "list":
		out, err = t.m.IndexText(ctx)
	case "read":
		out, miss, err = t.read(ctx, in)
	case "about":
		out, err = t.about(ctx, in)
	case "history":
		out, err = t.history(ctx, in)
	case "revert":
		out, err = t.revert(ctx, in)
	}
	logMemoryCall(ctx, in.Op, name, out, miss)
	return out, err
}

// logMemoryCall 把每次 memory 调用记进总账（op、name、bytes、turn），
// miss 也记一行（bytes=0，miss=true）。日志是 ~/.rune/rune.log 的审计来源。
func logMemoryCall(ctx context.Context, op, name, out string, miss bool) {
	bytes := len(out)
	if miss {
		bytes = 0
	}
	sc, _ := scope.FromContext(ctx)
	args := []any{"op", op, "name", name, "bytes", bytes,
		"turn", scope.TurnIDFromContext(ctx),
		"miss", miss, "session", sc.SessionID}
	if op == "read" && !miss {
		// 每轮总账的 read=[...] 字段：本轮 memory read 实际用到的条目名。
		args = append(args, "read", "["+name+"]")
	}
	slog.Info("memory: call", args...)
}

func (t memTool) save(ctx context.Context, in toolArgs) (string, error) {
	name := CleanName(in.Name)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if !t.m.prof.ValidType(in.Type) {
		return "", fmt.Errorf("unknown type %q (want one of: %s)",
			in.Type, strings.Join(t.m.prof.Order, ", "))
	}
	if in.Descr == "" || in.Body == "" {
		return "", fmt.Errorf("description and body are required")
	}
	op := Op{
		Kind: "upsert", Name: name, Type: in.Type, Descr: in.Descr,
		Body: in.Body, Entities: in.Entities, Related: in.Related,
		Reason: in.Reason,
	}
	if ok, why := capContent(&op); !ok {
		return "", fmt.Errorf("refused: %s; keep memory bodies under 8KB", why)
	}
	// 代码层密钥兜底：提示词"不存凭据"是软约束，这道扫描是硬约束。
	if LooksLikeSecret(op.Descr) || LooksLikeSecret(op.Body) {
		return "", fmt.Errorf("refused: content looks like a credential; do not store secrets in memory")
	}
	sc, _ := scope.FromContext(ctx)
	err := t.m.store.ApplyOps(ctx, []Op{op}, sc.SessionID)
	if err != nil {
		return "", err
	}
	t.m.markDirty(sc)
	return "saved: " + name, nil
}

// propose 提交一条记忆给服务端当场裁决；不直接写库，写与不写都由
// adjudicate 决定（add/update/supersede/reject/ask）。
func (t memTool) propose(ctx context.Context, in toolArgs) (Verdict, error) {
	return t.m.adjudicate(ctx, Op{
		Name: in.Name, Type: in.Type, Descr: in.Descr, Body: in.Body,
		Entities: in.Entities, Related: in.Related, Reason: in.Reason,
	}, in.Confirm)
}

// forget 软失效一条记忆：只置 invalid_at（行保留，history 可见），不物理
// 删除；作用域由 ctx 的 tenant+space 决定，不能跨空间失效。L0 规则与
// propose 同级保护：未确认只排队并问一句，confirm=true 必须命中排队确认。
func (t memTool) forget(ctx context.Context, in toolArgs) (string, bool, error) {
	name := CleanName(in.Name)
	if name == "" {
		return "", false, fmt.Errorf("name is required")
	}
	sc, _ := scope.FromContext(ctx)
	row, err := t.m.store.Get(ctx, name)
	if errors.Is(err, ErrNotFound) || (err == nil && row.Invalid()) {
		return "no such memory: " + name, true, nil
	}
	if err != nil {
		return "", false, err
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "forgotten by user"
	}
	if LooksLikeSecret(reason) {
		return "refused: reason looks like a credential", false, nil
	}
	if t.m.isL0(name) && !in.Confirm {
		t.m.queuePending(ctx, Op{Kind: "invalidate", Name: name, Reason: reason}, "")
		return fmt.Sprintf("ask: 修改规则《%s》需要你确认，确认吗？"+
			"（还没失效；用户确认后用 confirm=true 再调用 op=forget）", name), false, nil
	}
	if in.Confirm && !t.m.pendingFor(ctx, name, "invalidate") {
		return "refused: no pending confirmation for " + name + "; ask the user first", false, nil
	}
	if err := t.m.store.ApplyOps(ctx, []Op{{
		Kind: "invalidate", Name: name, Reason: reason,
	}}, sc.SessionID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return "no such memory: " + name, true, nil
		}
		return "", false, err
	}
	t.m.clearPending(ctx, name)
	t.m.markDirty(sc)
	return "invalidated: " + name + " (no longer used; kept in history)", false, nil
}

// read 按名取正文；单次结果 ≤readResultRunes 字，超长用 offset 分页。
// 已被取代（superseded）的旧条目仍可读，但头部标「已取代」、末尾强制追加
// ⚠ 告警指向当前有效版本（只认结构化 supersedes 链上的现行 successor）；
// 被 forget 的条目、或 successor 已被删除的旧条不可读（隐私语义不变）。
func (t memTool) read(ctx context.Context, in toolArgs) (string, bool, error) {
	name := CleanName(in.Name)
	if name == "" {
		return "", false, fmt.Errorf("name is required")
	}
	r, err := t.m.store.Get(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return "no such memory: " + name +
			" (not in the index; trust the index and do not guess)", true, nil
	}
	if err != nil {
		return "", false, err
	}
	by := ""
	if r.Invalid() {
		by = t.m.supersededBy(ctx, r)
		if by == "" {
			return "no such memory: " + name +
				" (not in the index; trust the index and do not guess)", true, nil
		}
	}
	out, err := renderReadPage(r, in.Offset, t.m.prof.IsChronicle(r.Type), by)
	if err == nil && !r.Invalid() {
		// 读命中记使用信号：read_count+1、last_accessed=now（dream 决策用）。
		// 已被取代的旧版 READ 不算使用信号，避免复活旧信念。
		t.m.noteUsage(ctx, []string{name}, true)
	}
	return out, false, err
}

// supersededBy 沿结构化 supersedes 反向边找 name 的现行取代版本：先找直接
// 取代者，若它自己也被更替（A←B←C 链）则继续上行；任一环被删除（没有
// 当前有效版本）或链断都返回 ""。只看 supersedes 列，不解析自由文本
// invalidated_reason——forget 的 reason 由调用方提供，可伪造 "superseded by"
// 前缀，信任它会让 forgotten 条目被重新读出。
func (m *Memory) supersededBy(ctx context.Context, r Row) string {
	cur := r.Name
	for range 16 {
		by, err := m.store.SupersededBy(ctx, cur)
		if err != nil || by == "" {
			return ""
		}
		next, err := m.store.Get(ctx, by)
		if err != nil {
			return "" // 取代者已被删除：无当前有效版本
		}
		if !next.Invalid() {
			return next.Name
		}
		cur = next.Name
	}
	return ""
}

// relatedLine 是 read 结果末尾的相关链接段：「相关：a, b」。related 逐项
// 清洗为 slug（cleanRelated），不渲染原始串。
func relatedLine(related []string) string {
	rels := cleanRelated(related)
	if len(rels) == 0 {
		return ""
	}
	return "\n\n相关：" + strings.Join(rels, ", ")
}

// renderReadPage 渲染一页正文：整条结果（头部元数据+正文+分页提示+相关链接+
// 已取代告警）不超过 readResultRunes 字；正文按 rune 切分，不切坏 UTF-8。
// 头部带更新时间/现行或已取代状态/取代关系；编年型正文由服务端按日期升序。
// 已被取代时末尾强制追加 ⚠ 告警（每一页都带，预算里先扣掉，永不被截掉）。
func renderReadPage(r Row, offset int, chronicle bool, supersededBy string) (string, error) {
	if offset < 0 {
		return "", fmt.Errorf("offset must be >= 0")
	}
	raw := r.Body
	if chronicle {
		raw = sortChronicleBody(raw)
	}
	body := []rune(raw)
	total := len(body)
	head := readHeader(r, chronicle, raw)
	warn := supersededWarning(r, supersededBy)
	headN := utf8.RuneCountInString(head)
	warnN := utf8.RuneCountInString(warn)
	budget := readResultRunes - headN - warnN
	if budget <= 0 {
		return "", fmt.Errorf("memory entry header exceeds %d chars", readResultRunes)
	}
	// 相关链接统一先按预算一半截断；后续分支只在此基础上再收窄。
	links := relatedLine(r.Related)
	if n := utf8.RuneCountInString(links); n > budget/2 {
		links = clipRunes(links, budget/2)
	}
	linksN := utf8.RuneCountInString(links)
	// fitLinks 返回不超 available 字的链接段（放不下就截断）。
	fitLinks := func(available int) string {
		if available <= 0 || linksN == 0 {
			return ""
		}
		if linksN <= available {
			return links
		}
		return clipRunes(links, available)
	}
	if offset >= total {
		if total == 0 {
			trimmed := strings.TrimRight(head, "\n")
			return trimmed + fitLinks(readResultRunes-utf8.RuneCountInString(trimmed)-warnN) + warn, nil
		}
		tail := fmt.Sprintf("(end of body; total %d chars)", total)
		if tailN := utf8.RuneCountInString(tail); tailN > budget {
			tail = clipRunes(tail, budget)
		}
		tailN := utf8.RuneCountInString(tail)
		return head + tail + fitLinks(budget-tailN) + warn, nil
	}
	// 末页：剩余正文 + 相关链接一并装下。
	if total-offset+linksN <= budget {
		return head + string(body[offset:total]) + links + warn, nil
	}
	// 剩余正文装得下、但加上链接超预算：正文优先，链接按剩余预算截断。
	if total-offset <= budget {
		return head + string(body[offset:total]) + fitLinks(budget-(total-offset)) + warn, nil
	}
	// 非末页：留出 [more: offset=N of M chars] 脚注，末页才带相关链接。
	end := min(offset+budget, total-1)
	for {
		footer := fmt.Sprintf("\n\n[more: offset=%d of %d chars]", end, total)
		maxBody := budget - utf8.RuneCountInString(footer)
		if maxBody <= 0 {
			return "", fmt.Errorf("memory entry header leaves no room for body")
		}
		next := min(offset+maxBody, total-1)
		if next <= offset {
			return "", fmt.Errorf("memory entry header leaves no room for body")
		}
		if next >= end {
			break
		}
		end = next
	}
	return head + string(body[offset:end]) +
		fmt.Sprintf("\n\n[more: offset=%d of %d chars]", end, total) + warn, nil
}

// clipRunes 把 s 截到至多 n 个 rune，截断时以 … 结尾。
func clipRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	return string(r[:n-1]) + "…"
}

func (t memTool) about(ctx context.Context, in toolArgs) (string, error) {
	entity := in.Entity
	if entity == "" {
		entity = in.Name // 兼容把实体写在 name 里的调用形态
	}
	rows, err := t.m.store.About(ctx, entity)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "no memories about " + entity, nil
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "- [%s] %s — %s\n  %s\n", r.Type, r.Name, r.Descr,
			strings.ReplaceAll(clip(t.m.bodyText(r), 400), "\n", "\n  "))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (t memTool) history(ctx context.Context, in toolArgs) (string, error) {
	name := CleanName(in.Name)
	changes, err := t.m.store.History(ctx, name)
	if err != nil {
		return "", err
	}
	if len(changes) == 0 {
		return "no history for " + name, nil
	}
	var b strings.Builder
	// 取代关系：本条现行版本取代了哪条旧记忆（旧版只在 history/告警 read 里）。
	if row, err := t.m.store.Get(ctx, name); err == nil && row.Supersedes != "" {
		fmt.Fprintf(&b, "取代：%s\n", row.Supersedes)
	}
	// 按时间线（旧→新）列出每一版：版本号、log id、有效时间（取日志
	// valid_from，与 read/index 的生效/失效日期一致；老日志回落写入时刻）、
	// op、旧→新、reason。
	for i := len(changes) - 1; i >= 0; i-- {
		c := changes[i]
		when := c.ValidFrom
		if when.IsZero() {
			when = c.At
		}
		fmt.Fprintf(&b, "- v%d #%d %s %s (%s) %s\n", len(changes)-i, c.ID,
			when.Format("2006-01-02 15:04"), c.Op, c.Sess, c.Reason)
		if c.OldBody != "" || c.NewBody != "" {
			fmt.Fprintf(&b, "  旧→新：%s → %s\n",
				clipOneLine(c.OldBody, 80), clipOneLine(c.NewBody, 80))
		}
	}
	// 复验流水（memory_verify）：判定 + 一句依据，供人工回看/回放。
	if vers, err := t.m.store.VerifyLog(ctx, name, 10); err == nil {
		for _, v := range vers {
			fmt.Fprintf(&b, "- verify %s %s — %s\n", v.Verdict,
				v.At.Format("2006-01-02 15:04"), v.Reason)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// revert 回退一条记忆：默认撤最近一次变更；给 log_id 则精确回到那次的
// 新状态。回退自身也进流水（sess='revert'），可无限互滚。
func (t memTool) revert(ctx context.Context, in toolArgs) (string, error) {
	name := CleanName(in.Name)
	if name == "" {
		return "", fmt.Errorf("revert needs name")
	}
	if err := t.m.store.Revert(ctx, name, in.LogID); err != nil {
		return "", err
	}
	if in.LogID > 0 {
		return fmt.Sprintf("reverted %s to log #%d", name, in.LogID), nil
	}
	return "reverted: " + name + " (one step)", nil
}
