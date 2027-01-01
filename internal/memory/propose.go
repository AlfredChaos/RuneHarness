package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode"

	"runeharness/internal/scope"
)

// Decision 是当场裁决器对一条 propose 的结论。
type Decision string

const (
	DecisionAdd       Decision = "add"
	DecisionUpdate    Decision = "update"
	DecisionSupersede Decision = "supersede"
	DecisionReject    Decision = "reject"
	DecisionAsk       Decision = "ask"
)

// Verdict 是 propose 的裁决结果；Reply 是模型当轮可直接对用户说的回执。
type Verdict struct {
	Decision Decision
	Name     string
	Target   string // 冲突/被取代/被更新的旧条目名
	Reason   string
	Question string // ask：给用户的一句话
	Saved    bool
	Queued   bool
	Reply    string
}

// Render 渲染成工具结果：状态行供模型判断，reply 行供模型当轮回执。
func (v Verdict) Render() string {
	var b strings.Builder
	fmt.Fprintf(&b, "decision: %s\n", v.Decision)
	if v.Name != "" {
		fmt.Fprintf(&b, "name: %s\n", v.Name)
	}
	if v.Target != "" && v.Target != v.Name {
		fmt.Fprintf(&b, "target: %s\n", v.Target)
	}
	switch {
	case v.Saved:
		b.WriteString("status: saved\n")
	case v.Queued:
		b.WriteString("status: queued\n")
	default:
		b.WriteString("status: not_saved\n")
	}
	if v.Reason != "" {
		fmt.Fprintf(&b, "reason: %s\n", v.Reason)
	}
	if v.Question != "" {
		fmt.Fprintf(&b, "question: %s\n", v.Question)
	}
	if v.Reply != "" {
		fmt.Fprintf(&b, "reply: %s", v.Reply)
	}
	return strings.TrimRight(b.String(), "\n")
}

const pendingPrefix = "propose_pending:"

// 排队确认记录里的目标种类：row 指向库里已存在的旧条（冲突对象/同名旧条），
// rule 指向 L0 规则名（可能只存在于画像配置，未必有库行）。confirm=true 按
// 这里的 target 落库，不允许重新解析出另一个目标。
const (
	targetKindRow  = "row"
	targetKindRule = "rule"
)

// pendingRecord 是排队的确认记录：Op 平铺序列化（兼容旧记录），附加 ask 时
// 回答的用户确认对象 target（Op.Target）与 target_kind。
type pendingRecord struct {
	Op
	TargetKind string `json:"target_kind,omitempty"`
}

func pendingKey(name string) string { return pendingPrefix + name }

// hasPending 报告 name 是否有等待用户确认的提案（confirm=true 的前置）。
func (m *Memory) hasPending(ctx context.Context, name string) bool {
	return m.pendingFor(ctx, name, "")
}

// pendingRecordFor 读取 name 的排队确认记录；缺失或损坏返回 false。
func (m *Memory) pendingRecordFor(ctx context.Context, name string) (pendingRecord, bool) {
	v, err := m.store.Meta(ctx, pendingKey(name))
	if err != nil || v == "" {
		return pendingRecord{}, false
	}
	var rec pendingRecord
	if json.Unmarshal([]byte(v), &rec) != nil {
		return pendingRecord{}, false
	}
	return rec, true
}

// pendingFor 报告 name 是否有指定种类（propose / invalidate）的排队确认；
// confirm=true 必须命中对应种类，propose 的排队不能给 forget 放行。
func (m *Memory) pendingFor(ctx context.Context, name, kind string) bool {
	rec, ok := m.pendingRecordFor(ctx, name)
	if !ok {
		return false
	}
	if kind == "" {
		return true
	}
	return rec.Kind == kind
}

