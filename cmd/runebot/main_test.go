package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/config"
)

// 技能目录解析优先级：RUNE_SKILLS > RUNE_SOUL 同目录 skills/ > $HOME/skills。
func TestSkillsDirPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("RUNE_SKILLS", "/custom/skills")
	t.Setenv("RUNE_SOUL", "/data/SOUL.md")
	if got := skillsDir(); got != filepath.Join("/custom", "skills") {
		t.Fatalf("skillsDir with RUNE_SKILLS = %q", got)
	}
	t.Setenv("RUNE_SKILLS", "")
	if got := skillsDir(); got != filepath.Join("/data", "skills") {
		t.Fatalf("skillsDir with RUNE_SOUL = %q, want /data/skills", got)
	}
	t.Setenv("RUNE_SOUL", "")
	if got := skillsDir(); got != filepath.Join(home, "skills") {
		t.Fatalf("skillsDir fallback = %q, want $HOME/skills", got)
	}
}

func withRuntimeNow(t *testing.T, now time.Time) {
	t.Helper()
	old := runtimeNow
	runtimeNow = func() time.Time { return now }
	t.Cleanup(func() { runtimeNow = old })
}

// 间隔格式化：分钟/小时/天三档口语量级。
func TestFormatGap(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{30 * time.Second, "1 分钟"},
		{3 * time.Minute, "3 分钟"},
		{59 * time.Minute, "59 分钟"},
		{5 * time.Hour, "5 小时"},
		{26 * time.Hour, "1 天"},
		{47 * time.Hour, "2 天"}, // 向下取整会得到"1 天"，被模型转述成"昨天"
		{3 * 24 * time.Hour, "3 天"},
	}
	for _, tc := range cases {
		if got := formatGap(tc.d); got != tc.want {
			t.Fatalf("formatGap(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// 用户轮：runtime 块独立成条插在当前 user 消息之前，当前时间按用户时区、
// 间隔按与上一条真实用户消息的差计算；历史与当前 user 只加日期前缀。
func TestRuntimeDecorateUserTurn(t *testing.T) {
	t.Setenv("RUNE_TZ", "")
	now := time.Date(2027, 1, 1, 9, 38, 0, 0, config.Location())
	withRuntimeNow(t, now)

	old := agent.Message{Role: agent.RoleUser, Kind: agent.KindMessage, Content: "我去洗澡",
		CreatedAt: now.Add(-3 * 24 * time.Hour).UnixMilli()}
	cur := agent.Message{Role: agent.RoleUser, Kind: agent.KindMessage, Content: "回来啦",
		CreatedAt: now.UnixMilli()}
	view := []agent.Message{
		{Role: agent.RoleSystem, Content: "sys"},
		old,
		{Role: agent.RoleAssistant, Content: "去吧"},
		cur,
	}
	out := runtimeDecorate(context.Background(), view)
	if len(out) != len(view)+1 {
		t.Fatalf("decorated len = %d, want %d", len(out), len(view)+1)
	}
	if got := out[1].Content; got != "[12-29 09:38] 我去洗澡" {
		t.Fatalf("old user content = %q, want dated prefix", got)
	}
	block := out[3].Content
	for _, want := range []string{
		"<runtime-context>当前时间 2027-01-01 09:38 周五（Asia/Shanghai）",
		"距上一条消息 3 天",
		"</runtime-context>",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("runtime block missing %q: %q", want, block)
		}
	}
	if got := out[4].Content; got != "——— 01-01 ———\n[01-01 09:38] 回来啦" {
		t.Fatalf("current user content = %q, want cross-day separator + dated prefix", got)
	}
	// 块不挂到任何历史/当前 user 消息上；入参副本不被改写。
	for i, m := range out {
		if i != 3 && strings.Contains(m.Content, "runtime-context") {
			t.Fatalf("out[%d] must not carry runtime-context: %q", i, m.Content)
		}
	}
	if view[1].Content != "我去洗澡" || view[3].Content != "回来啦" {
		t.Fatal("decorate must not mutate the input view")
	}
}

// cron/通知轮：最后一条是 inject，时间块仍独立成条，绝不挂到旧用户消息上；
// 间隔仍指向旧用户消息（距上一条消息 N）。
func TestRuntimeDecorateInjectTurn(t *testing.T) {
	t.Setenv("RUNE_TZ", "")
	now := time.Date(2027, 1, 1, 9, 38, 0, 0, config.Location())
	withRuntimeNow(t, now)

	old := agent.Message{Role: agent.RoleUser, Kind: agent.KindMessage, Content: "我去洗澡",
		CreatedAt: now.Add(-18 * time.Hour).UnixMilli()}
	inject := agent.Message{Role: agent.RoleUser, Kind: agent.KindInject, Content: "提醒她喝水",
		CreatedAt: now.UnixMilli()}
	view := []agent.Message{
		{Role: agent.RoleSystem, Content: "sys"},
		old,
		{Role: agent.RoleAssistant, Content: "去吧"},
		inject,
	}
	out := runtimeDecorate(context.Background(), view)
	if len(out) != len(view)+1 {
		t.Fatalf("decorated len = %d, want %d", len(out), len(view)+1)
	}
	if got := out[1].Content; got != "[12-31 15:38] 我去洗澡" {
		t.Fatalf("old user content = %q, want dated prefix", got)
	}
	if strings.Contains(out[1].Content, "runtime-context") {
		t.Fatalf("runtime context must not attach to old user message: %q", out[1].Content)
	}
	block := out[3].Content
	for _, want := range []string{
		"<runtime-context>当前时间 2027-01-01 09:38 周五（Asia/Shanghai）",
		"距上一条消息 18 小时",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("runtime block missing %q: %q", want, block)
		}
	}
	if got := out[4].Content; got != "——— 01-01 ———\n[01-01 09:38] 提醒她喝水" {
		t.Fatalf("inject content = %q, want cross-day separator + dated prefix", got)
	}
	if strings.Contains(out[4].Content, "runtime-context") {
		t.Fatalf("runtime context must stay independent: %q", out[4].Content)
	}
}

// 边界：首条消息无间隔；空视图原样；无时间戳的 inject 只加独立块不改正文；
// 工具续步（末尾是 tool 结果）仍带块并插在当前 user 之前。
func TestRuntimeDecorateEdgeCases(t *testing.T) {
	t.Setenv("RUNE_TZ", "")
	now := time.Date(2027, 1, 1, 9, 38, 0, 0, config.Location())
	withRuntimeNow(t, now)

	one := []agent.Message{{Role: agent.RoleUser, Kind: agent.KindMessage, Content: "hi", CreatedAt: now.UnixMilli()}}
	out := runtimeDecorate(context.Background(), one)
	if len(out) != 2 || !strings.Contains(out[0].Content, "<runtime-context>") {
		t.Fatalf("single message view = %+v, want independent block before user", out)
	}
	if strings.Contains(out[0].Content, "距上一条") {
		t.Fatal("first message has no previous gap")
	}
	if empty := runtimeDecorate(context.Background(), nil); empty != nil {
		t.Fatal("empty view stays empty")
	}

	inj := []agent.Message{{Role: agent.RoleUser, Kind: agent.KindInject, Content: "nag"}}
	out = runtimeDecorate(context.Background(), inj)
	if len(out) != 2 {
		t.Fatalf("inject-only view len = %d, want 2", len(out))
	}
	if !strings.Contains(out[0].Content, "<runtime-context>") || out[1].Content != "nag" {
		t.Fatalf("inject-only view = %+v, want block + untouched inject", out)
	}

	toolStep := []agent.Message{
		{Role: agent.RoleUser, Kind: agent.KindMessage, Content: "查一下", CreatedAt: now.UnixMilli()},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "c1", Name: "read_file"}}},
		{Role: agent.RoleTool, ToolCallID: "c1", Content: "ok"},
	}
	out = runtimeDecorate(context.Background(), toolStep)
	if len(out) != 4 || !strings.Contains(out[0].Content, "<runtime-context>") {
		t.Fatalf("tool step view = %+v, want block before current user", out)
	}
}

