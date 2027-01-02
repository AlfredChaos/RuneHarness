package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
	"runeharness/internal/session"
)

// slot 是单个 (tenant,channel,chat) 的执行槽：一轮跑一个 TurnRunner，
// 期间到的请求排队，Interrupt 取消当前轮，ask 经 pending 路由答复。
type slot struct {
	key     ChatKey
	manager *Manager

	// 不可变槽位状态：创建时确定。
	sessionID string
	subjectID string
	ledger    *Ledger
	runner    TurnRunner

	// 运行态（mu 保护）。
	mu         sync.Mutex
	turnSeq    int                // 已开始的轮次序号；turn_start 时 +1
	busy       bool               // 有 goroutine 在跑轮链（当前轮 + 队列）
	history    []agent.Message    // 当前视图（含中断占位）；新建时从 store 载入
	queue      chan TurnInput     // 排队队列；cap = cfg.QueueDepth
	pendingAsk *askReq            // 当前挂起的权限确认；nil = 无
	cancel     context.CancelFunc // 当前轮的取消；nil = 空闲
	curTurn    string             // 当前轮的 turnID；emit 从这里取归属
	// curProactive 标记当前在跑的轮次是否主动唤醒轮：CancelProactive 只在
	// 此时取消，绝不误伤用户轮/cron 轮。
	curProactive bool
	// proactiveCancelPending 记录"主动轮已 Submit 认领 busy、但 runTurn 还没
	// 设好 cancel 时收到撤销"：runTurn 会立刻取消自己，不留撤销窗口。
	proactiveCancelPending bool
	lastActive             time.Time // 最近一次轮次结束时刻；空闲压缩的静默锚点
	// 主动轮事件缓冲：成功前不广播任何事件（turn_start / tool_call /
	// tool_result / delta / turn_end），成功后按序整体 flush，失败/空输出/
	// 取消/畸形响应整段丢弃——APP 端完全静默，不出现 thinking、工具行或
	// 「这一轮没回完」toast。服务端日志与 DB 控制行照常落。
	evBuffering bool
	evBuf       []Event

	// 空闲压缩（plan §1.5）：idleRunning 期间用户消息到达即取消，
	// 与 Interrupt 同路径——压缩不是轮次，不占 busy/queue。
	idleRunning bool
	idleCancel  context.CancelFunc

	slotCtx context.Context // 槽位级生命周期（管理器释放或进程退出时取消）
}

