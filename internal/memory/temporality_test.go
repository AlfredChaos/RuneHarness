package memory

// 时效与因果（issue #20，提案 v2 §2.7）的单元与回归测试：
// 三问回归门在 temporality_gate_test.go；迁移幂等见 migrate_test.go。
// 这里覆盖纯函数（编年排序）、dream 注入 valid_from / 因果模板、取代链
// 告警与长正文分页告警。

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"runeharness/internal/agent"
	"runeharness/internal/session"
)

func TestChronicleHelpers(t *testing.T) {
	// 一行一件：按日期升序，且长度不变（只重排、不改写）。
	in := "- 2026-10-18: 叫停\n- 2026-09-22: 生日\n- 2026-12-29: 约定\n"
	want := "- 2026-09-22: 生日\n- 2026-10-18: 叫停\n- 2026-12-29: 约定\n"
	if got := sortChronicleBody(in); got != want {
		t.Fatalf("sortChronicleBody:\n got %q\nwant %q", got, want)
	}
	if len(sortChronicleBody(in)) != len(in) {
		t.Fatal("sort must not change length")
	}
	// 多行因果块：续行跟着块首日期走；前导标题留在最前。
	blocks := "编年\n" +
		"- 2026-12-29 决定：中午只发一条\n  起因：她中午太忙\n  状态：生效中\n" +
		"- 2026-09-22: 生日\n" +
		"- 2026-12-29 决定：晚上只发一条\n  起因：她晚上有空"
	got := sortChronicleBody(blocks)
	iSep := strings.Index(got, "2026-09-22")
	iMid := strings.Index(got, "中午只发一条")
	iEve := strings.Index(got, "晚上只发一条")
	if !(strings.HasPrefix(got, "编年\n") && iSep < iMid && iMid < iEve) ||
		strings.Index(got, "起因：她中午太忙") > iEve {
		t.Fatalf("blocks not sorted asc / continuation detached:\n%s", got)
	}
	// 无日期行原样返回；同日期稳定排序。
	plain := "没有日期的正文\n第二行"
	if sortChronicleBody(plain) != plain {
		t.Fatal("body without dates must be unchanged")
	}
	same := "- 2026-10-18: 第一件\n- 2026-10-18: 第二件\n"
	if sortChronicleBody(same) != same {
		t.Fatalf("same-date order must be stable: %q", sortChronicleBody(same))
	}
	// 渲染钩子按类型选择：编年型排好序，其余类型原样。
	if m, _ := newCompanionMem(t, ""); m.bodyText(Row{Type: "bond", Body: in}) != want {
		t.Fatal("bodyText must sort chronicle bodies")
	}
	// 最新事件日期只看块首日期，不把续行里的告警日期当事件。
	body := "- 2026-09-22: a\n- 2026-12-29 决定：b\n  状态：已于 2027-01-01 被 c 取代\n"
	if got := latestChronicleDate(body); got != "2026-12-29" {
		t.Fatalf("latestChronicleDate = %q, want 2026-12-29", got)
	}
	if got := latestChronicleDate("no dates"); got != "" {
		t.Fatalf("latestChronicleDate(no dates) = %q", got)
	}
}

