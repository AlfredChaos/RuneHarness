package memory

// 时效与因果回归门（issue #20，提案 v2 §2.7 / §2.6 P2）：
// 三道确定性回归题，只走生产同款渲染与只读 memory 工具（不调 LLM）：
//   Q1 时序（timeline）  —— 编年正文服务端按日期升序，索引显示最新事件日期；
//   Q2 覆盖（supersede） —— 同题冲突只展示现行版本，旧版只在 history/带告警 read；
//   Q3 因果（cause-effect）—— 决定正文含决定/起因/结果/状态，read 给出取代关系与告警。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// seedTemporalFixture 写入三问共用的记忆夹具，并把目标条目挤到 L2 索引：
// 8 条 1,400B 的新 filler 占满 L1（11,264B）只余 ~64B，目标条目落索引。
func seedTemporalFixture(t *testing.T, m *Memory, ctx context.Context) {
	t.Helper()
	oldAt := time.Date(2026, 12, 29, 9, 0, 0, 0, time.Local)
	newAt := time.Date(2026, 12, 31, 9, 0, 0, 0, time.Local)
	oldBody := "2026-12-29 决定：中午只发一条主动消息\n起因：她中午太忙，不想连续打扰\n" +
		"结果：每天 12:00 只发一句\n状态：生效中"
	newBody := "2026-12-31 决定：中午不再主动发消息\n起因：她说中午开会不想被打扰\n" +
		"结果：12:00 的定时任务已停用\n状态：生效中"
	chronicle := "- 2026-10-18: 故事里小小狗被写成小月亮，Ray 叫停\n" +
		"- 2026-09-22: 她生日，一起吃了蛋糕\n" +
		"- 2026-12-29: 约定每天中午只发一条\n"
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "midday-greeting-v1", Type: "expression",
			Descr: "中午主动消息决定", Body: oldBody, ValidFrom: oldAt},
		{Kind: "supersede", Name: "midday-greeting-v2", Type: "expression",
			Descr: "中午主动消息决定", Body: newBody, ValidFrom: newAt,
			Supersedes: "midday-greeting-v1", Reason: "她改口说中午不想被打扰"},
		{Kind: "upsert", Name: "bond-stories", Type: "bond",
			Descr: "故事与重要事件", Body: chronicle, ValidFrom: newAt},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	var fillers []Op
	for i := range 8 {
		fillers = append(fillers, Op{Kind: "upsert", Name: fmt.Sprintf("filler-%02d", i),
			Type: "bond", Descr: "较新的共同经历", Body: bodyTag("FILLER", 1400)})
	}
	if err := m.store.ApplyOps(ctx, fillers, "s1"); err != nil {
		t.Fatal(err)
	}
	st, ok := m.store.(*store)
	if !ok {
		t.Fatalf("unexpected store %T", m.store)
	}
	now := time.Now()
	// 目标条目旧于 filler（10 天前，未到 stale 阈值），保证 filler 先占 L1。
	oldSec := now.Add(-10 * 24 * time.Hour).Unix()
	if _, err := st.db.Exec(`UPDATE memories SET updated_at=? WHERE name IN
		('midday-greeting-v2','bond-stories')`, oldSec); err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		if _, err := st.db.Exec(`UPDATE memories SET updated_at=? WHERE name=?`,
			now.Add(-time.Duration(i)*time.Minute).Unix(), fmt.Sprintf("filler-%02d", i)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTemporalityRegressionGate 是 #20 的三道回归题：任一所验事实在
// 索引 / memory read / memory history 任一面缺失即失败。
func TestTemporalityRegressionGate(t *testing.T) {
	m, ctx := newCompanionMem(t, "")
	seedTemporalFixture(t, m, ctx)
	// 结构化时间与取代关系落库：valid_from / invalid_at / supersedes 反向边。
	oldRow, err := m.store.Get(ctx, "midday-greeting-v1")
	if err != nil || !oldRow.Invalid() ||
		oldRow.ValidFrom.Format("2006-01-02") != "2026-12-29" ||
		oldRow.InvalidAt.Format("2006-01-02") != "2026-12-31" {
		t.Fatalf("old superseded row temporal fields: %+v err=%v", oldRow, err)
	}
	curRow, err := m.store.Get(ctx, "midday-greeting-v2")
	if err != nil || curRow.Invalid() || curRow.Supersedes != "midday-greeting-v1" ||
		curRow.ValidFrom.Format("2006-01-02") != "2026-12-31" {
		t.Fatalf("current row temporal fields: %+v err=%v", curRow, err)
	}
	if by, _ := m.store.SupersededBy(ctx, "midday-greeting-v1"); by != "midday-greeting-v2" {
		t.Fatalf("SupersededBy = %q, want midday-greeting-v2", by)
	}
	tool := m.ReadTool()
	read := func(name string) string {
		t.Helper()
		out, err := tool.Run(ctx, json.RawMessage(fmt.Sprintf(`{"op":"read","name":%q}`, name)))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "no such memory") {
			t.Fatalf("read %s miss: %q", name, out)
		}
		return out
	}
	hist := func(name string) string {
		t.Helper()
		out, err := tool.Run(ctx, json.RawMessage(fmt.Sprintf(`{"op":"history","name":%q}`, name)))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	r, err := m.Render(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idx := indexPart(r.Text)
	if idx == "" {
		t.Fatalf("missing L2 index:\n%s", r.Text)
	}
	for _, name := range []string{"bond-stories", "midday-greeting-v2"} {
		if !strings.Contains(idx, "] "+name+" —") {
			t.Fatalf("question fixture %s must be visible in index:\n%s", name, idx)
		}
	}
	// 索引行带状态与日期；被取代的旧版不并列。
	for _, want := range []string{
		"现行 · 2026-12-31 起", "编年 · 最新 2026-12-29",
	} {
		if !strings.Contains(idx, want) {
			t.Fatalf("index missing %q:\n%s", want, idx)
		}
	}
	if strings.Contains(idx, "midday-greeting-v1") {
		t.Fatalf("superseded memory leaked into index:\n%s", idx)
	}

	questions := []struct {
		id  string
		run func(t *testing.T)
	}{
		{
			id: "timeline",
			run: func(t *testing.T) {
				out := read("bond-stories")
				body := out[strings.Index(out, "\n\n")+2:]
				iSep := strings.Index(body, "2026-09-22")
				iOct := strings.Index(body, "2026-10-18")
				iDec := strings.Index(body, "2026-12-29")
				if iSep < 0 || iOct < 0 || iDec < 0 || !(iSep < iOct && iOct < iDec) {
					t.Fatalf("timeline: chronicle body not sorted ascending:\n%s", out)
				}
				for _, fact := range []string{
					"她生日，一起吃了蛋糕", "故事里小小狗被写成小月亮", "约定每天中午只发一条",
				} {
					if !strings.Contains(out, fact) {
						t.Fatalf("timeline: missing fact %q:\n%s", fact, out)
					}
				}
			},
		},
		{
			id: "supersede",
			run: func(t *testing.T) {
				cur := read("midday-greeting-v2")
				for _, want := range []string{"现行", "生效：2026-12-31 起", "取代：midday-greeting-v1"} {
					if !strings.Contains(cur, want) {
						t.Fatalf("supersede: current read missing %q:\n%s", want, cur)
					}
				}
				if strings.Contains(cur, "中午只发一条") {
					t.Fatalf("supersede: old conflicting statement must not appear in current read:\n%s", cur)
				}
				old := read("midday-greeting-v1")
				for _, want := range []string{
					"已取代（2026-12-31）",
					"⚠ 本条已于 2026-12-31 被 midday-greeting-v2 取代，当前有效版本：midday-greeting-v2",
				} {
					if !strings.Contains(old, want) {
						t.Fatalf("supersede: old read missing forced warning %q:\n%s", want, old)
					}
				}
				// 旧版只在 history 与带告警的 read 出现：history 时间线完整。
				ho := hist("midday-greeting-v1")
				if !strings.Contains(ho, "upsert") || !strings.Contains(ho, "invalidate") ||
					!strings.Contains(ho, "superseded by midday-greeting-v2") {
					t.Fatalf("supersede: old history incomplete:\n%s", ho)
				}
				if strings.Index(ho, "upsert") > strings.Index(ho, "invalidate") {
					t.Fatalf("supersede: history not in timeline order:\n%s", ho)
				}
			},
		},
		{
			id: "cause-effect",
			run: func(t *testing.T) {
				cur := read("midday-greeting-v2")
				for _, want := range []string{
					"决定：中午不再主动发消息",
					"起因：她说中午开会不想被打扰",
					"结果：12:00 的定时任务已停用",
					"状态：生效中",
					"取代：midday-greeting-v1",
				} {
					if !strings.Contains(cur, want) {
						t.Fatalf("cause-effect: current read missing %q:\n%s", want, cur)
					}
				}
				// 旧决定可经 read（带取代告警）追溯：起因链不断。
				old := read("midday-greeting-v1")
				for _, want := range []string{
					"决定：中午只发一条主动消息",
					"起因：她中午太忙，不想连续打扰",
					"当前有效版本：midday-greeting-v2",
				} {
					if !strings.Contains(old, want) {
						t.Fatalf("cause-effect: old decision chain missing %q:\n%s", want, old)
					}
				}
				// history 旧→新可回放每版正文。
				hn := hist("midday-greeting-v2")
				if !strings.Contains(hn, "取代：midday-greeting-v1") ||
					!strings.Contains(hn, "旧→新：") {
					t.Fatalf("cause-effect: new history missing supersedes/old→new:\n%s", hn)
				}
			},
		},
	}

	for _, q := range questions {
		if ok := t.Run(q.id, q.run); !ok {
			t.Fatalf("temporality gate question %s failed", q.id)
		}
		t.Logf("temporality gate PASS question=%s", q.id)
	}
}
