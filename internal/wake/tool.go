package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"runeharness/internal/scope"
	"runeharness/internal/tools"
)

// ToolName 是模型侧写意图的工具名（runebot 用户轮可用；主动轮不可见）。
const ToolName = "wake_note"

// NoteTool 是 wake_note：模型在真实用户轮写下"晚点想主动找她说话"的意图。
// 它不直接发消息——到点后仍受硬过滤与 gate 约束。租户/chat/subject/来源
// 消息全部从 ctx 与存储服务端取得，模型参数碰不到这些边界。
type NoteTool struct {
	S      *Store
	Limits Limits
	Now    func() time.Time // nil 用 time.Now
}

func (NoteTool) Spec() tools.Spec {
	return tools.Spec{
		Name: ToolName,
		Description: "Record an intent to talk to the user later on your own initiative " +
			"(a delayed thought, not a fixed reminder). When it becomes due the system " +
			"decides whether it is a good time to speak; it may stay silent. " +
			"When the USER explicitly asks for a reminder (\"call me at 8\", \"remind me tomorrow\"), " +
			"use cron_create instead — user-requested reminders are not part of proactive quota. " +
			"Use wake_note only when YOU want to bring something up later " +
			"(e.g. follow up on how something went, ask what happened). " +
			"not_before must be before expires_at; expires_at defaults to not_before + 1h and must be " +
			"within 7 days. Times accept RFC3339 with offset, or local \"YYYY-MM-DD HH:MM\" in the user's timezone.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"reason": map[string]any{
					"type":        "string",
					"description": "why you want to reach out (required, short)",
				},
				"evidence": map[string]any{
					"type":        "string",
					"description": "what the user said that motivates this (optional, short)",
				},
				"not_before": map[string]any{
					"type":        "string",
					"description": "earliest time to consider speaking, RFC3339 or \"YYYY-MM-DD HH:MM\"",
				},
				"expires_at": map[string]any{
					"type":        "string",
					"description": "after this time the intent is dropped (default not_before + 1h; max 7 days)",
				},
			},
			"required": []string{"reason", "not_before"},
		},
	}
}

func (t NoteTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	if t.S == nil {
		return "", errors.New("wake_note: store not configured")
	}
	sc, err := scope.FromContext(ctx)
	if err != nil {
		return "", fmt.Errorf("wake_note: %w", err)
	}
	if sc.ChatID == "" {
		return "", errors.New("wake_note requires a chat context")
	}
	var args struct {
		Reason    string `json:"reason"`
		Evidence  string `json:"evidence"`
		NotBefore string `json:"not_before"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	reason := strings.TrimSpace(args.Reason)
	if reason == "" {
		return "", errors.New("reason is required")
	}
	if strings.TrimSpace(args.NotBefore) == "" {
		return "", errors.New("not_before is required")
	}
	// 来源消息 id 由服务端从当前会话取：只允许真实用户轮调用，并顺带
	// 证明当前确实存在可追溯的用户消息。
	srcID, kind, err := t.S.SourceMessage(ctx, sc.SessionID)
	if err != nil {
		return "", fmt.Errorf("wake_note: %w", err)
	}
	if kind != "msg" {
		return "", errors.New("wake_note is only available on real user turns")
	}

	lim := t.Limits
	if lim.MaxValidity <= 0 {
		lim = DefaultLimits()
	}
	loc := lim.Location()
	// 本地时间按该 chat 的时区解释：chat_settings.tz 覆盖全局默认（与评估器/
	// 投递侧 tzFor 同一口径），否则用户说"18:00"会按错误时区落库。
	if st, serr := t.S.Settings(ctx, sc.TenantID, sc.ChatID); serr == nil && st.TZ != "" {
		loc = locationOf(st.TZ, lim.TZ)
	}
	now := time.Now()
	if t.Now != nil {
		now = t.Now()
	}
	notBefore, err := parseWakeTime(args.NotBefore, loc)
	if err != nil {
		return "", fmt.Errorf("not_before: %w", err)
	}
	if notBefore.Before(now) {
		notBefore = now // 过去时间夹到现在：下个评估周期即可成为候选
	}
	expiresAt := notBefore.Add(time.Hour)
	if strings.TrimSpace(args.ExpiresAt) != "" {
		if expiresAt, err = parseWakeTime(args.ExpiresAt, loc); err != nil {
			return "", fmt.Errorf("expires_at: %w", err)
		}
	}
	if !notBefore.Before(expiresAt) {
		return "", errors.New("not_before must be before expires_at")
	}
	if expiresAt.After(now.Add(lim.MaxValidity)) {
		return "", fmt.Errorf("expires_at is too far in the future (max validity %s)", lim.MaxValidity)
	}

	it, err := t.S.CreateIntent(ctx, Intent{
		TenantID:    sc.TenantID,
		ChatID:      sc.ChatID,
		SubjectID:   sc.SubjectID,
		SessionID:   sc.SessionID,
		Reason:      clipRunes(reason, 500),
		Evidence:    clipRunes(strings.TrimSpace(args.Evidence), 1000),
		SourceMsgID: srcID,
		CreatedAt:   now,
		NotBefore:   notBefore,
		ExpiresAt:   expiresAt,
	})
	if err != nil {
		return "", fmt.Errorf("wake_note: %w", err)
	}
	return fmt.Sprintf("noted wake intent %s: earliest %s, expires %s. This is only a candidate — "+
		"quiet hours, frequency limits or the review gate may keep it silent.",
		it.ID, it.NotBefore.In(loc).Format("2006-01-02 15:04"), it.ExpiresAt.In(loc).Format("2006-01-02 15:04")), nil
}

// parseWakeTime 解析 RFC3339（带偏移）或本地/无偏移的日期时间。
func parseWakeTime(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339,
		"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04",
	} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized time %q (use RFC3339 or \"2006-01-02 15:04\")", s)
}
