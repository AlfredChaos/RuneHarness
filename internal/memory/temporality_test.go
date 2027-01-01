package memory

// 时效与因果（issue #20，提案 v2 §2.7）的单元与回归测试：
// 三问回归门在 temporality_gate_test.go；迁移幂等见 migrate_test.go。
// 这里覆盖纯函数（编年排序）、dream 注入 valid_from / 因果模板、取代链
// 告警与长正文分页告警。

import (
	"encoding/json"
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
