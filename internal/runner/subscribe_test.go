package runner

// /stream 订阅链路回归：慢消费者不能被静默丢帧（曾经 out/live 双层
// select-default 丢掉 turn_end，handleStream 永久挂起）。SubscribeLive
// 必须按游标补齐所有事件；环被覆盖时必须关闭 channel 终止订阅。

import (
	"context"
	"testing"
	"time"

	"runeharness/internal/agent"
)

// burstHarness 在单轮里连发 n 条 delta，模拟真实逐 chunk 的思维链/正文流。
func burstHarness(n int) Harness {
	return Harness{
		New: func(ctx context.Context, emit func(Event), ask func(agent.ToolCall, string, int, int) <-chan bool) (TurnRunner, error) {
			return func(ctx context.Context, hist []agent.Message) ([]agent.Message, error) {
				for range n {
					emit(Event{Event: EvDelta, Data: mustJSON(map[string]any{"content": "x"})})
				}
				return append(hist, agent.Message{Role: agent.RoleAssistant, Content: "done"}), nil
			}, nil
		},
	}
}

func waitIdleTurn(t *testing.T, m *Manager, ctx context.Context, k ChatKey) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for m.Active(ctx, k) {
		if time.Now().After(deadline) {
			t.Fatal("turn never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// 订阅者先不读（模拟移动端慢网络），轮次跑完并 emit 超过 256 帧后再读：
// 必须收到从 latest+1 起连续 seq 的每一帧，且最后能拿到 turn_end。
func TestSubscribeLiveSlowConsumerGetsContiguousSeqAndTurnEnd(t *testing.T) {
	const deltas = 600 // 远超 live 与 out 的 256 缓冲
	m := NewManager(Config{}, burstHarness(deltas), newFakeStore(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k := key()

	ch, latest, err := m.SubscribeLive(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Submit(ctx, k, TurnInput{Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitIdleTurn(t, m, ctx, k)

	var got []Event
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("subscription closed after %d frames before turn_end", len(got))
			}
			got = append(got, ev)
			if ev.Event == EvTurnEnd {
				goto done
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn_end after %d frames (events silently dropped)", len(got))
		}
	}
done:
	if len(got) != deltas+2 {
		t.Fatalf("frames = %d, want %d (turn_start + %d deltas + turn_end)", len(got), deltas+2, deltas)
	}
	for i, ev := range got {
		want := latest + 1 + int64(i)
		if ev.Seq != want {
			t.Fatalf("frame %d seq=%d (%s), want %d (gap/dup)", i, ev.Seq, ev.Event, want)
		}
	}
	if got[len(got)-1].Event != EvTurnEnd {
		t.Fatalf("last frame = %s, want turn_end", got[len(got)-1].Event)
	}
}

// 慢消费者停顿超过账本环容量：游标被覆盖（ErrLag）时订阅必须关闭，
// 而不是假装无事发生、让读端永远等下去。
func TestSubscribeLiveRingOverflowClosesSubscription(t *testing.T) {
	const ledgerCap = 16
	const deltas = 600 // 远超环容量 + out 缓冲
	m := NewManager(Config{LedgerCap: ledgerCap}, burstHarness(deltas), newFakeStore(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k := key()

	ch, latest, err := m.SubscribeLive(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Submit(ctx, k, TurnInput{Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitIdleTurn(t, m, ctx, k)

	var got []Event
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				for i, ev := range got {
					want := latest + 1 + int64(i)
					if ev.Seq != want {
						t.Fatalf("frame %d seq=%d, want %d (gap in delivered prefix)", i, ev.Seq, want)
					}
				}
				if len(got) >= deltas+2 {
					t.Fatalf("delivered all %d frames despite ring overflow; expected lag termination", len(got))
				}
				return
			}
			got = append(got, ev)
		case <-deadline:
			t.Fatalf("subscription neither terminated nor completed after %d frames (silent drop/hang)", len(got))
		}
	}
}
