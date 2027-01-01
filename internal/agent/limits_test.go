package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"runeharness/internal/tools"
)

// failTool 每次调用都失败，记录执行次数用于断言熔断后不再执行。
type failTool struct {
	spec tools.Spec
	ran  *int
}

func (t failTool) Spec() tools.Spec { return t.spec }
func (t failTool) Run(context.Context, json.RawMessage) (string, error) {
	*t.ran++
	return "", errors.New("boom")
}

// flakyTool 第 1、3 次失败，第 2 次成功：验证一次成功会清空同工具的连败计数。
type flakyTool struct {
	spec tools.Spec
	ran  *int
}

func (t flakyTool) Spec() tools.Spec { return t.spec }
func (t flakyTool) Run(context.Context, json.RawMessage) (string, error) {
	*t.ran++
	if *t.ran == 2 {
		return "ok", nil
	}
	return "", errors.New("boom")
}

func toolResultContents(hist []Message) []string {
	var out []string
	for _, m := range hist {
		if m.Role == RoleTool {
			out = append(out, m.Content)
		}
	}
	return out
}

// 每轮最多执行 4 次工具调用；触顶后下一次请求 tools=nil，模型给出最终回复。
func TestToolCallCapSendsNilTools(t *testing.T) {
	ran := 0
	reg := tools.NewRegistry(stubTool{spec: tools.Spec{Name: "t"}, ran: &ran, out: "ok"})
	calls := make([]Response, 0, 5)
	for n := range 4 {
		calls = append(calls, toolCallResp(ToolCall{
			ID: "c" + string(rune('1'+n)), Name: "t",
			Arguments: json.RawMessage(`{"n":` + string(rune('1'+n)) + `}`),
		}))
	}
	calls = append(calls, stopResp("final"))
	llm := &stubLLM{script: calls}
	a := New(llm, reg, 10)

	hist, err := a.Run(context.Background(), userHistory())
	if err != nil {
		t.Fatal(err)
	}
	if ran != 4 {
		t.Fatalf("tool ran %d times, want 4 (hard cap)", ran)
	}
	if llm.calls != 5 {
		t.Fatalf("llm called %d times, want 5", llm.calls)
	}
	for i := range 4 {
		if len(llm.specs[i]) == 0 {
			t.Fatalf("request %d must carry tools, got %v", i, llm.specs[i])
		}
	}
	if llm.specs[4] != nil {
		t.Fatalf("request after cap must send tools=nil, got %v", specNamesForTest(llm.specs[4]))
	}
	if last := hist[len(hist)-1]; last.Role != RoleAssistant || last.Content != "final" {
		t.Fatalf("final reply = %+v, want assistant 'final'", last)
	}
}

// 同一条 assistant 消息里超过上限的调用不执行，但每个 tool_call 都有结果。
func TestToolCallCapWithinBatch(t *testing.T) {
	ran := 0
	reg := tools.NewRegistry(stubTool{spec: tools.Spec{Name: "t"}, ran: &ran, out: "ok"})
	var batch []ToolCall
	for n := range 5 {
		batch = append(batch, ToolCall{
			ID: "c" + string(rune('1'+n)), Name: "t",
			Arguments: json.RawMessage(`{"n":` + string(rune('1'+n)) + `}`),
		})
	}
	llm := &stubLLM{script: []Response{toolCallResp(batch...), stopResp("final")}}
	a := New(llm, reg, 10)

	hist, err := a.Run(context.Background(), userHistory())
	if err != nil {
		t.Fatal(err)
	}
	if ran != 4 {
		t.Fatalf("tool ran %d times, want 4", ran)
	}
	if llm.calls != 2 {
		t.Fatalf("llm called %d times, want 2", llm.calls)
	}
	if llm.specs[1] != nil {
		t.Fatalf("request after cap must send tools=nil, got %v", specNamesForTest(llm.specs[1]))
	}
	results := toolResultContents(hist)
	// user + assistant + 5 tool results + assistant
	if len(results) != 5 {
		t.Fatalf("tool results = %d, want 5 (every call answered): %v", len(results), results)
	}
	last := results[4]
	if !strings.Contains(last, "closed") || !strings.Contains(last, "answer") {
		t.Fatalf("5th call rejection = %q, want actionable hint", last)
	}
}

// 同「工具 + 参数」第 2 次调用：不执行、中断本轮工具循环，下一请求 tools=nil。
func TestDuplicateToolCallAbortsTurn(t *testing.T) {
	ran := 0
	reg := tools.NewRegistry(stubTool{spec: tools.Spec{Name: "t"}, ran: &ran, out: "ok"})
	same := ToolCall{ID: "1", Name: "t", Arguments: json.RawMessage(`{"n":1}`)}
	llm := &stubLLM{script: []Response{
		toolCallResp(same),
		toolCallResp(ToolCall{ID: "2", Name: "t", Arguments: json.RawMessage(`{"n":1}`)}),
		stopResp("answered"),
	}}
	a := New(llm, reg, 10)

	hist, err := a.Run(context.Background(), userHistory())
	if err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("identical call ran %d times, want 1", ran)
	}
	if llm.calls != 3 {
		t.Fatalf("llm called %d times, want 3", llm.calls)
	}
	if llm.specs[2] != nil {
		t.Fatalf("request after duplicate must send tools=nil, got %v", specNamesForTest(llm.specs[2]))
	}
	results := toolResultContents(hist)
	if len(results) != 2 {
		t.Fatalf("tool results = %v, want 2", results)
	}
	for _, want := range []string{"duplicate", "change approach", "answer"} {
		if !strings.Contains(results[1], want) {
			t.Fatalf("duplicate rejection = %q, want hint containing %q", results[1], want)
		}
	}
	if last := hist[len(hist)-1]; last.Content != "answered" {
		t.Fatalf("final reply = %+v, want assistant 'answered'", last)
	}
}

