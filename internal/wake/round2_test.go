package wake

import (
	"context"
	"strings"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/cron"
)

// checkFromStore 用真实 sqlite 里的设置/触达/发送/用户消息组装 Check 输入。
func checkFromStore(t *testing.T, sf *storeFixture, now time.Time, limits Limits) (bool, string) {
	t.Helper()
	ctx := context.Background()
	st, err := sf.w.Settings(ctx, testTenant, testChat)
	if err != nil {
		t.Fatal(err)
	}
	lim := limits.Resolve(st)
	dayStart := DayStart(now, lim.TZ)
	sentToday, lastSent, err := sf.w.SentSince(ctx, testTenant, testChat, dayStart)
	if err != nil {
		t.Fatal(err)
	}
	lastTouch, err := sf.w.LastProactiveTouch(ctx, testTenant, testChat)
	if err != nil {
		t.Fatal(err)
	}
	lastUser, err := sf.w.LastRealUserMessage(ctx, sf.sid)
	if err != nil {
		t.Fatal(err)
	}
	return Check(CheckInput{
		Now: now,
		Intent: Intent{
			ID: "i1", NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
		},
		Settings: st, Limits: limits,
		LastRealUserAt: lastUser, LastSentAt: lastSent, LastProactiveAt: lastTouch,
		SentToday: sentToday,
	})
}

// Blocker 1：模型自建 cron 的成功送达与 wake 发送共用退避记账——
// 用户未回复连续两次送达 → backoff=2；用户回复后再送达 → 先归零再 +1 = 1。
// 记账结果被 min_gap（翻倍）与每日上限使用。
func TestRecordCronDeliveryAdvancesBackoffRealSQLite(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	ctx := context.Background()

	b, err := RecordCronDelivery(ctx, sf.w, testTenant, testChat, sf.sid, "task-self-1", cron.OriginSelf, now)
	if err != nil || b != 1 {
		t.Fatalf("delivery #1 backoff = %d, err=%v; want 1", b, err)
	}
	// 第一次送达后：backoff=1 → min_gap 翻倍到 4h；3h 间隔应被拦下。
	if ok, reason := checkFromStore(t, sf, now.Add(3*time.Hour), DefaultLimits()); ok || reason != ReasonMinGap {
		t.Fatalf("after delivery #1, 3h gap Check = (%v, %q), want min_gap", ok, reason)
	}
	b, err = RecordCronDelivery(ctx, sf.w, testTenant, testChat, sf.sid, "task-self-2", cron.OriginSelf, now.Add(10*time.Minute))
	if err != nil || b != 2 {
		t.Fatalf("delivery #2 backoff = %d, err=%v; want 2", b, err)
	}
	if st, _ := sf.w.Settings(ctx, testTenant, testChat); st.Backoff != 2 {
		t.Fatalf("backoff after two no-reply deliveries = %d, want 2", st.Backoff)
	}
	// 用户在第 2 次送达之后回复，再送达：先归零再 +1 = 1。
	sf.setLastUserAt(sf.sid, now.Add(20*time.Minute))
	b, err = RecordCronDelivery(ctx, sf.w, testTenant, testChat, sf.sid, "task-self-3", cron.OriginSelf, now.Add(30*time.Minute))
	if err != nil || b != 1 {
		t.Fatalf("delivery after user reply = %d, err=%v; want 1", b, err)
	}
	// 用户明确要求的提醒（origin 非 self）：不记配额、不推进退避。
	if b, err := RecordCronDelivery(ctx, sf.w, testTenant, testChat, sf.sid, "task-user", cron.OriginUser, now.Add(40*time.Minute)); err != nil || b != 0 {
		t.Fatalf("user-origin delivery backoff = %d, err=%v; want 0", b, err)
	}
	if st, _ := sf.w.Settings(ctx, testTenant, testChat); st.Backoff != 1 {
		t.Fatalf("user-origin delivery must not change backoff: %d", st.Backoff)
	}
	// 三次 sent 都落在当天：每日上限生效。
	if ok, reason := checkFromStore(t, sf, now.Add(6*time.Hour), DefaultLimits()); ok || reason != ReasonDailyCap {
		t.Fatalf("three self deliveries today should hit daily cap: (%v, %q)", ok, reason)
	}
}

