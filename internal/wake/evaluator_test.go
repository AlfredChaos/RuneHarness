package wake

import (
	"context"
	"sync"
	"testing"
	"time"
)

func newEvaluatorFor(sf *storeFixture, active func(string, string) bool, enqueue func(string)) *Evaluator {
	if active == nil {
		active = func(string, string) bool { return false }
	}
	return NewEvaluator(sf.w, DefaultLimits(), testChannel, active, enqueue)
}

func TestEvaluateQueuesDueIntentOnce(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	it := sf.intent(now.Add(-time.Minute), now.Add(time.Hour))
	var mu sync.Mutex
	var enq []string
	ev := newEvaluatorFor(sf, nil, func(id string) { mu.Lock(); enq = append(enq, id); mu.Unlock() })

	got := ev.Evaluate(now)
	if len(got) != 1 || got[0] != it.ID {
		t.Fatalf("Evaluate = %v, want [%s]", got, it.ID)
	}
	if len(enq) != 1 || enq[0] != it.ID {
		t.Fatalf("enqueued = %v", enq)
	}
	if sf.intentState(it.ID) != StateQueued {
		t.Fatalf("state = %s, want queued", sf.intentState(it.ID))
	}
	gotIntent, _ := sf.w.GetIntent(context.Background(), it.ID)
	if gotIntent.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", gotIntent.Attempts)
	}
	logs := sf.logs()
	if len(logs) != 1 || logs[0].Stage != StageCandidate || logs[0].Outcome != OutcomeQueued {
		t.Fatalf("candidate log = %+v", logs)
	}
	// 再次评估：已 queued 不再入队、不重复记 candidate
	if again := ev.Evaluate(now.Add(time.Minute)); len(again) != 0 {
		t.Fatalf("re-evaluate should not enqueue again: %v", again)
	}
	if len(sf.logs()) != 1 {
		t.Fatalf("logs grew on re-evaluate: %+v", sf.logs())
	}
}

func TestEvaluateDropsExpiredAndNeverReplaysAfterRestart(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	expired := sf.intent(now.Add(-2*time.Hour), now.Add(-time.Minute))
	// 模拟另一进程已认领但崩溃、且已过期：扫掉不补发
	queuedExpired := sf.intent(now.Add(-3*time.Hour), now.Add(-time.Minute))
	ok, err := sf.w.ClaimIntent(context.Background(), queuedExpired.ID, now.Add(-2*time.Hour))
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	var mu sync.Mutex
	var enq []string
	ev := newEvaluatorFor(sf, nil, func(id string) { mu.Lock(); enq = append(enq, id); mu.Unlock() })
	if got := ev.Evaluate(now); len(got) != 0 || len(enq) != 0 {
		t.Fatalf("expired intents must not enqueue: got=%v enq=%v", got, enq)
	}
	if sf.intentState(expired.ID) != StateDropped {
		t.Fatalf("expired state = %s, want dropped", sf.intentState(expired.ID))
	}
	if sf.intentState(queuedExpired.ID) != StateDropped {
		t.Fatalf("crashed queued expired state = %s, want dropped", sf.intentState(queuedExpired.ID))
	}
	// 两个过期意图各一条 dropped 审计：queued 过期由 SweepQueuedExpired 记，
	// pending 过期由评估器记（审计链完整，都能看到 expired 原因）。
	logs := sf.logs()
	if len(logs) != 2 {
		t.Fatalf("expired logs = %d, want 2: %+v", len(logs), logs)
	}
	byIntent := map[string]LogEntry{}
	for _, l := range logs {
		byIntent[l.IntentID] = l
		if l.HardFilterReason != ReasonExpired || l.Outcome != OutcomeDropped {
			t.Fatalf("expired log = %+v", l)
		}
	}
	if _, ok := byIntent[queuedExpired.ID]; !ok {
		t.Fatalf("swept queued-expired intent missing audit log: %+v", logs)
	}
	if _, ok := byIntent[expired.ID]; !ok {
		t.Fatalf("pending expired intent missing audit log: %+v", logs)
	}

	// 重启：新 evaluator（新连接）再评估，仍然不补发、不重复记日志
	sf2 := &storeFixture{t: t, path: sf.path, sess: sf.sess, w: nil, sid: sf.sid, now: now}
	w2, err := Open(sf.path)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	sf2.w = w2
	ev2 := newEvaluatorFor(sf2, nil, func(id string) { mu.Lock(); enq = append(enq, id); mu.Unlock() })
	if got := ev2.Evaluate(now.Add(time.Minute)); len(got) != 0 || len(enq) != 0 {
		t.Fatalf("restart must not replay expired intents: got=%v enq=%v", got, enq)
	}
	if got := len(sf.logs()); got != 2 {
		t.Fatalf("restart grew logs to %d: %+v", got, sf.logs())
	}
}

func TestEvaluateSkipsNotYetDue(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	it := sf.intent(now.Add(30*time.Minute), now.Add(2*time.Hour))
	ev := newEvaluatorFor(sf, nil, func(string) { t.Fatal("must not enqueue not-yet-due intent") })
	if got := ev.Evaluate(now); len(got) != 0 {
		t.Fatalf("Evaluate = %v", got)
	}
	if sf.intentState(it.ID) != StatePending {
		t.Fatalf("state = %s, want pending", sf.intentState(it.ID))
	}
	if len(sf.logs()) != 0 {
		t.Fatalf("not-due intent should not log filters: %+v", sf.logs())
	}
	// 到点后正常入队
	var enq []string
	ev2 := newEvaluatorFor(sf, nil, func(id string) { enq = append(enq, id) })
	if got := ev2.Evaluate(now.Add(31 * time.Minute)); len(got) != 1 || enq[0] != it.ID {
		t.Fatalf("due later: got=%v enq=%v", got, enq)
	}
}

