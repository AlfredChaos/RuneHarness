package runner

import (
	"context"
	"sync"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
)

// runner slot 必须在落库本轮发起行之后，把该行 id/kind 写进传给 runner 的
// turn ctx（真实用户轮=msg，Hidden/主动轮=inject）：wake_note 据此判断
// 发起人，不再从消息行历史推测。
func TestSlotPassesTurnInitiatorInContext(t *testing.T) {
	store := &rollbackStore{fakeStore: newFakeStore()}
	var mu sync.Mutex
	var got []scope.TurnInitiator
	mgr := NewManager(Config{}, Harness{
		New: func(_ context.Context, _ func(Event), _ func(agent.ToolCall, string, int, int) <-chan bool) (TurnRunner, error) {
			return func(turnCtx context.Context, hist []agent.Message) ([]agent.Message, error) {
				init, ok := scope.TurnInitiatorFromContext(turnCtx)
				if !ok {
					t.Fatal("turn context missing initiator")
				}
				mu.Lock()
				got = append(got, init)
				mu.Unlock()
				return append(hist, agent.Message{Role: agent.RoleAssistant, Content: "ok"}), nil
			}, nil
		},
	}, store, nil)

	k := key()
	runTurnEvents(t, mgr, k, TurnInput{Prompt: "用户消息"})
	runTurnEvents(t, mgr, k, TurnInput{Prompt: `<proactive_wake intent_id="x">主动搭话</proactive_wake>`, Hidden: true, Proactive: true})

	rows := store.rows("s1")
	var userRows []agent.Message
	for _, m := range rows {
		if m.Role == agent.RoleUser {
			userRows = append(userRows, m)
		}
	}
	if len(userRows) != 2 {
		t.Fatalf("user rows = %+v, want 2", userRows)
	}
	if len(got) != 2 {
		t.Fatalf("captured initiators = %+v, want 2", got)
	}
	if got[0].MessageID != userRows[0].ID || got[0].Kind != scope.TurnInitiatorMsg {
		t.Fatalf("user turn initiator = %+v, want id=%d kind=msg", got[0], userRows[0].ID)
	}
	if got[1].MessageID != userRows[1].ID || got[1].Kind != scope.TurnInitiatorInject {
		t.Fatalf("hidden proactive turn initiator = %+v, want id=%d kind=inject", got[1], userRows[1].ID)
	}
}