// 同批内重复调用：第 2 个不执行且后续调用被关闭，下一请求 tools=nil。
func TestDuplicateToolCallWithinBatch(t *testing.T) {
	ran := 0
	reg := tools.NewRegistry(stubTool{spec: tools.Spec{Name: "t"}, ran: &ran, out: "ok"})
	dup := ToolCall{ID: "1", Name: "t", Arguments: json.RawMessage(`{"n":1}`)}
	llm := &stubLLM{script: []Response{
		toolCallResp(
			dup,
			ToolCall{ID: "2", Name: "t", Arguments: json.RawMessage(`{"n":1}`)},
			ToolCall{ID: "3", Name: "t", Arguments: json.RawMessage(`{"n":2}`)},
		),
		stopResp("answered"),
	}}
	a := New(llm, reg, 10)

	hist, err := a.Run(context.Background(), userHistory())
	if err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("tool ran %d times, want 1 (loop aborted after duplicate)", ran)
	}
	if llm.specs[1] != nil {
		t.Fatalf("request after duplicate must send tools=nil, got %v", specNamesForTest(llm.specs[1]))
	}
	results := toolResultContents(hist)
	if len(results) != 3 {
		t.Fatalf("tool results = %v, want 3", results)
	}
	if !strings.Contains(results[1], "duplicate") {
		t.Fatalf("2nd call result = %q, want duplicate hint", results[1])
	}
	if !strings.Contains(results[2], "closed") {
		t.Fatalf("3rd call result = %q, want closed hint", results[2])
	}
}

// 同一工具连续 2 次失败：本轮禁用（后续请求不再带该工具、调用不执行），
// 第 2 次错误改写为可执行提示。
func TestConsecutiveToolErrorsDisableTool(t *testing.T) {
	badRan, okRan := 0, 0
	reg := tools.NewRegistry(
		failTool{spec: tools.Spec{Name: "bad"}, ran: &badRan},
		stubTool{spec: tools.Spec{Name: "ok"}, ran: &okRan, out: "ok"},
	)
	llm := &stubLLM{script: []Response{
		toolCallResp(ToolCall{ID: "1", Name: "bad", Arguments: json.RawMessage(`{"n":1}`)}),
		toolCallResp(ToolCall{ID: "2", Name: "bad", Arguments: json.RawMessage(`{"n":2}`)}),
		toolCallResp(ToolCall{ID: "3", Name: "bad", Arguments: json.RawMessage(`{"n":3}`)}),
		stopResp("done"),
	}}
	a := New(llm, reg, 10)

	hist, err := a.Run(context.Background(), userHistory())
	if err != nil {
		t.Fatal(err)
	}
	if badRan != 2 {
		t.Fatalf("bad ran %d times, want 2 (disabled after 2 consecutive errors)", badRan)
	}
	if okRan != 0 {
		t.Fatalf("ok ran %d times, want 0", okRan)
	}
	if len(llm.specs) != 4 {
		t.Fatalf("llm calls = %d, want 4", len(llm.specs))
	}
	if !hasSpecNameForTest(llm.specs[0], "bad") || !hasSpecNameForTest(llm.specs[1], "bad") {
		t.Fatal("tool must stay advertised until it fails twice")
	}
	if hasSpecNameForTest(llm.specs[2], "bad") {
		t.Fatalf("disabled tool must be dropped from request tools: %v", specNamesForTest(llm.specs[2]))
	}
	if !hasSpecNameForTest(llm.specs[2], "ok") {
		t.Fatalf("other tools must remain available: %v", specNamesForTest(llm.specs[2]))
	}
	results := toolResultContents(hist)
	if len(results) != 3 {
		t.Fatalf("tool results = %v, want 3", results)
	}
	for _, want := range []string{"failed 2 times", "disabled", "answer"} {
		if !strings.Contains(results[1], want) {
			t.Fatalf("2nd error = %q, want actionable hint containing %q", results[1], want)
		}
	}
	if !strings.Contains(results[2], "disabled") {
		t.Fatalf("3rd call result = %q, want disabled hint", results[2])
	}
}

// 一次成功会清空同工具的连败计数：失败-成功-失败不触发禁用。
func TestToolErrorStreakResetsOnSuccess(t *testing.T) {
	ran := 0
	reg := tools.NewRegistry(flakyTool{spec: tools.Spec{Name: "flaky"}, ran: &ran})
	llm := &stubLLM{script: []Response{
		toolCallResp(ToolCall{ID: "1", Name: "flaky", Arguments: json.RawMessage(`{"n":1}`)}),
		toolCallResp(ToolCall{ID: "2", Name: "flaky", Arguments: json.RawMessage(`{"n":2}`)}),
		toolCallResp(ToolCall{ID: "3", Name: "flaky", Arguments: json.RawMessage(`{"n":3}`)}),
		stopResp("done"),
	}}
	a := New(llm, reg, 10)

	if _, err := a.Run(context.Background(), userHistory()); err != nil {
		t.Fatal(err)
	}
	if ran != 3 {
		t.Fatalf("flaky ran %d times, want 3 (success resets streak)", ran)
	}
	if !hasSpecNameForTest(llm.specs[3], "flaky") {
		t.Fatalf("tool must stay advertised after failure-success-failure: %v", specNamesForTest(llm.specs[3]))
	}
}

func specNamesForTest(specs []tools.Spec) []string {
	out := make([]string, len(specs))
	for i, s := range specs {
		out[i] = s.Name
	}
	return out
}

func hasSpecNameForTest(specs []tools.Spec, name string) bool {
	for _, s := range specs {
		if s.Name == name {
			return true
		}
	}
	return false
}
