package wake

import (
	"testing"
	"time"
)

func shanghai(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestDefaultLimits(t *testing.T) {
	l := DefaultLimits()
	if l.MaxPerDay != 3 || l.MinGap != 2*time.Hour || l.QuietStart != "23:00" ||
		l.QuietEnd != "08:30" || l.TZ != "Asia/Shanghai" || l.GateMaxPerDay != 4 ||
		l.ActiveWindow != 90*time.Minute || l.BackoffPause != 2 || l.MaxValidity != 7*24*time.Hour {
		t.Fatalf("unexpected defaults: %+v", l)
	}
}

func TestLimitsFromEnvOverrides(t *testing.T) {
	for _, k := range []string{
		"RUNE_PROACTIVE_MAX_PER_DAY", "RUNE_PROACTIVE_MIN_GAP", "RUNE_PROACTIVE_QUIET_START",
		"RUNE_PROACTIVE_QUIET_END", "RUNE_PROACTIVE_TZ", "RUNE_TZ", "RUNE_PROACTIVE_GATE_MAX_PER_DAY",
		"RUNE_PROACTIVE_ACTIVE_WINDOW", "RUNE_PROACTIVE_BACKOFF_PAUSE", "RUNE_PROACTIVE_MAX_VALIDITY",
	} {
		t.Setenv(k, "")
	}
	l := LimitsFromEnv()
	if l.MaxPerDay != 3 || l.MinGap != 2*time.Hour || l.QuietStart != "23:00" || l.QuietEnd != "08:30" {
		t.Fatalf("env-clear should keep defaults, got %+v", l)
	}
	t.Setenv("RUNE_PROACTIVE_MAX_PER_DAY", "5")
	t.Setenv("RUNE_PROACTIVE_MIN_GAP", "45m")
	t.Setenv("RUNE_PROACTIVE_QUIET_START", "22:00")
	t.Setenv("RUNE_PROACTIVE_QUIET_END", "07:00")
	t.Setenv("RUNE_PROACTIVE_TZ", "UTC")
	t.Setenv("RUNE_PROACTIVE_GATE_MAX_PER_DAY", "2")
	t.Setenv("RUNE_PROACTIVE_ACTIVE_WINDOW", "30m")
	t.Setenv("RUNE_PROACTIVE_BACKOFF_PAUSE", "4")
	t.Setenv("RUNE_PROACTIVE_MAX_VALIDITY", "24h")
	l = LimitsFromEnv()
	if l.MaxPerDay != 5 || l.MinGap != 45*time.Minute || l.QuietStart != "22:00" ||
		l.QuietEnd != "07:00" || l.TZ != "UTC" || l.GateMaxPerDay != 2 ||
		l.ActiveWindow != 30*time.Minute || l.BackoffPause != 4 || l.MaxValidity != 24*time.Hour {
		t.Fatalf("env overrides not applied: %+v", l)
	}
	// 非法值回落默认（不静默改成别的语义）
	t.Setenv("RUNE_PROACTIVE_MAX_PER_DAY", "abc")
	t.Setenv("RUNE_PROACTIVE_MIN_GAP", "nope")
	t.Setenv("RUNE_PROACTIVE_QUIET_START", "25:99")
	l = LimitsFromEnv()
	if l.MaxPerDay != 3 || l.MinGap != 2*time.Hour || l.QuietStart != "23:00" {
		t.Fatalf("invalid env should fall back to defaults: %+v", l)
	}
}

func baseCheck(now time.Time) CheckInput {
	return CheckInput{
		Now: now,
		Intent: Intent{
			ID: "i1", NotBefore: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
			State: StatePending,
		},
		Limits:         DefaultLimits(),
		LastRealUserAt: now.Add(-10 * time.Hour),
		LastSentAt:     now.Add(-3 * time.Hour),
	}
}

func TestCheckHardFilters(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	day := time.Date(2027, 3, 1, 15, 0, 0, 0, loc) // 非安静时段
	cases := []struct {
		name   string
		mutate func(*CheckInput)
		now    time.Time
		wantOK bool
		want   string
	}{
		{"ok", func(in *CheckInput) {}, day, true, ""},
		{"muted", func(in *CheckInput) { in.Settings.Muted = true }, day, false, ReasonMuted},
		{"not_due", func(in *CheckInput) { in.Intent.NotBefore = day.Add(time.Minute) }, day, false, ReasonNotDue},
		{"expired", func(in *CheckInput) { in.Intent.ExpiresAt = day }, day, false, ReasonExpired},
		{"expired_in_past", func(in *CheckInput) { in.Intent.ExpiresAt = day.Add(-time.Second) }, day, false, ReasonExpired},
		{"chat_busy", func(in *CheckInput) { in.ChatActive = true }, day, false, ReasonChatBusy},
		{"active_conversation", func(in *CheckInput) { in.LastRealUserAt = day.Add(-30 * time.Minute) }, day, false, ReasonActiveConv},
		{"daily_cap", func(in *CheckInput) { in.SentToday = 3 }, day, false, ReasonDailyCap},
		{"backoff", func(in *CheckInput) { in.Settings.Backoff = 2 }, day, false, ReasonBackoff},
		{"min_gap", func(in *CheckInput) { in.LastSentAt = day.Add(-time.Hour) }, day, false, ReasonMinGap},
		{"gate_daily_cap", func(in *CheckInput) { in.GateCallsToday = 4 }, day, false, ReasonGateDailyCap},
		{"quiet_at_2330", func(in *CheckInput) {}, time.Date(2027, 3, 1, 23, 30, 0, 0, loc), false, ReasonQuietHours},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseCheck(tc.now)
			tc.mutate(&in)
			if tc.now != day {
				in.Intent.NotBefore = tc.now.Add(-time.Minute)
				in.Intent.ExpiresAt = tc.now.Add(time.Hour)
				in.LastSentAt = tc.now.Add(-3 * time.Hour)
				in.LastRealUserAt = tc.now.Add(-10 * time.Hour)
			}
			ok, reason := Check(in)
			if ok != tc.wantOK || reason != tc.want {
				t.Fatalf("Check() = (%v, %q), want (%v, %q)", ok, reason, tc.wantOK, tc.want)
			}
		})
	}
}

