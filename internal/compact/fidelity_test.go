package compact

import (
	"context"
	"errors"
	"strings"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
)

// 防编造校验（#17）：引文/路径/blob 引用必须在输入里有原文，[correction]/
// [permanent] 事实行必须有会话依据。
func TestFidelityProblems(t *testing.T) {
	chunk := []agent.Message{
		{Role: agent.RoleUser, Content: "以后禁止说「我在」和「真好」，只写我指定的角色，参考 files/story.md"},
		{Role: agent.RoleAssistant, Content: "好的，我会注意。"},
		{Role: agent.RoleTool, ToolCallID: "t1", Content: "blob stored at blob://res-abc123；记忆库：简历红线必须写真实日期"},
	}
	cases := []struct {
		name               string
		summary            string
		wantHard, wantSoft string // 期望问题里包含的子串；空 = 该级通过
	}{
		{"grounded quote", "SUMMARY:\n- [correction] （2026-12-28）禁止出现「我在」「真好」", "", ""},
		{"grounded path", "SUMMARY:\n参考 `files/story.md` 与 `blob://res-abc123`。", "", ""},
		{"paraphrased quote is soft", "SUMMARY:\n用户说「你怎么这么慢」", "", "quote not found in input"},
		{"fabricated path is hard", "SUMMARY:\n读取 `internal/secret.go`", "path/reference not found in input", ""},
		// 归一化后会撞上真实路径，但原文没有这个字符串：必须判 hard。
		{"normalized-only path is hard", "SUMMARY:\n见 `files/storymd`", "path/reference not found in input", ""},
		{"fabricated blob ref is hard", "SUMMARY:\n见 blob://res-zzz999", "unknown blob ref", ""},
		{"fabricated fact line is soft", "SUMMARY:\n- [permanent] 用户想养一只会唱歌的猫头鹰", "", "not grounded"},
		// 短事实行（<4 个二元组）不能静默跳过：完全无依据也必须告警。
		{"short fabricated fact line is soft", "SUMMARY:\n- [permanent] 用户爱猫", "", "not grounded"},
		{"single-char fabricated fact is soft", "SUMMARY:\n- [permanent] 喵", "", "not grounded"},
		{"short grounded fact line", "SUMMARY:\n- [permanent] 只写角色", "", ""},
		{"fact line grounded in tool output", "SUMMARY:\n- [permanent] 简历红线：必须写真实日期", "", ""},
		{"grounded fact line", "SUMMARY:\n- [correction] （2026-12-28）只写我指定的角色，禁止说「我在」", "", ""},
		// 转述压低词面重合是正常的，只要有一个词元能在输入里找到就通过。
		{"paraphrased fact line", "SUMMARY:\n- [permanent] 用户要求只写指定的角色", "", ""},
	}
	for _, tc := range cases {
		hard, soft := fidelityProblems(tc.summary, chunk, "")
		check := func(level string, got []string, want string) {
			joined := strings.Join(got, "; ")
			if want == "" && len(got) > 0 {
				t.Errorf("%s: unexpected %s problems: %v", tc.name, level, got)
			}
			if want != "" && !strings.Contains(joined, want) {
				t.Errorf("%s: %s problems = %v, want substring %q", tc.name, level, got, want)
			}
		}
		check("hard", hard, tc.wantHard)
		check("soft", soft, tc.wantSoft)
	}
}

