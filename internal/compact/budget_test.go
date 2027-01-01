package compact

import (
	"context"
	"strings"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/memory"
	"runeharness/internal/prompt"
)

// 每轮工具结果预算（#17）：工具结果总预算 20–30K、keepTurns 3–5 轮（按带工具
// 调用的 assistant 调用组计数）。验证默认取值与夹取范围。
func TestBudgetAndKeepTurnsClamp(t *testing.T) {
	if got := (Config{}).toolBudget(); got != 25_000 {
		t.Fatalf("default tool budget = %d, want 25000", got)
	}
	if got := (Config{}).keepTurns(); got != 4 {
		t.Fatalf("default keep turns = %d, want 4", got)
	}
	for _, tc := range []struct{ in, want int }{
		{1, 20_000}, {19_999, 20_000}, {22_000, 22_000}, {30_001, 30_000}, {100_000, 30_000},
	} {
		if got := (Config{ToolBudget: tc.in}).toolBudget(); got != tc.want {
			t.Errorf("toolBudget(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct{ in, want int }{
		{1, 3}, {2, 3}, {5, 5}, {6, 5}, {99, 5},
	} {
		if got := (Config{KeepTurns: tc.in}).keepTurns(); got != tc.want {
			t.Errorf("keepTurns(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// 预算从最新往回累：keepTurns 保护最近 3 轮原文，更早的结果在累计超过
// 20K token 后卸载；仍在预算内的较新旧结果保留。Maintain 在远低于压缩线
// 时也会执行，不触发摘要。
func TestPerTurnBudgetCoversTailAndKeepsRecentTurns(t *testing.T) {
	c, st, ctx := newTestCompactor(t, &fakeLLM{})
	c.cfg.KeepTurns = 3
	c.cfg.ToolBudget = 20_000
	// 5 轮，每轮工具结果 20_000 字符 ≈ 5,000 token（合计 25K token）。
	msgs := []agent.Message{{Role: agent.RoleSystem, Content: "sys"}}
	for n := 1; n <= 5; n++ {
		msgs = append(msgs, turn(n, big(20_000), "done")...)
	}
	view := recordAll(t, st, ctx, msgs...)
	if est := Estimate(view, 0); est >= c.cfg.CompactLine() {
		t.Fatalf("fixture estimate %d should be far below the compact line %d", est, c.cfg.CompactLine())
	}
	out, err := c.Maintain(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	byCall := map[string]string{}
	for _, m := range out {
		if m.Role == agent.RoleTool {
			byCall[m.ToolCallID] = m.Content
		}
	}
	// 最近 3 轮（call-3/4/5）保留原文。
	for _, id := range []string{"call-3", "call-4", "call-5"} {
		if byCall[id] != big(20_000) {
			t.Fatalf("%s (kept turn) must stay verbatim, got %.40q", id, byCall[id])
		}
	}
	// call-2 让累计达到 20K（恰好等于预算）保留；call-1 超过预算卸载。
	if byCall["call-2"] != big(20_000) {
		t.Fatalf("call-2 is within budget and must stay, got %.40q", byCall["call-2"])
	}
	if !strings.HasPrefix(byCall["call-1"], offloadedPrefix) {
		t.Fatalf("call-1 is over budget and must be offloaded: %.60q", byCall["call-1"])
	}
	// 落库折叠与内存视图一致。
	if loaded, err := st.LoadHistory(ctx, sessionID(ctx)); err != nil || agent.ViewHash(loaded) != agent.ViewHash(out) {
		t.Fatalf("folded view differs from in-memory view (err=%v)", err)
	}
}

// 被较新同键调用取代的旧结果无论大小都卸载（即使在最近轮保护内）；memory
// read 按普通结果处理；task 结论（≤8K）豁免；compact 结果不动。
func TestPerTurnStaleClearExemptions(t *testing.T) {
	c, st, ctx := newTestCompactor(t, nil)
	readArgs := []byte(`{"path":"a.go"}`)
	memArgs := []byte(`{"op":"read","name":"story-rules"}`)
	taskArgs := []byte(`{"prompt":"sub"}`)
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: "sys"},
		{Role: agent.RoleUser, Content: "q"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
			{ID: "r1", Name: "read_file", Arguments: readArgs},
			{ID: "m1", Name: "memory", Arguments: memArgs},
			{ID: "t1", Name: "task", Arguments: taskArgs},
		}},
		{Role: agent.RoleTool, ToolCallID: "r1", Content: "first read"},
		{Role: agent.RoleTool, ToolCallID: "m1", Content: big(120_000)}, // memory read：普通结果，超预算卸载
		{Role: agent.RoleTool, ToolCallID: "t1", Content: big(6_000)},   // task ≤8K：不可重建，豁免
		// 后续 4 个调用组受保护；第一组（r1/m1/t1）不受保护，走预算。
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "s2", Name: "run_command", Arguments: []byte(`{"command":"two"}`)}}},
		{Role: agent.RoleTool, ToolCallID: "s2", Content: "ok2"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "s3", Name: "run_command", Arguments: []byte(`{"command":"three"}`)}}},
		{Role: agent.RoleTool, ToolCallID: "s3", Content: "ok3"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "s4", Name: "run_command", Arguments: []byte(`{"command":"four"}`)}}},
		{Role: agent.RoleTool, ToolCallID: "s4", Content: "ok4"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "r2", Name: "read_file", Arguments: readArgs}}},
		{Role: agent.RoleTool, ToolCallID: "r2", Content: "second read"},
		{Role: agent.RoleAssistant, Content: "done"},
	}
	view := recordAll(t, st, ctx, msgs...)
	out, stats, err := c.offload(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	byCall := map[string]string{}
	for _, m := range out {
		if m.Role == agent.RoleTool {
			byCall[m.ToolCallID] = m.Content
		}
	}
	if !strings.Contains(byCall["r1"], "superseded by later call r2") {
		t.Fatalf("stale read inside last turn should be offloaded: %q", byCall["r1"])
	}
	if byCall["r2"] != "second read" {
		t.Fatalf("newer read must stay verbatim: %q", byCall["r2"])
	}
	if !strings.HasPrefix(byCall["m1"], offloadedPrefix) {
		t.Fatalf("memory read is re-readable and must get normal offload: %.60q", byCall["m1"])
	}
	if byCall["t1"] != big(6_000) {
		t.Fatalf("task result <=8K is non-reconstructible and must be exempt: %.40q", byCall["t1"])
	}
	if len(stats.Offloaded) != 2 || len(stats.Cleared) != 0 {
		t.Fatalf("stats = %+v, want 2 offloaded (r1, m1)", stats)
	}
}

