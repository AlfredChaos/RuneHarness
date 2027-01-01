package wake

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Evaluator 是评估层：挂在 cron.Scheduler 的 tick 上（节流到每分钟），
// 只做纯代码硬过滤与原子认领，把通过的意图变成队列事件（经 scheduler
// pending 队列 + OnFire 唤醒投递侧）。非属主进程不会被调用——复用
// workspace 调度属主锁防多进程双火。
type Evaluator struct {
	store   *Store
	limits  Limits
	channel string
	active  func(tenant, chatID string) bool
	enqueue func(intentID string)
	every   time.Duration
	now     func() time.Time

	mu         sync.Mutex
	lastTick   time.Time
	lastReason map[string]string // intent id → 上次记录的过滤原因（避免每分钟刷同一条）
}

// NewEvaluator 装配评估器。active 报告 chat 是否有在跑/排队的轮次（可为
// nil）；enqueue 把认领成功的意图送进调度器 pending 队列（可为 nil，测试用）。
func NewEvaluator(store *Store, limits Limits, channel string,
	active func(tenant, chatID string) bool, enqueue func(intentID string)) *Evaluator {
	if channel == "" {
		channel = "bear"
	}
	return &Evaluator{
		store: store, limits: limits, channel: channel,
		active: active, enqueue: enqueue,
		every:      time.Minute,
		now:        time.Now,
		lastReason: map[string]string{},
	}
}

// Tick 是调度器每一秒调用的入口：节流到 every（默认每分钟）再真正评估。
func (e *Evaluator) Tick(now time.Time) {
	e.mu.Lock()
	if !e.lastTick.IsZero() && now.Sub(e.lastTick) < e.every {
		e.mu.Unlock()
		return
	}
	e.lastTick = now
	e.mu.Unlock()
	e.Evaluate(now)
}

// Evaluate 评估全部到期意图，返回本次成功入队的意图 id。硬过滤未通过
// 不调模型（连队列都不进）；过期/静音的意图直接终止并记日志，其余
// 过滤（安静时段/活跃对话/上限/间隔/退避/gate 上限）保留 pending 等
// 下次评估，但同一原因只记一次日志，直到过期被丢弃。
func (e *Evaluator) Evaluate(now time.Time) []string {
	ctx := context.Background()
	if err := e.store.SweepQueuedExpired(ctx, now); err != nil {
		slog.Warn("wake: sweep queued expired failed", "err", err)
	}
	due, err := e.store.DueIntents(ctx, now)
	if err != nil {
		slog.Warn("wake: list due intents failed", "err", err)
		return nil
	}
	seen := make(map[string]bool, len(due))
	var queued []string
	for _, it := range due {
		seen[it.ID] = true
		if e.evaluateOne(ctx, it, now) {
			queued = append(queued, it.ID)
		}
	}
	e.mu.Lock()
	for id := range e.lastReason {
		if !seen[id] {
			delete(e.lastReason, id)
		}
	}
	e.mu.Unlock()
	return queued
}

func (e *Evaluator) evaluateOne(ctx context.Context, it Intent, now time.Time) bool {
	ok, reason, err := e.check(ctx, it, now)
	if err != nil {
		slog.Warn("wake: filter check failed", "intent", it.ID, "err", err)
		return false // fail safe：读不到状态就不发
	}
	if !ok {
		e.noteFilter(ctx, it, now, reason)
		return false
	}
	claimed, err := e.store.ClaimIntent(ctx, it.ID, now)
	if err != nil {
		slog.Warn("wake: claim intent failed", "intent", it.ID, "err", err)
		return false
	}
	if !claimed {
		return false // 别的进程/实例已认领
	}
	if err := e.store.Log(ctx, LogEntry{
		At: now, TenantID: it.TenantID, ChatID: it.ChatID, IntentID: it.ID,
		Stage: StageCandidate, Outcome: OutcomeQueued,
	}); err != nil {
		slog.Warn("wake: log candidate failed", "intent", it.ID, "err", err)
	}
	slog.Info("wake: candidate queued", "intent", it.ID, "tenant", it.TenantID, "chat", it.ChatID)
	if e.enqueue != nil {
		e.enqueue(it.ID)
	}
	return true
}

// check 组装当前状态并跑硬过滤。返回值 err 非空表示读状态失败（按不发处理）。
func (e *Evaluator) check(ctx context.Context, it Intent, now time.Time) (bool, string, error) {
	settings, err := e.store.Settings(ctx, it.TenantID, it.ChatID)
	if err != nil {
		return false, "", err
	}
	lim := e.limits.Resolve(settings)
	dayStart := DayStart(now, lim.TZ)
	sentToday, lastSent, err := e.store.SentSince(ctx, it.TenantID, it.ChatID, dayStart)
	if err != nil {
		return false, "", err
	}
	gateCalls, err := e.store.GateCallsSince(ctx, it.TenantID, it.ChatID, dayStart)
	if err != nil {
		return false, "", err
	}
	lastUser, err := e.store.LastRealUserMessage(ctx, it.SessionID)
	if err != nil {
		return false, "", err
	}
	lastTouch, err := e.store.LastProactiveTouch(ctx, it.TenantID, it.ChatID)
	if err != nil {
		return false, "", err
	}
	active := e.active != nil && e.active(it.TenantID, it.ChatID)
	ok, reason := Check(CheckInput{
		Now: now, Intent: it, Settings: settings, Limits: e.limits,
		LastRealUserAt: lastUser, LastSentAt: lastSent, LastProactiveAt: lastTouch,
		SentToday: sentToday, GateCallsToday: gateCalls, ChatActive: active,
	})
	return ok, reason, nil
}

// noteFilter 记录一次硬过滤未通过：过期/静音是终止态（dropped），其余
// 保留 pending 等下次评估（deferred），同一原因不重复刷日志。
func (e *Evaluator) noteFilter(ctx context.Context, it Intent, now time.Time, reason string) {
	terminal := reason == ReasonExpired || reason == ReasonMuted
	outcome := OutcomeDeferred
	if terminal {
		outcome = OutcomeDropped
		if _, err := e.store.SetIntentState(ctx, it.ID, StateDropped, now); err != nil {
			slog.Warn("wake: drop intent failed", "intent", it.ID, "err", err)
		}
	}
	e.mu.Lock()
	prev, logged := e.lastReason[it.ID]
	if !terminal && logged && prev == reason {
		e.mu.Unlock()
		return
	}
	e.lastReason[it.ID] = reason
	e.mu.Unlock()
	if err := e.store.Log(ctx, LogEntry{
		At: now, TenantID: it.TenantID, ChatID: it.ChatID, IntentID: it.ID,
		Stage: StageFilter, HardFilterReason: reason, Outcome: outcome,
	}); err != nil {
		slog.Warn("wake: log filter failed", "intent", it.ID, "err", err)
	}
	slog.Info("wake: intent filtered", "intent", it.ID, "reason", reason, "terminal", terminal)
}