// 历史跨天：每条 user 带 [MM-DD HH:MM]；跨天首条前插 ——— MM-DD ——— 分隔线。
func TestRuntimeDecorateHistoryCrossDay(t *testing.T) {
	t.Setenv("RUNE_TZ", "")
	now := time.Date(2027, 1, 1, 9, 38, 0, 0, config.Location())
	withRuntimeNow(t, now)

	night := agent.Message{Role: agent.RoleUser, Kind: agent.KindMessage, Content: "晚安",
		CreatedAt: time.Date(2026, 12, 31, 23, 50, 0, 0, config.Location()).UnixMilli()}
	morning := agent.Message{Role: agent.RoleUser, Kind: agent.KindMessage, Content: "早啊",
		CreatedAt: time.Date(2027, 1, 1, 9, 0, 0, 0, config.Location()).UnixMilli()}
	view := []agent.Message{
		{Role: agent.RoleSystem, Content: "sys"},
		night,
		{Role: agent.RoleAssistant, Content: "晚安"},
		morning,
	}
	out := runtimeDecorate(context.Background(), view)
	if got := out[1].Content; got != "[12-31 23:50] 晚安" {
		t.Fatalf("first-day user = %q", got)
	}
	want := "——— 01-01 ———\n[01-01 09:00] 早啊"
	if got := out[len(out)-1].Content; got != want {
		t.Fatalf("cross-day user = %q, want %q", got, want)
	}

	// 同一天不插分隔线。
	sameDay := agent.Message{Role: agent.RoleUser, Kind: agent.KindMessage, Content: "宵夜吃啥",
		CreatedAt: time.Date(2026, 12, 31, 23, 55, 0, 0, config.Location()).UnixMilli()}
	view = append([]agent.Message{{Role: agent.RoleSystem, Content: "sys"}}, night, sameDay)
	out = runtimeDecorate(context.Background(), view)
	if got := out[len(out)-1].Content; got != "[12-31 23:55] 宵夜吃啥" {
		t.Fatalf("same-day last user = %q", got)
	}
	for i, m := range out {
		if strings.Contains(m.Content, "———") {
			t.Fatalf("same-day history must not insert separator at %d: %q", i, m.Content)
		}
	}
}
