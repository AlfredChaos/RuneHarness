package compact

import (
	"strings"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/config"
)

// 摘要输入里的每个事件带 [MM-DD HH:MM]（按用户时区），让 CompanionPrompt
// 能写绝对日期；未落库（CreatedAt=0）的消息保持旧的 [role] 形态。
func TestRenderEventTimestamp(t *testing.T) {
	t.Setenv("RUNE_TZ", "")
	at := time.Date(2026, 12, 31, 23, 12, 0, 0, config.Location())
	var b strings.Builder
	renderEvent(&b, agent.Message{Role: agent.RoleUser, Content: "晚安", CreatedAt: at.UnixMilli()}, renderToolChars)
	if got := b.String(); !strings.HasPrefix(got, "[12-31 23:12] [user]\n晚安") {
		t.Fatalf("renderEvent = %q, want timestamped user event", got)
	}

	b.Reset()
	renderEvent(&b, agent.Message{Role: agent.RoleAssistant, Content: "嗯", CreatedAt: at.UnixMilli()}, renderToolChars)
	if got := b.String(); !strings.HasPrefix(got, "[12-31 23:12] [assistant]\n嗯") {
		t.Fatalf("renderEvent assistant = %q, want timestamp", got)
	}

	b.Reset()
	renderEvent(&b, agent.Message{Role: agent.RoleUser, Content: "hi"}, renderToolChars)
	if got := b.String(); got != "[user]\nhi\n" {
		t.Fatalf("renderEvent without CreatedAt = %q, want legacy shape", got)
	}
}