// Blocker 2a：sent + 用户回复 + 连续 3 次失败说明 → backoff 依次 [1,2,3]，
// 不能因为"上次发送后用户回复过"就每次重置成 1 而永远到不了 BackoffPause。
func TestFailureBackoffAccumulatesAfterReply(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	ctx := context.Background()

	// 上一次成功发送在 5h 前；用户在 4h 前回复过。
	if err := sf.w.Log(ctx, LogEntry{
		At: now.Add(-5 * time.Hour), TenantID: testTenant, ChatID: testChat,
		Stage: StageTurn, Outcome: OutcomeSent,
	}); err != nil {
		t.Fatal(err)
	}
	sf.setLastUserAt(sf.sid, now.Add(-4*time.Hour))

	for i, at := range []time.Time{
		now.Add(-3 * time.Hour), now.Add(-2 * time.Hour), now.Add(-time.Hour),
	} {
		want := i + 1
		b, err := RecordCronFailure(ctx, sf.w, testTenant, testChat, sf.sid, "task-self", cron.OriginSelf, at)
		if err != nil || b != want {
			t.Fatalf("failure #%d backoff = %d, err=%v; want %d", i+1, b, err, want)
		}
	}
	// 第 2 次失败已达 BackoffPause=2：没有新用户回复应被退避拦下。
	if ok, reason := checkFromStore(t, sf, now, DefaultLimits()); ok || reason != ReasonBackoff {
		t.Fatalf("no reply after 3 failures should hit backoff: ok=%v reason=%q", ok, reason)
	}
}

// Blocker 2b：从未成功发送（LastSentAt=0）、连续 2 次失败说明把退避推到暂停
// 阈值；之后真实用户回复必须清除退避并放行 wake 候选，不能永久卡在
// ReasonBackoff。
func TestCheckClearsBackoffAfterFailuresWithoutSent(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	ctx := context.Background()

	// 两次失败说明（now-4h, now-3h）；没有任何 sent 记录。
	for i, at := range []time.Time{now.Add(-4 * time.Hour), now.Add(-3 * time.Hour)} {
		b, err := RecordCronFailure(ctx, sf.w, testTenant, testChat, sf.sid, "task-self", cron.OriginSelf, at)
		if err != nil || b != i+1 {
			t.Fatalf("failure #%d backoff = %d, err=%v; want %d", i+1, b, err, i+1)
		}
	}
	if _, lastSent, err := sf.w.SentSince(ctx, testTenant, testChat, time.UnixMilli(0)); err != nil || !lastSent.IsZero() {
		t.Fatalf("test precondition: no sent record, got %s err=%v", lastSent, err)
	}
	it := sf.intent(now.Add(-time.Hour), now.Add(time.Hour))
	ev := NewEvaluator(sf.w, DefaultLimits(), testChannel, nil, nil)

	// 用户未回复：退避拦截，不认领。
	if got := ev.Evaluate(now); len(got) != 0 {
		t.Fatalf("backoff pause must block intent without user reply, queued=%v", got)
	}
	logs := sf.logs()
	var sawBackoff bool
	for _, l := range logs {
		if l.IntentID == it.ID && l.HardFilterReason == ReasonBackoff {
			sawBackoff = true
		}
	}
	if !sawBackoff {
		t.Fatalf("missing backoff filter log: %+v", logs)
	}
	if st := sf.intentState(it.ID); st != StatePending {
		t.Fatalf("state = %s, want pending while backoff", st)
	}

	// 用户在最后一次失败说明之后回复（2h 前，超出 90m 活跃对话窗口）：
	// 退避归零，Check 放行并认领入队。
	sf.setLastUserAt(sf.sid, now.Add(-2*time.Hour))
	if ok, reason := checkFromStore(t, sf, now, DefaultLimits()); !ok {
		t.Fatalf("user reply after failures must clear backoff without LastSentAt: %q", reason)
	}
	if got := ev.Evaluate(now); len(got) != 1 || got[0] != it.ID {
		t.Fatalf("after user reply, evaluator queued = %v, want [%s]", got, it.ID)
	}
}