// dream：valid_from 取源消息时间（LLM 输出的 valid_from 被忽略）；因果模板
// 写进 prompt；跨名 supersede（supersedes 字段）在同事务失效旧条。
func TestDreamValidFromPromptAndCrossNameSupersede(t *testing.T) {
	src := time.Date(2026, 12, 31, 10, 0, 0, 0, time.Local)
	sess := &fakeSess{
		sessions: []session.Session{{ID: "s1", Kind: session.KindMain,
			Workspace: "/ws/proj", UpdatedAt: time.Now()}},
		rows: map[string][]agent.Message{
			"s1": {{ID: 7, Role: agent.RoleUser, Content: "以后中午别发消息了",
				CreatedAt: src.UnixMilli()}},
		},
	}
	llm := &fakeLLM{replies: []string{
		`[{"op":"supersede","name":"no-midday-ping","supersedes":"midday-ping",` +
			`"type":"project","description":"中午不再主动发消息",` +
			`"body":"2026-12-31 决定：中午不再主动发消息\n起因：她说中午开会\n结果：12:00 的 cron 停用\n状态：生效中",` +
			`"reason":"用户改口","valid_from":"1999-01-01"}]`,
	}}
	m, err := New(sess, llm, Config{DBPath: ":memory:", Profile: Lookup("coding")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxFor("t1", "/ws/proj", "cur")
	if err := m.store.SetMeta(ctx, metaLastVerify, time.Now().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "midday-ping", Type: "project", Descr: "中午主动消息",
		Body:      "2026-12-29 决定：中午发一条",
		ValidFrom: time.Date(2026, 12, 29, 9, 0, 0, 0, time.Local),
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dream(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"起因", "结果", "状态", "已于 YYYY-MM-DD 被", "不得改写", "编年", "supersedes",
	} {
		if !strings.Contains(llm.lastSys, want) {
			t.Fatalf("dream prompt missing causal/time rule %q:\n%s", want, llm.lastSys)
		}
	}
	cur, err := m.store.Get(ctx, "no-midday-ping")
	if err != nil || cur.Supersedes != "midday-ping" {
		t.Fatalf("cross-name supersede row: %+v err=%v", cur, err)
	}
	if cur.ValidFrom.Unix() != src.Unix() {
		t.Fatalf("valid_from = %v, want source message time %v (LLM 1999 must be ignored)",
			cur.ValidFrom, src)
	}
	old, err := m.store.Get(ctx, "midday-ping")
	if err != nil || !old.Invalid() || old.InvalidAt.Unix() != src.Unix() {
		t.Fatalf("old must be invalidated at source time: %+v err=%v", old, err)
	}
	heads, _ := m.store.List(ctx)
	if len(heads) != 1 || heads[0].Name != "no-midday-ping" {
		t.Fatalf("index must show only the current entry: %+v", heads)
	}
}

// 取代链 A←B←C：read A 的强制告警指向现行版本 C（不是中间版 B）。
func TestSupersedeChainWarningPointsToCurrent(t *testing.T) {
	m, ctx := newCompanionMem(t, "")
	tool := m.ReadTool()
	at := func(day int) time.Time {
		return time.Date(2026, 12, day, 9, 0, 0, 0, time.Local)
	}
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "eat-v1", Type: "expression", Descr: "饮食约定",
			Body: "v1", ValidFrom: at(29)},
		{Kind: "supersede", Name: "eat-v2", Type: "expression", Descr: "饮食约定",
			Body: "v2", ValidFrom: at(30), Supersedes: "eat-v1", Reason: "改为少吃"},
		{Kind: "supersede", Name: "eat-v3", Type: "expression", Descr: "饮食约定",
			Body: "v3", ValidFrom: at(31), Supersedes: "eat-v2", Reason: "改回正常吃"},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	out, err := tool.Run(ctx, json.RawMessage(`{"op":"read","name":"eat-v1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "被 eat-v3 取代，当前有效版本：eat-v3") {
		t.Fatalf("chain warning must point to current version eat-v3:\n%s", out)
	}
	heads, _ := m.store.List(ctx)
	if len(heads) != 1 || heads[0].Name != "eat-v3" {
		t.Fatalf("index must contain only the chain head: %+v", heads)
	}
}

// 同名 supersede 多版：索引只现行版，history 按时间线列 v1→v2→v3。
func TestSameNameSupersedeHistoryTimeline(t *testing.T) {
	m, ctx := newTestMem(t) // coding：project 落 L2 索引
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "reply-style", Type: "project", Descr: "回复风格",
			Body: "v1 body", ValidFrom: time.Date(2026, 12, 29, 9, 0, 0, 0, time.Local)},
		{Kind: "supersede", Name: "reply-style", Type: "project", Descr: "回复风格",
			Body: "v2 body", ValidFrom: time.Date(2026, 12, 30, 9, 0, 0, 0, time.Local), Reason: "补充"},
		{Kind: "supersede", Name: "reply-style", Type: "project", Descr: "回复风格",
			Body: "v3 body", ValidFrom: time.Date(2026, 12, 31, 9, 0, 0, 0, time.Local), Reason: "改口"},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	row, err := m.store.Get(ctx, "reply-style")
	if err != nil || row.Body != "v3 body" || row.ValidFrom.Format("2006-01-02") != "2026-12-31" ||
		row.Supersedes != "" {
		t.Fatalf("current row after same-name supersede: %+v err=%v", row, err)
	}
	idx, err := m.IndexText(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(idx, "] reply-style —") != 1 || !strings.Contains(idx, "现行 · 2026-12-31 起") ||
		strings.Contains(idx, "v1 body") || strings.Contains(idx, "v2 body") {
		t.Fatalf("index must show only current version with date/status:\n%s", idx)
	}
	hist, err := m.ReadTool().Run(ctx, json.RawMessage(`{"op":"history","name":"reply-style"}`))
	if err != nil {
		t.Fatal(err)
	}
	i1, i2, i3 := strings.Index(hist, "- v1 "), strings.Index(hist, "- v2 "), strings.Index(hist, "- v3 ")
	if i1 < 0 || i2 < 0 || i3 < 0 || !(i1 < i2 && i2 < i3) {
		t.Fatalf("history must list v1→v2→v3 in timeline order:\n%s", hist)
	}
	for _, want := range []string{"v1 body", "v2 body", "v3 body", "旧→新：", "补充", "改口"} {
		if !strings.Contains(hist, want) {
			t.Fatalf("history missing %q:\n%s", want, hist)
		}
	}
}

// 已被取代的长正文分页：每页都带强制告警且不超 4,096 字预算。
func TestSupersededLongBodyKeepsWarningOnEveryPage(t *testing.T) {
	m, ctx := newCompanionMem(t, "")
	tool := m.ReadTool()
	oldBody := strings.Repeat("旧", 5000)
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "old-long", Type: "expression", Descr: "旧版长正文",
			Body: oldBody, ValidFrom: time.Date(2026, 12, 29, 9, 0, 0, 0, time.Local)},
		{Kind: "supersede", Name: "new-short", Type: "expression", Descr: "新版",
			Body: "新正文", ValidFrom: time.Date(2026, 12, 31, 9, 0, 0, 0, time.Local),
			Supersedes: "old-long", Reason: "改口"},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	offset := 0
	seen := 0
	for seen < 5 {
		args, _ := json.Marshal(map[string]any{"op": "read", "name": "old-long", "offset": offset})
		out, err := tool.Run(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		seen++
		if n := utf8.RuneCountInString(out); n > readResultRunes {
			t.Fatalf("page %d = %d runes, exceeds %d", seen, n, readResultRunes)
		}
		if !strings.Contains(out, "⚠ 本条已于") || !strings.Contains(out, "当前有效版本：new-short") {
			t.Fatalf("page %d missing forced warning:\n%s", seen, out)
		}
		i := strings.LastIndex(out, "[more: offset=")
		if i < 0 {
			break
		}
		var next int
		if _, err := fmt.Sscanf(out[i:], "[more: offset=%d of 5000 chars]", &next); err != nil {
			t.Fatalf("bad paging footer: %v\n%s", err, out)
		}
		if next <= offset {
			t.Fatalf("paging did not advance: %d -> %d", offset, next)
		}
		offset = next
	}
	if seen < 2 {
		t.Fatalf("expected at least 2 pages for 5,000-char body, got %d", seen)
	}
}

// tidy 是对已有条目的合并/清洗，没有新源消息：不得把原条目的 valid_from
// 或跨名 supersede 旧条的 invalid_at 重置成整理当天；老数据 valid_from=0
// 时回落其展示口径的 updated_at，不回落 now。tidy 提示也带因果四段模板。
func TestTidyPreservesValidFromAndInvalidAt(t *testing.T) {
	raw := `[
	  {"op":"supersede","name":"beta","supersedes":"gamma","type":"project",
	   "description":"beta merged","body":"beta fact + gamma fact merged","reason":"gamma outdated"},
	  {"op":"merge-into","name":"alpha","target":"beta","reason":"alpha duplicate of beta"},
	  {"op":"supersede","name":"legacy","type":"project",
	   "description":"legacy cleaned","body":"legacy fact cleaned","reason":"cleanup"}
	]`
	llm := &fakeLLM{replies: []string{raw}}
	m, err := New(&fakeSess{}, llm, Config{DBPath: ":memory:", Profile: Lookup("coding")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxFor("t1", "/ws/proj", "cur")
	dec := func(day int) time.Time { return time.Date(2026, 12, day, 9, 0, 0, 0, time.Local) }
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "alpha", Type: "project", Descr: "alpha", Body: "alpha fact", ValidFrom: dec(20)},
		{Kind: "upsert", Name: "beta", Type: "project", Descr: "beta", Body: "beta fact", ValidFrom: dec(28)},
		{Kind: "upsert", Name: "gamma", Type: "project", Descr: "gamma", Body: "gamma old fact", ValidFrom: dec(10)},
		{Kind: "upsert", Name: "legacy", Type: "project", Descr: "legacy", Body: "legacy fact"},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	st, ok := m.store.(*store)
	if !ok {
		t.Fatalf("unexpected store %T", m.store)
	}
	// legacy 模拟 v4 老数据：valid_from=0，updated_at 钉在 12-15（展示回落日期）。
	if _, err := st.db.Exec(`UPDATE memories SET valid_from=0, updated_at=? WHERE name='legacy'`,
		dec(15).Unix()); err != nil {
		t.Fatal(err)
	}
	// 把 seeded 条目的 updated_at 也钉到各自日期，避免与“今天”混淆。
	for name, day := range map[string]int{"alpha": 20, "beta": 28, "gamma": 10} {
		if _, err := st.db.Exec(`UPDATE memories SET updated_at=? WHERE name=?`, dec(day).Unix(), name); err != nil {
			t.Fatal(err)
		}
	}

	merged, _ := m.tidy(ctx, false)
	if merged != 1 {
		t.Fatalf("tidy merged = %d, want 1 (alpha)", merged)
	}
	// tidy 提示带因果四段模板与取代措辞。
	for _, want := range []string{"起因", "结果", "状态", "已于 YYYY-MM-DD 被"} {
		if !strings.Contains(llm.lastSys, want) {
			t.Fatalf("tidy prompt missing causal template %q:\n%s", want, llm.lastSys)
		}
	}
	if _, err := m.store.Get(ctx, "alpha"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("merged source alpha should be deleted: %v", err)
	}
	beta, err := m.store.Get(ctx, "beta")
	if err != nil || beta.Body != "beta fact + gamma fact merged" || beta.Supersedes != "gamma" ||
		beta.ValidFrom.Format("2006-01-02") != "2026-12-28" {
		t.Fatalf("beta must keep original valid_from 2026-12-28 and supersedes gamma: %+v err=%v", beta, err)
	}
	gamma, err := m.store.Get(ctx, "gamma")
	if err != nil || !gamma.Invalid() ||
		gamma.InvalidAt.Format("2006-01-02") != "2026-12-28" {
		t.Fatalf("gamma invalid_at must be the superseding fact's effective time 2026-12-28: %+v err=%v", gamma, err)
	}
	legacy, err := m.store.Get(ctx, "legacy")
	if err != nil || legacy.ValidFrom.Format("2006-01-02") != "2026-12-15" {
		t.Fatalf("legacy valid_from=0 must fall back to old updated_at 2026-12-15, not tidy day: %+v err=%v", legacy, err)
	}
	idx, err := m.IndexText(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"现行 · 2026-12-28 起", "现行 · 2026-12-15 起",
	} {
		if !strings.Contains(idx, want) {
			t.Fatalf("index missing %q after tidy:\n%s", want, idx)
		}
	}
	if strings.Contains(idx, "gamma") || strings.Contains(idx, "alpha") {
		t.Fatalf("superseded/deleted entries leaked into index:\n%s", idx)
	}
	today := time.Now().Format("2006-01-02")
	if strings.Contains(idx, "现行 · "+today+" 起") {
		t.Fatalf("tidy reset a valid_from date to today (%s):\n%s", today, idx)
	}
	// 旧条 history 的 invalidate 有效时间与 read 的「已取代（日期）」一致。
	hist, err := m.ReadTool().Run(ctx, json.RawMessage(`{"op":"history","name":"gamma"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hist, "2026-12-28") {
		t.Fatalf("gamma history missing effective invalidation time 2026-12-28:\n%s", hist)
	}
}

// 悬空 supersedes 必须被拒：validateOps 无条件校验目标存在；ApplyOps 在目标
// 缺失或已非现行（UPDATE 影响 0 行）时报错并整批回滚。
func TestDanglingSupersedesRejectedEverywhere(t *testing.T) {
	m, ctx := newTestMem(t)
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "keep", Type: "project", Descr: "keep", Body: "keep body text",
		ValidFrom: time.Date(2026, 12, 20, 9, 0, 0, 0, time.Local),
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	// validateOps：op.Name 已存在、Supersedes 指向不存在的名字 → 拒收；
	// 合法的同名 supersede（无 supersedes）仍通过。
	ops := m.validateOps(ctx, []Op{
		{Kind: "supersede", Name: "keep", Type: "project", Descr: "keep",
			Body: "keep body text updated", Reason: "update", Supersedes: "ghost"},
		{Kind: "supersede", Name: "keep", Type: "project", Descr: "keep",
			Body: "keep body text updated", Reason: "update"},
	}, false)
	if len(ops) != 1 || ops[0].Supersedes != "" {
		t.Fatalf("dangling supersedes must be rejected, valid same-name kept: %+v", ops)
	}

	// ApplyOps 直接路径：新条 + 悬空 supersedes → 报错且整批回滚。
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "supersede", Name: "ghost-new", Supersedes: "ghost",
		Type: "project", Descr: "d", Body: "b", Reason: "r",
	}}, "s1"); err == nil {
		t.Fatal("ApplyOps must reject missing supersedes target")
	}
	if _, err := m.store.Get(ctx, "ghost-new"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rolled-back op leaked row: %v", err)
	}
	if h, _ := m.store.History(ctx, "ghost-new"); len(h) != 0 {
		t.Fatalf("rolled-back op leaked log: %+v", h)
	}
	// op.Name 已存在 + Supersedes 悬空：同样报错，keep 保持不变。
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "supersede", Name: "keep", Supersedes: "ghost",
		Type: "project", Descr: "keep", Body: "rewritten body text", Reason: "r",
	}}, "s1"); err == nil {
		t.Fatal("ApplyOps must reject dangling supersedes even when op.Name exists")
	}
	keep, err := m.store.Get(ctx, "keep")
	if err != nil || keep.Body != "keep body text" || keep.Supersedes != "" || keep.Invalid() {
		t.Fatalf("failed supersede damaged keep: %+v err=%v", keep, err)
	}

	// 目标已被取代（非现行）：ApplyOps 不能用 0 行 UPDATE 静默通过。
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "supersede", Name: "keep-v2", Supersedes: "keep",
			Type: "project", Descr: "keep v2", Body: "keep body text", Reason: "replace"},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "supersede", Name: "keep-v2", Supersedes: "keep",
		Type: "project", Descr: "keep v2", Body: "keep body text v3", Reason: "replace again",
	}}, "s1"); err == nil {
		t.Fatal("ApplyOps must reject supersedes target that is not current")
	}
	v2, err := m.store.Get(ctx, "keep-v2")
	if err != nil || v2.Body != "keep body text" || v2.Invalid() {
		t.Fatalf("failed 0-row supersede damaged keep-v2: %+v err=%v", v2, err)
	}
}

