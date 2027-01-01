package compact

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
	"runeharness/internal/session"
	"runeharness/internal/session/sqlite"
)

// newTestStore 开一个内存库并建会话，返回 store 与带该会话 scope 的 ctx。
func newTestStore(t *testing.T) (*sqlite.Store, context.Context) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	base := scope.WithScope(context.Background(), scope.Scope{TenantID: "t", Workspace: t.TempDir()})
	ssn, err := st.CreateSession(base, session.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	return st, scope.WithSession(base, ssn.ID)
}

func newTestCompactor(t *testing.T, llm agent.LLM) (*Compactor, *sqlite.Store, context.Context) {
	t.Helper()
	st, ctx := newTestStore(t)
	c, err := New(llm, st, Config{Window: 128_000, MaxOutput: 8192, Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	return c, st, ctx
}

func call(name string) agent.ToolCall {
	return agent.ToolCall{ID: "c-" + name, Name: name, Arguments: json.RawMessage(`{}`)}
}

func toolMsg(content string) agent.Message {
	return agent.Message{Role: agent.RoleTool, Content: content}
}

// blobRef 从 persisted-output 指针里取出 ref。
func blobRef(t *testing.T, content string) string {
	t.Helper()
	_, rest, ok := strings.Cut(content, `src="blob://`)
	if !ok {
		t.Fatalf("no blob pointer in %q", content)
	}
	ref, _, _ := strings.Cut(rest, `"`)
	return ref
}

func TestBackfillEmptyMarkers(t *testing.T) {
	c, _, ctx := newTestCompactor(t, nil)
	out, err := c.Backfill(ctx, []agent.ToolCall{call("run_command"), call("run_command")},
		[]agent.Message{toolMsg(" \n"), {Role: agent.RoleTool, IsError: true}})
	if err != nil {
		t.Fatal(err)
	}
	if out[0].Content != EmptyOutput || out[1].Content != EmptyErrorOutput {
		t.Fatalf("markers = %q, %q", out[0].Content, out[1].Content)
	}
}

// 第 0 档源头截断：单条结果 >8KB（含 read_file）落头尾各 1,500 字符预览 +
// 指针，blob 存全文；≤8KB 原样进上下文。
func TestBackfillSpill(t *testing.T) {
	c, st, ctx := newTestCompactor(t, nil)
	big := "HEAD" + strings.Repeat("x", 300_000) + "TAIL-ERROR"
	mid := strings.Repeat("m", 30_000)
	read := strings.Repeat("r", 60_000)
	small := strings.Repeat("s", 8*1024) // 恰好 8KB，不截断
	out, err := c.Backfill(ctx,
		[]agent.ToolCall{call("run_command"), call("run_command"), call("read_file"), call("list_dir")},
		[]agent.Message{toolMsg(big), toolMsg(mid), toolMsg(read), toolMsg(small)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out[0].Content, "HEAD") || !strings.Contains(out[0].Content, "TAIL-ERROR") ||
		len(out[0].Content) > 4_000 {
		t.Fatalf("spilled preview = %d chars", len(out[0].Content))
	}
	full, err := st.LoadBlob(ctx, blobRef(t, out[0].Content))
	if err != nil || full != big {
		t.Fatalf("blob full text mismatch: %d chars, %v", len(full), err)
	}
	if !strings.HasPrefix(out[1].Content, "<persisted-output") || !strings.HasPrefix(out[2].Content, "<persisted-output") {
		t.Fatal("results over 8KB must be truncated to a preview pointer")
	}
	if out[3].Content != small {
		t.Fatal("result at exactly 8KB must pass through unchanged")
	}
	for i, want := range map[int]string{1: mid, 2: read} {
		if full, err := st.LoadBlob(ctx, blobRef(t, out[i].Content)); err != nil || full != want {
			t.Fatalf("blob %d full text mismatch: %d chars, %v", i, len(full), err)
		}
	}
}

// 49,617 B 的 read_file 结果（生产里 read_file data/memory.db 的单条体积）：
// 进入上下文的是 <8KB 的头尾预览 + 指针，原文在 blob 里可按需翻页读回。
func TestBackfillReadFile49617DoesNotEnterContext(t *testing.T) {
	c, st, ctx := newTestCompactor(t, nil)
	const size = 49_617
	content := "HEAD-" + strings.Repeat("x", size-len("HEAD-")-len("-TAIL")) + "-TAIL"
	if len(content) != size {
		t.Fatalf("fixture size = %d", len(content))
	}
	out, err := c.Backfill(ctx, []agent.ToolCall{call("read_file")}, []agent.Message{toolMsg(content)})
	if err != nil {
		t.Fatal(err)
	}
	got := out[0].Content
	if !strings.HasPrefix(got, "<persisted-output") {
		t.Fatalf("result did not become a pointer: %.80q", got)
	}
	if len(got) >= truncateThreshold {
		t.Fatalf("preview = %d bytes, want < %d", len(got), truncateThreshold)
	}
	if !strings.Contains(got, "HEAD-") || !strings.Contains(got, "-TAIL") {
		t.Fatal("preview must keep both head and tail")
	}
	if strings.Contains(got, strings.Repeat("x", previewEdge+1)) {
		t.Fatalf("preview leaked middle content beyond %d chars", previewEdge)
	}
	full, err := st.LoadBlob(ctx, blobRef(t, got))
	if err != nil || full != content {
		t.Fatalf("blob full text mismatch: %d bytes, %v", len(full), err)
	}
	// 五条 49,617 B 的读库结果（生产轨迹 turn 8/15）合计也不再撑爆上下文。
	calls := make([]agent.ToolCall, 5)
	results := make([]agent.Message, 5)
	for i := range calls {
		calls[i] = call("read_file")
		results[i] = toolMsg(content)
	}
	outs, err := c.Backfill(ctx, calls, results)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, m := range outs {
		total += len(m.Content)
	}
	if total >= 5*truncateThreshold {
		t.Fatalf("five 49,617B results -> %d bytes in context, want < %d", total, 5*truncateThreshold)
	}
}

// 二进制结果（NUL 或非法 UTF-8）一律拒绝进入上下文，文案指向 memory read。
func TestBackfillRejectsBinary(t *testing.T) {
	c, _, ctx := newTestCompactor(t, nil)
	out, err := c.Backfill(ctx,
		[]agent.ToolCall{call("run_command"), call("run_command")},
		[]agent.Message{toolMsg("abc\x00def"), toolMsg(string([]byte{0xff, 0xfe, 0xfd}))})
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range out {
		if m.Content != binaryOutputRefusal || !m.IsError {
			t.Fatalf("result %d = %q (isError=%v), want binary refusal", i, m.Content, m.IsError)
		}
		if strings.ContainsAny(m.Content, "\x00") || !strings.Contains(m.Content, "memory read") {
			t.Fatalf("result %d refusal text = %q", i, m.Content)
		}
	}
}

// 整批合计超 200K：小于 8KB 的条目在批内从最大的开始落，直到达标；
// 硬上限 400KB 在落 blob 前截断（原文超限，blob 只存截断后的版本）。
func TestBackfillBatchBudgetAndHardCap(t *testing.T) {
	c, st, ctx := newTestCompactor(t, nil)
	var calls []agent.ToolCall
	var res []agent.Message
	for i := range 30 { // 30 × 7K = 210K > 200K，单条都低于 8KB
		calls = append(calls, call("run_command"))
		res = append(res, toolMsg(strings.Repeat(string(rune('a'+i%26)), 7_000)))
	}
	out, err := c.Backfill(ctx, calls, res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out[0].Content, "<persisted-output") {
		t.Fatal("batch over budget must spill from the largest result")
	}
	total := 0
	for _, m := range out {
		total += len(m.Content)
	}
	if total > batchBudget {
		t.Fatalf("batch total = %d, want <= %d", total, batchBudget)
	}
	if full, err := st.LoadBlob(ctx, blobRef(t, out[0].Content)); err != nil || len(full) != 7_000 {
		t.Fatalf("batch-spilled blob = %d bytes, %v", len(full), err)
	}

	huge := strings.Repeat("z", 500_000)
	out, err = c.Backfill(ctx, []agent.ToolCall{call("read_file")}, []agent.Message{toolMsg(huge)})
	if err != nil {
		t.Fatal(err)
	}
	if len(out[0].Content) >= truncateThreshold || !strings.HasPrefix(out[0].Content, "<persisted-output") {
		t.Fatalf("hard cap preview = %d chars", len(out[0].Content))
	}
	full, err := st.LoadBlob(ctx, blobRef(t, out[0].Content))
	if err != nil || len(full) > hardCap+100 || !strings.Contains(full, "truncated at 400000 chars") {
		t.Fatalf("hard-capped blob = %d chars, %v", len(full), err)
	}
}