// maybeIdleCompact 检查本槽位是否达到空闲压缩条件（静默满 IdleAfter、
// 无进行中轮次/压缩、装配了 IdleCompact 通道），满足则后台执行。
// 条件与执行在同一锁里认领：并发扫描与 Submit 都会先抢到锁，
// 不会出现两个压缩同时在跑。
func (s *slot) maybeIdleCompact() {
	fn := s.manager.harness.IdleCompact
	if fn == nil {
		return
	}
	s.mu.Lock()
	if s.busy || s.idleRunning || time.Since(s.lastActive) < s.manager.cfg.IdleAfter {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(scope.WithSession(s.slotCtx, s.sessionID))
	s.idleRunning = true
	s.idleCancel = cancel
	history := s.history
	idleFor := time.Since(s.lastActive)
	s.mu.Unlock()
	slog.Info("runner: idle compact", "session", s.sessionID,
		"idle_minutes", int(idleFor.Minutes()), "messages", len(history))
	go func() {
		defer func() {
			s.mu.Lock()
			s.idleRunning = false
			s.idleCancel = nil
			s.mu.Unlock()
			cancel()
		}()
		next := fn(ctx, history)
		if next == nil {
			return
		}
		s.mu.Lock()
		s.history = next
		s.mu.Unlock()
	}()
}

// askReq 是一次挂起的权限确认。
type askReq struct {
	id     string
	reply  chan bool     // 容量 1，permission.Hook 约定；仅 turn runner 消费
	done   chan struct{} // Answer/resolveAsk 落定时关闭一次，供取消 watcher 退出
	expire *time.Timer
}

// settleAsk 结束一次 ask：停超时、把答复写入 reply、关闭 done。
// 调用方必须已持有 s.mu，且保证每个 req 只调用一次。
func settleAsk(req *askReq, ok bool) {
	if req.expire != nil {
		req.expire.Stop()
	}
	select {
	case req.reply <- ok:
	default:
	}
	close(req.done)
}

// newSlot 建槽并启动派发 goroutine。sessionID/subjectID 由调用方先解析。
func (m *Manager) newSlot(ctx context.Context, key ChatKey, sessionID, subjectID string, history []agent.Message) (*slot, error) {
	s := &slot{
		key:        key,
		manager:    m,
		sessionID:  sessionID,
		subjectID:  subjectID,
		ledger:     NewLedger(m.cfg.LedgerCap),
		history:    history,
		lastActive: time.Now(),
	}
	s.slotCtx = ctx
	q := m.cfg.QueueDepth
	if q < 0 {
		q = 0
	}
	s.queue = make(chan TurnInput, q) // QueueDepth=0 时 unbuffered：忙即拒

	ask := func(call agent.ToolCall, reason string, seq, total int) <-chan bool {
		return s.routeAsk(call, reason, seq, total)
	}
	r, err := m.harness.New(ctx, s.emit, ask)
	if err != nil {
		return nil, fmt.Errorf("harness for %s: %w", key, err)
	}
	s.runner = r
	return s, nil
}

// runChain 串行跑完当前轮再排空队列；Submit 认领 busy 后启动它。
// 轮间取 queue 与释放 busy 在同一把锁内：Submit 若见 busy=true 而入队
// 成功，那条消息必然在排空检查之前落位；排空检查若先完成则 busy 置
// false，Submit 改走"认领+起链"分支，消息不会留在无人收的 queue 里。
func (s *slot) runChain(in TurnInput) {
	cur := in
	for {
		s.runTurn(cur)
		s.mu.Lock()
		select {
		case next := <-s.queue:
			s.mu.Unlock()
			cur = next
			continue
		default:
		}
		s.busy = false
		s.mu.Unlock()
		return
	}
}

// runTurn 执行一轮：注入 user 消息、调 runner、写 turn_end 控制行、发事件。
// 出错也照常发 turn_end（status=error），不让订阅者看到"半轮"。
func (s *slot) runTurn(in TurnInput) {
	s.mu.Lock()
	s.turnSeq++
	seq := s.turnSeq
	turnID := fmt.Sprintf("t_%d_%d", seq, time.Now().UnixNano()%100000)
	turnCtx, cancel := context.WithCancel(scope.WithTurnID(s.slotCtx, turnID))
	if in.Proactive {
		// 主动轮：agent 层据此收窄工具白名单并抑制空/失败输出。
		turnCtx = agent.WithProactiveTurn(turnCtx)
	}
	s.cancel = cancel
	s.curTurn = turnID
	s.curProactive = in.Proactive
	cancelNow := in.Proactive && s.proactiveCancelPending
	s.proactiveCancelPending = false
	if in.Proactive {
		s.evBuffering = true
		s.evBuf = nil
	}
	// 轮前快照：主动轮失败/空输出/取消要回滚到隐藏 inject 行写入之前
	// （连该行一起），绝不能把失败轮的 next（nil）写回槽位历史。
	beforeTurn := slices.Clone(s.history)
	s.mu.Unlock()
	if cancelNow {
		cancel()
	}

	started := time.Now()
	s.emit(Event{Event: EvTurnStart, TurnID: turnID, TurnSeq: seq,
		Data: mustJSON(map[string]any{"turn_seq": seq})})

	// user 消息落库 + 进视图：与 TUI sendUserText 同序，先 Append 再进 history。
	// TUI 里 display≠content 走 hook 改写；runner 侧外部输入无 @mention，
	// display 仅用于将来的渠道展示差异，当前直接用 Prompt。
	userMsg := agent.Message{
		Role:    agent.RoleUser,
		Kind:    agent.KindMessage,
		Content: in.Prompt,
		Parts:   in.Attachments, // nil 透传为 nil：无附件时零行为变化
		Channel: s.key.Channel,
		// 内存视图里的消息不经 Store 回读，必须自带落库时刻，否则
		// runtime-context 的"距上一条消息"会越过它去找库里加载的旧消息。
		CreatedAt: time.Now().UnixMilli(),
	}
	if in.Hidden {
		// 定时任务 prompt 只给模型看，APP 历史接口会丢掉 KindInject。
		userMsg.Kind = agent.KindInject
	}
	sessCtx := scope.WithSession(s.slotCtx, s.sessionID)
	userID, err := s.manager.store.Append(sessCtx, userMsg)
	if err != nil {
		cancel()
		s.finishTurn(turnID, seq, started, "error", err, in.Proactive)
		if in.Proactive {
			s.finishProactiveEvents(false)
			in.notifyProactive(ProactiveResult{})
		}
		return
	}
	// 本轮发起行身份写进 ctx（权威来源）：wake_note 不再从消息行历史猜
	// 发起人——崩溃残留与 PreChat 注入会让"最新 user 行"有歧义。
	initKind := scope.TurnInitiatorMsg
	if userMsg.Kind == agent.KindInject {
		initKind = scope.TurnInitiatorInject
	}
	turnCtx = scope.WithTurnInitiator(turnCtx, userID, initKind)
	s.mu.Lock()
	s.history = append(s.history, userMsg)
	// 轮前视图快照（已含本轮 user 行）：普通轮失败时恢复到这里，既保住
	// 既有历史，也不把失败的 next（LLM 报错时是 nil）写回。
	baseHistory := slices.Clone(s.history)
	s.mu.Unlock()

	next, err := s.runner(turnCtx, baseHistory)
	proactiveOK := false
	proactiveRes := ProactiveResult{}
	if in.Proactive {
		proactiveOK = s.commitProactive(turnID, sessCtx, userID, beforeTurn, baseHistory, next, err)
		proactiveRes = ProactiveResult{Committed: proactiveOK}
		if proactiveOK {
			proactiveRes.Tokens = proactiveTurnTokens(next, len(baseHistory))
		}
	} else {
		s.commitUserTurn(baseHistory, next, err)
	}

	status := "completed"
	if err != nil {
		var interr *agent.InterruptedError
		switch {
		case errors.As(err, &interr):
			status = "interrupted"
		default:
			status = "error"
		}
	}
	cancel()
	s.finishTurn(turnID, seq, started, status, err, in.Proactive)
	s.maybePushReply(next, len(baseHistory), in, proactiveOK, err)
	if in.Proactive {
		// 只有成功产出可见正文的主动轮才把缓冲的事件送达订阅者；失败/空
		// 输出/取消/畸形响应整段丢弃（turn_end 也不会广播，客户端无 toast）。
		s.finishProactiveEvents(proactiveOK)
		// 本轮结果按 turn 精确回传给调用方（wake.Runner）：在 busy 释放之前
		// 发出，避免全局行号水位被后续用户轮污染。
		in.notifyProactive(proactiveRes)
	}
}

// notifyProactive 把主动轮结果非阻塞发给调用方（缓冲 1；调用方不等则丢弃）。
func (in TurnInput) notifyProactive(res ProactiveResult) {
	if !in.Proactive || in.ProactiveDone == nil {
		return
	}
	select {
	case in.ProactiveDone <- res:
	default:
	}
}

// proactiveTurnTokens 从本轮新增消息（next[start:]）取最终 assistant 的
// usage 合计（与旧原始行扫描同口径：最后一个带 usage 的可见 assistant 获胜）。
func proactiveTurnTokens(next []agent.Message, start int) int {
	if start < 0 {
		start = 0
	}
	tokens := 0
	for i := start; i < len(next); i++ {
		m := next[i]
		if m.Role != agent.RoleAssistant || m.Kind != agent.KindMessage {
			continue
		}
		if u := m.Usage; u != nil {
			tokens = u.Prompt + u.Completion
		}
	}
	return tokens
}

// maybePushReply 在 cron（Hidden 非 Proactive）或主动唤醒（Proactive）轮
// 成功产出可见 assistant 正文并落库后，异步触发 OnPushReply；普通用户轮
// 与失败/空输出轮不触发。回调 goroutine 自带超时与容错，不阻塞事件流。
func (s *slot) maybePushReply(next []agent.Message, start int, in TurnInput, proactiveOK bool, err error) {
	fn := s.manager.OnPushReply
	if fn == nil {
		return
	}
	if in.Proactive {
		if !proactiveOK {
			return
		}
	} else if !in.Hidden || err != nil {
		return
	}
	reply := lastVisibleAssistantSince(next, start)
	if reply == "" {
		return
	}
	key := s.key
	go fn(key, reply)
}

// lastVisibleAssistantSince 返回 next 自 start 之后最后一条有正文的可见
// assistant 消息（主动轮只留最终一条；cron 轮有工具步时取最终回答）。
func lastVisibleAssistantSince(next []agent.Message, start int) string {
	if start < 0 {
		start = 0
	}
	for i := len(next) - 1; i >= start; i-- {
		m := next[i]
		if m.Role == agent.RoleAssistant && m.Kind == agent.KindMessage &&
			strings.TrimSpace(m.Content) != "" {
			return m.Content
		}
	}
	return ""
}

// hasVisibleAssistantSince 报告 next 自 start 之后是否追加了可见 assistant
// 正文（主动轮成功的唯一口径；中间步 preamble 与 thinking 已被清空）。
func hasVisibleAssistantSince(next []agent.Message, start int) bool {
	if start < 0 {
		start = 0
	}
	for i := start; i < len(next); i++ {
		m := next[i]
		if m.Role == agent.RoleAssistant && m.Kind == agent.KindMessage &&
			strings.TrimSpace(m.Content) != "" {
			return true
		}
	}
	return false
}

// commitProactive 落地主动轮结果：只有产出可见 assistant 正文的成功轮才
// 采用 next（历史留给后续用户轮带入）并返回 true；失败/空输出/取消/畸形
// 一律回滚——槽位历史恢复到轮前（不含隐藏 inject 行），会话库里本轮写入
// 的行（inject + 残留 assistant/tool）整段删除并留日志，返回 false（事件
// 缓冲随之丢弃，客户端完全静默）。wake 侧据此记 wake_log 事件。
func (s *slot) commitProactive(turnID string, sessCtx context.Context, userID int64, beforeTurn, afterUser, next []agent.Message, err error) bool {
	if err == nil && hasVisibleAssistantSince(next, len(afterUser)) {
		s.mu.Lock()
		s.history = next
		s.mu.Unlock()
		return true
	}
	s.mu.Lock()
	s.history = beforeTurn
	s.mu.Unlock()
	deleted := int64(-1)
	if rb, ok := s.manager.store.(HistoryRollback); ok && userID > 0 {
		n, derr := rb.DeleteMessagesFrom(sessCtx, s.sessionID, userID)
		if derr != nil {
			slog.Warn("runner: proactive rollback delete failed",
				"session", s.sessionID, "turn", turnID, "err", derr)
		} else {
			deleted = n
		}
	}
	slog.Info("runner: proactive turn rolled back", "session", s.sessionID,
		"turn", turnID, "rows_deleted", deleted, "err", err)
	return false
}

// finishProactiveEvents 结束主动轮事件缓冲：flush=true（成功）按原序送入
// 账本广播，false（失败/空输出/取消/畸形）整段丢弃。持槽锁 flush 保证
// 缓冲事件先于后续任何事件进入账本。
func (s *slot) finishProactiveEvents(flush bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	buf := s.evBuf
	s.evBuf = nil
	s.evBuffering = false
	if !flush {
		return
	}
	for _, ev := range buf {
		s.ledger.Append(ev)
	}
}

// commitUserTurn 落地普通轮结果：成功采用 next；中断与 MaxSteps 保留部分
// 进度（可续跑）；其它失败（LLM/落库/拦截等）恢复轮前快照，不把失败轮的
// next 写回槽位历史，否则下一条用户轮的历史只剩新消息。
func (s *slot) commitUserTurn(base, next []agent.Message, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.history = next
		return
	}
	var ie *agent.InterruptedError
	var me *agent.MaxStepsError
	if (errors.As(err, &ie) || errors.As(err, &me)) && next != nil {
		s.history = next
		return
	}
	s.history = base
}

