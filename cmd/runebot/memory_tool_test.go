package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"runeharness/internal/cron"
	"runeharness/internal/memory"
	"runeharness/internal/skill"
	"runeharness/internal/tools"
)

// 生产 bot 注册的记忆工具：只读 op + propose（服务端裁决）+ forget（软失效）；
// save/revert 不暴露给聊天模型。
func TestMemoryToolOpsInBot(t *testing.T) {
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
	if got != "read,list,about,history,propose,forget" {
		t.Fatalf("bot memory ops = %q, want read,list,about,history,propose,forget", got)
	}
	for _, forbidden := range []string{"save", "revert"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("bot memory tool must not expose %q: %v", forbidden, ops)
		}
	}
}

func toolSpecNames(ts []tools.Tool) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Spec().Name
	}
	return out
}

// bot 工具面只保留 memory（只读）/ cron 三件套 / get_current_time；
// run_command 等运维工具不得出现（issue #14）。
func TestBotToolFaceNarrowed(t *testing.T) {
	if got := toolSpecNames(botTools(nil, nil, nil)); !slices.Equal(got, []string{"get_current_time"}) {
		t.Fatalf("bare bot tools = %v, want [get_current_time]", got)
	}

	mem, err := memory.New(nil, nil, memory.Config{
		DBPath: ":memory:", Profile: memory.Lookup("companion"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	cstore := cron.Open(filepath.Join(t.TempDir(), "cron_tasks.json"))
	got := toolSpecNames(botTools(mem, cstore, nil))
	want := []string{"get_current_time", "cron_create", "cron_list", "cron_delete", "memory"}
	if !slices.Equal(got, want) {
		t.Fatalf("bot tools = %v, want %v", got, want)
	}
	for _, forbidden := range []string{
		"run_command", "list_dir", "read_file", "task_list", "task_kill",
		"compact", "task", "todo_write",
	} {
		if slices.Contains(got, forbidden) {
			t.Fatalf("bot tool face must not expose %q: %v", forbidden, got)
		}
	}
}

// 技能目录非空时 botTools 注册 skill；为空时保持旧工具面不变。
func TestBotToolsRegistersSkillOnlyWhenAvailable(t *testing.T) {
	if got := toolSpecNames(botTools(nil, nil, []skill.Meta{})); !slices.Equal(got, []string{"get_current_time"}) {
		t.Fatalf("empty skills must not register skill: %v", got)
	}
	skills := []skill.Meta{{
		Name: "story", Description: "写睡前故事",
		Path: filepath.Join(t.TempDir(), "story", "SKILL.md"),
	}}
	got := toolSpecNames(botTools(nil, nil, skills))
	want := []string{"get_current_time", skill.ToolName}
	if !slices.Equal(got, want) {
		t.Fatalf("bot tools with skills = %v, want %v", got, want)
	}
}
