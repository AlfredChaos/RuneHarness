package main

import (
	"strings"
	"testing"

	"runeharness/internal/prompt"
	"runeharness/internal/tools"
)

// 主动轮 system prompt 只列主动轮白名单工具（get_current_time + 只读
// memory），不把完整 registry（cron_create/run_command/写记忆）写给 schema
// 层已收窄的主动轮；普通轮 system 仍列完整工具面。
func TestProactiveEnvListsOnlyWhitelistedTools(t *testing.T) {
	fullTools := []tools.Spec{
		{Name: "get_current_time", Description: "返回当前时间", Parameters: map[string]any{"type": "object"}},
		{Name: "memory", Description: "读写记忆（含 propose/forget）", Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"op":   map[string]any{"type": "string", "enum": []string{"read", "list", "about", "history", "propose", "forget"}},
				"type": map[string]any{"type": "string"},
				"body": map[string]any{"type": "string"},
			},
		}},
		{Name: "skill", Description: "加载技能", Parameters: map[string]any{"type": "object"}},
		{Name: "cron_create", Description: "创建定时任务", Parameters: map[string]any{"type": "object"}},
		{Name: "run_command", Description: "执行 shell 命令", Parameters: map[string]any{"type": "object"}},
	}
	env := prompt.Env{
		Tools:       fullTools,
		Skills:      "任务与下列某项技能匹配时，必须先用 skill 工具读取其完整说明：\n- story: 写睡前故事",
		MemoryGuide: "完整记忆说明：用户说记住时调用 op=propose",
		Soul:        "你是熊。",
	}
	pEnv := proactiveEnv(env, "只读记忆说明：用 op=read 查正文")
	if pEnv.Skills != "" {
		t.Fatalf("proactiveEnv must clear Skills, got %q", pEnv.Skills)
	}
	sys := prompt.BuildBot(pEnv)
	for _, want := range []string{"get_current_time", "memory", "只读记忆说明"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("proactive system missing %q:\n%s", want, sys)
		}
	}
	for _, forbid := range []string{"cron_create", "run_command", "op=propose", "propose/forget", "## 技能", "skill 工具", "- story:"} {
		if strings.Contains(sys, forbid) {
			t.Fatalf("proactive system leaked non-whitelisted content %q:\n%s", forbid, sys)
		}
	}

	// 对照：普通轮 system 仍是完整工具面、聊天口径记忆说明与技能段。
	normal := prompt.BuildBot(env)
	for _, want := range []string{"cron_create", "run_command", "op=propose", "## 技能", "- story: 写睡前故事"} {
		if !strings.Contains(normal, want) {
			t.Fatalf("normal system missing %q:\n%s", want, normal)
		}
	}
}
