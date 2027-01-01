package wake

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"runeharness/internal/session/sqlite"
)

func TestIntentLifecycleAndAtomicClaim(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	path := filepath.Join(t.TempDir(), "sessions.db")
	if _, err := sqlite.Open(path); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// 第二个连接模拟另一个进程打开同一库
	w2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()

	ctx := context.Background()
	it, err := w.CreateIntent(ctx, Intent{
		TenantID: "t1", ChatID: "c1", SubjectID: "u1", SessionID: "s1",
		Reason: "问候", Evidence: "她说去复查", SourceMsgID: 7,
		NotBefore: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if it.ID == "" || it.State != StatePending || it.SourceMsgID != 7 {
		t.Fatalf("unexpected created intent: %+v", it)
	}
	got, err := w.GetIntent(ctx, it.ID)
	if err != nil || got.Reason != "问候" || !got.NotBefore.Equal(now.Add(-time.Minute)) ||
		!got.ExpiresAt.Equal(now.Add(time.Hour)) || got.SessionID != "s1" {
		t.Fatalf("GetIntent = %+v, %v", got, err)
	}
	if _, err := w.GetIntent(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing intent err = %v, want ErrNotFound", err)
	}

	// 未到期不出现
	future, _ := w.CreateIntent(ctx, Intent{
		TenantID: "t1", ChatID: "c1", Reason: "以后", NotBefore: now.Add(time.Hour), ExpiresAt: now.Add(2 * time.Hour),
	})
	due, err := w.DueIntents(ctx, now)
	if err != nil || len(due) != 1 || due[0].ID != it.ID {
		t.Fatalf("DueIntents = %+v, %v", due, err)
	}
	_ = future

	// 两个连接抢同一条：只有一个成功（多进程不双火）
	ok1, err := w.ClaimIntent(ctx, it.ID, now)
	if err != nil || !ok1 {
		t.Fatalf("first claim = %v, %v", ok1, err)
	}
	ok2, err := w2.ClaimIntent(ctx, it.ID, now)
	if err != nil || ok2 {
		t.Fatalf("second claim must fail: %v, %v", ok2, err)
	}
	got, _ = w.GetIntent(ctx, it.ID)
	if got.State != StateQueued || got.Attempts != 1 {
		t.Fatalf("after claim: state=%s attempts=%d", got.State, got.Attempts)
	}
	if ok, err := w.SetIntentState(ctx, it.ID, StateDone, now); err != nil || !ok {
		t.Fatalf("SetIntentState = %v, %v", ok, err)
	}
	got, _ = w.GetIntent(ctx, it.ID)
	if got.State != StateDone {
		t.Fatalf("state = %s, want done", got.State)
	}
	if due, _ := w.DueIntents(ctx, now.Add(2*time.Hour)); len(due) != 1 || due[0].ID != future.ID {
		t.Fatalf("only the future pending intent should be due later: %+v", due)
	}
}

func TestSweepQueuedExpired(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	ctx := context.Background()

	expired := sf.intent(now.Add(-2*time.Hour), now.Add(-time.Minute))
	ok, err := sf.w.ClaimIntent(ctx, expired.ID, now.Add(-90*time.Minute))
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := sf.w.SweepQueuedExpired(ctx, now); err != nil {
		t.Fatal(err)
	}
	got, _ := sf.w.GetIntent(ctx, expired.ID)
	if got.State != StateDropped {
		t.Fatalf("queued+expired intent should be dropped after sweep, got %s", got.State)
	}
	// 清理也写审计：wake_log 有一条 delivery/dropped/expired 记录
	logs := sf.logs()
	if len(logs) != 1 || logs[0].IntentID != expired.ID ||
		logs[0].Stage != StageDelivery || logs[0].HardFilterReason != ReasonExpired ||
		logs[0].Outcome != OutcomeDropped || logs[0].TenantID != "t1" || logs[0].ChatID != "c1" {
		t.Fatalf("sweep log = %+v", logs)
	}
	// 再扫一遍不重复记日志
	if err := sf.w.SweepQueuedExpired(ctx, now); err != nil {
		t.Fatal(err)
	}
	if again := sf.logs(); len(again) != 1 {
		t.Fatalf("second sweep should not duplicate logs: %+v", again)
	}
}

// 在途投递（delivering 且在宽限期内）不被清扫触碰；超过宽限期（投递进程
// 崩溃遗留）才清扫并留审计；终结态不会被后续状态写翻转。
func TestSweepSkipsInFlightDeliveringAndSweepsStale(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	ctx := context.Background()

	it := sf.intent(now.Add(-time.Hour), now.Add(2*time.Hour))
	if ok, err := sf.w.ClaimIntent(ctx, it.ID, now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, err := sf.w.MarkDelivering(ctx, it.ID, now); err != nil || !ok {
		t.Fatalf("MarkDelivering: %v %v", ok, err)
	}
	// 第二次 MarkDelivering（已不是 queued）必须失败：守卫防重复投递。
	if ok, err := sf.w.MarkDelivering(ctx, it.ID, now); err != nil || ok {
		t.Fatalf("second MarkDelivering = %v, %v; want false", ok, err)
	}

	// 宽限期内清扫：投递在跑，绝不能把意图标 dropped（否则已送达消息会
	// 配上 dropped(expired) 的矛盾审计）。
	if err := sf.w.SweepQueuedExpired(ctx, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := sf.w.GetIntent(ctx, it.ID); got.State != StateDelivering {
		t.Fatalf("in-flight delivering intent must not be swept, state=%s", got.State)
	}
	if logs := sf.logs(); len(logs) != 0 {
		t.Fatalf("sweep must not log for in-flight delivery: %+v", logs)
	}

	// 超过宽限期（模拟投递进程崩溃）：清扫为 dropped 并留审计。
	if err := sf.w.SweepQueuedExpired(ctx, now.Add(deliveringStaleGrace+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := sf.w.GetIntent(ctx, it.ID); got.State != StateDropped {
		t.Fatalf("stale delivering intent should be dropped, state=%s", got.State)
	}
	logs := sf.logs()
	if len(logs) != 1 || logs[0].IntentID != it.ID || logs[0].Stage != StageDelivery ||
		logs[0].HardFilterReason != ReasonDeliveryStale || logs[0].Outcome != OutcomeDropped {
		t.Fatalf("stale sweep log = %+v", logs)
	}

	// 终结态不可被 SetIntentState 翻转/覆盖（返回 false，状态保持 dropped）。
	if ok, err := sf.w.SetIntentState(ctx, it.ID, StateDone, now.Add(time.Hour)); err != nil || ok {
		t.Fatalf("SetIntentState on finalized intent = %v, %v; want false", ok, err)
	}
	if got, _ := sf.w.GetIntent(ctx, it.ID); got.State != StateDropped {
		t.Fatalf("finalized state flipped to %s", got.State)
	}
}

// delivering 期间即使意图已过期，宽限期内也不清（在途消息可能已经送出）；
// 过期清理只在崩溃宽限期之后发生，原因记 expired。
func TestSweepExpiredDeliveringOnlyAfterGraceWithExpiredReason(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	ctx := context.Background()

	it := sf.intent(now.Add(-time.Hour), now.Add(time.Minute))
	if ok, err := sf.w.ClaimIntent(ctx, it.ID, now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, err := sf.w.MarkDelivering(ctx, it.ID, now); err != nil || !ok {
		t.Fatalf("MarkDelivering: %v %v", ok, err)
	}
	if err := sf.w.SweepQueuedExpired(ctx, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := sf.w.GetIntent(ctx, it.ID); got.State != StateDelivering {
		t.Fatalf("expired but in-flight intent must not be swept, state=%s", got.State)
	}
	if err := sf.w.SweepQueuedExpired(ctx, now.Add(deliveringStaleGrace+2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	logs := sf.logs()
	if len(logs) != 1 || logs[0].HardFilterReason != ReasonExpired || logs[0].Outcome != OutcomeDropped {
		t.Fatalf("stale+expired sweep log = %+v", logs)
	}
}

func TestSettingsPutAndDefaults(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	ctx := context.Background()
	st, err := sf.w.Settings(ctx, "t1", "c1")
	if err != nil || st != (Settings{}) {
		t.Fatalf("missing settings should be zero value: %+v, %v", st, err)
	}
	want := Settings{
		Muted: true, QuietStart: "22:00", QuietEnd: "07:00",
		MaxPerDay: 2, MinGapSec: 3600, Backoff: 1, TZ: "UTC",
	}
	if err := sf.w.PutSettings(ctx, "t1", "c1", want); err != nil {
		t.Fatal(err)
	}
	got, err := sf.w.Settings(ctx, "t1", "c1")
	if err != nil || got != want {
		t.Fatalf("Settings = %+v, %v; want %+v", got, err, want)
	}
	// 退避计数原子增减（下限 0）
	if b, err := sf.w.AdjustBackoff(ctx, "t1", "c2", 1); err != nil || b != 1 {
		t.Fatalf("adjust +1 = %d, %v", b, err)
	}
	if b, err := sf.w.AdjustBackoff(ctx, "t1", "c2", 1); err != nil || b != 2 {
		t.Fatalf("adjust +1 = %d, %v", b, err)
	}
	if b, err := sf.w.AdjustBackoff(ctx, "t1", "c2", -5); err != nil || b != 0 {
		t.Fatalf("adjust clamp = %d, %v", b, err)
	}
	if err := sf.w.ResetBackoff(ctx, "t1", "c1"); err != nil {
		t.Fatal(err)
	}
	got, _ = sf.w.Settings(ctx, "t1", "c1")
	if got.Backoff != 0 || !got.Muted {
		t.Fatalf("reset backoff should keep other fields: %+v", got)
	}
}

func TestSentAndGateCountsAndLogs(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	ctx := context.Background()

	// 昨天一条 sent 不计今日，但仍是最近一次发送
	if err := sf.w.Log(ctx, LogEntry{At: now.Add(-24 * time.Hour), TenantID: "t1", ChatID: "c1",
		Stage: StageTurn, Outcome: OutcomeSent}); err != nil {
		t.Fatal(err)
	}
	// 今天两条 sent（一条 wake、一条模型自建 cron）
	if err := sf.w.Log(ctx, LogEntry{At: now.Add(-3 * time.Hour), TenantID: "t1", ChatID: "c1",
		Stage: StageTurn, Outcome: OutcomeSent}); err != nil {
		t.Fatal(err)
	}
	if err := sf.w.Log(ctx, LogEntry{At: now.Add(-2 * time.Hour), TenantID: "t1", ChatID: "c1",
		IntentID: "task1", Source: "cron", Stage: StageCron, Outcome: OutcomeSent}); err != nil {
		t.Fatal(err)
	}
	start := DayStart(now, "Asia/Shanghai")
	n, last, err := sf.w.SentSince(ctx, "t1", "c1", start)
	if err != nil || n != 2 || !last.Equal(now.Add(-2*time.Hour)) {
		t.Fatalf("SentSince = %d, %s, %v", n, last, err)
	}
	// gate 调用按 stage='gate' 计数；skipped 不计 sent
	if err := sf.w.Log(ctx, LogEntry{At: now.Add(-time.Hour), TenantID: "t1", ChatID: "c1",
		Stage: StageGate, GateResult: "skip", Outcome: OutcomeSkipped}); err != nil {
		t.Fatal(err)
	}
	g, err := sf.w.GateCallsSince(ctx, "t1", "c1", start)
	if err != nil || g != 1 {
		t.Fatalf("GateCallsSince = %d, %v", g, err)
	}
	// GateCallsSinceExcept 排除指定意图自己的 gate 记录（投递前复查用）。
	if err := sf.w.Log(ctx, LogEntry{At: now.Add(-30 * time.Minute), TenantID: "t1", ChatID: "c1",
		IntentID: "cand", Stage: StageGate, GateResult: "go"}); err != nil {
		t.Fatal(err)
	}
	all, err := sf.w.GateCallsSince(ctx, "t1", "c1", start)
	if err != nil || all != 2 {
		t.Fatalf("GateCallsSince = %d, %v; want 2", all, err)
	}
	except, err := sf.w.GateCallsSinceExcept(ctx, "t1", "c1", start, "cand")
	if err != nil || except != 1 {
		t.Fatalf("GateCallsSinceExcept = %d, %v; want 1", except, err)
	}
	n, _, _ = sf.w.SentSince(ctx, "t1", "c1", start)
	if n != 2 {
		t.Fatalf("skipped gate must not count as sent, n=%d", n)
	}
	logs, err := sf.w.Logs(ctx, "t1", "c1", 0)
	if err != nil || len(logs) != 5 {
		t.Fatalf("Logs = %d, %v", len(logs), err)
	}
	if logs[0].Stage != StageTurn || logs[3].Stage != StageGate || logs[3].GateResult != "skip" ||
		logs[4].IntentID != "cand" {
		t.Fatalf("unexpected log order/content: %+v", logs)
	}
	limited, _ := sf.w.Logs(ctx, "t1", "c1", 2)
	if len(limited) != 2 || limited[1].IntentID != "cand" || limited[1].Stage != StageGate {
		t.Fatalf("limit should return latest entries: %+v", limited)
	}
}
