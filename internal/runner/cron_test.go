package runner

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/cron"
	"runeharness/internal/scope"
	"runeharness/internal/session"
)

// chatStore 是按 session 隔离的内存库，并记下 chat_bindings，
// 用来断言 cron 结果落到指定 chat，而不是写进别的会话。
type chatStore struct {
	mu              sync.Mutex
	nextSID         int
	nextMsg         int64
	msgs            map[string][]agent.Message
	bindings        map[string]string // tenant/channel/chat -> session
	subjects        map[string]string // chat_bindings.subject_id
	sessionSubjects map[string]string // sessions.subject_id
}

func newChatStore() *chatStore {
	return &chatStore{
		msgs:            map[string][]agent.Message{},
		bindings:        map[string]string{},
		subjects:        map[string]string{},
		sessionSubjects: map[string]string{},
	}
}

func bindKey(tenant, channel, chatID string) string {
	return tenant + "/" + channel + "/" + chatID
}

func (s *chatStore) CreateSession(ctx context.Context, meta session.Meta) (session.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSID++
	id := "s" + itoa(s.nextSID)
	s.msgs[id] = nil
	subject := meta.SubjectID
	if subject == "" {
		if sc, err := scope.FromContext(ctx); err == nil {
			subject = sc.SubjectID
		}
	}
	s.sessionSubjects[id] = subject
	return session.Session{ID: id, SubjectID: subject}, nil
}

func (s *chatStore) SessionSubject(ctx context.Context, sessionID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionSubjects[sessionID], nil
}

func (s *chatStore) Append(ctx context.Context, msg agent.Message) (int64, error) {
	sc, err := scope.FromContext(ctx)
	if err != nil || sc.SessionID == "" {
		return 0, errors.New("append needs session scope")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextMsg++
	msg.ID = s.nextMsg
	s.msgs[sc.SessionID] = append(s.msgs[sc.SessionID], msg)
	return s.nextMsg, nil
}

func (s *chatStore) LoadHistory(ctx context.Context, sid string) ([]agent.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]agent.Message(nil), s.msgs[sid]...), nil
}

func (s *chatStore) GetBinding(ctx context.Context, tenant, channel, chatID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bindings[bindKey(tenant, channel, chatID)], nil
}

func (s *chatStore) UpsertBinding(ctx context.Context, tenant, channel, chatID, sessionID, subjectID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bindings[bindKey(tenant, channel, chatID)] = sessionID
	s.subjects[bindKey(tenant, channel, chatID)] = subjectID
	return sessionID, nil
}

func (s *chatStore) history(tenant, channel, chatID string) []agent.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	sid := s.bindings[bindKey(tenant, channel, chatID)]
	return append([]agent.Message(nil), s.msgs[sid]...)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

type cronHarness struct {
	store    *chatStore
	mu       sync.Mutex
	runs     int
	inputs   []string
	subjects []string
	reply    string
	fail     error
	empty    bool
}

func (h *cronHarness) harness() Harness {
	return Harness{
		New: func(ctx context.Context, emit func(Event), ask func(agent.ToolCall, string, int, int) <-chan bool) (TurnRunner, error) {
			return func(ctx context.Context, hist []agent.Message) ([]agent.Message, error) {
				h.mu.Lock()
				h.runs++
				if sc, err := scope.FromContext(ctx); err == nil {
					h.subjects = append(h.subjects, sc.SubjectID)
				}
				if n := len(hist); n > 0 {
					h.inputs = append(h.inputs, hist[n-1].Content)
				}
				reply, fail, empty := h.reply, h.fail, h.empty
				h.mu.Unlock()
				if fail != nil {
					return hist, fail
				}
				if empty {
					return hist, nil
				}
				msg := agent.Message{Role: agent.RoleAssistant, Content: reply}
				if _, err := h.store.Append(ctx, msg); err != nil {
					return hist, err
				}
				return append(hist, msg), nil
			}, nil
		},
	}
}

func (h *cronHarness) runCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runs
}

