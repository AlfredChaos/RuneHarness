package main

import (
	"strings"
	"testing"

	"runeharness/internal/memory"
)

// 生产 bot 注册的记忆工具只有只读 op；companion 画像也不影响只读面。
func TestMemoryToolIsReadOnlyInBot(t *testing.T) {
	mem, err := memory.New(nil, nil, memory.Config{
		DBPath:  ":memory:",
		Profile: memory.Lookup("companion"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()

	if memoryTool(nil) != nil {
		t.Fatal("nil memory must yield no tool")
	}
	tool := memoryTool(mem)
	if tool == nil {
		t.Fatal("bot must register the memory tool")
	}
	spec := tool.Spec()
	if spec.Name != memory.ToolName {
		t.Fatalf("tool name = %q, want %q", spec.Name, memory.ToolName)
	}
	props := spec.Parameters["properties"].(map[string]any)
	ops := props["op"].(map[string]any)["enum"].([]string)
	got := strings.Join(ops, ",")
	if got != "read,list,about,history" {
		t.Fatalf("bot memory ops = %q, want read,list,about,history", got)
	}
	for _, forbidden := range []string{"save", "forget", "revert"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("bot memory tool must not expose %q: %v", forbidden, ops)
		}
	}
}
