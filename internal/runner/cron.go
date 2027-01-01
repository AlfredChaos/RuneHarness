package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/cron"
	"runeharness/internal/scope"
)

const (
	cronFailNotice  = "刚才的定时任务没有顺利完成。"
	cronEmptyNotice = "刚才的定时任务没有产出内容。"
	cronBusyWait    = 20 * time.Millisecond
	cronTurnWait    = 10 * time.Minute
)

// CronRunnerConfig 是 cron 点火后投递到 chat 的装配项。
type CronRunnerConfig struct {
	Channel        string
	FallbackTenant string
	// ListChats 返回该租户已有会话，按最近活跃排序；任务没带 ChatID 时取第一条。
	ListChats func(tenant string) []ChatKey
	// WakeHandler 处理主动唤醒候选事件（Event.WakeID 非空）：与定时任务
	// 共用调度队列与投递循环，但走独立的主动 Handle（静默失败、不写说明）。
	WakeHandler func(ctx context.Context, ev cron.Event) error
	// OnDelivered 在定时任务成功产出 assistant 回复后回调（模型自建 cron
	// 计入主动配额的记账点）；nil 可。
	OnDelivered func(key ChatKey, ev cron.Event)
	// OnDeliveryFailed 在定时任务投递失败/空输出（已补可见说明）后回调；
	// 模型自建 cron 据此推进未回复退避（失败说明也算一次主动触达）；nil 可。
	OnDeliveryFailed func(key ChatKey, ev cron.Event)
}

// CronRunner 把调度器到点事件变成对应 chat 上的一轮 agent 执行。
// 复用 Manager.Submit / Harness，不另起执行器。
type CronRunner struct {
	mgr    *Manager
	sched  *cron.Scheduler
	store  SessionStore
	binder Binder
	cfg    CronRunnerConfig
	wake   chan struct{}
}

// NewCronRunner 绑定 runner、调度器与会话存储。sched 可为 nil（仅 Handle 测试）。
func NewCronRunner(mgr *Manager, sched *cron.Scheduler, store SessionStore, cfg CronRunnerConfig) *CronRunner {
	if cfg.Channel == "" {
		cfg.Channel = "bear"
	}
	if cfg.FallbackTenant == "" {
		cfg.FallbackTenant = "local"
	}
	var binder Binder
	if b, ok := store.(Binder); ok {
		binder = b
	}
	return &CronRunner{
		mgr: mgr, sched: sched, store: store, binder: binder, cfg: cfg,
		wake: make(chan struct{}, 1),
	}
}

// Kick 通知投递循环排空调度队列。OnFire 里调用，不可阻塞调度 tick。
func (c *CronRunner) Kick() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Run 等到 Kick 后 Drain 并逐条 Handle，直到 ctx 取消。
func (c *CronRunner) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
			if c.sched == nil {
				continue
			}
			retry := false
			for _, ev := range c.sched.Drain() {
				if err := c.Handle(ctx, ev); err != nil {
					slog.Warn("cron: dispatch failed", "task", ev.Task.ID, "err", err)
					c.sched.Requeue([]cron.Event{ev})
					retry = true
				}
			}
			if retry {
				// Requeue 不会自己再 Kick；不补这一下，失败事件会一直躺到下次点火。
				select {
				case <-ctx.Done():
					return
				case <-time.After(cronBusyWait):
				}
				c.Kick()
			}
		}
	}
}

// Handle 同步跑完一次触发：解析目标 chat，提交隐藏 prompt 的一轮，
// 失败或空输出时补一条熊的说明。
func (c *CronRunner) Handle(ctx context.Context, ev cron.Event) error {
	if c == nil || c.mgr == nil {
		return fmt.Errorf("cron runner: not configured")
	}
	if ev.WakeID != "" {
		if c.cfg.WakeHandler == nil {
			slog.Warn("cron: wake event without handler", "intent", ev.WakeID)
			return nil
		}
		return c.cfg.WakeHandler(ctx, ev)
	}
	key := c.resolve(ctx, ev)
	if err := c.waitIdle(ctx, key); err != nil {
		return err
	}
	before := c.historyLen(ctx, key)
	prompt := cron.DeliverText([]cron.Event{ev})
	if err := c.submitWhenFree(ctx, key, TurnInput{Prompt: prompt, Hidden: true}); err != nil {
		return err
	}
	if err := c.waitTurn(ctx, key, before); err != nil {
		c.writeNotice(ctx, key, cronFailNotice)
		// 已经向用户交代过失败，不再归还队列，避免同一任务再跑一轮。
		if ctx.Err() != nil {
			return err
		}
		c.deliveryFailed(key, ev)
		return nil
	}
	if c.lastTurnFailed(key) {
		c.writeNotice(ctx, key, cronFailNotice)
		c.deliveryFailed(key, ev)
		return nil
	}
	if !c.hasAssistantReply(ctx, key, before) {
		c.writeNotice(ctx, key, cronEmptyNotice)
		c.deliveryFailed(key, ev)
		return nil
	}
	if c.cfg.OnDelivered != nil {
		c.cfg.OnDelivered(key, ev)
	}
	return nil
}

// deliveryFailed 通知投递失败（自我 cron 推进退避等）；未装配回调时无操作。
func (c *CronRunner) deliveryFailed(key ChatKey, ev cron.Event) {
	if c.cfg.OnDeliveryFailed != nil {
		c.cfg.OnDeliveryFailed(key, ev)
	}
}

