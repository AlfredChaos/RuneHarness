package wake

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
)

func toolArgs(t *testing.T, v map[string]any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWakeNoteStoresIntentFromContext(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	srcID := sf.addUserMessage("晚点记得问我复查结果", agent.KindMessage)
	tool := NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}

	out, err := tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
		"reason":     "想问问她复查结果",
		"evidence":   "她说下午去复查",
		"not_before": "2027-03-01 18:00",
		"expires_at": "2027-03-01 19:30",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "noted wake intent") {
		t.Fatalf("ack = %q", out)
	}
	// 通过 id 取回（ack 里含 id；直接查库里最新一条 pending）
	due, err := sf.w.DueIntents(context.Background(), time.Date(2027, 3, 1, 18, 30, 0, 0, loc))
	if err != nil || len(due) != 1 {
		t.Fatalf("due intents = %+v, %v", due, err)
	}
	it := due[0]
	if it.TenantID != testTenant || it.ChatID != testChat || it.SubjectID != testSubject || it.SessionID != sf.sid {
		t.Fatalf("identity must come from ctx: %+v", it)
	}
	if it.SourceMsgID != srcID {
		t.Fatalf("source msg id = %d, want %d (server-side from ctx)", it.SourceMsgID, srcID)
	}
	if it.Reason != "想问问她复查结果" || it.Evidence != "她说下午去复查" {
		t.Fatalf("reason/evidence = %q / %q", it.Reason, it.Evidence)
	}
	if !it.NotBefore.Equal(time.Date(2027, 3, 1, 18, 0, 0, 0, loc)) ||
		!it.ExpiresAt.Equal(time.Date(2027, 3, 1, 19, 30, 0, 0, loc)) {
		t.Fatalf("window = %s .. %s", it.NotBefore, it.ExpiresAt)
	}
}

func TestWakeNoteDefaultsAndClamps(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	sf.addUserMessage("hi", agent.KindMessage)
	tool := NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}

	// 省略 expires_at → 默认 not_before + 1h；RFC3339 也接受
	if _, err := tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
		"reason": "晚点聊", "not_before": "2027-03-01T18:00:00+08:00",
	})); err != nil {
		t.Fatal(err)
	}
	// 过去的 not_before 夹到 now
	if _, err := tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
		"reason": "马上聊", "not_before": "2027-03-01 10:00",
	})); err != nil {
		t.Fatal(err)
	}
	due, err := sf.w.DueIntents(context.Background(), now)
	if err != nil || len(due) != 1 {
		t.Fatalf("clamped intent should be due now: %+v, %v", due, err)
	}
	if !due[0].NotBefore.Equal(now) || !due[0].ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("defaulted window = %s .. %s", due[0].NotBefore, due[0].ExpiresAt)
	}
	// 第一条 18:00 到期时，expires 是 19:00
	later, _ := sf.w.DueIntents(context.Background(), time.Date(2027, 3, 1, 18, 30, 0, 0, loc))
	if len(later) != 2 {
		t.Fatalf("due at 18:30 = %d, want 2", len(later))
	}
	for _, it := range later {
		if it.Reason == "晚点聊" && !it.ExpiresAt.Equal(time.Date(2027, 3, 1, 19, 0, 0, 0, loc)) {
			t.Fatalf("default expires = %s, want 19:00", it.ExpiresAt)
		}
	}
}

// 本地时间解释跟随 chat_settings.TZ（per-chat 时区覆盖全局默认）：用户说
// "18:00" 时按该 chat 时区落库，而不是全局 Asia/Shanghai。
func TestWakeNoteUsesChatTimezone(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc) // 07:00 UTC
	sf := newStoreFixture(t, now)
	sf.addUserMessage("晚点提醒我", agent.KindMessage)
	ctx := context.Background()
	if err := sf.w.PutSettings(ctx, testTenant, testChat, Settings{TZ: "UTC"}); err != nil {
		t.Fatal(err)
	}
	tool := NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}
	if _, err := tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
		"reason": "晚点聊", "not_before": "2027-03-01 18:00", "expires_at": "2027-03-01 19:00",
	})); err != nil {
		t.Fatal(err)
	}
	due, err := sf.w.DueIntents(ctx, time.Date(2027, 3, 1, 18, 30, 0, 0, time.UTC))
	if err != nil || len(due) != 1 {
		t.Fatalf("due = %+v, %v", due, err)
	}
	if !due[0].NotBefore.Equal(time.Date(2027, 3, 1, 18, 0, 0, 0, time.UTC)) ||
		!due[0].ExpiresAt.Equal(time.Date(2027, 3, 1, 19, 0, 0, 0, time.UTC)) {
		t.Fatalf("window = %s .. %s, want 18:00-19:00 UTC", due[0].NotBefore, due[0].ExpiresAt)
	}
}

func TestWakeNoteValidation(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	sf.addUserMessage("hi", agent.KindMessage)
	tool := NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}

	bad := []map[string]any{
		{"not_before": "2027-03-01 18:00"},          // 缺 reason
		{"reason": "x"},                             // 缺 not_before
		{"reason": "x", "not_before": "not-a-time"}, // 时间格式坏
		{"reason": "x", "not_before": "2027-03-01 18:00", "expires_at": "2027-03-01 17:00"}, // not_before >= expires
		{"reason": "x", "not_before": "2027-03-01 18:00", "expires_at": "2027-03-01 18:00"}, // 相等也不行
		{"reason": "x", "not_before": "2027-03-01 18:00", "expires_at": "2027-03-20 10:00"}, // 超过 7 天
	}
	for _, args := range bad {
		if _, err := tool.Run(sf.wakeCtx(), toolArgs(t, args)); err == nil {
			t.Errorf("args %v should be rejected", args)
		}
	}
	// 7 天边界内允许
	if _, err := tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
		"reason": "一周后", "not_before": "2027-03-08 14:00", "expires_at": "2027-03-08 15:00",
	})); err != nil {
		t.Fatalf("valid within 7 days rejected: %v", err)
	}
	// 非真实用户轮（最新 user 行是 inject）：拒绝
	sf.addUserMessage("定时任务 prompt", agent.KindInject)
	if _, err := tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
		"reason": "x", "not_before": "2027-03-01 18:00",
	})); err == nil {
		t.Fatal("wake_note must be rejected on inject/proactive turns")
	}
	// 无 chat 上下文：拒绝
	gf := newStoreFixture(t, now)
	gf.addUserMessage("hi", agent.KindMessage)
	tool2 := NoteTool{S: gf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}
	if _, err := tool2.Run(scope.WithScope(context.Background(), scope.Scope{
		TenantID: testTenant, Workspace: testWS, SubjectID: testSubject, SessionID: gf.sid,
	}), toolArgs(t, map[string]any{"reason": "x", "not_before": "2027-03-01 18:00"})); err == nil {
		t.Fatal("wake_note must require a chat context")
	}
}