func TestEvaluateQuietHoursDeferredLoggedOnce(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 23, 30, 0, 0, loc) // 安静时段 23:00–08:30
	sf := newStoreFixture(t, now)
	sf.setLastUserAt(sf.sid, now.Add(-10*24*time.Hour))
	it := sf.intent(now.Add(-time.Minute), now.Add(90*time.Minute))
	ev := newEvaluatorFor(sf, nil, func(string) { t.Fatal("quiet hours must not enqueue") })
	for i := 0; i < 3; i++ {
		if got := ev.Evaluate(now.Add(time.Duration(i) * time.Minute)); len(got) != 0 {
			t.Fatalf("Evaluate in quiet hours = %v", got)
		}
	}
	if sf.intentState(it.ID) != StatePending {
		t.Fatalf("quiet-hours intent stays pending until expiry, got %s", sf.intentState(it.ID))
	}
	logs := sf.logs()
	if len(logs) != 1 || logs[0].HardFilterReason != ReasonQuietHours || logs[0].Outcome != OutcomeDeferred {
		t.Fatalf("quiet deferred log should be recorded once: %+v", logs)
	}
}

func TestEvaluateActiveChatAndBackoffBlockEnqueue(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	// 活跃对话保护
	sf := newStoreFixture(t, now)
	it := sf.intent(now.Add(-time.Minute), now.Add(time.Hour))
	enqCalls := 0
	ev := newEvaluatorFor(sf, func(string, string) bool { return true }, func(string) { enqCalls++ })
	if got := ev.Evaluate(now); len(got) != 0 || enqCalls != 0 {
		t.Fatalf("busy chat must not enqueue: %v enq=%d", got, enqCalls)
	}
	if sf.intentState(it.ID) != StatePending {
		t.Fatalf("state = %s", sf.intentState(it.ID))
	}
	if logs := sf.logs(); len(logs) != 1 || logs[0].HardFilterReason != ReasonChatBusy {
		t.Fatalf("busy log = %+v", logs)
	}

	// 未回复退避
	sf2 := newStoreFixture(t, now)
	it2 := sf2.intent(now.Add(-time.Minute), now.Add(time.Hour))
	if err := sf2.w.PutSettings(context.Background(), testTenant, testChat, Settings{Backoff: 2}); err != nil {
		t.Fatal(err)
	}
	if err := sf2.w.Log(context.Background(), LogEntry{
		At: now.Add(-3 * time.Hour), TenantID: testTenant, ChatID: testChat,
		Stage: StageTurn, Outcome: OutcomeSent,
	}); err != nil {
		t.Fatal(err)
	}
	ev2 := newEvaluatorFor(sf2, nil, func(string) { t.Fatal("backoff must not enqueue") })
	if got := ev2.Evaluate(now); len(got) != 0 {
		t.Fatalf("backoff should block enqueue: %v", got)
	}
	if sf2.intentState(it2.ID) != StatePending {
		t.Fatalf("state = %s", sf2.intentState(it2.ID))
	}
	logs := sf2.logs()
	// 最近一条是本次 filter
	if logs[len(logs)-1].HardFilterReason != ReasonBackoff {
		t.Fatalf("backoff log = %+v", logs)
	}
}

func TestEvaluateGateDailyCapBlocksEnqueue(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	it := sf.intent(now.Add(-time.Minute), now.Add(time.Hour))
	for i := 0; i < 4; i++ {
		if err := sf.w.Log(context.Background(), LogEntry{
			At: now.Add(-time.Hour), TenantID: testTenant, ChatID: testChat,
			Stage: StageGate, GateResult: "skip",
		}); err != nil {
			t.Fatal(err)
		}
	}
	ev := newEvaluatorFor(sf, nil, func(string) { t.Fatal("gate cap must not enqueue") })
	if got := ev.Evaluate(now); len(got) != 0 {
		t.Fatalf("gate cap should block enqueue: %v", got)
	}
	if sf.intentState(it.ID) != StatePending {
		t.Fatalf("state = %s", sf.intentState(it.ID))
	}
	logs := sf.logs()
	if logs[len(logs)-1].HardFilterReason != ReasonGateDailyCap {
		t.Fatalf("gate cap log = %+v", logs)
	}
}

func TestEvaluateNoDoubleFireAcrossProcesses(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	it := sf.intent(now.Add(-time.Minute), now.Add(time.Hour))

	w2, err := Open(sf.path)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	var mu sync.Mutex
	var enq []string
	enqueue := func(id string) { mu.Lock(); enq = append(enq, id); mu.Unlock() }
	e1 := NewEvaluator(sf.w, DefaultLimits(), testChannel, nil, enqueue)
	e2 := NewEvaluator(w2, DefaultLimits(), testChannel, nil, enqueue)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); e1.Evaluate(now) }()
	go func() { defer wg.Done(); e2.Evaluate(now) }()
	wg.Wait()
	if len(enq) != 1 || enq[0] != it.ID {
		t.Fatalf("exactly one process must enqueue: %v", enq)
	}
	got, _ := sf.w.GetIntent(context.Background(), it.ID)
	if got.State != StateQueued || got.Attempts != 1 {
		t.Fatalf("state=%s attempts=%d", got.State, got.Attempts)
	}
}