// Blocker 3：轮次中途崩溃（没有最终 assistant/turn_end）时，下一轮的
// 发起行仍必须是最近那一个——崩溃的 user 行之后的 cron inject 轮要被识别为
// inject（wake_note 拒绝），崩溃的 inject 残留之后的真实用户轮要被识别为
// msg（wake_note 接受）。
func TestSourceMessageCrashResidue(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	ctx := context.Background()

	t.Run("crashed_user_then_cron_inject", func(t *testing.T) {
		sf := newStoreFixture(t, now)
		// seed 1 user + 2 assistant(final)。随后真实用户轮发起行 msg=3 崩溃。
		msgID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleUser, Kind: agent.KindMessage, Content: "崩溃的用户轮", Channel: testChannel,
		})
		if err != nil {
			t.Fatal(err)
		}
		if msgID != 3 {
			t.Fatalf("msg id = %d, want 3", msgID)
		}
		// 崩溃残留：未完成工具步（没有最终 assistant 与 turn_end）。
		if _, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleTool, ToolCallID: "c1", Content: "partial result",
		}); err != nil {
			t.Fatal(err)
		}
		injectID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleUser, Kind: agent.KindInject, Content: "[cron] 下一轮注入", Channel: testChannel,
		})
		if err != nil {
			t.Fatal(err)
		}
		if injectID != 5 {
			t.Fatalf("inject id = %d, want 5", injectID)
		}
		gotID, gotKind, err := sf.w.SourceMessage(ctx, sf.sid)
		if err != nil || gotID != injectID || gotKind != "inject" {
			t.Fatalf("SourceMessage = (%d, %q, %v), want (%d, inject)", gotID, gotKind, err, injectID)
		}
		tool := NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}
		_, err = tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
			"reason": "x", "not_before": "2027-03-01 18:00",
		}))
		if err == nil || !strings.Contains(err.Error(), "real user turns") {
			t.Fatalf("wake_note on cron inject turn after crashed user row = %v, want rejection", err)
		}
	})

	t.Run("crashed_inject_then_real_user", func(t *testing.T) {
		sf := newStoreFixture(t, now)
		// seed 1 user + 2 assistant(final)。崩溃的 cron 注入发起行 inject=3。
		injectID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleUser, Kind: agent.KindInject, Content: "[cron] 崩溃的注入轮", Channel: testChannel,
		})
		if err != nil {
			t.Fatal(err)
		}
		if injectID != 3 {
			t.Fatalf("inject id = %d, want 3", injectID)
		}
		userID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleUser, Kind: agent.KindMessage, Content: "真实用户新问题", Channel: testChannel,
		})
		if err != nil {
			t.Fatal(err)
		}
		if userID != 4 {
			t.Fatalf("user id = %d, want 4", userID)
		}
		gotID, gotKind, err := sf.w.SourceMessage(ctx, sf.sid)
		if err != nil || gotID != userID || gotKind != "msg" {
			t.Fatalf("SourceMessage = (%d, %q, %v), want (%d, msg)", gotID, gotKind, err, userID)
		}
		tool := NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}
		if _, err := tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
			"reason": "晚点问问", "not_before": "2027-03-01 18:00",
		})); err != nil {
			t.Fatalf("wake_note must be accepted on real user turn after crashed inject residue: %v", err)
		}
		due, err := sf.w.DueIntents(ctx, time.Date(2027, 3, 1, 18, 30, 0, 0, loc))
		if err != nil || len(due) != 1 || due[0].SourceMsgID != userID {
			t.Fatalf("due = %+v, err=%v; want source msg %d", due, err, userID)
		}
	})
}