func (c *CronRunner) resolve(ctx context.Context, ev cron.Event) ChatKey {
	tenant := ev.Task.Tenant
	if tenant == "" {
		tenant = c.cfg.FallbackTenant
	}
	chatID := ev.Task.ChatID
	subject := ""
	if c.cfg.ListChats != nil {
		chats := c.cfg.ListChats(tenant)
		if chatID == "" && len(chats) > 0 {
			chatID = chats[0].ChatID
			subject = chats[0].SubjectID
		}
		for _, ch := range chats {
			if ch.ChatID == chatID {
				subject = ch.SubjectID
				break
			}
		}
	}
	if chatID == "" {
		chatID = "main"
	}
	key := ChatKey{TenantID: tenant, Channel: c.cfg.Channel, ChatID: chatID, SubjectID: subject}
	// chat_bindings.subject_id 可能为空（旧数据，issue #9）；此时按绑定
	// session 的 sessions.subject_id 兜底，避免回落到 subject/local-user
	// 空空间、cron 轮看不到用户记忆。
	if key.SubjectID == "" {
		key.SubjectID = c.sessionSubject(ctx, key)
	}
	return key
}

// sessionSubject 从会话上的 subject 归属解析缺失的 ChatKey.SubjectID。
func (c *CronRunner) sessionSubject(ctx context.Context, key ChatKey) string {
	sid := c.sessionID(ctx, key)
	if sid == "" || c.store == nil {
		return ""
	}
	r, ok := c.store.(SessionSubjectResolver)
	if !ok {
		return ""
	}
	sub, err := r.SessionSubject(c.scoped(ctx, key, sid), sid)
	if err != nil {
		slog.Warn("cron: resolve session subject failed", "chat", key.ChatID, "session", sid, "err", err)
		return ""
	}
	return sub
}

func (c *CronRunner) submitWhenFree(ctx context.Context, key ChatKey, in TurnInput) error {
	deadline := time.Now().Add(cronTurnWait)
	for {
		err := c.mgr.Submit(ctx, key, in)
		if err == nil {
			return nil
		}
		if !errorsIsQueueFull(err) {
			return err
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cronBusyWait):
		}
	}
}

func errorsIsQueueFull(err error) bool {
	return errors.Is(err, ErrQueueFull)
}

func (c *CronRunner) waitIdle(ctx context.Context, key ChatKey) error {
	deadline := time.Now().Add(cronTurnWait)
	for c.mgr.Active(ctx, key) {
		if time.Now().After(deadline) {
			return fmt.Errorf("cron: chat %s stayed busy", key)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cronBusyWait):
		}
	}
	return nil
}

func (c *CronRunner) waitTurn(ctx context.Context, key ChatKey, before int) error {
	deadline := time.Now().Add(cronTurnWait)
	seenBusy := false
	for {
		active := c.mgr.Active(ctx, key)
		if active {
			seenBusy = true
		}
		if !active && (seenBusy || c.historyLen(ctx, key) > before) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cron: turn on %s timed out", key)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cronBusyWait):
		}
	}
}

func (c *CronRunner) sessionID(ctx context.Context, key ChatKey) string {
	if c.binder == nil {
		return ""
	}
	sid, err := c.binder.GetBinding(ctx, key.TenantID, key.Channel, key.ChatID)
	if err != nil {
		return ""
	}
	return sid
}

func (c *CronRunner) scoped(ctx context.Context, key ChatKey, sid string) context.Context {
	ws := ""
	if c.mgr != nil {
		ws = c.mgr.cfg.Workspace
	}
	return scope.WithSession(scope.WithScope(ctx, scope.Scope{
		TenantID: key.TenantID, SubjectID: key.SubjectID,
		Workspace: ws, ChatID: key.ChatID, SessionID: sid,
	}), sid)
}

func (c *CronRunner) load(ctx context.Context, key ChatKey) []agent.Message {
	sid := c.sessionID(ctx, key)
	if sid == "" || c.store == nil {
		return nil
	}
	msgs, err := c.store.LoadHistory(c.scoped(ctx, key, sid), sid)
	if err != nil {
		slog.Warn("cron: load history failed", "chat", key.ChatID, "err", err)
		return nil
	}
	return msgs
}

func (c *CronRunner) historyLen(ctx context.Context, key ChatKey) int {
	return len(c.load(ctx, key))
}

func (c *CronRunner) hasAssistantReply(ctx context.Context, key ChatKey, before int) bool {
	msgs := c.load(ctx, key)
	if before > len(msgs) {
		before = 0
	}
	for _, m := range msgs[before:] {
		if m.Role == agent.RoleAssistant && strings.TrimSpace(m.Content) != "" {
			return true
		}
	}
	return false
}

func (c *CronRunner) lastTurnFailed(key ChatKey) bool {
	c.mgr.mu.Lock()
	s := c.mgr.slots[key]
	c.mgr.mu.Unlock()
	if s == nil {
		return false
	}
	evs, _, err := s.ledger.Since(0)
	if err != nil {
		return false
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Event != EvTurnEnd {
			continue
		}
		var out TurnOutcome
		if json.Unmarshal(evs[i].Data, &out) != nil {
			return false
		}
		return out.Status == "error" || out.Status == "crashed"
	}
	return false
}

func (c *CronRunner) writeNotice(ctx context.Context, key ChatKey, text string) {
	msg := agent.Message{Role: agent.RoleAssistant, Content: text, Channel: key.Channel}
	if err := c.mgr.AppendAssistant(ctx, key, msg); err != nil {
		slog.Warn("cron: cannot persist notice", "chat", key.ChatID, "err", err)
	}
}