// finishTurn 写 turn_end 控制行并广播终局；幂等（重复调用只发一次）。
// proactive 轮跳过 OnTurnComplete（主动轮不触发 AI 命名等后置钩子）。
func (s *slot) finishTurn(turnID string, seq int, started time.Time, status string, err error, proactive bool) {
	outcome := TurnOutcome{
		Status:   status,
		TurnSeq:  seq,
		Duration: time.Since(started).Milliseconds(),
	}
	// 用量与 system 尺寸从最终视图取：下次排查不必再翻 usage_json。
	s.mu.Lock()
	if len(s.history) > 0 && s.history[0].Role == agent.RoleSystem {
		outcome.SystemBytes = len(s.history[0].Content)
	}
	for i := len(s.history) - 1; i >= 0; i-- {
		if u := s.history[i].Usage; u != nil {
			outcome.PromptTokens = u.Prompt
			break
		}
	}
	s.mu.Unlock()
	if err != nil {
		switch {
		case proactive:
			// 主动轮失败静默：原始错误只进服务端日志，turn_end 不下发错误文案。
			slog.Warn("runner: proactive turn failed",
				"session", s.sessionID, "turn", turnID, "err", err)
		case agent.IsProviderError(err):
			// provider 失败：面客只给通用文案，原始详情只进日志。
			slog.Warn("runner: provider call failed",
				"session", s.sessionID, "turn", turnID, "err", err)
			outcome.ErrorCode = ErrorCodeProvider
			outcome.Error = ProviderErrorMessage
		default:
			outcome.Error = err.Error()
		}
	}
	// 轮次终态落库：agent.Message.Kind=turn_end 控制行，Content 是 outcome JSON。
	row, rowErr := sessionControlRow(agent.KindTurnEnd, outcome)
	if rowErr == nil {
		sessCtx := scope.WithSession(s.slotCtx, s.sessionID)
		// 落库失败不阻塞事件流——终态通知比持久化重要（重放靠 requests 表）。
		_, _ = s.manager.store.Append(sessCtx, row)
	}
	s.emit(Event{Event: EvTurnEnd, TurnID: turnID, TurnSeq: seq,
		Data: mustJSON(outcome)})

	s.mu.Lock()
	s.cancel = nil
	s.curTurn = ""
	s.curProactive = false
	s.proactiveCancelPending = false
	s.lastActive = time.Now()
	s.mu.Unlock()

	// 成功轮次收尾钩子（AI 命名等后台任务）：异步执行，不阻塞事件流；
	// 只挑 completed——interrupted/error 的残轮不构成"完整一轮"。
	if status == "completed" && !proactive {
		if fn := s.manager.OnTurnComplete; fn != nil {
			key, sid := s.key, s.sessionID
			go fn(key, sid)
		}
	}
}

