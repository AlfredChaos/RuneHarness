package wake

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Limits 是主动唤醒的频控与过滤参数。进程默认值见 DefaultLimits；env 覆盖
// 见 LimitsFromEnv；per-chat 的 chat_settings 非零字段再覆盖。
type Limits struct {
	MaxPerDay     int           // 每日最多发几条主动消息（sent 口径）
	MinGap        time.Duration // 距上次主动消息的最小间隔（连续未回复时翻倍）
	QuietStart    string        // 安静时段起点 "HH:MM"（聊天时区）
	QuietEnd      string        // 安静时段终点 "HH:MM"（支持跨天：start > end）
	TZ            string        // IANA 时区
	ActiveWindow  time.Duration // 用户最近多久内有真实消息算活跃对话
	BackoffPause  int           // 连续未回复达到该次数即暂停
	GateMaxPerDay int           // gate 每日最多调用次数
	MaxValidity   time.Duration // wake_note 允许的最大有效期（7 天）
}

// DefaultLimits 是 owner 拍板的默认频控：3 次/天、最小间隔 2h、
// 安静时段 23:00–08:30（Asia/Shanghai）、gate 4 次/天上限。
func DefaultLimits() Limits {
	return Limits{
		MaxPerDay:     3,
		MinGap:        2 * time.Hour,
		QuietStart:    "23:00",
		QuietEnd:      "08:30",
		TZ:            "Asia/Shanghai",
		ActiveWindow:  90 * time.Minute,
		BackoffPause:  2,
		GateMaxPerDay: 4,
		MaxValidity:   7 * 24 * time.Hour,
	}
}

// LimitsFromEnv 在默认值上叠加环境变量覆盖（非法值回落默认，不静默改语义）。
//
//	RUNE_PROACTIVE_MAX_PER_DAY      每日上限（默认 3）
//	RUNE_PROACTIVE_MIN_GAP          duration，如 2h（默认 2h）
//	RUNE_PROACTIVE_QUIET_START/END  "HH:MM"（默认 23:00 / 08:30）
//	RUNE_PROACTIVE_TZ               IANA 时区（默认 RUNE_TZ 或 Asia/Shanghai）
//	RUNE_PROACTIVE_GATE_MAX_PER_DAY gate 每日上限（默认 4）
//	RUNE_PROACTIVE_ACTIVE_WINDOW    活跃对话保护窗口（默认 90m）
//	RUNE_PROACTIVE_BACKOFF_PAUSE    未回复退避暂停阈值（默认 2）
//	RUNE_PROACTIVE_MAX_VALIDITY     wake_note 最大有效期（默认 168h）
func LimitsFromEnv() Limits {
	l := DefaultLimits()
	if v := os.Getenv("RUNE_PROACTIVE_MAX_PER_DAY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			l.MaxPerDay = n
		}
	}
	if v := os.Getenv("RUNE_PROACTIVE_GATE_MAX_PER_DAY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			l.GateMaxPerDay = n
		}
	}
	if v := os.Getenv("RUNE_PROACTIVE_MIN_GAP"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			l.MinGap = d
		}
	}
	if v := os.Getenv("RUNE_PROACTIVE_QUIET_START"); parseHHMM(v) >= 0 {
		l.QuietStart = v
	}
	if v := os.Getenv("RUNE_PROACTIVE_QUIET_END"); parseHHMM(v) >= 0 {
		l.QuietEnd = v
	}
	if v := os.Getenv("RUNE_PROACTIVE_TZ"); v != "" {
		if _, err := time.LoadLocation(v); err == nil {
			l.TZ = v
		}
	} else if v := os.Getenv("RUNE_TZ"); v != "" {
		if _, err := time.LoadLocation(v); err == nil {
			l.TZ = v
		}
	}
	if v := os.Getenv("RUNE_PROACTIVE_ACTIVE_WINDOW"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			l.ActiveWindow = d
		}
	}
	if v := os.Getenv("RUNE_PROACTIVE_BACKOFF_PAUSE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			l.BackoffPause = n
		}
	}
	if v := os.Getenv("RUNE_PROACTIVE_MAX_VALIDITY"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			l.MaxValidity = d
		}
	}
	return l
}

// Resolve 叠加 per-chat 设置的非零字段。
func (l Limits) Resolve(s Settings) Limits {
	out := l
	if s.QuietStart != "" {
		out.QuietStart = s.QuietStart
	}
	if s.QuietEnd != "" {
		out.QuietEnd = s.QuietEnd
	}
	if s.MaxPerDay > 0 {
		out.MaxPerDay = s.MaxPerDay
	}
	if s.MinGapSec > 0 {
		out.MinGap = time.Duration(s.MinGapSec) * time.Second
	}
	if s.TZ != "" {
		out.TZ = s.TZ
	}
	return out
}

// Location 返回解析后的时区；非法名回落 Asia/Shanghai，再回落固定 +08:00。
func (l Limits) Location() *time.Location {
	return locationOf(l.TZ)
}