func waitIdle(t *testing.T, mgr *Manager, key ChatKey) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.Active(context.Background(), key) {
			// Submit 是异步起链：先等到 busy，再等到结束。这里给调度一点时间。
			time.Sleep(20 * time.Millisecond)
			if !mgr.Active(context.Background(), key) {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("chat did not become idle")
}

func waitRuns(t *testing.T, h *cronHarness, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.runCount() >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("agent runs = %d, want >= %d", h.runCount(), n)
}

func newCronFixture(t *testing.T, h *cronHarness) (*Manager, *cron.Scheduler, *cron.Store, *CronRunner) {
	t.Helper()
	store := h.store
	mgr := NewManager(Config{Workspace: "/tmp/rune-cron-ws"}, h.harness(), store, store)
	cstore := cron.Open(filepath.Join(t.TempDir(), "cron_tasks.json"))
	now := time.Date(2024, 6, 3, 10, 0, 0, 0, time.UTC)
	sched := cron.NewScheduler(cstore, scope.WithScope(context.Background(), scope.Scope{
		TenantID: "local", Workspace: "/tmp/rune-cron-ws",
	}), cron.Config{
		LockPath: filepath.Join(t.TempDir(), "sched.lock"),
		Now:      func() time.Time { return now },
	})
	runner := NewCronRunner(mgr, sched, store, CronRunnerConfig{
		Channel:        "bear",
		FallbackTenant: "local",
		ListChats: func(tenant string) []ChatKey {
			return []ChatKey{{TenantID: tenant, Channel: "bear", ChatID: "main", SubjectID: "alice"}}
		},
	})
	return mgr, sched, cstore, runner
}

func lastAssistant(msgs []agent.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == agent.RoleAssistant && strings.TrimSpace(msgs[i].Content) != "" {
			return msgs[i].Content
		}
	}
	return ""
}

func visibleUserContents(msgs []agent.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role == agent.RoleUser && m.Kind == agent.KindMessage {
			out = append(out, m.Content)
		}
	}
	return out
}

// 到点触发必须跑一轮 agent，并把熊的回复写进任务所属 chat；
// 任务 prompt 不得作为普通用户消息出现在会话里。
func TestCronFireRunsAgentAndWritesChatMessage(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "傍晚好，下班了吗？"}
	mgr, _, _, cr := newCronFixture(t, h)

	ev := cron.Event{Task: cron.Task{
		ID: "job1", Prompt: "现在是傍晚六点，找我聊两句",
		Tenant: "local", ChatID: "main",
	}}
	if err := cr.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitRuns(t, h, 1)
	key := ChatKey{TenantID: "local", Channel: "bear", ChatID: "main", SubjectID: "alice"}
	waitIdle(t, mgr, key)

	if h.runCount() != 1 {
		t.Fatalf("agent runs = %d, want 1", h.runCount())
	}
	if len(h.inputs) != 1 || !strings.Contains(h.inputs[0], "找我聊两句") {
		t.Fatalf("agent input should carry the task prompt, got %q", h.inputs)
	}
	msgs := store.history("local", "bear", "main")
	if got := lastAssistant(msgs); got != "傍晚好，下班了吗？" {
		t.Fatalf("assistant chat message = %q, history=%+v", got, msgs)
	}
	for _, c := range visibleUserContents(msgs) {
		if strings.Contains(c, "找我聊两句") {
			t.Fatalf("prompt must not appear as a visible user message: %q", c)
		}
	}
}

// 错过的一次性任务保持「先问用户」：agent 输入带 missed 标记，
// 不得把原 prompt 当普通到点任务直接执行。
func TestCronMissedAsksInChat(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "有一条定时任务错过了，要现在补跑吗？"}
	mgr, _, _, cr := newCronFixture(t, h)

	notice := "The following one-shot scheduled task was missed\nDo NOT execute these prompts yet. First ask the user whether to run each one now"
	ev := cron.Event{Task: cron.Task{ID: "missed", Prompt: notice, Tenant: "local"}, Missed: true}
	if err := cr.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitRuns(t, h, 1)
	waitIdle(t, mgr, ChatKey{TenantID: "local", Channel: "bear", ChatID: "main"})

	if len(h.inputs) != 1 || !strings.Contains(h.inputs[0], `missed="true"`) {
		t.Fatalf("missed fire must keep ask-first semantics, input=%q", h.inputs)
	}
	if !strings.Contains(h.inputs[0], "Do NOT execute") {
		t.Fatalf("missed notice missing from agent input: %q", h.inputs)
	}
	msgs := store.history("local", "bear", "main")
	if got := lastAssistant(msgs); !strings.Contains(got, "要现在补跑吗") {
		t.Fatalf("chat should contain the bear asking the user, got %q", got)
	}
}