// sessionControlRow 生成 turn_end 控制行。复用 session.ControlRow 的语义
// （marshal meta 进 Content、Kind 标记），但 meta 是 TurnOutcome——
// 这里直接构造避免 import internal/session 只为一个函数。
func sessionControlRow(kind agent.Kind, v any) (agent.Message, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return agent.Message{}, err
	}
	return agent.Message{Kind: kind, Content: string(b)}, nil
}

// emit 是槽位唯一的发射点；补 chat_id/turn_id 后进账本。主动轮缓冲期间
// 事件只进 evBuf（成功才 flush，失败丢弃），不写入账本也不通知订阅者。
func (s *slot) emit(ev Event) {
	if ev.ChatID == "" {
		ev.ChatID = s.key.ChatID
	}
	s.mu.Lock()
	if ev.TurnID == "" {
		ev.TurnID = s.curTurn
	}
	if ev.TurnSeq == 0 && ev.TurnID != "" {
		ev.TurnSeq = s.turnSeq
	}
	ev.At = time.Now().UnixMilli()
	if s.evBuffering {
		s.evBuf = append(s.evBuf, ev)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.ledger.Append(ev)
}

// routeAsk 处理 permission 层上报的确认请求：发 ask 事件、登记 pending、
// 返回 reply channel。timeout 由 AskTimeout 兜底；slot 取消视为 deny。
func (s *slot) routeAsk(call agent.ToolCall, reason string, seq, total int) <-chan bool {
	reply := make(chan bool, 1)
	id := fmt.Sprintf("ask_%d", time.Now().UnixNano())
	req := &askReq{id: id, reply: reply, done: make(chan struct{})}

	s.mu.Lock()
	s.pendingAsk = req
	s.mu.Unlock()

	req.expire = time.AfterFunc(s.manager.cfg.AskTimeout, func() {
		s.resolveAsk(id, false)
	})

	s.emit(Event{Event: EvAsk, Data: mustJSON(map[string]any{
		"ask_id": id,
		"call":   call,
		"reason": reason,
		"seq":    seq,
		"total":  total,
	})})

	// watcher 只等槽位取消或 ask 落定，不读 reply：reply 必须只有 turn runner 一个消费者。
	go func() {
		select {
		case <-s.slotCtx.Done():
			s.resolveAsk(id, false)
		case <-req.done:
		}
	}()
	return reply
}

// resolveAsk 把一次答复路由到当前挂起的 ask；应答后发空事件确认落定。
func (s *slot) resolveAsk(id string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingAsk == nil || s.pendingAsk.id != id {
		return
	}
	req := s.pendingAsk
	s.pendingAsk = nil
	settleAsk(req, ok)
}

// Submit 把一条外部输入送进槽位：闲时直接跑，忙时排队或拒绝。
// 返回 (turnSeq 预估值, 是否入队)。ErrQueueFull 时调用方按协议回错误帧。
func (m *Manager) Submit(ctx context.Context, key ChatKey, in TurnInput) error {
	s, err := m.slotFor(ctx, key)
	if err != nil {
		return err
	}
	// 空闲压缩与轮次互斥：新消息到达即取消压缩（与 Interrupt 同语义），
	// 等它让出 history 再认领 busy——压缩中途写的视图不能被轮次覆盖。
	s.mu.Lock()
	for s.idleRunning {
		cancel := s.idleCancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		runtime.Gosched()
		s.mu.Lock()
	}
	if !s.busy {
		// 空闲：认领 busy 并起链；不经 queue，无起跑竞态。
		s.busy = true
		s.curProactive = in.Proactive
		s.proactiveCancelPending = false
		s.mu.Unlock()
		go s.runChain(in)
		return nil
	}
	// 主动唤醒轮只在完全空闲时跑：忙时直接拒绝（不进队列），避免排在用户
	// 轮之后延迟投递；调用方按 chat_busy 丢弃（宁可沉默）。proactive 不排队
	// 也保证了 CancelProactive 只需取消当前轮，不必清理队列。
	if in.Proactive {
		err := &BusyError{TurnID: s.curTurn, TurnSeq: s.turnSeq,
			Seq: s.ledger.Latest()}
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	// 忙：queue cap=QueueDepth，满即拒（QueueDepth=0 时 unbuffered，
	// runChain 在轮间 default 分支非阻塞取——忙期间一律被拒）。
	// BusyError 携带在跑轮次的归属与账本 seq 上界，给调用方填请求级错误帧。
	select {
	case s.queue <- in:
		return nil
	default:
		s.mu.Lock()
		err := &BusyError{TurnID: s.curTurn, TurnSeq: s.turnSeq,
			Seq: s.ledger.Latest()}
		s.mu.Unlock()
		return err
	}
}

// Interrupt 取消当前正在跑的轮次；空闲槽是 no-op（对齐 plan：idle 无靶）。
func (m *Manager) Interrupt(ctx context.Context, key ChatKey) error {
	s, err := m.slotFor(ctx, key)
	if err != nil {
		return err
	}
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel == nil {
		return nil
	}
	s.emit(Event{Event: EvInterrupt, Data: mustJSON(map[string]any{
		"reason": "client_cancel",
	})})
	cancel()
	return nil
}

// CancelProactive 取消当前正在跑的主动唤醒轮。只在槽位当前轮确实是主动轮
// 时取消（主动轮投递超时撤销用）——用户轮/cron 轮绝不会被误伤；空闲槽或
// 当前跑的是别的轮次时返回 false。不广播 client_cancel 中断事件。
func (m *Manager) CancelProactive(key ChatKey) bool {
	m.mu.Lock()
	s, ok := m.slots[key]
	m.mu.Unlock()
	if !ok {
		return false
	}
	s.mu.Lock()
	proactive, cancel := s.curProactive, s.cancel
	if !proactive {
		s.mu.Unlock()
		return false
	}
	if cancel == nil {
		// runTurn 尚未建好 ctx：留下撤销标记，runTurn 一开始就自我取消。
		s.proactiveCancelPending = true
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	cancel()
	return true
}

// Answer 把客户端的权限应答路由到当前挂起的 ask；ask_id 不匹配时拒绝。
func (m *Manager) Answer(ctx context.Context, key ChatKey, askID string, ok bool) error {
	s, err := m.slotFor(ctx, key)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingAsk == nil || s.pendingAsk.id != askID {
		return ErrNotFound
	}
	req := s.pendingAsk
	s.pendingAsk = nil
	settleAsk(req, ok)
	return nil
}

// Subscribe 返回该 chat 的事件 channel；since>0 时先回放存量再接 live。
// 落后出窗返回 ErrLag——调用方应发 reset 让客户端全量重拉。
func (m *Manager) Subscribe(ctx context.Context, key ChatKey, since int64) (<-chan Event, int64, error) {
	s, err := m.slotFor(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	// 先注册 live 订阅再读存量：两者之间追加的事件会同时出现在存量与
	// 唤醒里，follower 按游标去重，不会漏也不会重复。
	live, _, unsub := s.ledger.Subscribe()
	events, latest, err := s.ledger.Since(since)
	if err != nil {
		unsub()
		return nil, 0, err
	}
	next := latest + 1
	if len(events) > 0 {
		next = events[len(events)-1].Seq + 1
	}
	return followLedger(ctx, s.ledger, live, unsub, next, events), latest, nil
}

// SubscribeLive 只转发订阅建立之后产生的事件，不回放账本存量。
// 给 /stream 这类“提交+收流”端点用：先订阅再提交，本次请求引发的轮次
// 必然落在订阅窗口内；订阅早于 Submit 建立也不会引入旧轮重放。
// （Subscribe 的 since=0 语义是“回放全部缓存”，那是断线续传场景的约定，
// 混用到 /stream 上会让客户端在旧轮的 turn_end 处提前收流。）
func (m *Manager) SubscribeLive(ctx context.Context, key ChatKey) (<-chan Event, int64, error) {
	s, err := m.slotFor(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	live, latest, unsub := s.ledger.Subscribe()
	return followLedger(ctx, s.ledger, live, unsub, latest+1, nil), latest, nil
}

// followLedger 以游标无丢失地把账本事件转发到 out：live 只是唤醒信号
// （Append 非阻塞合并，不携带事件），每次唤醒都按 Since(next) 拉取
// [next, ∞) 并推进游标。消费端慢时 out 的阻塞发送是预期背压；若游标
// 已被环覆盖（ErrLag），关闭 out 终止订阅，让上游重连并重拉历史，绝不
// 静默丢帧。
func followLedger(ctx context.Context, ledger *Ledger, live <-chan struct{}, unsub func(), next int64, initial []Event) <-chan Event {
	out := make(chan Event, 256)
	go func() {
		defer unsub()
		defer close(out)
		send := func(ev Event) bool {
			select {
			case out <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for _, ev := range initial {
			if !send(ev) {
				return
			}
			next = ev.Seq + 1
		}
		for {
			events, _, err := ledger.Since(next)
			if err != nil {
				return // ErrLag：环已覆盖游标，无法无丢失续传 → 终止
			}
			for _, ev := range events {
				if ev.Seq < next {
					continue
				}
				if !send(ev) {
					return
				}
				next = ev.Seq + 1
			}
			select {
			case <-ctx.Done():
				return
			case _, ok := <-live:
				if !ok {
					return
				}
			}
		}
	}()
	return out
}

// ActiveChat 报告该 (tenant, channel, chat_id) 下是否有任一槽位在跑或排队。
// 主动唤醒的活跃对话保护用它：调用方只有 chat 级身份（wake intent 不
// 依赖完整 ChatKey 的 SubjectID 对齐），不能因 key 字段差异漏判忙碌。
func (m *Manager) ActiveChat(tenant, channel, chatID string) bool {
	m.mu.Lock()
	slots := make([]*slot, 0, len(m.slots))
	for k, s := range m.slots {
		if k.TenantID == tenant && k.Channel == channel && k.ChatID == chatID {
			slots = append(slots, s)
		}
	}
	m.mu.Unlock()
	for _, s := range slots {
		s.mu.Lock()
		busy := s.busy
		s.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

// Active 报告该 chat 是否有在跑或排队的轮次（给 GET /v1/chats 列表用）。
func (m *Manager) Active(ctx context.Context, key ChatKey) bool {
	m.mu.Lock()
	s, ok := m.slots[key]
	m.mu.Unlock()
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy
}

// AppendAssistant 把一条熊的可见消息写入会话与槽位视图。
// cron 失败/空输出补说明时用，保证下一轮模型也能看到这条交代。
func (m *Manager) AppendAssistant(ctx context.Context, key ChatKey, msg agent.Message) error {
	s, err := m.slotFor(ctx, key)
	if err != nil {
		return err
	}
	if msg.Role == "" {
		msg.Role = agent.RoleAssistant
	}
	sessCtx := scope.WithSession(s.slotCtx, s.sessionID)
	if _, err := m.store.Append(sessCtx, msg); err != nil {
		return err
	}
	s.mu.Lock()
	s.history = append(s.history, msg)
	s.mu.Unlock()
	return nil
}

// slotFor 取或建槽：惰性解析 binding -> session_id -> LoadHistory -> harness.New。
func (m *Manager) slotFor(ctx context.Context, key ChatKey) (*slot, error) {
	m.mu.Lock()
	if s, ok := m.slots[key]; ok {
		m.mu.Unlock()
		return s, nil
	}
	m.mu.Unlock()

	// 慢路径：查/建 session，载入历史，装配 harness。
	sc := scope.Scope{
		TenantID:  key.TenantID,
		Workspace: m.workspace(key),
		SubjectID: key.SubjectID,
		ChatID:    key.ChatID,
	}
	// 槽位生命周期独立于请求：不能用传入 ctx——它是 HTTP/WS 请求上下文，
	// 响应一结束就取消，会把槽位一起杀掉。tenant/subject 已经进 sc，
	// 不需要请求方的取消信号与 deadline。
	base := scope.WithScope(context.Background(), sc)

	var sessionID, subjectID string
	if m.binder != nil {
		sid, err := m.binder.GetBinding(base, key.TenantID, key.Channel, key.ChatID)
		if err == nil && sid != "" {
			sessionID = sid
		}
	}
	var history []agent.Message
	if sessionID == "" {
		// 建 session：meta.SubjectID 空则 ctx 继承。
		rec, err := m.store.CreateSession(base, m.sessionMeta(key))
		if err != nil {
			return nil, err
		}
		sessionID, subjectID = rec.ID, rec.SubjectID
		if m.binder != nil {
			if _, err := m.binder.UpsertBinding(base, key.TenantID, key.Channel,
				key.ChatID, sessionID, subjectID); err != nil {
				return nil, fmt.Errorf("bind %s: %w", key, err)
			}
		}
	} else {
		h, err := m.store.LoadHistory(scope.WithSession(base, sessionID), sessionID)
		if err != nil {
			return nil, fmt.Errorf("load %s history: %w", sessionID, err)
		}
		history = h
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.slots[key]; ok { // 并发创建竞争：第二个用先到的
		return s, nil
	}
	slotCtx := scope.WithSession(base, sessionID)
	s, err := m.newSlot(slotCtx, key, sessionID, subjectID, history)
	if err != nil {
		return nil, err
	}
	m.slots[key] = s
	return s, nil
}

// workspace 给新槽位定工作目录。当前无渠道差异：统一进程 cwd。
// 渠道级 workspace 归属是 v2 话题（多机器人分目录）。
func (m *Manager) workspace(key ChatKey) string {
	return m.cfg.Workspace // 空串时下游自行回落 cwd
}

// sessionMeta 组装新 session 的 Meta；渠道与 chat_id 写进 Title 供
// /v1/chats 列表展示。
func (m *Manager) sessionMeta(key ChatKey) session.Meta {
	return session.Meta{
		Kind:      session.KindMain,
		Title:     fmt.Sprintf("%s:%s", key.Channel, key.ChatID),
		SubjectID: key.SubjectID,
	}
}

// mustJSON 序列化事件载荷；marshal 失败只可能发生在未知类型，一律降级为
// {}，不让事件发射因载荷坏掉。
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}
