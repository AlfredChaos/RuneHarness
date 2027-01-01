package runner

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/tools"
)

// rollbackStore 在 fakeStore 上实现 HistoryRollback（记录删除行数）。
type rollbackStore struct {
	*fakeStore
	deleted int64
}

func (r *rollbackStore) DeleteMessagesFrom(_ context.Context, sessionID string, fromID int64) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var kept []agent.Message
	var n int64
	for _, m := range r.msgs[sessionID] {
		if m.ID >= fromID {
			n++
			continue
		}
		kept = append(kept, m)
	}
	r.msgs[sessionID] = kept
	r.deleted += n
	return n, nil
}

func (r *rollbackStore) rows(sid string) []agent.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.msgs[sid])
}

// runnerChatStep 是一次 Chat 的流式脚本。
type runnerChatStep struct {
	partials []agent.Partial
	resp     agent.Response
	err      error
}

type runnerChatLLM struct {
	mu          sync.Mutex
	steps       []runnerChatStep
	calls       int
	histories   [][]agent.Message
	callbackNil []bool
}

func (l *runnerChatLLM) Chat(_ context.Context, hist []agent.Message, _ []tools.Spec, onPartial func(agent.Partial)) (agent.Response, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	idx := l.calls
	l.calls++
	l.histories = append(l.histories, slices.Clone(hist))
	l.callbackNil = append(l.callbackNil, onPartial == nil)
	step := l.steps[idx]
	if onPartial != nil {
		for _, p := range step.partials {
			onPartial(p)
		}
	}
	return step.resp, step.err
}

func (l *runnerChatLLM) historyAt(i int) []agent.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i >= len(l.histories) {
		return nil
	}
	return slices.Clone(l.histories[i])
}

func (l *runnerChatLLM) callCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// issue36TimeTool 是主动轮白名单内的只读工具桩。
type issue36TimeTool struct{}

func (issue36TimeTool) Spec() tools.Spec {
	return tools.Spec{
		Name: "get_current_time", Description: "current time",
		Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
	}
}
func (issue36TimeTool) Run(context.Context, json.RawMessage) (string, error) {
	return "2027-03-01 15:00", nil
}

func newIssue36Manager(t *testing.T, llm agent.LLM, store SessionStore) *Manager {
	t.Helper()
	a := agent.New(llm, tools.NewRegistry(issue36TimeTool{}), 6)
	a.Rec = store
	ah := &AgentHarness{Agent: a, Store: store}
	return NewManager(Config{}, Harness{New: ah.New}, store, nil)
}

// runTurnEvents 订阅 live 事件流并提交一轮，收集到 turn_end 为止。
func runTurnEvents(t *testing.T, mgr *Manager, k ChatKey, in TurnInput) []Event {
	t.Helper()
	ch, _, err := mgr.SubscribeLive(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Submit(context.Background(), k, in); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	var evs []Event
	for {
		select {
		case ev := <-ch:
			evs = append(evs, ev)
			if ev.Event == EvTurnEnd {
				return evs
			}
		case <-deadline:
			t.Fatal("no turn_end event")
		}
	}
}

func deltasOf(evs []Event) []map[string]any {
	var out []map[string]any
	for _, ev := range evs {
		if ev.Event != EvDelta {
			continue
		}
		var d map[string]any
		_ = json.Unmarshal(ev.Data, &d)
		out = append(out, d)
	}
	return out
}

func outcomeOf(t *testing.T, evs []Event) (TurnOutcome, string) {
	t.Helper()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Event != EvTurnEnd {
			continue
		}
		var o TurnOutcome
		if err := json.Unmarshal(evs[i].Data, &o); err != nil {
			t.Fatal(err)
		}
		return o, string(evs[i].Data)
	}
	t.Fatal("missing turn_end")
	return TurnOutcome{}, ""
}

