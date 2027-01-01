package memory

import (
	"strings"
	"testing"
	"unicode/utf8"

	"runeharness/internal/agent"
)

// 压缩前 flush 记忆（≤8,000 字）：输入截到 8,000 rune，复用 dream 的提取
// 管线落库（自动路径禁 delete），不推进 dream 游标。
func TestFlushCapsInputAndAppliesOps(t *testing.T) {
	llm := &fakeLLM{replies: []string{
		`[{"op":"upsert","name":"story-rule","type":"expression","description":"讲故事规则","body":"一句一行，只写指定角色"}]`,
	}}
	m, _ := New(nil, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	ctx := ctxFor("t1", "/ws/proj", "s1")
	events := []agent.Message{
		{Role: agent.RoleUser, Content: strings.Repeat("用户纠正长文", 1_500)}, // ~9,000 字
		{Role: agent.RoleAssistant, Content: "收到"},
	}
	stats, err := m.Flush(ctx, events)
	if err != nil {
		t.Fatal(err)
	}
	if stats.OpsApplied != 1 {
		t.Fatalf("ops applied = %d, want 1", stats.OpsApplied)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM calls = %d, want 1", llm.calls)
	}
	// 用户消息渲染体（去掉固定开头）≤ 8,000 字。
	body := strings.TrimPrefix(llm.lastUser, flushPromptPrefix)
	if n := utf8.RuneCountInString(body); n > FlushMaxChars {
		t.Fatalf("flush input = %d runes > %d", n, FlushMaxChars)
	}
	if !strings.Contains(llm.lastSys, "输出契约") {
		t.Fatal("flush should reuse the dream extraction prompt (ops contract)")
	}
	row, err := m.Get(ctx, "story-rule")
	if err != nil || !strings.Contains(row.Body, "一句一行") {
		t.Fatalf("flushed memory row = %+v, err=%v", row, err)
	}
}

// flush 的输入为空时直接返回，不调 LLM。
func TestFlushEmptyEventsIsNoop(t *testing.T) {
	llm := &fakeLLM{}
	m, _ := New(nil, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	ctx := ctxFor("t1", "/ws/proj", "s1")
	if _, err := m.Flush(ctx, []agent.Message{{Role: agent.RoleSystem, Content: "sys"}}); err != nil {
		t.Fatal(err)
	}
	if llm.calls != 0 {
		t.Fatalf("LLM calls = %d, want 0", llm.calls)
	}
}

// 自动路径禁 delete：flush 返回的 delete op 必须被校验层拒绝。
func TestFlushRejectsDelete(t *testing.T) {
	llm := &fakeLLM{replies: []string{
		`[{"op":"delete","name":"story-rules"}]`,
	}}
	m, _ := New(nil, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	ctx := ctxFor("t1", "/ws/proj", "s1")
	// 先放一条记忆，确认 flush 不会删掉它。
	if err := m.store.ApplyOps(ctx, []Op{{Kind: "upsert", Name: "story-rules", Type: "expression",
		Descr: "d", Body: "规则正文"}}, "seed"); err != nil {
		t.Fatal(err)
	}
	stats, err := m.Flush(ctx, []agent.Message{{Role: agent.RoleUser, Content: "删掉 story-rules"}})
	if err != nil {
		t.Fatal(err)
	}
	if stats.OpsApplied != 0 {
		t.Fatalf("delete must be rejected on the flush path, applied=%d", stats.OpsApplied)
	}
	if _, err := m.Get(ctx, "story-rules"); err != nil {
		t.Fatalf("story-rules should still exist: %v", err)
	}
}