// memory read 被较新的同名 read 取代时按普通结果卸载（记忆层不豁免）。
func TestMemoryReadSupersededByNewerRead(t *testing.T) {
	c, st, ctx := newTestCompactor(t, nil)
	args := []byte(`{"op":"read","name":"story-rules"}`)
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: "sys"},
		{Role: agent.RoleUser, Content: "q"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "m1", Name: "memory", Arguments: args}}},
		{Role: agent.RoleTool, ToolCallID: "m1", Content: big(5_000)},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "m2", Name: "memory", Arguments: args}}},
		{Role: agent.RoleTool, ToolCallID: "m2", Content: big(4_000)}, // 正文变了
		{Role: agent.RoleAssistant, Content: "done"},
	}
	view := recordAll(t, st, ctx, msgs...)
	out, stats, err := c.offload(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats.Offloaded) != 1 || stats.Offloaded[0] != "m1:memory" {
		t.Fatalf("stats = %+v, want old memory read offloaded", stats)
	}
	byCall := map[string]string{}
	for _, m := range out {
		if m.Role == agent.RoleTool {
			byCall[m.ToolCallID] = m.Content
		}
	}
	if !strings.Contains(byCall["m1"], "superseded by later call m2") {
		t.Fatalf("stale memory read index = %q", byCall["m1"])
	}
	if byCall["m2"] != big(4_000) {
		t.Fatal("newer memory read must stay verbatim")
	}
}

// 与较新同键结果逐字节相同的重复结果直接清除（不写 blob）；内容不同则
// 卸载到 blob 保留可读性。
func TestDuplicateResultClearedAndChangedResultOffloaded(t *testing.T) {
	c, st, ctx := newTestCompactor(t, nil)
	run := []byte(`{"command":"ls"}`)
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: "sys"},
		{Role: agent.RoleUser, Content: "q"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "a", Name: "run_command", Arguments: run}}},
		{Role: agent.RoleTool, ToolCallID: "a", Content: big(20_000)}, // 与 b 完全相同
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "b", Name: "run_command", Arguments: run}}},
		{Role: agent.RoleTool, ToolCallID: "b", Content: big(20_000)},
		// 另一条同路径读：内容变了，旧结果必须落 blob 而不是清掉。
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "c", Name: "read_file", Arguments: []byte(`{"path":"b.go"}`)}}},
		{Role: agent.RoleTool, ToolCallID: "c", Content: "old b.go"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "d", Name: "read_file", Arguments: []byte(`{"path":"b.go"}`)}}},
		{Role: agent.RoleTool, ToolCallID: "d", Content: "new b.go"},
		{Role: agent.RoleAssistant, Content: "done"},
	}
	view := recordAll(t, st, ctx, msgs...)
	out, stats, err := c.offload(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	byCall := map[string]string{}
	for _, m := range out {
		if m.Role == agent.RoleTool {
			byCall[m.ToolCallID] = m.Content
		}
	}
	if !strings.HasPrefix(byCall["a"], clearedPrefix) || !strings.Contains(byCall["a"], "duplicate of b") {
		t.Fatalf("identical duplicate should be cleared: %.80q", byCall["a"])
	}
	if byCall["b"] != big(20_000) {
		t.Fatal("newer duplicate must stay verbatim")
	}
	if !strings.HasPrefix(byCall["c"], offloadedPrefix) || !strings.Contains(byCall["c"], "superseded by later call d") {
		t.Fatalf("changed superseded read must be offloaded, not cleared: %.80q", byCall["c"])
	}
	if len(stats.Cleared) != 1 || len(stats.Offloaded) != 1 {
		t.Fatalf("stats = %+v, want 1 cleared + 1 offloaded", stats)
	}
	if loaded, err := st.LoadHistory(ctx, sessionID(ctx)); err != nil || agent.ViewHash(loaded) != agent.ViewHash(out) {
		t.Fatalf("folded view differs from in-memory view (err=%v)", err)
	}
}