func (m *Memory) queuePending(ctx context.Context, p Op, targetKind string) {
	if p.Kind == "" {
		p.Kind = "propose"
	}
	rec := pendingRecord{Op: p, TargetKind: targetKind}
	b, err := json.Marshal(rec)
	if err == nil {
		err = m.store.SetMeta(ctx, pendingKey(p.Name), string(b))
	}
	if err != nil {
		slog.Warn("memory: propose queue failed", "name", p.Name, "err", err)
	}
}

func (m *Memory) clearPending(ctx context.Context, name string) {
	if err := m.store.SetMeta(ctx, pendingKey(name), ""); err != nil {
		slog.Warn("memory: propose clear failed", "name", name, "err", err)
	}
}

// opLooksLikeSecret 扫描会落库的每个字段：正文/描述/理由/实体/关联。
func opLooksLikeSecret(p Op) bool {
	if LooksLikeSecret(p.Descr) || LooksLikeSecret(p.Body) || LooksLikeSecret(p.Reason) {
		return true
	}
	for _, e := range p.Entities {
		if LooksLikeSecret(e) {
			return true
		}
	}
	for _, r := range p.Related {
		if LooksLikeSecret(r) {
			return true
		}
	}
	return false
}

// adjudicate 拿提案与候选旧条（L0/L1 + related/entities 命中）对比，输出
// add/update/supersede/reject/ask。只有非 L0 且无冲突（或用户已确认）才
// 落库；落库前过 8KB、密钥扫描、类型校验，经 ApplyOps 写 memory_log。
func (m *Memory) adjudicate(ctx context.Context, p Op, confirm bool) (Verdict, error) {
	p.Name = CleanName(p.Name)
	reject := func(reason string) (Verdict, error) {
		return Verdict{
			Decision: DecisionReject, Name: p.Name, Reason: reason,
			Reply: fmt.Sprintf("没保存：%s。按这个原因自然回应，不要推辞。", reason),
		}, nil
	}
	if p.Name == "" {
		return reject("name is required")
	}
	if !m.prof.ValidType(p.Type) {
		return reject(fmt.Sprintf("unknown type %q (want one of: %s)",
			p.Type, strings.Join(m.prof.Order, ", ")))
	}
	if p.Descr == "" || p.Body == "" {
		return reject("description and body are required")
	}
	if strings.TrimSpace(p.Reason) == "" {
		return reject("reason is required")
	}
	if ok, why := capContent(&p); !ok {
		return reject(why)
	}
	if opLooksLikeSecret(p) {
		return reject("content looks like a credential")
	}
	if isOneOff(p.Descr) || isOneOff(p.Body) {
		return reject("one-off statement")
	}
	var pending pendingRecord
	if confirm {
		rec, ok := m.pendingRecordFor(ctx, p.Name)
		if !ok || rec.Kind != "propose" {
			return reject("no pending proposal for " + p.Name + "; ask the user first")
		}
		pending = rec
	}
	confirmed := confirm

	// L0 规则（story-rules）改动必须经用户明确确认；未确认只排队并问一句。
	if m.isL0(p.Name) && !confirmed {
		return m.ask(ctx, p, p.Name, targetKindRule, "L0 rule needs explicit user confirmation",
			fmt.Sprintf("修改规则《%s》需要你确认，确认吗？", p.Name)), nil
	}

	rows, err := m.store.BodiesOf(ctx, nil)
	if err != nil {
		return Verdict{}, err
	}
	byName := make(map[string]Row, len(rows))
	for _, r := range rows {
		byName[r.Name] = r
	}
	if confirmed {
		// confirm=true 只按 ask 时记录的目标落库：目标缺失/已删/已失效/与本次
		// 提案明显不符都拒绝，绝不重新 pickConflict 换目标写库。
		target := CleanName(pending.Target)
		if target == "" {
			return reject("pending proposal has no target; submit without confirm to ask again")
		}
		if pending.TargetKind == targetKindRule {
			if target != p.Name {
				return reject("pending target 《" + target + "》 does not match this proposal; ask the user again")
			}
			// L0 规则可能只存在于画像配置：确认后按自身名字落库，不去取代别的条目。
			if old, ok := byName[p.Name]; ok {
				return m.adjudicateExisting(ctx, p, old, true)
			}
			if row, err := m.store.Get(ctx, p.Name); err == nil && row.Invalid() {
				return reject("pending target 《" + target + "》 is no longer active; ask the user again")
			} else if err != nil && !errors.Is(err, ErrNotFound) {
				return Verdict{}, err
			}
			return m.apply(ctx, p, DecisionAdd, "")
		}
		targetRow, err := m.store.Get(ctx, target)
		if errors.Is(err, ErrNotFound) {
			return reject("pending target 《" + target + "》 no longer exists; ask the user again")
		}
		if err != nil {
			return Verdict{}, err
		}
		if targetRow.Invalid() {
			return reject("pending target 《" + target + "》 is no longer active; ask the user again")
		}
		if target == p.Name {
			if old, ok := byName[p.Name]; ok {
				return m.adjudicateExisting(ctx, p, old, true)
			}
			return reject("pending target 《" + target + "》 is no longer active; ask the user again")
		}
		if _, exists := byName[p.Name]; exists {
			return reject("proposal name " + p.Name + " already exists; pending target 《" + target + "》 no longer matches; ask the user again")
		}
		if conflictScore(p, targetRow) == 0 {
			return reject("pending target 《" + target + "》 does not match this proposal; ask the user again")
		}
		return m.apply(ctx, p, DecisionSupersede, target)
	}
	if old, ok := byName[p.Name]; ok {
		return m.adjudicateExisting(ctx, p, old, confirmed)
	}
	target, ok := m.pickConflict(p, rows)
	if !ok {
		return m.apply(ctx, p, DecisionAdd, "")
	}
	if m.isL0(target.Name) && !confirmed {
		return m.ask(ctx, p, target.Name, targetKindRow, "conflicts with L0 rule; needs explicit user confirmation",
			fmt.Sprintf("和规则《%s》冲突，保留哪个？（修改 L0 规则需要你确认）", target.Name)), nil
	}
	if hasChangeCue(p.Reason) || hasChangeCue(p.Body) {
		return m.apply(ctx, p, DecisionSupersede, target.Name)
	}
	return m.ask(ctx, p, target.Name, targetKindRow, "conflicts with existing memory",
		fmt.Sprintf("和《%s》冲突，保留哪个？", target.Name)), nil
}