// 漏跑询问必须进任务原来的 chat，不能落到默认 main。
func TestCronMissedRoutesToTaskChat(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "chat_b 里问要不要补跑"}
	mgr, _, _, cr := newCronFixture(t, h)
	cr.cfg.ListChats = func(tenant string) []ChatKey {
		return []ChatKey{
			{TenantID: tenant, Channel: "bear", ChatID: "main", SubjectID: "alice"},
			{TenantID: tenant, Channel: "bear", ChatID: "chat_b", SubjectID: "alice"},
		}
	}

	notice := "The following one-shot scheduled task was missed\nDo NOT execute these prompts yet."
	ev := cron.Event{Task: cron.Task{
		ID: "missed", Prompt: notice, Tenant: "local", ChatID: "chat_b",
	}, Missed: true}
	if err := cr.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitRuns(t, h, 1)
	waitIdle(t, mgr, ChatKey{TenantID: "local", Channel: "bear", ChatID: "chat_b"})

	if got := lastAssistant(store.history("local", "bear", "chat_b")); !strings.Contains(got, "要不要补跑") {
		t.Fatalf("missed ask missing from task chat: %q", got)
	}
	if got := lastAssistant(store.history("local", "bear", "main")); got != "" {
		t.Fatalf("default chat must stay empty, got %q", got)
	}
}

// 运行失败时 chat 里必须留下一条熊的说明，不能静默。
func TestCronFailureWritesNotice(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, fail: errors.New("llm unavailable")}
	mgr, _, _, cr := newCronFixture(t, h)

	ev := cron.Event{Task: cron.Task{ID: "job1", Prompt: "找我聊两句", Tenant: "local", ChatID: "main"}}
	if err := cr.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitRuns(t, h, 1)
	waitIdle(t, mgr, ChatKey{TenantID: "local", Channel: "bear", ChatID: "main"})

	msgs := store.history("local", "bear", "main")
	got := lastAssistant(msgs)
	if got == "" {
		t.Fatalf("failure must leave a chat message, history=%+v", msgs)
	}
	if strings.Contains(got, "找我聊两句") {
		t.Fatalf("failure notice must not echo the prompt: %q", got)
	}
}

// 空输出同样要落一条说明，避免聊天列表看起来像没发生过。
func TestCronEmptyOutputWritesNotice(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, empty: true}
	mgr, _, _, cr := newCronFixture(t, h)

	ev := cron.Event{Task: cron.Task{ID: "job1", Prompt: "找我聊两句", Tenant: "local", ChatID: "main"}}
	if err := cr.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitRuns(t, h, 1)
	waitIdle(t, mgr, ChatKey{TenantID: "local", Channel: "bear", ChatID: "main"})

	if got := lastAssistant(store.history("local", "bear", "main")); got == "" {
		t.Fatal("empty agent output must leave a chat message")
	}
}

// 任务带着 ChatID 时，结果必须进那个 chat，不能误写入默认 main。
func TestCronFireRoutesToTaskChat(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "只出现在目标会话"}
	mgr, _, _, cr := newCronFixture(t, h)
	cr.cfg.ListChats = func(tenant string) []ChatKey {
		return []ChatKey{
			{TenantID: tenant, Channel: "bear", ChatID: "main", SubjectID: "alice"},
			{TenantID: tenant, Channel: "bear", ChatID: "chat_b", SubjectID: "alice"},
		}
	}

	ev := cron.Event{Task: cron.Task{ID: "job1", Prompt: "hello", Tenant: "local", ChatID: "chat_b"}}
	if err := cr.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitRuns(t, h, 1)
	waitIdle(t, mgr, ChatKey{TenantID: "local", Channel: "bear", ChatID: "chat_b"})

	if got := lastAssistant(store.history("local", "bear", "chat_b")); got != "只出现在目标会话" {
		t.Fatalf("target chat missing reply: %q", got)
	}
	if got := lastAssistant(store.history("local", "bear", "main")); got != "" {
		t.Fatalf("default chat must stay empty, got %q", got)
	}
}