// 每轮总账：system / memory / history / tool / total / dropped / read /
// offloaded 八个字段齐备；memory 块从 system 里单独计量；read 记下本轮
// memory 工具读的名字；Dropped 合并清除项与记忆注入被丢的条目名。
func TestLedgerFieldsAndBreakdown(t *testing.T) {
	c, st, ctx := newTestCompactor(t, nil)
	c.cfg.DroppedMemory = func(context.Context) []string { return []string{"reply-style"} }
	sys := strings.Repeat("SOUL rule text. ", 200) + "\n\n## 记忆\n<memory-index>\n- [rules] story-rules\n</memory-index>\n" +
		"<memory name=\"story-rules\" type=\"rules\">\nbe kind\n</memory>"
	memArgs := []byte(`{"op":"read","name":"story-rules"}`)
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: sys},
		{Role: agent.RoleUser, Content: "q"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
			{ID: "m1", Name: "memory", Arguments: memArgs},
			{ID: "c1", Name: "read_file", Arguments: []byte(`{"path":"x.go"}`)},
		}},
		{Role: agent.RoleTool, ToolCallID: "m1", Content: "story rules body"},
		{Role: agent.RoleTool, ToolCallID: "c1", Content: "file body"},
		{Role: agent.RoleAssistant, Content: "answer"},
	}
	view := recordAll(t, st, ctx, msgs...)
	stats := offloadStats{Offloaded: []string{"c9:run_command"}, Cleared: []string{"c8:run_command"}}
	l := c.BuildLedger(ctx, view, stats)
	if l.System <= 0 || l.Memory <= 0 {
		t.Fatalf("system=%d memory=%d: memory block must be split out of system", l.System, l.Memory)
	}
	if l.History <= 0 || l.Tool <= 0 || l.Total <= 0 {
		t.Fatalf("history=%d tool=%d total=%d must be positive", l.History, l.Tool, l.Total)
	}
	if l.Memory >= l.System {
		t.Fatalf("memory=%d should be smaller than the system total=%d", l.Memory, l.System)
	}
	if len(l.Read) != 1 || l.Read[0] != "read:story-rules" {
		t.Fatalf("read = %v, want [read:story-rules]", l.Read)
	}
	if !containsStr(l.Dropped, "c8:run_command") || !containsStr(l.Dropped, "reply-style") {
		t.Fatalf("dropped = %v, want cleared result + dropped memory name", l.Dropped)
	}
	if !containsStr(l.Offloaded, "c9:run_command") {
		t.Fatalf("offloaded = %v", l.Offloaded)
	}
	raw := l.String()
	for _, key := range []string{`"system"`, `"memory"`, `"history"`, `"tool"`, `"total"`,
		`"dropped"`, `"read"`, `"offloaded"`} {
		if !strings.Contains(raw, key) {
			t.Fatalf("ledger JSON missing %s: %s", key, raw)
		}
	}
}