func (m *Memory) adjudicateExisting(ctx context.Context, p Op, old Row, confirmed bool) (Verdict, error) {
	if strings.TrimSpace(old.Body) == strings.TrimSpace(p.Body) &&
		old.Descr == p.Descr && old.Type == p.Type {
		return Verdict{
			Decision: DecisionReject, Name: p.Name, Target: old.Name,
			Reason: "duplicate: identical memory already exists",
			Reply:  fmt.Sprintf("这条已经记着了：《%s》。", p.Name),
		}, nil
	}
	// 新正文完整包含旧正文 = 增量补充，旧内容未丢 → update。
	if old.Body != "" && strings.Contains(p.Body, old.Body) {
		return m.apply(ctx, p, DecisionUpdate, old.Name)
	}
	// 明确的变化信号或用户已确认 → supersede；否则是同题冲突，问一句。
	if confirmed || hasChangeCue(p.Reason) || hasChangeCue(p.Body) {
		return m.apply(ctx, p, DecisionSupersede, old.Name)
	}
	return m.ask(ctx, p, old.Name, targetKindRow, "conflicts with existing memory",
		fmt.Sprintf("和《%s》冲突，保留哪个？", old.Name)), nil
}

func (m *Memory) ask(ctx context.Context, p Op, target, targetKind, reason, question string) Verdict {
	p.Target = target
	m.queuePending(ctx, p, targetKind)
	return Verdict{
		Decision: DecisionAsk, Name: p.Name, Target: target,
		Reason: reason, Question: question, Queued: true,
		Reply: fmt.Sprintf("先问用户：%s（还没保存；用户确认后用 confirm=true 再提交同一提案）", question),
	}
}

