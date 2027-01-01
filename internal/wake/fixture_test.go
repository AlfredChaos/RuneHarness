package wake

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/cron"
	"runeharness/internal/runner"
	"runeharness/internal/scope"
	"runeharness/internal/session"
	"runeharness/internal/session/sqlite"
	"runeharness/internal/tools"
)

const (
	testTenant  = "t1"
	testChat    = "c1"
	testSubject = "u1"
	testChannel = "bear"
	testWS      = "/tmp/wake-test-ws"
)

func testLocation(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// storeFixture 是真实 SQLite 会话库 + wake 表的测试夹具：seedSession 建
// 会话/绑定/两条旧消息（时间回拨 10 天，避免活跃对话保护误判）。
type storeFixture struct {
	t    *testing.T
	path string
	sess *sqlite.Store
	w    *Store
	sid  string
	now  time.Time
}

func newStoreFixture(t *testing.T, now time.Time) *storeFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sessions.db")
	sess, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	f := &storeFixture{t: t, path: path, sess: sess, w: w, now: now}
	f.sid = f.seedSession()
	return f
}

func (f *storeFixture) seedSession() string {
	f.t.Helper()
	ctx := scope.WithScope(context.Background(), scope.Scope{
		TenantID: testTenant, Workspace: testWS, SubjectID: testSubject,
	})
	sess, err := f.sess.CreateSession(ctx, session.Meta{
		Title: testChannel + ":" + testChat, SubjectID: testSubject,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	sctx := scope.WithSession(ctx, sess.ID)
	if _, err := f.sess.Append(sctx, agent.Message{
		Role: agent.RoleUser, Content: "我今天身体很不舒服", Channel: testChannel,
	}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.sess.Append(sctx, agent.Message{
		Role: agent.RoleAssistant, Content: "先好好休息", Channel: testChannel,
	}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.sess.UpsertBinding(ctx, testTenant, testChannel, testChat, sess.ID, testSubject); err != nil {
		f.t.Fatal(err)
	}
	f.setLastUserAt(sess.ID, f.now.Add(-10*24*time.Hour))
	return sess.ID
}

// setLastUserAt 直接回拨/推进会话里真实用户消息的落库时间（测试时间控制）。
func (f *storeFixture) setLastUserAt(sid string, at time.Time) {
	f.t.Helper()
	if _, err := f.w.db.Exec(`UPDATE messages SET created_at = ?
		WHERE session_id = ? AND role = 'user' AND kind = 'msg'`, at.UnixMilli(), sid); err != nil {
		f.t.Fatal(err)
	}
}

// addUserMessage 往会话追加一条 user 行并返回行 id；kind 为空表示真实用户
// 消息（DB 存 'msg'），KindInject 模拟 cron/主动轮注入行。追加前先给上一个
// 未收尾的轮次写 turn_end 控制行（与 runner slot 每轮收尾一致），这样新
// user 行才是"本轮发起消息"。
func (f *storeFixture) addUserMessage(content string, kind agent.Kind) int64 {
	f.t.Helper()
	f.closeOpenTurn()
	id, err := f.sess.Append(f.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: kind, Content: content, Channel: testChannel,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

// addInject 往当前轮追加一条 PreChat 注入行（role=user, kind=inject），不
// 结束当前轮——模拟 todo nag / 压缩提醒在真实用户消息之后落库。
func (f *storeFixture) addInject(content string) int64 {
	f.t.Helper()
	id, err := f.sess.Append(f.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindInject, Content: content, Channel: testChannel,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

// scopeCtx 是带会话 scope 的落库上下文（fixture 专用）。
func (f *storeFixture) scopeCtx() context.Context {
	return scope.WithSession(scope.WithScope(context.Background(), scope.Scope{
		TenantID: testTenant, Workspace: testWS, SubjectID: testSubject, ChatID: testChat,
	}), f.sid)
}

// closeOpenTurn 若最后一条 turn_end 之后已有 user 行（存在未收尾的轮次），
// 追加一条 turn_end 控制行把它收尾（与 slot.finishTurn 的落库形态一致）。
func (f *storeFixture) closeOpenTurn() {
	f.t.Helper()
	var lastEnd, open int64
	if err := f.w.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM messages
		WHERE session_id = ? AND kind = 'turn_end'`, f.sid).Scan(&lastEnd); err != nil {
		f.t.Fatal(err)
	}
	if err := f.w.db.QueryRow(`SELECT COUNT(*) FROM messages
		WHERE session_id = ? AND id > ? AND role = 'user' AND kind IN ('msg', 'inject')`,
		f.sid, lastEnd).Scan(&open); err != nil {
		f.t.Fatal(err)
	}
	if open == 0 {
		return
	}
	if _, err := f.sess.Append(f.scopeCtx(), agent.Message{
		Kind: agent.KindTurnEnd, Content: `{"status":"completed"}`,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *storeFixture) intent(notBefore, expires time.Time) Intent {
	f.t.Helper()
	it, err := f.w.CreateIntent(context.Background(), Intent{
		TenantID: testTenant, ChatID: testChat, SubjectID: testSubject, SessionID: f.sid,
		Reason: "想问问她复查结果", Evidence: "她说今天会去复查", SourceMsgID: 1,
		CreatedAt: f.now, NotBefore: notBefore, ExpiresAt: expires,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return it
}

func (f *storeFixture) queuedIntent(notBefore, expires time.Time) Intent {
	f.t.Helper()
	it := f.intent(notBefore, expires)
	ok, err := f.w.ClaimIntent(context.Background(), it.ID, f.now)
	if err != nil || !ok {
		f.t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	it.State = StateQueued
	return it
}

func (f *storeFixture) intentState(id string) State {
	f.t.Helper()
	it, err := f.w.GetIntent(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return it.State
}

func (f *storeFixture) logs() []LogEntry {
	f.t.Helper()
	logs, err := f.w.Logs(context.Background(), testTenant, testChat, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return logs
}

func (f *storeFixture) wakeCtx() context.Context {
	return scope.WithScope(context.Background(), scope.Scope{
		TenantID: testTenant, Workspace: testWS, SubjectID: testSubject,
		ChatID: testChat, SessionID: f.sid,
	})
}

func (f *storeFixture) rawHistory() []agent.Message {
	f.t.Helper()
	ctx := scope.WithSession(scope.WithScope(context.Background(), scope.Scope{
		TenantID: testTenant, SubjectID: testSubject, Workspace: testWS,
	}), f.sid)
	msgs, err := f.sess.LoadRawHistory(ctx, f.sid)
	if err != nil {
		f.t.Fatal(err)
	}
	return msgs
}

// ---- 脚本化 LLM（gate 与完整轮共用同一种假实现，各自独立实例）----

type scriptedReply struct {
	resp agent.Response
	err  error
}

type scriptedLLM struct {
	mu         sync.Mutex
	replies    []scriptedReply
	calls      int
	specNames  [][]string
	specShapes [][]tools.Spec
	history    [][]agent.Message
	hook       func()        // 每次 Chat 开始时调用（锁外；模拟并发状态变化）
	block      bool          // 阻塞到 ctx 取消再返回（模拟慢响应且尊重取消）
	delay      time.Duration // 无视 ctx 的延迟（模拟无视取消的慢响应）
}

func (s *scriptedLLM) push(resp agent.Response, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replies = append(s.replies, scriptedReply{resp: resp, err: err})
}

func (s *scriptedLLM) setHook(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = fn
}

func (s *scriptedLLM) setBlock(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.block = v
}

func (s *scriptedLLM) setDelay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay = d
}

func (s *scriptedLLM) Chat(ctx context.Context, history []agent.Message, specs []tools.Spec, _ func(agent.Partial)) (agent.Response, error) {
	s.mu.Lock()
	s.calls++
	names := make([]string, len(specs))
	for i, sp := range specs {
		names[i] = sp.Name
	}
	s.specNames = append(s.specNames, names)
	s.specShapes = append(s.specShapes, cloneSpecs(specs))
	s.history = append(s.history, slices.Clone(history))
	hook, block, delay := s.hook, s.block, s.delay
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	if block {
		<-ctx.Done()
		return agent.Response{}, ctx.Err()
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.replies) == 0 {
		return agent.Response{}, errors.New("scripted llm: no more replies")
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	return r.resp, r.err
}

func cloneSpecs(in []tools.Spec) []tools.Spec {
	out := make([]tools.Spec, len(in))
	copy(out, in)
	return out
}

func (s *scriptedLLM) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *scriptedLLM) specsAt(i int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.specNames) {
		return nil
	}
	return slices.Clone(s.specNames[i])
}

func (s *scriptedLLM) historyAt(i int) []agent.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.history) {
		return nil
	}
	return slices.Clone(s.history[i])
}

func (s *scriptedLLM) specsFullAt(i int) []tools.Spec {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.specShapes) {
		return nil
	}
	return cloneSpecs(s.specShapes[i])
}

// memoryOpEnum 从 tools.Spec 里取出 op 参数的 enum（断言 schema 只读用）。
func memoryOpEnum(t *testing.T, specs []tools.Spec, name string) []string {
	t.Helper()
	for _, sp := range specs {
		if sp.Name != name {
			continue
		}
		props, _ := sp.Parameters["properties"].(map[string]any)
		op, _ := props["op"].(map[string]any)
		raw, _ := op["enum"].([]string)
		return slices.Clone(raw)
	}
	t.Fatalf("tool %q not in specs", name)
	return nil
}

func replyText(content string, usage *agent.Usage) agent.Response {
	return agent.Response{
		Message:      agent.Message{Role: agent.RoleAssistant, Content: content, Usage: usage},
		FinishReason: agent.FinishReasonStop,
	}
}

func replyTools(calls ...agent.ToolCall) agent.Response {
	return agent.Response{
		Message:      agent.Message{Role: agent.RoleAssistant, ToolCalls: calls},
		FinishReason: agent.FinishReasonToolCalls,
	}
}

// ---- 工具间谍：记录是否被真正执行 ----

type spyTool struct {
	name  string
	out   string
	mu    sync.Mutex
	calls []json.RawMessage
}

func (s *spyTool) Spec() tools.Spec {
	return tools.Spec{
		Name: s.name, Description: "spy " + s.name,
		Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
	}
}

func (s *spyTool) Run(_ context.Context, raw json.RawMessage) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, slices.Clone(raw))
	return s.out, nil
}

func (s *spyTool) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *spyTool) callsRaw() []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// ---- 完整 runner 夹具：真 agent + 真 sqlite + 真 wake store ----

type runnerFixture struct {
	*storeFixture
	harnessLLM    *scriptedLLM
	gateLLM       *scriptedLLM
	spies         map[string]*spyTool
	mgr           *runner.Manager
	run           *Runner
	baseRaw       int
	runs          atomic.Int32
	proactiveRuns atomic.Int32
	named         atomic.Int32
}

func newRunnerFixture(t *testing.T) *runnerFixture {
	t.Helper()
	return newRunnerFixtureWithConfig(t, runner.Config{Workspace: testWS})
}

// newRunnerFixtureWithConfig 允许测试自定义 Manager 配置（如 QueueDepth>0
// 以便在主动轮在跑时排队用户轮，模拟用户轮落进 waitTurn/CancelWait 窗口）。
func newRunnerFixtureWithConfig(t *testing.T, mgrCfg runner.Config) *runnerFixture {
	t.Helper()
	loc := testLocation(t)
	// 2027-03-01 15:00 上海：非安静时段
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)
	rf := &runnerFixture{
		storeFixture: sf,
		harnessLLM:   &scriptedLLM{},
		gateLLM:      &scriptedLLM{},
		spies:        map[string]*spyTool{},
	}
	spyTools := make([]tools.Tool, 0, 4)
	for _, name := range []string{"get_current_time", "memory", "cron_create", "run_command"} {
		sf := &spyTool{name: name, out: "ok from " + name}
		rf.spies[name] = sf
		spyTools = append(spyTools, sf)
	}
	reg := tools.NewRegistry(spyTools...)
	h := runner.Harness{
		New: func(slotCtx context.Context, emit func(runner.Event),
			ask func(agent.ToolCall, string, int, int) <-chan bool) (runner.TurnRunner, error) {
			a := agent.New(rf.harnessLLM, reg, 8)
			a.Rec = rf.sess
			a.Requests = rf.sess
			// 与 cmd/runebot 的装配一致：用 AgentHarness.New 接上
			// OnPartial/OnToolCall/OnToolResult/OnInject → emit 回调，
			// 否则事件静默类断言是空转（emit 永远收不到东西）。
			ah := &runner.AgentHarness{Agent: a, Store: rf.sess}
			tr, err := ah.New(slotCtx, emit, ask)
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context, hist []agent.Message) ([]agent.Message, error) {
				rf.runs.Add(1)
				if agent.IsProactiveTurn(ctx) {
					rf.proactiveRuns.Add(1)
				}
				return tr(ctx, hist)
			}, nil
		},
	}
	mgr := runner.NewManager(mgrCfg, h, rf.sess, rf.sess)
	mgr.OnTurnComplete = func(runner.ChatKey, string) { rf.named.Add(1) }
	rf.mgr = mgr
	rf.baseRaw = len(rf.rawHistory())
	rf.run = NewRunner(rf.w, mgr, rf.sess, nil, rf.gateLLM, DefaultLimits(), RunnerConfig{
		Channel: testChannel, Workspace: testWS, TurnWait: 2 * time.Second,
		Now: func() time.Time { return rf.now },
	})
	return rf
}

func (rf *runnerFixture) handle(id string) {
	rf.t.Helper()
	if err := rf.run.Handle(context.Background(), cron.Event{WakeID: id}); err != nil {
		rf.t.Fatalf("Handle = %v", err)
	}
}

func (rf *runnerFixture) assistantRows() []agent.Message {
	rows := rf.rawHistory()
	if rf.baseRaw > len(rows) {
		return nil
	}
	var out []agent.Message
	for _, m := range rows[rf.baseRaw:] {
		if m.Role == agent.RoleAssistant && m.Kind == agent.KindMessage {
			out = append(out, m)
		}
	}
	return out
}

func (rf *runnerFixture) visibleAssistantTexts() []string {
	var out []string
	for _, m := range rf.assistantRows() {
		if strings.TrimSpace(m.Content) != "" {
			out = append(out, m.Content)
		}
	}
	return out
}

// logTextColumns 返回 wake_log 里所有文本列的值（断言不含消息正文用）。
func (rf *runnerFixture) logTextColumns() []string {
	rf.t.Helper()
	rows, err := rf.w.db.Query(`SELECT intent_id, source, stage, hard_filter_reason,
		gate_result, gate_reason, gate_angle, outcome FROM wake_log`)
	if err != nil {
		rf.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var vals [8]string
		if err := rows.Scan(&vals[0], &vals[1], &vals[2], &vals[3], &vals[4], &vals[5], &vals[6], &vals[7]); err != nil {
			rf.t.Fatal(err)
		}
		out = append(out, vals[:]...)
	}
	return out
}

// waitFor 轮询短条件（异步回调断言用）。
func waitFor(t *testing.T, d time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// maxRowID 返回消息行的最大 id（测试用种子水位）。
func maxRowID(rows []agent.Message) int64 {
	var maxID int64
	for _, m := range rows {
		if m.ID > maxID {
			maxID = m.ID
		}
	}
	return maxID
}