// 摘要编造引文：带纠正指令重试一次即通过（总调用 2 次），摘要来自重试结果。
func TestFabricatedSummaryRetriesOnce(t *testing.T) {
	llm := &fakeLLM{replies: []string{
		"ANALYSIS:\n...\n\nSUMMARY:\n用户说「原文没有的话」",
		"ANALYSIS:\n...\n\nSUMMARY:\n用户说「原文里的话」",
	}}
	c, st, ctx := newTestCompactor(t, llm)
	msgs := []agent.Message{{Role: agent.RoleSystem, Content: "sys"}}
	for n := 1; n <= 22; n++ {
		msgs = append(msgs, turn(n, "ok", "原文里的话 "+big(16_000))...)
	}
	view := recordAll(t, st, ctx, msgs...)
	next, err := c.Maintain(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	if llm.calls() != 2 {
		t.Fatalf("LLM calls = %d, want 2 (one fidelity retry)", llm.calls())
	}
	if len(llm.systems) < 2 || !strings.Contains(llm.systems[1], "not supported by the input") {
		t.Fatalf("retry prompt missing fidelity instruction: %q", llm.systems)
	}
	if !summaryContains(next, "原文里的话") {
		t.Fatalf("summary should come from the grounded retry: %v", viewContents(next))
	}
}

// soft 项（引文转述未逐字命中）重试后仍在：接受摘要并告警，不算失败。
func TestSoftUnverifiedSummaryAcceptedAfterRetry(t *testing.T) {
	bad := "SUMMARY:\n用户说「输入里没有的转述」"
	llm := &fakeLLM{replies: []string{bad, bad}}
	c, st, ctx := newTestCompactor(t, llm)
	view := recordAll(t, st, ctx, heavyChat(22, 16_000)...)
	next, err := c.Maintain(ctx, view)
	if err != nil {
		t.Fatalf("soft fidelity warning must not fail compaction: %v", err)
	}
	if llm.calls() != 2 {
		t.Fatalf("LLM calls = %d, want 2 (one corrective retry)", llm.calls())
	}
	if !summaryContains(next, "输入里没有的转述") {
		t.Fatalf("summary should be kept after retry: %v", viewContents(next))
	}
	if st, _ := c.loadState(ctx); st.Failures != 0 {
		t.Fatalf("failures = %d, want 0", st.Failures)
	}
}

// 重试后仍含明确编造（不存在的 blob 引用）：记 summary_fabricated 失败、
// 熔断计数 +1，原视图不变，失败现场（发送形态 + 原始响应）落库可回放；
// 连续 3 次后熔断断开。
func TestFabricatedSummaryFailsAndKeepsTrace(t *testing.T) {
	bad := "SUMMARY:\n见 blob://res-deadbeef"
	llm := &fakeLLM{replies: []string{bad, bad, bad, bad, bad, bad}}
	c, st, ctx := newTestCompactor(t, llm)
	sc, _ := scope.FromContext(ctx)
	view := recordAll(t, st, ctx, heavyChat(22, 16_000)...)
	for i := range 3 {
		next, err := c.Maintain(ctx, view)
		if err != nil {
			t.Fatalf("round %d: fabrication failure must not fail the turn: %v", i, err)
		}
		if agent.ViewHash(next) != agent.ViewHash(view) {
			t.Fatalf("round %d: history must stay unchanged on failure", i)
		}
	}
	if st, _ := c.loadState(ctx); st.Failures != 3 {
		t.Fatalf("failures = %d, want 3", st.Failures)
	}
	failures, err := st.LoadCompactFailures(ctx, sc.SessionID)
	if err != nil || len(failures) != 3 {
		t.Fatalf("failures = %d, %v; want 3", len(failures), err)
	}
	f := failures[0]
	if f.Class != "summary_fabricated" || !strings.Contains(f.Error, "summary_fabricated") {
		t.Fatalf("failure record = %+v", f)
	}
	if !strings.Contains(f.Payload, "NEW EVENTS") || f.Response != bad {
		t.Fatalf("failure trace lost: %+v", f)
	}
	if !strings.Contains(f.Payload, "not supported by the input") {
		t.Fatalf("retry payload should keep the corrective instruction: %+v", f)
	}
	// 第 4 次自动压缩熔断，不再调 API。
	calls := llm.calls()
	if _, err := c.Maintain(ctx, view); err != nil || llm.calls() != calls {
		t.Fatalf("open circuit: err=%v calls=%d want %d", err, llm.calls(), calls)
	}
	if _, err := c.Compact(ctx, view, "model"); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("err = %v, want ErrCircuitOpen", err)
	}
}

// 摘要产物 ≤8K token：模型无视预算时按 rune 裁剪并留省略标记。
func TestSummaryArtifactCappedAtBudget(t *testing.T) {
	llm := &fakeLLM{replies: []string{"SUMMARY:\n" + big(200_000)}}
	c, st, ctx := newTestCompactor(t, llm)
	view := recordAll(t, st, ctx, heavyChat(22, 16_000)...)
	out, err := c.Maintain(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	var summary *agent.Message
	for i := range out {
		if out[i].Kind == agent.KindSummary {
			summary = &out[i]
		}
	}
	if summary == nil {
		t.Fatal("no summary in view")
	}
	body := strings.TrimPrefix(summary.Content, summaryHeader)
	body = strings.TrimSuffix(body, summaryFooter)
	if got := TextTokens(body); got > summaryBudget {
		t.Fatalf("summary body = %d tokens > budget %d", got, summaryBudget)
	}
	if !strings.Contains(body, "[summary truncated]") {
		t.Fatalf("capped summary should carry truncation marker: %.60q", body)
	}
}

// 压缩前 flush 记忆（≤8,000 字由记忆层保证）：摘要前调用一次，参数是即将被
// 折叠的中段事件；flush 失败只告警，不阻断压缩。
func TestPreCompactionMemoryFlush(t *testing.T) {
	llm := &fakeLLM{}
	c, st, ctx := newTestCompactor(t, llm)
	var flushed []agent.Message
	calls := 0
	c.cfg.FlushMemory = func(_ context.Context, events []agent.Message) error {
		calls++
		flushed = events
		return errors.New("flush backend down")
	}
	view := recordAll(t, st, ctx, heavyChat(22, 16_000)...)
	next, err := c.Maintain(ctx, view)
	if err != nil {
		t.Fatalf("flush failure must not fail compaction: %v", err)
	}
	if calls != 1 || len(flushed) == 0 {
		t.Fatalf("flush calls=%d events=%d, want 1 non-empty call", calls, len(flushed))
	}
	for _, m := range flushed {
		if m.Role == agent.RoleSystem || m.Kind == agent.KindSummary {
			t.Fatalf("flush events must be middle events only, got %+v", m.Role)
		}
	}
	if !summaryContains(next, "summary #1") {
		t.Fatalf("compaction should still succeed after flush error: %v", viewContents(next))
	}
}
