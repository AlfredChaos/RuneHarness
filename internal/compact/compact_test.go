package compact

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
)

// 每轮工具结果治理覆盖整个视图（含 tail）：超预算的旧结果落 blob + 索引；
// 过期的小结果也卸载并带 superseded 标记；>2K 的旧参数字段换索引且仍是
// 合法 JSON；最近轮原文不动；落库后 LoadHistory 与内存视图一致。
func TestOffloadWholeViewAndTail(t *testing.T) {
	c, st, ctx := newTestCompactor(t, nil)
	heredoc, _ := json.Marshal(map[string]string{"command": "cat > f.go <<EOF\n" + big(5_000) + "\nEOF"})
	msgs := chatOf(3, "ok", "done") // 首部 3 轮（结果很小）
	// 第 4 轮：一条大结果（~30K token > 25K 预算）+ 一条被后读取代的小读 + 大参数
	msgs = append(msgs,
		agent.Message{Role: agent.RoleUser, Content: "question 4"},
		agent.Message{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
			{ID: "r1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			{ID: "w1", Name: "run_command", Arguments: heredoc},
		}},
		agent.Message{Role: agent.RoleTool, ToolCallID: "r1", Content: "old a.go"}, // 小，但被后面的重读取代
		agent.Message{Role: agent.RoleTool, ToolCallID: "w1", Content: big(120_000)},
	)
	for n := 5; n <= 8; n++ { // 最近 4 轮（受保护）
		msgs = append(msgs, turn(n, "ok", "done")...)
	}
	msgs = append(msgs,
		agent.Message{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "r2", Name: "read_file", Arguments: json.RawMessage(`{"path": "a.go"}`)}}},
		agent.Message{Role: agent.RoleTool, ToolCallID: "r2", Content: "new a.go"},
	)
	view := recordAll(t, st, ctx, msgs...)
	out, stats, err := c.offload(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Saved <= 0 || len(stats.Offloaded) != 2 {
		t.Fatalf("stats = %+v, want 2 offloaded results saving tokens", stats)
	}
	byCall := map[string]string{}
	for _, m := range out {
		if m.Role == agent.RoleTool {
			byCall[m.ToolCallID] = m.Content
		}
	}
	if !strings.HasPrefix(byCall["w1"], offloadedPrefix) {
		t.Fatalf("over-budget old result should be offloaded: %q", byCall["w1"])
	}
	if !strings.Contains(byCall["r1"], "superseded by later call r2") {
		t.Fatalf("stale read should be offloaded with marker: %q", byCall["r1"])
	}
	if byCall["r2"] != "new a.go" {
		t.Fatal("tail must not change")
	}
	ref := strings.TrimSuffix(strings.Split(byCall["w1"], "blob://")[1], "]")
	if full, err := st.LoadBlob(ctx, ref); err != nil || full != big(120_000) {
		t.Fatalf("offloaded blob unreadable: %v", err)
	}
	var args map[string]string
	var w1 *agent.Message
	for i := range out {
		for _, tc := range out[i].ToolCalls {
			if tc.ID == "w1" {
				w1 = &out[i]
			}
		}
	}
	if w1 == nil {
		t.Fatal("assistant with w1 not found")
	}
	if err := json.Unmarshal(w1.ToolCalls[1].Arguments, &args); err != nil {
		t.Fatalf("offloaded arguments must stay valid JSON: %v", err)
	}
	if !strings.HasPrefix(args["command"], argsPrefix) || w1.ToolCalls[1].ID != "w1" {
		t.Fatalf("large argument not offloaded: %q", args["command"])
	}
	sc, _ := scope.FromContext(ctx)
	loaded, err := st.LoadHistory(ctx, sc.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if agent.ViewHash(loaded) != agent.ViewHash(out) {
		t.Fatal("folded view from storage differs from the in-memory view")
	}
}

// 过强制压缩线且无可卸载内容：Maintain 摘要中段，新视图 = system + 首部 +
// 摘要 + 尾部；落库视图一致；二次压缩的输入含旧摘要，首部逐字节不变。
func TestMaintainSummarizesAndRolls(t *testing.T) {
	llm := &fakeLLM{}
	c, st, ctx := newTestCompactor(t, llm)
	sc, _ := scope.FromContext(ctx)
	// 30 轮、每轮 assistant 正文 ~4K token：总量 ~120K，正文不可卸载
	view := recordAll(t, st, ctx, heavyChat(30, 16_000)...)
	next, err := c.Maintain(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	if llm.calls() != 1 {
		t.Fatalf("summary calls = %d, want 1", llm.calls())
	}
	got := viewContents(next)
	if got[0] != "sys" || got[1] != "question 1" || got[4] != "<summary>" {
		t.Fatalf("view head = %v", got[:6])
	}
	if !strings.Contains(next[4].Content, "summary #1") {
		t.Fatalf("summary text = %q", next[4].Content)
	}
	if est := Estimate(next, 0); est >= c.cfg.ReminderLine() {
		t.Fatalf("post-compaction %d tokens should be below the reminder line %d", est, c.cfg.ReminderLine())
	}
	loaded, err := st.LoadHistory(ctx, sc.SessionID)
	if err != nil || agent.ViewHash(loaded) != agent.ViewHash(next) {
		t.Fatalf("storage fold differs from in-memory view (err=%v)", err)
	}

	// 继续工作再次过线：摘要输入含旧摘要，首部不变
	more := recordAll(t, st, ctx, heavyChat(25, 16_000)[1:]...)
	next2, err := c.Maintain(ctx, append(next, more...))
	if err != nil {
		t.Fatal(err)
	}
	if llm.calls() < 2 || !strings.Contains(llm.inputs[1], "summary #1") {
		t.Fatalf("second summary's first chunk must carry the old summary, calls=%d inputs=%v",
			llm.calls(), llm.inputs)
	}
	if !slices.Equal(viewContents(next2)[:4], viewContents(next)[:4]) {
		t.Fatal("system + head must stay byte-identical across compactions")
	}
	if strings.Count(strings.Join(viewContents(next2), "|"), "<summary>") != 1 {
		t.Fatal("only the latest summary stays in the view")
	}
	loaded, _ = st.LoadHistory(ctx, sc.SessionID)
	if agent.ViewHash(loaded) != agent.ViewHash(next2) {
		t.Fatal("storage fold differs after the second compaction")
	}
}

// 熔断：调用报错 / 缺 SUMMARY / 防编造校验失败各计一次；第 3 次后自动通道不再
// 调 API，模型入口返回 ErrCircuitOpen；/compact 照常执行，成功后清零。
func TestBreaker(t *testing.T) {
	fabricated := "SUMMARY:\n见 blob://res-deadbeef"
	llm := &fakeLLM{
		errs: []error{errBoom},
		replies: []string{
			"",                                                    // call 0: errBoom
			"no summary section here", "still no summary section", // call 1 + retry: unparsable
			fabricated, fabricated, // call 3 + retry: summary_fabricated
		},
	}
	c, st, ctx := newTestCompactor(t, llm)
	// 22 轮：粗估 ~98K，介于强制压缩线 95K 与阻断线 108K 之间
	view := recordAll(t, st, ctx, heavyChat(22, 16_000)...)
	if est := Estimate(view, 0); est < c.cfg.CompactLine() || est >= c.cfg.BlockLine() {
		t.Fatalf("fixture estimate %d out of range", est)
	}
	for i := 0; i < 3; i++ {
		next, err := c.Maintain(ctx, view)
		if err != nil {
			t.Fatalf("round %d: summary failure must not fail the turn: %v", i, err)
		}
		if agent.ViewHash(next) != agent.ViewHash(view) {
			t.Fatalf("round %d: history must stay unchanged on failure", i)
		}
	}
	if st, _ := c.loadState(ctx); st.Failures != 3 {
		t.Fatalf("failures = %d, want 3", st.Failures)
	}
	if _, err := c.Maintain(ctx, view); err != nil || llm.calls() != 5 {
		t.Fatalf("open circuit: Maintain err=%v, calls=%d (want no new call)", err, llm.calls())
	}
	if _, err := c.Compact(ctx, view, "model"); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("model compact with open circuit: err = %v", err)
	}
	if _, err := c.CompactWith(ctx, view, ""); err != nil {
		t.Fatalf("manual /compact should probe and succeed: %v", err)
	}
	if st, _ := c.loadState(ctx); st.Failures != 0 {
		t.Fatalf("failures after success = %d, want 0", st.Failures)
	}
}

// 压缩无效：摘要产物已压到 8K 上限，但压缩后的视图本身仍 ≥ 压缩线（system 与
// 尾部就撑满），判 errIneffective，计入熔断。
func TestIneffectiveCompaction(t *testing.T) {
	c, st, ctx := newTestCompactor(t, &fakeLLM{})
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: big(400_000)},
		{Role: agent.RoleUser, Content: "q1"},
		{Role: agent.RoleUser, Content: "q2"},
		{Role: agent.RoleUser, Content: "q3"},
		{Role: agent.RoleUser, Content: "q4"},
		{Role: agent.RoleAssistant, Content: big(400_000)},
	}
	view := recordAll(t, st, ctx, msgs...)
	if _, err := c.Compact(ctx, view, "model"); !errors.Is(err, errIneffective) {
		t.Fatalf("err = %v, want errIneffective", err)
	}
}