func locationOf(tzs ...string) *time.Location {
	for _, tz := range tzs {
		if tz == "" {
			continue
		}
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

// CheckInput 是一次硬过滤判定所需的全部输入（不含任何模型调用）。
type CheckInput struct {
	Now            time.Time
	Intent         Intent
	Settings       Settings
	Limits         Limits
	LastRealUserAt time.Time // 最近一条真实用户消息；零值 = 没有
	LastSentAt     time.Time // 最近一次成功主动发送；零值 = 没发过
	// LastProactiveAt 是最近一次主动触达（成功发送或失败说明）；零值回退
	// LastSentAt。用于判断用户是否已经回复（失败说明之后回复也要能清退避），
	// 以及最小间隔的起算点（失败说明同样是给用户看的消息）。
	LastProactiveAt time.Time
	SentToday       int  // 当日已发主动消息数（sent 口径）
	GateCallsToday  int  // 当日 gate 调用数
	ChatActive      bool // 该 chat 有在跑或排队的轮次
}

// 硬过滤原因常量（写日志/测试断言用）。
const (
	ReasonMuted        = "muted"
	ReasonNotDue       = "not_due"
	ReasonExpired      = "expired"
	ReasonQuietHours   = "quiet_hours"
	ReasonChatBusy     = "chat_busy"
	ReasonActiveConv   = "active_conversation"
	ReasonDailyCap     = "daily_cap"
	ReasonBackoff      = "backoff"
	ReasonMinGap       = "min_gap"
	ReasonGateDailyCap = "gate_daily_cap"
	// ReasonDeliveryStale 是清扫发现 delivering 超过宽限期（投递进程崩溃）的原因。
	ReasonDeliveryStale = "delivery_stale"
)

// Check 按 §4.2 顺序执行纯代码硬过滤（0 token）。通过返回 ("", true)；
// 否则返回原因。任何未通过都不得进入 gate / 完整轮。
func Check(in CheckInput) (ok bool, reason string) {
	lim := in.Limits.Resolve(in.Settings)
	loc := locationOf(in.Settings.TZ, lim.TZ)
	switch {
	case in.Settings.Muted:
		return false, ReasonMuted
	case in.Now.Before(in.Intent.NotBefore):
		return false, ReasonNotDue
	case !in.Now.Before(in.Intent.ExpiresAt):
		return false, ReasonExpired
	case inQuietHours(in.Now, lim.QuietStart, lim.QuietEnd, loc):
		return false, ReasonQuietHours
	case in.ChatActive:
		return false, ReasonChatBusy
	case !in.LastRealUserAt.IsZero() && in.Now.Sub(in.LastRealUserAt) < lim.ActiveWindow:
		return false, ReasonActiveConv
	case in.SentToday >= lim.MaxPerDay:
		return false, ReasonDailyCap
	}
	// 主动触达 = 成功发送或失败说明（后者也是用户可见消息）；没有触达记录
	// 时回退到 LastSentAt，保持既有调用方语义。
	touch := in.LastProactiveAt
	if touch.IsZero() {
		touch = in.LastSentAt
	}
	backoff := in.Settings.Backoff
	// 用户在上一条主动触达之后说过话 = 已回复，连续未回复计数归零。
	// 用 touch 而非 LastSentAt：只发生过失败说明（LastSentAt 为空）时也要
	// 能靠用户回复解除 ReasonBackoff，不能永久卡住。
	if !touch.IsZero() && !in.LastRealUserAt.IsZero() && in.LastRealUserAt.After(touch) {
		backoff = 0
	}
	if backoff >= lim.BackoffPause {
		return false, ReasonBackoff
	}
	if !touch.IsZero() {
		gap := lim.MinGap
		if backoff >= 1 {
			gap *= 2 // 连续 1 次未回复 → 下次间隔翻倍
		}
		if in.Now.Sub(touch) < gap {
			return false, ReasonMinGap
		}
	}
	if in.GateCallsToday >= lim.GateMaxPerDay {
		return false, ReasonGateDailyCap
	}
	return true, ""
}

// inQuietHours 判断 now 是否落在安静时段内（支持跨天；空/非法/起止相同 = 无）。
func inQuietHours(now time.Time, start, end string, loc *time.Location) bool {
	s, e := parseHHMM(start), parseHHMM(end)
	if s < 0 || e < 0 || s == e {
		return false
	}
	t := now.In(loc)
	mins := t.Hour()*60 + t.Minute()
	if s < e {
		return mins >= s && mins < e
	}
	return mins >= s || mins < e
}

// parseHHMM 把 "HH:MM" 解析成当天分钟数；非法返回 -1。
func parseHHMM(s string) int {
	s = strings.TrimSpace(s)
	hh, mm, ok := strings.Cut(s, ":")
	if !ok {
		return -1
	}
	h, err1 := strconv.Atoi(hh)
	m, err2 := strconv.Atoi(mm)
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return -1
	}
	return h*60 + m
}

// DayStart 返回 now 在聊天时区当天的 00:00（每日上限的计数起点）。
func DayStart(now time.Time, tz string) time.Time {
	t := now.In(locationOf(tz))
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}