// forget 的自由文本 reason 不能伪造取代关系（旧条不可被重新读出）；取代者
// 被删除后旧条也按“无当前有效版本”处理。
func TestForgetReasonCannotForgeSupersedeAndDeletedSuccessorUnreadable(t *testing.T) {
	m, ctx := newTestMem(t)
	tool := m.ChatTool()
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "secret-note", Type: "project", Descr: "秘密",
			Body: "需要忘掉的正文", ValidFrom: time.Date(2026, 12, 20, 9, 0, 0, 0, time.Local)},
		{Kind: "upsert", Name: "old-fact", Type: "project", Descr: "旧事实",
			Body: "旧事实正文", ValidFrom: time.Date(2026, 12, 20, 9, 0, 0, 0, time.Local)},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	// 伪造 superseded by 前缀的 forget reason：read 必须仍当 forget 处理。
	out, err := tool.Run(ctx, json.RawMessage(
		`{"op":"forget","name":"secret-note","reason":"superseded by old-fact: user asked"}`))
	if err != nil || !strings.Contains(out, "invalidated: secret-note") {
		t.Fatalf("forget: %q err=%v", out, err)
	}
	read, err := tool.Run(ctx, json.RawMessage(`{"op":"read","name":"secret-note"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read, "no such memory") || strings.Contains(read, "需要忘掉的正文") {
		t.Fatalf("forged forget reason must not make forgotten entry readable: %q", read)
	}
	// 真正被取代的旧条可读且带告警。
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "supersede", Name: "new-fact", Supersedes: "old-fact", Type: "project",
		Descr: "新事实", Body: "新事实正文", Reason: "改口",
		ValidFrom: time.Date(2026, 12, 28, 9, 0, 0, 0, time.Local),
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	read, err = tool.Run(ctx, json.RawMessage(`{"op":"read","name":"old-fact"}`))
	if err != nil || !strings.Contains(read, "当前有效版本：new-fact") {
		t.Fatalf("superseded old entry should be readable with warning: %q err=%v", read, err)
	}
	// 删除 successor：旧条不再有现行有效版本 → 不可读（不显示已删除的名字）。
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "delete", Name: "new-fact", Reason: "user asked",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	if by, err := m.store.SupersededBy(ctx, "old-fact"); err != nil || by != "" {
		t.Fatalf("SupersededBy after successor deleted = %q err=%v, want empty", by, err)
	}
	read, err = tool.Run(ctx, json.RawMessage(`{"op":"read","name":"old-fact"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read, "no such memory") || strings.Contains(read, "new-fact") ||
		strings.Contains(read, "旧事实正文") {
		t.Fatalf("old entry with deleted successor must be treated as no current version: %q", read)
	}
}

// history 展示每版的实际有效时间（memory_log.valid_from），不是日志写入时刻。
func TestHistoryShowsEffectiveTime(t *testing.T) {
	m, ctx := newTestMem(t)
	tool := m.ReadTool()
	dec20 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.Local)
	dec28 := time.Date(2026, 12, 28, 9, 0, 0, 0, time.Local)
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "memo", Type: "project", Descr: "备忘",
			Body: "第一版", ValidFrom: dec20},
		{Kind: "supersede", Name: "memo", Type: "project", Descr: "备忘",
			Body: "第二版", Reason: "改口", ValidFrom: dec28},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	hist, err := m.store.History(ctx, "memo")
	if err != nil || len(hist) != 2 {
		t.Fatalf("history: %+v err=%v", hist, err)
	}
	if hist[0].ValidFrom.Format("2006-01-02") != "2026-12-28" ||
		hist[1].ValidFrom.Format("2006-01-02") != "2026-12-20" {
		t.Fatalf("log valid_from = %v / %v, want 12-28 / 12-20",
			hist[0].ValidFrom, hist[1].ValidFrom)
	}
	out, err := tool.Run(ctx, json.RawMessage(`{"op":"history","name":"memo"}`))
	if err != nil {
		t.Fatal(err)
	}
	i1, i2 := strings.Index(out, "2026-12-20"), strings.Index(out, "2026-12-28")
	if i1 < 0 || i2 < 0 || i1 > i2 {
		t.Fatalf("history must show effective dates 2026-12-20 then 2026-12-28:\n%s", out)
	}
	if today := time.Now().Format("2006-01-02"); today != "2026-12-20" && today != "2026-12-28" &&
		strings.Contains(out, today) {
		t.Fatalf("history must display effective time, not write day %s:\n%s", today, out)
	}
}
