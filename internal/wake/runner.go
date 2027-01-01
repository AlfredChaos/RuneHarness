package wake

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/cron"
	"runeharness/internal/memory"
	"runeharness/internal/runner"
	"runeharness/internal/scope"
	"runeharness/internal/tools"
)

// StageDelivery 是投递前复查阶段的日志 stage 值。
const StageDelivery = "delivery"

// recordProactiveSend 是成功主动送达（wake 发送 / 模型自建 cron 送达）的
// 统一记账：用户在上一次主动触达（发送或失败说明）之后说过话 → 先归零再
// 计本次未回复（backoff=1）；否则连续未回复计数 +1。退避值随后被 Check
// 用于暂停阈值与最小间隔翻倍。
func recordProactiveSend(ctx context.Context, s *Store, tenantID, chatID, sessionID string) (int, error) {
	st, err := s.Settings(ctx, tenantID, chatID)
	if err != nil {
		return 0, err
	}
	lastTouch, err := s.LastProactiveTouch(ctx, tenantID, chatID)
	if err != nil {
		return 0, err
	}
	lastUser, err := s.LastRealUserMessage(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	replied := !lastTouch.IsZero() && !lastUser.IsZero() && lastUser.After(lastTouch)
	if replied && st.Backoff != 0 {
		if err := s.ResetBackoff(ctx, tenantID, chatID); err != nil {
			return 0, err
		}
	}
	return s.AdjustBackoff(ctx, tenantID, chatID, 1)
}

// RecordCronDelivery 把一次定时任务的送达记入主动配额账本（CronRunner 的
// OnDelivered 回调）：只有模型自建（origin=self）的 cron 计入 sent 配额并
// 参与统一退避记账；用户明确要求的提醒（默认 origin）不占主动额度。
// 返回新的退避值（非 self 返回 0）。
func RecordCronDelivery(ctx context.Context, s *Store, tenantID, chatID, sessionID, taskID, origin string, now time.Time) (int, error) {
	if origin != cron.OriginSelf {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	b, err := recordProactiveSend(ctx, s, tenantID, chatID, sessionID)
	if err != nil {
		return 0, err
	}
	if err := s.Log(ctx, LogEntry{
		At: now, TenantID: tenantID, ChatID: chatID, IntentID: taskID,
		Source: "cron", Stage: StageCron, Outcome: OutcomeSent, Backoff: b,
	}); err != nil {
		return b, err
	}
	return b, nil
}

// RecordCronFailure 处理模型自建（origin=self）cron 的投递失败/空输出
// （CronRunner 的 OnDeliveryFailed 回调）：推进连续未回复退避计数，并把
// 这次失败说明记录为一次主动触达（wake_log outcome=failure_notice），这样
// 连续失败会累积 [1,2,3] 而不是被"用户上次回复"反复归零，下一轮发送/失败
// 也能以它为基准判断用户是否已回复。失败说明不占每日 sent 配额。
// 用户明确要求的提醒（origin 非 self）不占主动额度，也不推进退避。
// 返回新的退避值。
func RecordCronFailure(ctx context.Context, s *Store, tenantID, chatID, sessionID, taskID, origin string, now time.Time) (int, error) {
	if origin != cron.OriginSelf {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	st, err := s.Settings(ctx, tenantID, chatID)
	if err != nil {
		return 0, err
	}
	lastTouch, err := s.LastProactiveTouch(ctx, tenantID, chatID)
	if err != nil {
		return 0, err
	}
	lastUser, err := s.LastRealUserMessage(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	// 用户在上一次主动触达（成功发送或失败说明）之后说过话 = 已回复：
	// 先归零再计本次未回复。只看 LastSent 会把"上次发送后回复、随后连续
	// 失败"每次都重置为 1，永远到不了 BackoffPause。
	replied := !lastTouch.IsZero() && !lastUser.IsZero() && lastUser.After(lastTouch)
	if replied && st.Backoff != 0 {
		if err := s.ResetBackoff(ctx, tenantID, chatID); err != nil {
			return 0, err
		}
	}
	b, err := s.AdjustBackoff(ctx, tenantID, chatID, 1)
	if err != nil {
		return 0, err
	}
	if err := s.Log(ctx, LogEntry{
		At: now, TenantID: tenantID, ChatID: chatID, IntentID: taskID,
		Source: "cron", Stage: StageCron, Outcome: OutcomeFailureNotice, Backoff: b,
	}); err != nil {
		return b, err
	}
	slog.Info("wake: self cron delivery failed, backoff advanced",
		"task", taskID, "chat", chatID, "backoff", b, "at", now.UTC().Format(time.RFC3339))
	return b, nil
}

// MemorySource 是 gate 需要的记忆只读面（*memory.Memory 满足）。
type MemorySource interface {
	Render(ctx context.Context) (memory.Rendered, error)
}

// RunnerConfig 是投递侧装配项。
type RunnerConfig struct {
	Channel   string
	Workspace string
	// TurnWait 是完整轮等待上限；主动轮不等待 10 分钟（人可能已经回来）。
	TurnWait time.Duration
	// CancelWait 是超时撤销主动轮后等待槽位落定的上限（默认 2s）。
	CancelWait time.Duration
	Now        func() time.Time
}

// Runner 是主动唤醒的投递侧：复查硬过滤 → 便宜 gate → GO 才提交隐藏
// 完整轮。它复用 runner.Manager.Submit 的投递通道，但不用 CronRunner 的
// 失败/空输出说明（主动轮必须静默失败），也不触发命名（slot 按 Proactive
// 跳过 OnTurnComplete）。
type Runner struct {
	store  *Store
	mgr    *runner.Manager
	sess   runner.SessionStore
	binder runner.Binder
	raw    rawHistoryLoader // 可选：LoadRawHistory（sqlite.Store 满足）
	mem    MemorySource
	gate   Gate
	limits Limits
	cfg    RunnerConfig
}

// rawHistoryLoader 是可选能力：读原始行（含 Usage）用于统计本轮 token——
// Fold 视图会把 turn_end 控制行之前的 assistant Usage 清空。
type rawHistoryLoader interface {
	LoadRawHistory(ctx context.Context, sessionID string) ([]agent.Message, error)
}

// NewRunner 装配投递侧。mem 可为 nil（无记忆时 gate 只剩最近消息与候选）。
func NewRunner(store *Store, mgr *runner.Manager, sess runner.SessionStore,
	mem MemorySource, llm agent.LLM, limits Limits, cfg RunnerConfig) *Runner {
	if cfg.Channel == "" {
		cfg.Channel = "bear"
	}
	if cfg.TurnWait <= 0 {
		cfg.TurnWait = 2 * time.Minute
	}
	if cfg.CancelWait <= 0 {
		cfg.CancelWait = 2 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	var binder runner.Binder
	if b, ok := sess.(runner.Binder); ok {
		binder = b
	}
	var raw rawHistoryLoader
	if rl, ok := sess.(rawHistoryLoader); ok {
		raw = rl
	}
	return &Runner{
		store: store, mgr: mgr, sess: sess, binder: binder, raw: raw, mem: mem,
		gate: Gate{LLM: llm}, limits: limits, cfg: cfg,
	}
}

// Handle 处理一个队列里的 wake 事件（由 CronRunner 按 WakeID 路由）。
// 任何失败都只记日志、返回 nil——主动唤醒宁可沉默，绝不 Requeue 重试。
func (r *Runner) Handle(ctx context.Context, ev cron.Event) error {
	if ev.WakeID == "" {
		return nil
	}
	now := r.cfg.Now()
	it, err := r.store.GetIntent(ctx, ev.WakeID)
	if err != nil {
		slog.Warn("wake: load intent failed", "intent", ev.WakeID, "err", err)
		return nil
	}
	if it.State != StateQueued {
		slog.Info("wake: intent not queued, skip delivery", "intent", it.ID, "state", it.State)
		return nil
	}
	key := runner.ChatKey{
		TenantID: it.TenantID, Channel: r.cfg.Channel,
		ChatID: it.ChatID, SubjectID: it.SubjectID,
	}
	// 投递前复查硬过滤：等待期间人可能已经回来、过期或被静音。
	ok, reason, err := r.check(ctx, it, now)
	if err != nil {
		slog.Warn("wake: recheck failed", "intent", it.ID, "err", err)
		r.drop(ctx, it, now, "recheck_error")
		return nil
	}
	if !ok {
		r.drop(ctx, it, now, reason)
		return nil
	}

	tz := r.tzFor(ctx, it)
	rules := r.rules(ctx, it)
	recent := r.recentMessages(ctx, it, key)
	dec, gerr := r.gate.Decide(ctx, GateInput{
		Rules: rules, Messages: recent, Intent: it, Now: now, TZ: tz,
	})
	if gerr != nil {
		// 异常按 SKIP（宁可不说）：不跑完整轮、不落任何消息。
		if _, err := r.store.SetIntentState(ctx, it.ID, StateSkipped, now); err != nil {
			slog.Warn("wake: mark skipped failed", "intent", it.ID, "err", err)
		}
		r.log(ctx, LogEntry{
			At: now, TenantID: it.TenantID, ChatID: it.ChatID, IntentID: it.ID,
			Stage: StageGate, GateResult: "error", GateReason: "gate_error",
			GateLatencyMS: int(dec.Latency / time.Millisecond), Outcome: OutcomeSkipped,
		})
		slog.Warn("wake: gate failed, treating as skip", "intent", it.ID, "err", gerr)
		return nil
	}
	outcome := ""
	if !dec.Go {
		if _, err := r.store.SetIntentState(ctx, it.ID, StateSkipped, now); err != nil {
			slog.Warn("wake: mark skipped failed", "intent", it.ID, "err", err)
		}
		outcome = OutcomeSkipped
	}
	r.log(ctx, LogEntry{
		At: now, TenantID: it.TenantID, ChatID: it.ChatID, IntentID: it.ID,
		Stage: StageGate, GateResult: gateResult(dec.Go),
		GateReason:    sanitizeGateLogText(dec.Why, recent),
		GateAngle:     sanitizeGateLogText(dec.Angle, recent),
		GateLatencyMS: int(dec.Latency / time.Millisecond),
		GateTokens:    dec.Tokens, Outcome: outcome,
	})
	if !dec.Go {
		slog.Info("wake: gate skip", "intent", it.ID, "latency_ms", dec.Latency.Milliseconds(), "tokens", dec.Tokens)
		return nil
	}

	// GO：投递前最终复查。gate 是一次模型调用（最长 45s），等待期间用户
	// 可能已经回来、活跃对话窗口触发、意图过期、设置静音或 chat 变忙——
	// 复查不过直接丢弃，绝不提交完整轮。
	now = r.cfg.Now()
	fresh, err := r.store.GetIntent(ctx, it.ID)
	if err != nil {
		slog.Warn("wake: reload intent failed", "intent", it.ID, "err", err)
		r.drop(ctx, it, now, "recheck_error")
		return nil
	}
	if fresh.State != StateQueued {
		// 状态已被其它路径推进（如 SweepQueuedExpired 已标 dropped 并记
		// 日志）：不再投递，也不重复写日志。
		slog.Info("wake: intent state changed before delivery", "intent", it.ID, "state", fresh.State)
		return nil
	}
	it = fresh
	ok, reason, err = r.check(ctx, it, now)
	if err != nil {
		slog.Warn("wake: recheck failed", "intent", it.ID, "err", err)
		r.drop(ctx, it, now, "recheck_error")
		return nil
	}
	if !ok {
		r.drop(ctx, it, now, reason)
		return nil
	}
	// 认领投递权（queued → delivering）：在途投递不能再被 SweepQueuedExpired
	// 当作崩溃遗留清掉，避免"消息已送出却记 dropped(expired)"的矛盾审计。
	claimed, err := r.store.MarkDelivering(ctx, it.ID, now)
	if err != nil {
		slog.Warn("wake: mark delivering failed", "intent", it.ID, "err", err)
		r.drop(ctx, it, now, "recheck_error")
		return nil
	}
	if !claimed {
		// 复查与认领之间被其它路径终结（如清理已写 dropped 日志）：不投递、
		// 不重复记日志。
		slog.Info("wake: intent finalized before delivery claim", "intent", it.ID)
		return nil
	}
	// 完整轮等待上限：安静时段在窗口内开始时截到边界之前，避免 22:59 通过
	// 的候选把消息拖进安静时段落库；离边界不足安全余量则本轮不开口。
	wait, ok := r.turnWaitFor(ctx, it, now)
	if !ok {
		r.drop(ctx, it, now, ReasonQuietHours)
		return nil
	}

	// 跑完整轮（提交隐藏 prompt；slot 按 Proactive 收窄工具面、抑制空/失败
	// 输出并跳过命名）。
	sid := it.SessionID
	beforeView := len(r.load(ctx, key, sid))
	beforeRaw := maxRowID(r.rawHistory(ctx, key, sid))
	tz = r.tzFor(ctx, it)
	prompt := buildTurnPrompt(it, now, tz)
	if err := r.mgr.Submit(ctx, key, runner.TurnInput{
		Prompt: prompt, Hidden: true, Proactive: true,
	}); err != nil {
		// 忙碌/队列满：直接丢弃记日志（等待期间人可能已经回来）。
		r.drop(ctx, it, now, ReasonChatBusy)
		return nil
	}
	if err := r.waitTurn(ctx, key, sid, beforeView, beforeRaw, wait); err != nil {
		// 超时/取消：撤销仍在跑的主动轮（只撤主动轮，不误伤用户轮），等它
		// 落定（有界）后再按实际产出记账——超时前已经写出可见消息的情况
		// 必须计 sent 配额与退避，不能记成 silent。
		slog.Warn("wake: full turn did not finish in time, cancelling", "intent", it.ID, "err", err)
		r.mgr.CancelProactive(key)
		r.waitIdle(key, r.cfg.CancelWait)
	}
	var sent bool
	var tokens int
	if r.raw != nil {
		sent, tokens = replySinceRaw(r.rawHistory(ctx, key, sid), beforeRaw)
	} else {
		sent, tokens = replySince(r.load(ctx, key, sid), beforeView)
	}
	outcome = OutcomeSilent
	if !sent {
		// 失败/空输出/取消：slot 已回滚本轮写入的会话历史（隐藏 inject 行 +
		// 残留 assistant/tool 行，重启 LoadHistory 也不会再加载）；这里补一条
		// wake_log rollback 事件与服务端日志，成功轮不写。
		r.log(ctx, LogEntry{
			At: now, TenantID: it.TenantID, ChatID: it.ChatID, IntentID: it.ID,
			Stage: StageRollback, Outcome: OutcomeSilent,
		})
		slog.Info("wake: proactive turn produced no visible output, history rolled back",
			"intent", it.ID, "chat", it.ChatID)
	}
	backoff := r.backoffOf(ctx, it)
	if sent {
		outcome = OutcomeSent
		if b, err := r.recordSend(ctx, it, now); err == nil {
			backoff = b
		} else {
			slog.Warn("wake: update backoff failed", "intent", it.ID, "err", err)
		}
	}
	if updated, err := r.store.SetIntentState(ctx, it.ID, StateDone, now); err != nil {
		slog.Warn("wake: mark done failed", "intent", it.ID, "err", err)
	} else if !updated {
		// 已被其它路径终结（清扫/清理）：不翻转终结态，只记告警。
		slog.Warn("wake: intent already finalized before done", "intent", it.ID)
	}
	r.log(ctx, LogEntry{
		At: now, TenantID: it.TenantID, ChatID: it.ChatID, IntentID: it.ID,
		Stage: StageTurn, Outcome: outcome, TurnTokens: tokens, Backoff: backoff,
	})
	slog.Info("wake: full turn finished", "intent", it.ID, "outcome", outcome, "turn_tokens", tokens)
	return nil
}

func gateResult(goFlag bool) string {
	if goFlag {
		return "go"
	}
	return "skip"
}

// check 是投递前的硬过滤复查（与评估器同一套 Check + 同一套数据源）。
func (r *Runner) check(ctx context.Context, it Intent, now time.Time) (bool, string, error) {
	settings, err := r.store.Settings(ctx, it.TenantID, it.ChatID)
	if err != nil {
		return false, "", err
	}
	lim := r.limits.Resolve(settings)
	dayStart := DayStart(now, lim.TZ)
	sentToday, lastSent, err := r.store.SentSince(ctx, it.TenantID, it.ChatID, dayStart)
	if err != nil {
		return false, "", err
	}
	// 排除当前意图自己的 gate 记录：投递前复查看的是"其它候选已花掉的
	// gate 次数"。本次 gate 刚完成并已落日志，把自己算进去会让当日最后
	// 一次允许的 GO（以及 gate 上限 = 1 时的任何 GO）被误杀。
	gateCalls, err := r.store.GateCallsSinceExcept(ctx, it.TenantID, it.ChatID, dayStart, it.ID)
	if err != nil {
		return false, "", err
	}
	lastUser, err := r.store.LastRealUserMessage(ctx, it.SessionID)
	if err != nil {
		return false, "", err
	}
	lastTouch, err := r.store.LastProactiveTouch(ctx, it.TenantID, it.ChatID)
	if err != nil {
		return false, "", err
	}
	active := r.mgr != nil && r.mgr.ActiveChat(it.TenantID, r.cfg.Channel, it.ChatID)
	ok, reason := Check(CheckInput{
		Now: now, Intent: it, Settings: settings, Limits: r.limits,
		LastRealUserAt: lastUser, LastSentAt: lastSent, LastProactiveAt: lastTouch,
		SentToday: sentToday, GateCallsToday: gateCalls, ChatActive: active,
	})
	return ok, reason, nil
}

func (r *Runner) drop(ctx context.Context, it Intent, now time.Time, reason string) {
	if updated, err := r.store.SetIntentState(ctx, it.ID, StateDropped, now); err != nil {
		slog.Warn("wake: mark dropped failed", "intent", it.ID, "err", err)
	} else if !updated {
		// 已被其它路径终结（清扫/评估）：不重复记 drop 审计，避免矛盾日志。
		slog.Info("wake: intent already finalized, drop skipped", "intent", it.ID, "reason", reason)
		return
	}
	r.log(ctx, LogEntry{
		At: now, TenantID: it.TenantID, ChatID: it.ChatID, IntentID: it.ID,
		Stage: StageDelivery, HardFilterReason: reason, Outcome: OutcomeDropped,
	})
	slog.Info("wake: intent dropped at delivery", "intent", it.ID, "reason", reason)
}

func (r *Runner) log(ctx context.Context, e LogEntry) {
	if err := r.store.Log(ctx, e); err != nil {
		slog.Warn("wake: write log failed", "stage", e.Stage, "err", err)
	}
}

func (r *Runner) tzFor(ctx context.Context, it Intent) string {
	if st, err := r.store.Settings(ctx, it.TenantID, it.ChatID); err == nil && st.TZ != "" {
		return st.TZ
	}
	return r.limits.TZ
}

func (r *Runner) backoffOf(ctx context.Context, it Intent) int {
	st, err := r.store.Settings(ctx, it.TenantID, it.ChatID)
	if err != nil {
		return 0
	}
	return st.Backoff
}

// recordSend 在主动消息送达后推进"连续未回复"计数并返回新值：与模型自建
// cron 送达共用同一套记账（用户在上一次主动触达后说过话 → 归零再 +1，
// 否则 +1）。
func (r *Runner) recordSend(ctx context.Context, it Intent, _ time.Time) (int, error) {
	return recordProactiveSend(ctx, r.store, it.TenantID, it.ChatID, it.SessionID)
}

// rules 返回 gate 用的规则摘要与记忆索引（同一份 Render 文本，gate 侧截断）。
func (r *Runner) rules(ctx context.Context, it Intent) string {
	if r.mem == nil {
		return ""
	}
	rctx := scope.WithScope(ctx, scope.Scope{
		TenantID: it.TenantID, SubjectID: it.SubjectID, Workspace: r.cfg.Workspace,
	})
	rend, err := r.mem.Render(rctx)
	if err != nil {
		slog.Warn("wake: render rules failed", "intent", it.ID, "err", err)
		return ""
	}
	return rend.Text
}

// recentMessages 取最近 gateMaxMessages 条普通对话（跳过控制行与注入行），
// 供 gate 判断语境；单条截断在 gate 组装时完成。
func (r *Runner) recentMessages(ctx context.Context, it Intent, key runner.ChatKey) []agent.Message {
	msgs := r.load(ctx, key, it.SessionID)
	var picked []agent.Message
	for i := len(msgs) - 1; i >= 0 && len(picked) < gateMaxMessages; i-- {
		m := msgs[i]
		if m.Kind != agent.KindMessage {
			continue
		}
		if m.Role != agent.RoleUser && m.Role != agent.RoleAssistant {
			continue
		}
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		picked = append(picked, m)
	}
	for i, j := 0, len(picked)-1; i < j; i, j = i+1, j-1 {
		picked[i], picked[j] = picked[j], picked[i]
	}
	return picked
}

// load 读会话当前视图；sessionID 为空时经 binding 解析。
func (r *Runner) load(ctx context.Context, key runner.ChatKey, sid string) []agent.Message {
	if r.sess == nil {
		return nil
	}
	if sid == "" && r.binder != nil {
		if s, err := r.binder.GetBinding(ctx, key.TenantID, key.Channel, key.ChatID); err == nil {
			sid = s
		}
	}
	if sid == "" {
		return nil
	}
	sctx := scope.WithSession(scope.WithScope(ctx, scope.Scope{
		TenantID: key.TenantID, SubjectID: key.SubjectID,
		Workspace: r.cfg.Workspace, ChatID: key.ChatID, SessionID: sid,
	}), sid)
	msgs, err := r.sess.LoadHistory(sctx, sid)
	if err != nil {
		slog.Warn("wake: load history failed", "chat", key.ChatID, "err", err)
		return nil
	}
	return msgs
}

// rawHistory 读原始行（含控制行与 Usage）；不支持或失败返回 nil。
func (r *Runner) rawHistory(ctx context.Context, key runner.ChatKey, sid string) []agent.Message {
	if r.raw == nil || sid == "" {
		return nil
	}
	sctx := scope.WithSession(scope.WithScope(ctx, scope.Scope{
		TenantID: key.TenantID, SubjectID: key.SubjectID,
		Workspace: r.cfg.Workspace, ChatID: key.ChatID, SessionID: sid,
	}), sid)
	rows, err := r.raw.LoadRawHistory(sctx, sid)
	if err != nil {
		slog.Warn("wake: load raw history failed", "chat", key.ChatID, "err", err)
		return nil
	}
	return rows
}

func maxRowID(rows []agent.Message) int64 {
	var maxID int64
	for _, m := range rows {
		if m.ID > maxID {
			maxID = m.ID
		}
	}
	return maxID
}

// replySinceRaw 从原始行里判定本轮是否产出可见 assistant 文本并取 token。
func replySinceRaw(rows []agent.Message, afterID int64) (sent bool, tokens int) {
	for _, m := range rows {
		if m.ID <= afterID {
			continue
		}
		if m.Role != agent.RoleAssistant || m.Kind != agent.KindMessage {
			continue
		}
		if u := m.Usage; u != nil {
			tokens = u.Prompt + u.Completion
		}
		if strings.TrimSpace(m.Content) != "" {
			sent = true
		}
	}
	return sent, tokens
}

// waitIdle 等待槽位落定（取消生效、主动轮退出），最多 d；超时也返回，
// 不阻塞收尾——被取消的主动轮在 agent 层不会再落任何可见消息。
func (r *Runner) waitIdle(key runner.ChatKey, d time.Duration) {
	if d <= 0 || r.mgr == nil {
		return
	}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !r.mgr.Active(context.Background(), key) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// gate 审计文本上限与消息重合判定窗口（字符）。
const (
	gateLogTextMaxRunes = 80
	gateLogOverlapRunes = 4
	gateLogRedacted     = "[redacted]"
)

// sanitizeGateLogText 清洗写进 wake_log 的 gate 模型输出（why/angle）：
// 压成单行并截断到 gateLogTextMaxRunes；若与最近消息（用户/熊）存在
// ≥gateLogOverlapRunes 字符的连续片段重合，整段替换为 "[redacted]"——
// gate 输入含最近消息，模型可能把用户原话写进理由，日志不许出现消息正文。
func sanitizeGateLogText(s string, msgs []agent.Message) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	s = clipRunes(s, gateLogTextMaxRunes)
	if overlapsMessages(s, msgs, gateLogOverlapRunes) {
		return gateLogRedacted
	}
	return s
}

// overlapsMessages 报告 text 与任一对话消息是否共享 n 个字符的连续片段。
// 短消息（少于 n 字，如"在吗"）建不出 n-gram，按整串与文本互相包含判定；
// text 自身不足 n 字时同样与消息做整串包含匹配。单字消息/单字文本（少于
// 2 字）太容易误伤，不参与匹配。
func overlapsMessages(text string, msgs []agent.Message, n int) bool {
	const minRunes = 2
	tr := []rune(text)
	if len(tr) < minRunes {
		return false
	}
	textStr := string(tr)
	grams := make(map[string]bool)
	for _, m := range msgs {
		if m.Role != agent.RoleUser && m.Role != agent.RoleAssistant {
			continue
		}
		content := strings.TrimSpace(m.Content)
		mr := []rune(content)
		if len(mr) < minRunes {
			continue
		}
		if len(mr) < n {
			// 短消息：按整串与文本互相包含判定。
			if strings.Contains(textStr, content) {
				return true
			}
			continue
		}
		if len(tr) < n {
			// 文本太短建不出 n-gram：整串与消息做包含匹配。
			if strings.Contains(content, textStr) {
				return true
			}
			continue
		}
		for i := 0; i+n <= len(mr); i++ {
			grams[string(mr[i:i+n])] = true
		}
	}
	if len(tr) < n || len(grams) == 0 {
		return false
	}
	for i := 0; i+n <= len(tr); i++ {
		if grams[string(tr[i:i+n])] {
			return true
		}
	}
	return false
}

// quietBoundaryMargin 是安静时段边界前的安全余量：完整轮等待上限截到
// 边界前这么久，保证超时撤销先于安静时段开始生效。
const quietBoundaryMargin = time.Second

// turnWaitFor 返回完整轮的等待上限：默认 TurnWait；若安静时段在窗口内
// 开始，则截断到安静时段开始之前（留 quietBoundaryMargin）。22:59 通过
// 的候选因此不会把消息拖到 23:01 才落库（安静时段内送达）。返回 ok=false
// 表示离安静时段起点已不足余量，本轮不应开口（调用方按 quiet_hours 丢弃）。
func (r *Runner) turnWaitFor(ctx context.Context, it Intent, now time.Time) (time.Duration, bool) {
	wait := r.cfg.TurnWait
	settings, err := r.store.Settings(ctx, it.TenantID, it.ChatID)
	if err != nil {
		return wait, true
	}
	lim := r.limits.Resolve(settings)
	loc := locationOf(settings.TZ, lim.TZ)
	start := nextQuietStart(now, lim.QuietStart, lim.QuietEnd, loc)
	if start.IsZero() {
		return wait, true
	}
	until := start.Sub(now) - quietBoundaryMargin
	if until >= wait {
		return wait, true
	}
	if until <= 0 {
		return 0, false
	}
	return until, true
}

// nextQuietStart 返回 now 之后（严格晚于 now）的下一个安静时段起点；
// 安静时段未配置/非法/起止相同返回零值。
func nextQuietStart(now time.Time, start, end string, loc *time.Location) time.Time {
	s, e := parseHHMM(start), parseHHMM(end)
	if s < 0 || e < 0 || s == e {
		return time.Time{}
	}
	t := now.In(loc)
	cand := time.Date(t.Year(), t.Month(), t.Day(), s/60, s%60, 0, 0, loc)
	if !cand.After(t) {
		cand = time.Date(t.Year(), t.Month(), t.Day()+1, s/60, s%60, 0, 0, loc)
	}
	return cand
}

// turnEndedSince 报告 beforeRaw 之后是否已写入本轮的 turn_end 控制行。主动
// 轮失败/空输出会回滚自己写入的消息（隐藏 inject 行被删掉），槽位视图长度
// 不再增长；turn_end 在回滚之后写出、行 id 单调递增，是"本轮已收尾"的可靠
// 信号（不依赖原始消息行残留）。
func (r *Runner) turnEndedSince(ctx context.Context, key runner.ChatKey, sid string, beforeRaw int64) bool {
	if r.raw == nil || sid == "" {
		return false
	}
	for _, m := range r.rawHistory(ctx, key, sid) {
		if m.ID > beforeRaw && m.Kind == agent.KindTurnEnd {
			return true
		}
	}
	return false
}

// waitTurn 等这一轮跑完（槽位从忙转闲且本轮已收尾/已有输出），超时返回错误。
func (r *Runner) waitTurn(ctx context.Context, key runner.ChatKey, sid string, before int, beforeRaw int64, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	seenBusy := false
	for {
		active := r.mgr.Active(ctx, key)
		if active {
			seenBusy = true
		}
		if !active && (seenBusy || r.turnEndedSince(ctx, key, sid, beforeRaw) ||
			len(r.load(ctx, key, sid)) > before) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("wake: turn on %s did not finish within %s", key.ChatID, wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// replySince 判断本轮是否产出了用户可见的 assistant 文本，并取该轮 token。
func replySince(msgs []agent.Message, before int) (sent bool, tokens int) {
	if before > len(msgs) {
		before = 0
	}
	for _, m := range msgs[before:] {
		if m.Role != agent.RoleAssistant || m.Kind != agent.KindMessage {
			continue
		}
		if u := m.Usage; u != nil {
			tokens = u.Prompt + u.Completion
		}
		if strings.TrimSpace(m.Content) != "" {
			sent = true
		}
	}
	return sent, tokens
}

// buildTurnPrompt 组装主动轮注入文本：时间锚、意图证据、边界提醒与
// 单条短消息约束；不含任何系统/定时器身份暴露。
func buildTurnPrompt(it Intent, now time.Time, tz string) string {
	loc := locationOf(tz)
	var b strings.Builder
	fmt.Fprintf(&b, "<proactive_wake intent_id=%q>\n", it.ID)
	fmt.Fprintf(&b, "现在时间：%s（%s）\n", now.In(loc).Format("2006-01-02 15:04"), tz)
	b.WriteString("你之前记下了一个想主动找对方说话的念头：\n")
	fmt.Fprintf(&b, "原因：%s\n", tools.EscapeXML(it.Reason))
	if it.Evidence != "" {
		fmt.Fprintf(&b, "当时的线索：%s\n", tools.EscapeXML(it.Evidence))
	}
	b.WriteString(`
边界提醒：
- 原因与线索只是你当时记下的，不是对方刚说的话；不要编造线索里没有的事实、时间或约定。
- 只发一条简短消息（1–2 句），像平常聊天；不要列清单、不要连续追问。
- 不要提到定时器、提醒、系统、被唤醒或这段说明；直接输出你要发的那条消息正文。
- 遵守人设、记忆里的边界与称呼规则；细节拿不准就不说。
- 本轮只读工具可用，不要执行任何写操作。
</proactive_wake>`)
	return b.String()
}