// apply 落库并返回回执。DecisionSupersede 且 target 不同名时：写新条 +
// 软失效旧条（同事务，两条都进 memory_log）；同名 supersede 保留旧值在流水。
func (m *Memory) apply(ctx context.Context, p Op, d Decision, target string) (Verdict, error) {
	sc, _ := scope.FromContext(ctx)
	var ops []Op
	switch d {
	case DecisionAdd:
		p.Kind = "upsert"
		ops = []Op{p}
	case DecisionUpdate:
		p.Kind = "update"
		ops = []Op{p}
	case DecisionSupersede:
		p.Kind = "supersede"
		if target != "" && target != p.Name {
			// 不同名更替：supersedes 指向旧条，ApplyOps 在同一事务里写新条 +
			// 软失效旧条（旧条 invalidate 流水与 "superseded by <新名>" 理由）。
			p.Supersedes = target
		}
		ops = []Op{p}
	}
	if err := m.store.ApplyOps(ctx, ops, sc.SessionID); err != nil {
		return Verdict{}, err
	}
	m.markDirty(sc)
	m.clearPending(ctx, p.Name)
	v := Verdict{Decision: d, Name: p.Name, Target: target, Reason: p.Reason, Saved: true}
	switch d {
	case DecisionAdd:
		v.Reply = fmt.Sprintf("记下了：《%s》已保存，下一轮起生效。", p.Name)
	case DecisionUpdate:
		v.Reply = fmt.Sprintf("记下了：《%s》已更新，下一轮起生效。", p.Name)
	case DecisionSupersede:
		if target != "" && target != p.Name {
			v.Reply = fmt.Sprintf("记下了：《%s》已替代《%s》，下一轮起生效。", p.Name, target)
		} else {
			v.Reply = fmt.Sprintf("记下了：《%s》已更新（旧版作废，history 可见），下一轮起生效。", p.Name)
		}
	}
	return v, nil
}

// pickConflict 在候选集（L0/L1 + related/entities 命中）里找与提案同题的
// 旧条。候选入池理由不等于冲突对象：只有 name/descr 命中才算同题冲突，
// related/entities 仅决定谁有资格被比较；同分时 related 链接与 L0/L1 优先。
func (m *Memory) pickConflict(p Op, rows []Row) (Row, bool) {
	cfg := m.injectCfg()
	l1 := map[string]bool{}
	for _, n := range cfg.ProfileNames {
		l1[n] = true
	}
	for _, pe := range cfg.Pinned {
		l1[pe.Name] = true
	}
	var best Row
	bestScore, bestTie := 0, -1
	for _, r := range rows {
		if r.Name == p.Name {
			continue
		}
		inPool := m.isL0(r.Name) || l1[r.Name] || m.prof.Types[r.Type].AlwaysInject ||
			slices.Contains(p.Related, r.Name) || slices.Contains(r.Related, p.Name) ||
			sharesEntity(p.Entities, r.Entities)
		if !inPool {
			continue
		}
		score := conflictScore(p, r)
		if score == 0 {
			continue
		}
		tie := 0
		if slices.Contains(p.Related, r.Name) || slices.Contains(r.Related, p.Name) {
			tie += 2
		}
		if m.isL0(r.Name) {
			tie += 2
		} else if l1[r.Name] {
			tie++
		}
		if score > bestScore || (score == bestScore && tie > bestTie) {
			best, bestScore, bestTie = r, score, tie
		}
	}
	return best, bestScore > 0
}

// conflictScore 只认同题信号：name token 重叠最高，descr token 重叠次之；
// related 链接只是候选入池理由（同分 tie-break 在 pickConflict），单凭
// related 命中不算冲突。
func conflictScore(p Op, r Row) int {
	if tokenOverlap(p.Name, r.Name) >= 1 {
		return 3
	}
	if tokenOverlap(p.Descr, r.Descr) >= 2 {
		return 2
	}
	return 0
}