// submitAndCollect 订阅 live 事件流并提交一轮，等到槽位空闲且 LLM 调用数
// 达到 wantCalls 后再等一小段静默窗口，返回收集到的全部事件。用于断言
// 静默主动轮不产生任何事件（失败轮没有 turn_end 可等）。
func submitAndCollect(t *testing.T, mgr *Manager, k ChatKey, in TurnInput, llm *runnerChatLLM, wantCalls int) []Event {
	t.Helper()
	ch, _, err := mgr.SubscribeLive(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Submit(context.Background(), k, in); err != nil {
		t.Fatal(err)
	}
	var evs []Event
	deadline := time.Now().Add(3 * time.Second)
	for llm.callCount() < wantCalls || mgr.ActiveChat(k.TenantID, k.Channel, k.ChatID) {
		select {
		case ev := <-ch:
			evs = append(evs, ev)
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn did not settle: calls=%d active=%v", llm.callCount(), mgr.ActiveChat(k.TenantID, k.Channel, k.ChatID))
		}
	}
	for {
		select {
		case ev := <-ch:
			evs = append(evs, ev)
		case <-time.After(40 * time.Millisecond):
			return evs
		}
	}
}

// 成功的主动轮：调用期间不流式（回调 nil），落库成功后只交付一条最终 delta
// （正文、无 thinking）；thinking 不落库，历史保留给下一条用户轮。
func TestProactiveSuccessDeliversOneFinalDeltaAndKeepsHistory(t *testing.T) {
	store := &rollbackStore{fakeStore: newFakeStore()}
	llm := &runnerChatLLM{steps: []runnerChatStep{
		{
			partials: []agent.Partial{{Thinking: "先看看", Content: "让我先看看。"}},
			resp: agent.Response{
				Message: agent.Message{Role: agent.RoleAssistant, Content: "让我先看看。",
					ToolCalls: []agent.ToolCall{{ID: "c1", Name: "get_current_time", Arguments: json.RawMessage(`{}`)}}},
				FinishReason: agent.FinishReasonToolCalls,
			},
		},
		{
			partials: []agent.Partial{{Thinking: "嗯", Content: "复查结果怎么样？"}},
			resp: agent.Response{
				Message:      agent.Message{Role: agent.RoleAssistant, Content: "复查结果怎么样？", Thinking: "秘密推理"},
				FinishReason: agent.FinishReasonStop,
			},
		},
		{
			partials: []agent.Partial{{Thinking: "想", Content: "你好"}},
			resp: agent.Response{
				Message:      agent.Message{Role: agent.RoleAssistant, Content: "你好"},
				FinishReason: agent.FinishReasonStop,
			},
		},
	}}
	mgr := newIssue36Manager(t, llm, store)
	k := key()
	const wakePrompt = `<proactive_wake intent_id="x">主动搭话</proactive_wake>`
	evs := runTurnEvents(t, mgr, k, TurnInput{Prompt: wakePrompt, Hidden: true, Proactive: true})

	// 成功时按原序 flush 缓冲：turn_start → tool_call → tool_result → 最终
	// delta → turn_end(completed)。
	var names []string
	for _, ev := range evs {
		names = append(names, ev.Event)
	}
	wantNames := []string{EvTurnStart, EvToolCall, EvToolResult, EvDelta, EvTurnEnd}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("successful proactive event sequence = %v, want %v", names, wantNames)
	}

	// 成功前无任何流式 delta：只交付一条正文（无 thinking、无 preamble）。
	got := deltasOf(evs)
	if len(got) != 1 || got[0]["content"] != "复查结果怎么样？" || got[0]["thinking"] != "" {
		t.Fatalf("deltas = %+v, want single final content without thinking", got)
	}
	for _, early := range llm.callbackNil {
		if !early {
			t.Fatal("proactive chat call must not receive OnPartial callback")
		}
	}
	// 落库：隐藏 inject 行 + 最终 assistant 保留；thinking 与 preamble 不落库。
	rows := store.rows("s1")
	var contents []string
	for _, m := range rows {
		if strings.TrimSpace(m.Thinking) != "" {
			t.Fatalf("thinking must not be persisted: %+v", m)
		}
		contents = append(contents, m.Content)
	}
	joined := strings.Join(contents, "\n")
	if !strings.Contains(joined, wakePrompt) || !strings.Contains(joined, "复查结果怎么样？") {
		t.Fatalf("successful proactive turn must keep history rows, got %+v", rows)
	}
	if strings.Contains(joined, "让我先看看") || strings.Contains(joined, "秘密推理") {
		t.Fatalf("preamble/thinking leaked into stored history: %q", joined)
	}
	if store.deleted != 0 {
		t.Fatalf("successful proactive turn must not roll back rows, deleted=%d", store.deleted)
	}

	// 下一条用户轮带入成功主动轮的历史。
	runTurnEvents(t, mgr, k, TurnInput{Prompt: "你再想想"})
	nextHist := llm.historyAt(2)
	nextJoined := ""
	for _, m := range nextHist {
		nextJoined += m.Content + "\n"
	}
	if !strings.Contains(nextJoined, "复查结果怎么样？") {
		t.Fatalf("later user turn must carry successful proactive history: %q", nextJoined)
	}
}