// Run 在 Kick 后应 Drain 调度队列，并把结果写进 chat。
func TestCronRunnerRunDrainsOnKick(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "到点回你"}
	mgr, sched, _, cr := newCronFixture(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cr.Run(ctx)

	sched.Requeue([]cron.Event{{Task: cron.Task{
		ID: "job1", Prompt: "找我聊两句", Tenant: "local", ChatID: "main",
	}}})
	cr.Kick()
	waitRuns(t, h, 1)
	waitIdle(t, mgr, ChatKey{TenantID: "local", Channel: "bear", ChatID: "main"})
	if got := lastAssistant(store.history("local", "bear", "main")); got != "到点回你" {
		t.Fatalf("Run/Kick did not write chat reply: %q", got)
	}
}

// 主动唤醒候选（WakeID 非空）必须路由到 WakeHandler，不跑 cron 轮、不落消息。
func TestCronRunnerRoutesWakeEvent(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "should not run"}
	_, _, _, cr := newCronFixture(t, h)
	var got []string
	cr.cfg.WakeHandler = func(ctx context.Context, ev cron.Event) error {
		got = append(got, ev.WakeID)
		return nil
	}
	if err := cr.Handle(context.Background(), cron.Event{WakeID: "intent1"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "intent1" {
		t.Fatalf("wake handler calls = %v", got)
	}
	if h.runCount() != 0 {
		t.Fatalf("wake event must not trigger a cron turn, runs=%d", h.runCount())
	}
}

// 未配置 WakeHandler 时静默丢弃 wake 事件：不报错、不落消息。
func TestCronRunnerWakeEventWithoutHandler(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store}
	_, _, _, cr := newCronFixture(t, h)
	if err := cr.Handle(context.Background(), cron.Event{WakeID: "w1"}); err != nil {
		t.Fatal(err)
	}
	if len(store.history("local", "bear", "main")) != 0 {
		t.Fatalf("unhandled wake event must leave chat untouched: %+v", store.history("local", "bear", "main"))
	}
}

// OnDelivered 只在成功产出 assistant 回复后回调（模型自建 cron 计入配额
// 的记账点）；空输出/失败的轮次不回调。
func TestCronRunnerOnDelivered(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "到点回你"}
	mgr, _, _, cr := newCronFixture(t, h)
	var gotChat, gotTask, gotOrigin string
	cr.cfg.OnDelivered = func(key ChatKey, ev cron.Event) {
		gotChat, gotTask, gotOrigin = key.ChatID, ev.Task.ID, ev.Task.Origin
	}
	ev := cron.Event{Task: cron.Task{
		ID: "self1", Prompt: "我自己排的", Tenant: "local", ChatID: "main", Origin: cron.OriginSelf,
	}}
	if err := cr.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, mgr, ChatKey{TenantID: "local", Channel: "bear", ChatID: "main"})
	if gotTask != "self1" || gotChat != "main" || gotOrigin != cron.OriginSelf {
		t.Fatalf("OnDelivered = (%q,%q,%q)", gotChat, gotTask, gotOrigin)
	}

	// 空输出：写空输出说明但不回调
	store2 := newChatStore()
	h2 := &cronHarness{store: store2, empty: true}
	mgr2, _, _, cr2 := newCronFixture(t, h2)
	called := false
	cr2.cfg.OnDelivered = func(ChatKey, cron.Event) { called = true }
	if err := cr2.Handle(context.Background(), cron.Event{Task: cron.Task{
		ID: "self2", Prompt: "空", Tenant: "local", ChatID: "main", Origin: cron.OriginSelf,
	}}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, mgr2, ChatKey{TenantID: "local", Channel: "bear", ChatID: "main"})
	if called {
		t.Fatal("empty output must not trigger OnDelivered")
	}
}