// splitSystemMemory 只切真实记忆块：真实 BuildBot 输出里 Guide 在 MemoryBody
// 之前，且 Guide 正文行内就含 `<memory-index>/<memory>` 字面量。Guide 必须
// 留在 system 里，记忆块只有 MemoryBody。
func TestLedgerSplitRealBuildBotWithGuide(t *testing.T) {
	m, err := memory.New(nil, nil, memory.Config{DBPath: ":memory:", Profile: memory.Lookup("companion")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	guide := m.ReadOnlyGuide()
	if !strings.Contains(guide, "<memory-index>") {
		t.Fatalf("guide fixture must mention <memory-index> inline: %q", guide[:80])
	}
	body := "<memory name=\"story-rules\" type=\"rules\">\n只写指定的角色\n</memory>\n" +
		"<memory-index updated=\"2026-01-01T00:00:00Z\">\n- [rules] story-rules\n</memory-index>\n"
	sys := prompt.BuildBot(prompt.Env{Soul: "SOUL", MemoryGuide: guide, MemoryBody: body})
	if !strings.HasSuffix(sys, body) || !strings.Contains(sys, guide+"\n\n"+body) {
		t.Fatalf("BuildBot layout changed: guide/body not adjacent at tail")
	}
	gotSys, gotMem := splitSystemMemory(sys)
	wantSys, wantMem := TextTokens(strings.TrimSuffix(sys, body)), TextTokens(body)
	if gotSys != wantSys || gotMem != wantMem {
		t.Fatalf("split = (%d,%d), want (%d,%d); guide must stay in system and only MemoryBody in memory",
			gotSys, gotMem, wantSys, wantMem)
	}
	// 旧的"最早标签"切法会把 Guide 切进 memory：确认修复确实改变了取值。
	if probe := strings.Index(sys, "<memory-index>/<memory>"); probe < 0 || probe > len(sys)-len(body) {
		t.Fatalf("inline guide literal position unexpected")
	}
	// 没有记忆块：全部算 system。
	noMem := prompt.BuildBot(prompt.Env{Soul: "SOUL", MemoryGuide: guide})
	if s, mm := splitSystemMemory(noMem); mm != 0 || s != TextTokens(noMem) {
		t.Fatalf("no memory body: split = (%d,%d), want (%d,0)", s, mm, TextTokens(noMem))
	}
	// 只有索引块（没有 L0 常驻块）：索引块也算记忆。
	idxOnly := prompt.BuildBot(prompt.Env{Soul: "SOUL", MemoryGuide: guide,
		MemoryBody: "<memory-index updated=\"2026-01-01T00:00:00Z\">\n- [w] x\n</memory-index>\n"})
	if s, mm := splitSystemMemory(idxOnly); mm <= 0 || s != TextTokens(strings.TrimSuffix(idxOnly, "<memory-index updated=\"2026-01-01T00:00:00Z\">\n- [w] x\n</memory-index>\n")) {
		t.Fatalf("index-only body: split = (%d,%d)", s, mm)
	}
}

// 短过期结果换成更长的索引时 stats.Saved ≤ 0，但 view_clear 已落库：Maintain
// 必须采用 offload 的 next 视图（返回视图与落库折叠一致），不能停在旧视图。
func TestMaintainAdoptsOffloadWhenSavedNonPositive(t *testing.T) {
	c, st, ctx := newTestCompactor(t, &fakeLLM{})
	readArgs := []byte(`{"path":"a.go"}`)
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: "sys"},
		{Role: agent.RoleUser, Content: "q"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "r1", Name: "read_file", Arguments: readArgs}}},
		{Role: agent.RoleTool, ToolCallID: "r1", Content: "tiny"}, // 极短旧结果
		{Role: agent.RoleAssistant, Content: "next"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "r2", Name: "read_file", Arguments: readArgs}}},
		{Role: agent.RoleTool, ToolCallID: "r2", Content: "newer content"},
		{Role: agent.RoleAssistant, Content: "done"},
	}
	view := recordAll(t, st, ctx, msgs...)
	next, stats, err := c.offload(ctx, view)
	if err != nil {
		t.Fatal(err)
	}
	if !stats.Changed || stats.Saved > 0 {
		t.Fatalf("fixture must produce Changed with Saved<=0, got changed=%v saved=%d", stats.Changed, stats.Saved)
	}
	if !strings.HasPrefix(toolContentByCall(next, "r1"), offloadedPrefix) {
		t.Fatalf("offload must replace r1 with an index, got %.60q", toolContentByCall(next, "r1"))
	}
	// 用新库重放同一输入，走 Maintain。
	c2, st2, ctx2 := newTestCompactor(t, &fakeLLM{})
	view2 := recordAll(t, st2, ctx2, msgs...)
	out, err := c2.Maintain(ctx2, view2)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolContentByCall(out, "r1"); !strings.HasPrefix(got, offloadedPrefix) {
		t.Fatalf("Maintain dropped the offload (r1 still %.60q): adopted view must match stored view_clear", got)
	}
	if loaded, err := st2.LoadHistory(ctx2, sessionID(ctx2)); err != nil || agent.ViewHash(loaded) != agent.ViewHash(out) {
		t.Fatalf("folded view differs from returned view (err=%v)", err)
	}
}

// toolContentByCall 返回指定 tool_call id 的结果内容。
func toolContentByCall(view []agent.Message, callID string) string {
	for _, m := range view {
		if m.Role == agent.RoleTool && m.ToolCallID == callID {
			return m.Content
		}
	}
	return ""
}

func containsStr(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}