// 被动自愈：端点报出的窗口钳小有效配置并持久化；只往下钳。
func TestNoteLimitClampsAndPersists(t *testing.T) {
	c, _, ctx := newTestCompactor(t, nil)
	c.NoteLimit(ctx, 90_000)
	if c.cfg.Window != 90_000 {
		t.Fatalf("window = %d, want clamped to 90000", c.cfg.Window)
	}
	if want := 90_000 - (reserveSummary + reserveBuffer + reserveUser); c.cfg.CompactLine() != want {
		t.Fatalf("compact line = %d, want %d (W−36K four-part reserve)", c.cfg.CompactLine(), want)
	}
	st, _ := c.loadState(ctx)
	if st.WindowLimit != 90_000 {
		t.Fatalf("persisted limit = %d", st.WindowLimit)
	}
	c.NoteLimit(ctx, 999_000) // 更大的值不得放大窗口
	if c.cfg.Window != 90_000 {
		t.Fatalf("window must not grow back: %d", c.cfg.Window)
	}
	// 新压缩器（模拟 resume）：持久化钳制在首次 loadState 时生效
	c2, _, ctx2 := newTestCompactor(t, nil)
	if err := c2.store.PutState(ctx2, json.RawMessage(`{"window_limit":80000}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.loadState(ctx2); err != nil {
		t.Fatal(err)
	}
	if c2.cfg.Window != 80_000 {
		t.Fatalf("resumed window = %d, want 80000", c2.cfg.Window)
	}
}

// 熔断期间用量过阻断线：拒发请求。
func TestBlockLineWhenCircuitOpen(t *testing.T) {
	c, st, ctx := newTestCompactor(t, &fakeLLM{})
	if err := c.saveState(ctx, state{Failures: maxFailures}); err != nil {
		t.Fatal(err)
	}
	view := recordAll(t, st, ctx, heavyChat(30, 20_000)...) // ~150K > 108K
	if _, err := c.Maintain(ctx, view); !errors.Is(err, agent.ErrContextFull) {
		t.Fatalf("err = %v, want ErrContextFull", err)
	}
}