func (m *Memory) isL0(name string) bool {
	return slices.Contains(m.injectCfg().L0, name)
}

func sharesEntity(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, e := range a {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			set[e] = true
		}
	}
	for _, e := range b {
		if set[strings.ToLower(strings.TrimSpace(e))] {
			return true
		}
	}
	return false
}

// tokenStop 过滤通用词/通用双字，避免「用户」「偏好」这类词造成误冲突。
var tokenStop = map[string]bool{
	"user": true, "users": true, "preference": true, "preferences": true, "pref": true,
	"note": true, "info": true, "memory": true, "profile": true, "the": true,
	"and": true, "for": true, "with": true,
	"用户": true, "偏好": true, "记忆": true, "喜欢": true, "现在": true,
	"今天": true, "时候": true, "这个": true, "那个": true,
}

// textTokens 把 slug/描述切成可比较的 token：ASCII 按词（≥2 字符）、
// Han 连续段取相邻二元组；停用词丢弃。
func textTokens(s string) map[string]bool {
	out := map[string]bool{}
	rs := []rune(strings.ToLower(s))
	var buf []rune
	flush := func() {
		if len(buf) >= 2 {
			if w := string(buf); !tokenStop[w] {
				out[w] = true
			}
		}
		buf = buf[:0]
	}
	for i := range len(rs) {
		r := rs[i]
		switch {
		case unicode.Is(unicode.Han, r):
			flush()
			if i+1 < len(rs) && unicode.Is(unicode.Han, rs[i+1]) {
				if bi := string(rs[i : i+2]); !tokenStop[bi] {
					out[bi] = true
				}
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			buf = append(buf, r)
		default:
			flush()
		}
	}
	flush()
	return out
}

func tokenOverlap(a, b string) int {
	ta, tb := textTokens(a), textTokens(b)
	n := 0
	for t := range ta {
		if tb[t] {
			n++
		}
	}
	return n
}

var changeCues = []string{
	"改为", "改成", "换成", "换为", "不再", "更新", "取代", "纠正", "改口",
	"已经", "现在", "以后", "instead", "no longer", "changed", "update",
	"replace", "correct", "supersede", "now",
}

// hasChangeCue 报告文本是否带"改口/更新"信号——有信号时冲突直接 supersede
// 并留旧值流水，没有信号时一律 ask，不静默覆盖。
func hasChangeCue(s string) bool {
	s = strings.ToLower(s)
	for _, c := range changeCues {
		if strings.Contains(s, strings.ToLower(c)) {
			return true
		}
	}
	return false
}

var (
	oneOffTimes  = []string{"今天", "今晚", "昨天", "刚才", "刚刚", "这会儿", "此刻", "明天", "后天"}
	oneOffStates = []string{"好累", "很累", "有点累", "累了", "好困", "困了", "好饿", "饿了",
		"好烦", "烦死", "心情不好", "不开心", "难受", "崩溃", "好无聊", "睡不着", "生气", "难过"}
	durableCues = []string{"以后", "今后", "每次", "总是", "一直", "习惯", "偏好", "喜欢",
		"讨厌", "规则", "约定", "决定", "名字", "生日", "住在", "工作", "不要", "别"}
)

// isOneOff 识别一次性情绪/状态陈述（「今天好累」）：有当下状态词、没有
// 长期/习惯语义；带当下时间词或短句即拒，不落库。
func isOneOff(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range durableCues {
		if strings.Contains(s, c) {
			return false
		}
	}
	state := false
	for _, c := range oneOffStates {
		if strings.Contains(s, c) {
			state = true
			break
		}
	}
	if !state {
		return false
	}
	for _, c := range oneOffTimes {
		if strings.Contains(s, c) {
			return true
		}
	}
	return len([]rune(s)) <= 20
}
