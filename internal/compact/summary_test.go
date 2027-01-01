package compact

import (
	"strings"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
)

// parseSummary 接受常见格式变体，包括生产事故里的 `# SUMMARY`（缺字面冒号）。
func TestParseSummaryVariants(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
		ok   bool
	}{
		{"literal colon", "ANALYSIS:\nstuff\n\nSUMMARY:\nsummary body", "summary body", true},
		{"hash heading no colon", "ANALYSIS:\nstuff\n\n# SUMMARY\nsummary body", "summary body", true},
		{"h2 heading colon", "## Summary:\nsummary body", "summary body", true},
		{"bold colon next line", "**SUMMARY:**\nsummary body", "summary body", true},
		{"bold inline", "**SUMMARY**: summary body", "summary body", true},
		{"full-width colon", "SUMMARY：中文摘要", "中文摘要", true},
		{"colon same line", "SUMMARY: inline body", "inline body", true},
		{"plain heading", "SUMMARY\nline 1\nline 2", "line 1\nline 2", true},
		{"inline fallback", "ANALYSIS: x\n\nSUMMARY: tail", "tail", true},
		{"missing section", "ANALYSIS:\nno summary here", "", false},
		{"empty section", "SUMMARY:\n   \n", "", false},
		{"empty bold heading", "**SUMMARY:**\n", "", false},
	}
	for _, tc := range cases {
		got, ok := parseSummary(tc.out)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Fatalf("%s: parseSummary(%q) = %q, %v; want %q, %v", tc.name, tc.out, got, ok, tc.want, tc.ok)
		}
	}
}

// 摘要响应是 `# SUMMARY` 标题形态：一次调用直接成功，不触发重试。
func TestSummaryAcceptsHashHeading(t *testing.T) {
	llm := &fakeLLM{replies: []string{"ANALYSIS:\nstuff happened\n\n# SUMMARY\nhash heading body"}}
	c, st, ctx := newTestCompactor(t, llm)
	view := recordAll(t, st, ctx, chatOf(22, "ok", big(16_000))...)
	next, err := c.Maintain(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	if llm.calls() != 1 {
		t.Fatalf("LLM calls = %d, want 1 (valid # SUMMARY variant must not retry)", llm.calls())
	}
	if !summaryContains(next, "hash heading body") {
		t.Fatalf("summary missing parsed body: %v", viewContents(next))
	}
}

// 解析失败重试一次并成功；重试请求带「必须输出字面 SUMMARY:」的指令。
func TestSummaryRetriesUnparsableOnce(t *testing.T) {
	llm := &fakeLLM{replies: []string{
		"ANALYSIS:\nforgot the heading",
		"SUMMARY:\nretried summary",
	}}
	c, st, ctx := newTestCompactor(t, llm)
	view := recordAll(t, st, ctx, chatOf(22, "ok", big(16_000))...)
	next, err := c.Maintain(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	if llm.calls() != 2 {
		t.Fatalf("LLM calls = %d, want 2 (one retry)", llm.calls())
	}
	if len(llm.systems) < 2 || !strings.Contains(llm.systems[1], `"SUMMARY:"`) {
		t.Fatalf("retry prompt missing explicit SUMMARY: instruction: %q", llm.systems)
	}
	if !summaryContains(next, "retried summary") {
		t.Fatalf("summary missing retried body: %v", viewContents(next))
	}
}

// 压缩失败留痕：调用错误与（重试后仍）解析失败都落库，保留发送形态、
// 原始响应与错误原文，可按会话读回。
func TestCompactionFailureTrace(t *testing.T) {
	llm := &fakeLLM{
		errs:    []error{errBoom, nil},
		replies: []string{"", "unparsable first", "unparsable retry"},
	}
	c, st, ctx := newTestCompactor(t, llm)
	sc, _ := scope.FromContext(ctx)
	view := recordAll(t, st, ctx, chatOf(22, "ok", big(16_000))...)

	if _, err := c.Maintain(ctx, view); err != nil {
		t.Fatalf("summary call failure must not fail the turn: %v", err)
	}
	if _, err := c.Maintain(ctx, view); err != nil {
		t.Fatalf("unparsable summary must not fail the turn: %v", err)
	}
	failures, err := st.LoadCompactFailures(ctx, sc.SessionID)
	if err != nil || len(failures) != 2 {
		t.Fatalf("failures = %d, %v; want 2", len(failures), err)
	}
	callErr := failures[0]
	if callErr.Reason != "auto" || callErr.Class != "summary_call_error" ||
		!strings.Contains(callErr.Error, "summary_call_error") || !strings.Contains(callErr.Error, "boom") {
		t.Fatalf("call failure record = %+v", callErr)
	}
	if !strings.Contains(callErr.Payload, "NEW EVENTS") || callErr.Response != "" {
		t.Fatalf("call failure trace = %+v", callErr)
	}
	parseErr := failures[1]
	if parseErr.Class != "summary_unparsable" || !strings.Contains(parseErr.Error, "summary_unparsable") {
		t.Fatalf("parse failure record = %+v", parseErr)
	}
	if parseErr.Response != "unparsable retry" || !strings.Contains(parseErr.Payload, "NEW EVENTS") ||
		!strings.Contains(parseErr.Payload, "parsable SUMMARY") {
		t.Fatalf("parse failure trace = %+v", parseErr)
	}
}

func summaryContains(view []agent.Message, sub string) bool {
	for _, m := range view {
		if m.Kind == agent.KindSummary && strings.Contains(m.Content, sub) {
			return true
		}
	}
	return false
}