func TestQuietHoursBoundaries(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	mk := func(h, m int) CheckInput {
		now := time.Date(2027, 3, 1, h, m, 0, 0, loc)
		in := baseCheck(now)
		return in
	}
	for _, tc := range []struct {
		h, m int
		want bool // true = quiet
	}{
		{22, 59, false}, {23, 0, true}, {23, 59, true}, {0, 0, true},
		{8, 29, true}, {8, 30, false}, {7, 0, true}, {12, 0, false},
	} {
		ok, reason := Check(mk(tc.h, tc.m))
		if tc.want && (ok || reason != ReasonQuietHours) {
			t.Errorf("%02d:%02d should be quiet, got ok=%v reason=%q", tc.h, tc.m, ok, reason)
		}
		if !tc.want && !ok {
			t.Errorf("%02d:%02d should not be quiet, got reason=%q", tc.h, tc.m, reason)
		}
	}
	// 跨天自定义安静时段 01:00–02:00
	in := mk(1, 30)
	in.Settings.QuietStart, in.Settings.QuietEnd = "01:00", "02:00"
	if ok, reason := Check(in); ok || reason != ReasonQuietHours {
		t.Errorf("01:30 in custom quiet window: ok=%v reason=%q", ok, reason)
	}
	in = mk(2, 0)
	in.Settings.QuietStart, in.Settings.QuietEnd = "01:00", "02:00"
	if ok, _ := Check(in); !ok {
		t.Error("02:00 should be outside custom quiet window")
	}
	// 起止相同 = 关闭安静时段
	in = mk(23, 30)
	in.Settings.QuietStart, in.Settings.QuietEnd = "12:00", "12:00"
	if ok, _ := Check(in); !ok {
		t.Error("equal quiet start/end should disable quiet hours")
	}
	// 时区覆盖：23:30 上海 = 15:30 UTC，UTC 下不在安静时段
	in = mk(23, 30)
	in.Settings.TZ = "UTC"
	if ok, _ := Check(in); !ok {
		t.Error("settings TZ=UTC should move 23:30 CST out of quiet hours")
	}
}

func TestMinGapDoublesAfterOneUnanswered(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	in := baseCheck(now)
	in.Settings.Backoff = 1
	in.LastSentAt = now.Add(-3 * time.Hour) // > 2h 但 < 4h（翻倍）
	if ok, reason := Check(in); ok || reason != ReasonMinGap {
		t.Fatalf("backoff=1 with 3h gap should hit min_gap (doubled to 4h): ok=%v reason=%q", ok, reason)
	}
	in.LastSentAt = now.Add(-4*time.Hour - time.Minute)
	if ok, reason := Check(in); !ok {
		t.Fatalf("backoff=1 with 4h1m gap should pass: %q", reason)
	}
}

func TestUserReplyResetsBackoff(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	in := baseCheck(now)
	in.Settings.Backoff = 2
	in.LastSentAt = now.Add(-3 * time.Hour)
	in.LastRealUserAt = now.Add(-2 * time.Hour) // 用户在上次主动消息之后说话了
	if ok, reason := Check(in); !ok {
		t.Fatalf("user reply after last proactive message should reset backoff: %q", reason)
	}
}

func TestSettingsOverrideLimits(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	// MaxPerDay：默认 3 放行，设置 1 时拦截
	in := baseCheck(now)
	in.SentToday = 1
	if ok, _ := Check(in); !ok {
		t.Fatal("SentToday=1 should pass default limit 3")
	}
	in.Settings.MaxPerDay = 1
	if ok, reason := Check(in); ok || reason != ReasonDailyCap {
		t.Fatalf("settings MaxPerDay=1 should cap: ok=%v reason=%q", ok, reason)
	}
	// MinGapSec：默认 2h 拦 90m，设置 1h 放行
	in = baseCheck(now)
	in.LastSentAt = now.Add(-90 * time.Minute)
	if ok, reason := Check(in); ok || reason != ReasonMinGap {
		t.Fatalf("90m gap should hit default 2h min gap: ok=%v reason=%q", ok, reason)
	}
	in.Settings.MinGapSec = 3600
	if ok, reason := Check(in); !ok {
		t.Fatalf("settings MinGapSec=3600 should allow 90m gap: %q", reason)
	}
}

func TestDayStartUsesChatTimezone(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 23, 30, 0, 0, loc)
	start := DayStart(now, "Asia/Shanghai")
	want := time.Date(2027, 3, 1, 0, 0, 0, 0, loc)
	if !start.Equal(want) {
		t.Fatalf("DayStart = %s, want %s", start, want)
	}
	// 同一时刻按 UTC 属于 3 月 1 日 15:30 → 当天 00:00 UTC
	startUTC := DayStart(now, "UTC")
	wantUTC := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	if !startUTC.Equal(wantUTC) {
		t.Fatalf("DayStart(UTC) = %s, want %s", startUTC, wantUTC)
	}
}
