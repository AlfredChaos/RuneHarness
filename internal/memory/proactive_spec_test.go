package memory

import (
	"slices"
	"strings"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/tools"
)

// 主动轮看到的 memory schema 必须显式只读：runebot 注册的 ChatTool 暴露
// propose/forget（#30），ProactiveSpecs 要把 op 枚举裁到 read/list/about/
// history，并去掉写/propose 的参数与描述。
func TestChatToolSpecNarrowedForProactiveTurn(t *testing.T) {
	m, _ := newTestMem(t)
	full := m.ChatTool().Spec()

	// 基线：ChatTool 暴露 propose/forget（主动轮不能直接沿用）
	fullEnum := opEnum(t, full)
	for _, op := range []string{"propose", "forget"} {
		if !slices.Contains(fullEnum, op) {
			t.Fatalf("ChatTool should expose %q before narrowing: %v", op, fullEnum)
		}
	}

	narrowed := agent.ProactiveSpecs([]tools.Spec{
		{Name: "get_current_time", Description: "now"},
		full,
		{Name: "cron_create", Description: "cron"},
		{Name: "run_command", Description: "shell"},
		{Name: "wake_note", Description: "wake"},
	})
	var names []string
	for _, sp := range narrowed {
		names = append(names, sp.Name)
	}
	if !slices.Equal(names, []string{"get_current_time", "memory"}) {
		t.Fatalf("proactive specs = %v, want [get_current_time memory]", names)
	}

	mem := narrowed[1]
	wantOps := []string{"read", "list", "about", "history"}
	if got := opEnum(t, mem); !slices.Equal(got, wantOps) {
		t.Fatalf("proactive memory op enum = %v, want %v", got, wantOps)
	}
	for _, banned := range []string{"propose", "forget", "save", "revert"} {
		if slices.Contains(opEnum(t, mem), banned) {
			t.Fatalf("proactive memory schema must not expose %q", banned)
		}
		if strings.Contains(mem.Description, banned) {
			t.Fatalf("proactive memory description must not mention %q: %q", banned, mem.Description)
		}
	}
	props := mem.Parameters["properties"].(map[string]any)
	for _, writeProp := range []string{"body", "type", "description", "entities", "related", "reason", "confirm", "log_id"} {
		if _, ok := props[writeProp]; ok {
			t.Fatalf("proactive memory schema must not include property %q", writeProp)
		}
	}
	for _, readProp := range []string{"op", "name", "entity", "offset"} {
		if _, ok := props[readProp]; !ok {
			t.Fatalf("proactive memory schema missing read property %q", readProp)
		}
	}
	// 原 spec 不被改写（普通轮的 ChatTool 仍看到 propose/forget）
	if got := opEnum(t, full); !slices.Equal(got, fullEnum) {
		t.Fatalf("ProactiveSpecs mutated the source spec: %v -> %v", fullEnum, got)
	}

	// nil（循环熔断已收口工具面）保持 nil：不额外放开
	if agent.ProactiveSpecs(nil) != nil {
		t.Fatal("ProactiveSpecs(nil) must stay nil")
	}
}

func opEnum(t *testing.T, sp tools.Spec) []string {
	t.Helper()
	props, ok := sp.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("spec %q has no properties", sp.Name)
	}
	op, ok := props["op"].(map[string]any)
	if !ok {
		t.Fatalf("spec %q has no op property", sp.Name)
	}
	got, ok := op["enum"].([]string)
	if !ok {
		t.Fatalf("spec %q op enum is %T, want []string", sp.Name, op["enum"])
	}
	return got
}