// 失败/空输出/畸形响应/取消的主动轮：不广播任何 delta、turn_end 不带错误
// 文案（provider 原文只在服务端日志）、会话库回滚（隐藏 inject 行与残留
// assistant 行删除）、槽位历史恢复；下一条用户轮不带主动轮痕迹。
func TestProactiveSilentTurnsRollbackDBAndMemory(t *testing.T) {
	cases := []struct {
		name  string
		step  runnerChatStep
		probe string // provider 原始错误不该出现在事件/历史里
	}{
		{
			name: "provider_error",
			step: runnerChatStep{
				partials: []agent.Partial{{Thinking: "t", Content: "半句话"}},
				err:      &agent.ProviderError{Err: errors.New("503 upstream secret-detail")},
			},
			probe: "secret-detail",
		},
		{
			name: "plain_error",
			step: runnerChatStep{
				partials: []agent.Partial{{Thinking: "t", Content: "半句话"}},
				err:      errors.New("llm exploded"),
			},
		},
		{
			name: "empty_output",
			step: runnerChatStep{
				partials: []agent.Partial{{Thinking: "t", Content: "半句话"}},
				resp:     agent.Response{Message: agent.Message{Role: agent.RoleAssistant, Content: "   "}, FinishReason: agent.FinishReasonStop},
			},
		},
		{
			name: "malformed_response",
			step: runnerChatStep{
				partials: []agent.Partial{{Thinking: "t", Content: "半句话"}},
				resp: agent.Response{
					Message:      agent.Message{Role: agent.RoleAssistant, Content: "我要调工具"},
					FinishReason: agent.FinishReasonToolCalls,
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &rollbackStore{fakeStore: newFakeStore()}
			llm := &runnerChatLLM{steps: []runnerChatStep{
				tc.step,
				{resp: agent.Response{Message: agent.Message{Role: agent.RoleAssistant, Content: "你好"}, FinishReason: agent.FinishReasonStop}},
			}}
			mgr := newIssue36Manager(t, llm, store)
			k := key()
			const wakePrompt = `<proactive_wake intent_id="x">主动搭话</proactive_wake>`
			evs := submitAndCollect(t, mgr, k, TurnInput{Prompt: wakePrompt, Hidden: true, Proactive: true}, llm, 1)
			// 失败/空输出/取消/畸形响应：零事件（无 delta/thinking、无 tool 事件、
			// 无 turn_start、无会触发 APP error toast 的 turn_end）。
			if len(evs) != 0 {
				t.Fatalf("silent proactive turn emitted events: %+v", evs)
			}
			if tc.probe != "" {
				for _, ev := range evs {
					if strings.Contains(string(ev.Data), tc.probe) {
						t.Fatalf("provider raw error leaked to event %s: %s", ev.Event, ev.Data)
					}
				}
			}
			// 会话库回滚：隐藏 inject 行与残留 assistant 行都被删除。
			if store.deleted == 0 {
				t.Fatal("rollback must delete current turn rows from store")
			}
			for _, m := range store.rows("s1") {
				if strings.Contains(m.Content, "<proactive_wake") || m.Role == agent.RoleAssistant {
					t.Fatalf("rolled-back turn rows still in store: %+v", m)
				}
			}
			// 槽位历史恢复：下一条用户轮只看到自己的消息（不带隐藏主动轮 prompt）。
			runTurnEvents(t, mgr, k, TurnInput{Prompt: "你好呀"})
			hist := llm.historyAt(1)
			for _, m := range hist {
				if strings.Contains(m.Content, "<proactive_wake") {
					t.Fatalf("failed proactive prompt leaked into next user turn history: %+v", hist)
				}
			}
			if len(hist) == 0 || hist[len(hist)-1].Content != "你好呀" {
				t.Fatalf("next user turn history = %+v", hist)
			}
		})
	}
}

// 普通用户轮 provider 失败：turn_end outcome 返回 error_code=provider_error +
// 面客文案；原始 provider 详情只进日志；失败轮不落 assistant 内容；槽位历史
// 恢复（下一条用户轮仍带上一句用户消息）。非 provider 错误保持原样。
func TestProviderErrorOutcomeAndHistoryRestore(t *testing.T) {
	store := &rollbackStore{fakeStore: newFakeStore()}
	llm := &runnerChatLLM{steps: []runnerChatStep{
		{err: &agent.ProviderError{Err: errors.New("429 quota exhausted: token=sk-secret")}},
		{resp: agent.Response{Message: agent.Message{Role: agent.RoleAssistant, Content: "恢复啦"}, FinishReason: agent.FinishReasonStop}},
	}}
	mgr := newIssue36Manager(t, llm, store)
	k := key()
	evs := runTurnEvents(t, mgr, k, TurnInput{Prompt: "第一句"})
	out, rawOutcome := outcomeOf(t, evs)
	if out.Status != "error" || out.ErrorCode != ErrorCodeProvider || out.Error != ProviderErrorMessage {
		t.Fatalf("provider failure outcome = %+v", out)
	}
	if strings.Contains(rawOutcome, "quota") || strings.Contains(rawOutcome, "sk-secret") {
		t.Fatalf("raw provider detail must not leak to client: %s", rawOutcome)
	}
	for _, m := range store.rows("s1") {
		if m.Role == agent.RoleAssistant {
			t.Fatalf("failed provider turn must not persist assistant content: %+v", m)
		}
	}

	// 失败轮恢复历史：下一条用户轮仍能看到上一句用户消息。
	runTurnEvents(t, mgr, k, TurnInput{Prompt: "第二句"})
	hist := llm.historyAt(1)
	var joined string
	for _, m := range hist {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "第一句") || !strings.Contains(joined, "第二句") {
		t.Fatalf("failed turn must restore slot history: %q", joined)
	}

	// 非 provider 错误：outcome.Error 保持原文、无 error_code。
	store2 := &rollbackStore{fakeStore: newFakeStore()}
	llm2 := &runnerChatLLM{steps: []runnerChatStep{{err: errors.New("llm exploded")}}}
	mgr2 := newIssue36Manager(t, llm2, store2)
	evs2 := runTurnEvents(t, mgr2, k, TurnInput{Prompt: "hi"})
	out2, _ := outcomeOf(t, evs2)
	if out2.Error != "llm exploded" || out2.ErrorCode != "" {
		t.Fatalf("non-provider error outcome changed: %+v", out2)
	}
}

// 主动轮失败且中途调用过只读工具（preamble + tool + provider error）：
// 事件序列为空——tool_call/tool_result 被缓冲后连同 turn_start/turn_end
// 一起丢弃，APP 端零可见事件；库中只留服务端控制行，无残留消息行。
func TestProactiveFailedTurnWithToolEmitsNoEvents(t *testing.T) {
	store := &rollbackStore{fakeStore: newFakeStore()}
	llm := &runnerChatLLM{steps: []runnerChatStep{
		{
			partials: []agent.Partial{{Thinking: "先看看", Content: "让我先看看。"}},
			resp: agent.Response{
				Message: agent.Message{Role: agent.RoleAssistant, Content: "让我先看看。",
					ToolCalls: []agent.ToolCall{{ID: "c1", Name: "get_current_time",
						Arguments: json.RawMessage(`{}`)}}},
				FinishReason: agent.FinishReasonToolCalls,
			},
		},
		{err: &agent.ProviderError{Err: errors.New("503 upstream secret-detail")}},
	}}
	mgr := newIssue36Manager(t, llm, store)
	k := key()
	const wakePrompt = `<proactive_wake intent_id="x">主动搭话</proactive_wake>`
	evs := submitAndCollect(t, mgr, k, TurnInput{Prompt: wakePrompt, Hidden: true, Proactive: true}, llm, 2)
	if len(evs) != 0 {
		t.Fatalf("failed proactive turn with tool emitted events: %+v", evs)
	}
	for _, m := range store.rows("s1") {
		if m.Kind == agent.KindTurnEnd {
			continue // 服务端控制行可留（waitTurn/边界判断用），不广播
		}
		if m.Role == agent.RoleAssistant || m.Role == agent.RoleTool ||
			strings.Contains(m.Content, "<proactive_wake") {
			t.Fatalf("failed proactive turn left message row in store: %+v", m)
		}
	}
}