// Handle 失败时事件必须回到队列，随后 Kick 才能再投递。
func TestCronRunnerRunRequeuesFailedHandle(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "unused"}
	_, sched, _, _ := newCronFixture(t, h)
	cr := NewCronRunner(nil, sched, store, CronRunnerConfig{Channel: "bear", FallbackTenant: "local"})
	sched.Requeue([]cron.Event{{Task: cron.Task{
		ID: "job1", Prompt: "找我聊两句", Tenant: "local", ChatID: "main",
	}}})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		cr.Run(ctx)
		close(done)
	}()
	cr.Kick()
	<-done
	left := sched.Drain()
	if len(left) != 1 || left[0].Task.ID != "job1" {
		t.Fatalf("failed Handle must requeue the event, got %+v", left)
	}
}

// issue #9：chat_bindings.subject_id 为空而 sessions.subject_id = app 时，
// cron 轮解析出的 ChatKey.SubjectID 必须是 app，与手聊轮同一记忆空间。
func TestCronResolveSubjectFromSessionWhenBindingEmpty(t *testing.T) {
	store := newChatStore()
	store.bindings["local/bear/main"] = "s-app"
	store.subjects["local/bear/main"] = "" // 旧绑定行 subject_id 为空
	store.sessionSubjects["s-app"] = "app"
	store.msgs["s-app"] = nil
	h := &cronHarness{store: store, reply: "hi"}
	mgr, _, _, cr := newCronFixture(t, h)
	cr.cfg.ListChats = func(tenant string) []ChatKey {
		// 模拟只拿到 chat_bindings 的空 subject_id。
		return []ChatKey{{TenantID: tenant, Channel: "bear", ChatID: "main",
			SubjectID: store.subjects["local/bear/main"]}}
	}

	ev := cron.Event{Task: cron.Task{ID: "job1", Prompt: "hello", Tenant: "local", ChatID: "main"}}
	key := cr.resolve(context.Background(), ev)
	if key.SubjectID != "app" {
		t.Fatalf("resolved SubjectID = %q, want app (from sessions.subject_id)", key.SubjectID)
	}
	if manual := (ChatKey{TenantID: "local", Channel: "bear", ChatID: "main", SubjectID: "app"}); key != manual {
		t.Fatalf("cron key = %+v, want same key as manual chat %+v", key, manual)
	}

	if err := cr.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitRuns(t, h, 1)
	waitIdle(t, mgr, key)
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subjects) != 1 || h.subjects[0] != "app" {
		t.Fatalf("cron turn scope subject = %v, want [app]", h.subjects)
	}
}

// 定时任务投递失败/空输出时触发 OnDeliveryFailed 回调（自我 cron 据此推进
// 未回复退避）；成功不触发。
func TestCronOnDeliveryFailedCallback(t *testing.T) {
	cases := []struct {
		name  string
		fail  error
		empty bool
		want  int
	}{
		{name: "failure", fail: errors.New("llm unavailable"), want: 1},
		{name: "empty", empty: true, want: 1},
		{name: "success", want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newChatStore()
			h := &cronHarness{store: store, fail: tc.fail, empty: tc.empty, reply: "晚点聊"}
			mgr, _, _, cr := newCronFixture(t, h)
			var fired []cron.Event
			cr.cfg.OnDeliveryFailed = func(key ChatKey, ev cron.Event) {
				fired = append(fired, ev)
			}
			ev := cron.Event{Task: cron.Task{
				ID: "job-self", Prompt: "找我聊两句", Tenant: "local", ChatID: "main",
				Origin: cron.OriginSelf,
			}}
			if err := cr.Handle(context.Background(), ev); err != nil {
				t.Fatal(err)
			}
			waitIdle(t, mgr, ChatKey{TenantID: "local", Channel: "bear", ChatID: "main"})
			if len(fired) != tc.want {
				t.Fatalf("OnDeliveryFailed fired %d times: %+v, want %d", len(fired), fired, tc.want)
			}
			if tc.want > 0 && fired[0].Task.ID != "job-self" {
				t.Fatalf("callback event task = %q, want job-self", fired[0].Task.ID)
			}
		})
	}
}
