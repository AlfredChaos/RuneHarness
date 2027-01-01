package agent

import (
	"context"
	"sync"
	"testing"

	"runeharness/internal/tools"
)

type seqLLM struct {
	mu      sync.Mutex
	replies []Response
	calls   int
}

func (s *seqLLM) Chat(_ context.Context, _ []Message, _ []tools.Spec, _ func(Partial)) (Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if len(s.replies) == 0 {
		return Response{}, nil
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	return r, nil
}

// 主动轮：PreChat hook 不注入（todo nag/压缩提醒/bg 通知不进主动搭话）。
func TestProactiveTurnSkipsPreChatInjection(t *testing.T) {
	llm := &seqLLM{replies: []Response{{
		Message:      Message{Role: RoleAssistant, Content: "在吗"},
		FinishReason: FinishReasonStop,
	}}}
	rec := &spyRecorder{}
	a := New(llm, tools.NewRegistry(), 4)
	a.Rec = rec
	prechats := 0
	a.Hooks.OnPreChat(func(context.Context, []Message) string {
		prechats++
		return "todo nag reminder"
	})

	hist := []Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}}
	out, err := a.Run(WithProactiveTurn(context.Background()), hist)
	if err != nil {
		t.Fatal(err)
	}
	if prechats != 0 {
		t.Fatalf("proactive turn must skip PreChat hooks, calls=%d", prechats)
	}
	for _, m := range out {
		if m.Content == "todo nag reminder" {
			t.Fatalf("proactive turn must not contain hook injection: %+v", out)
		}
	}
	if len(out) != 2 || out[1].Content != "在吗" {
		t.Fatalf("proactive answer should be recorded: %+v", out)
	}

	// 普通轮：PreChat 照旧注入（默认行为不变）
	prechats = 0
	llm2 := &seqLLM{replies: []Response{{
		Message:      Message{Role: RoleAssistant, Content: "好"},
		FinishReason: FinishReasonStop,
	}}}
	a2 := New(llm2, tools.NewRegistry(), 4)
	a2.Rec = &spyRecorder{}
	a2.Hooks.OnPreChat(func(context.Context, []Message) string {
		prechats++
		return "todo nag reminder"
	})
	if _, err := a2.Run(context.Background(), []Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if prechats != 1 {
		t.Fatalf("normal turn should still run PreChat hooks, calls=%d", prechats)
	}
}

// 主动轮空输出不落库、不进历史（不产生用户可见消息）。
func TestProactiveTurnEmptyOutputNotRecorded(t *testing.T) {
	llm := &seqLLM{replies: []Response{{
		Message:      Message{Role: RoleAssistant, Content: "   "},
		FinishReason: FinishReasonStop,
	}}}
	rec := &spyRecorder{}
	a := New(llm, tools.NewRegistry(), 4)
	a.Rec = rec
	in := []Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}}
	out, err := a.Run(WithProactiveTurn(context.Background()), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != len(in) {
		t.Fatalf("empty proactive output must not enter history: %+v", out)
	}
	for _, m := range rec.msgs {
		if m.Role == RoleAssistant {
			t.Fatalf("empty proactive output must not be recorded: %+v", rec.msgs)
		}
	}
}

// 主动轮异常 finish_reason：不落库（连截断内容也不产生用户可见消息）。
func TestProactiveTurnAbnormalFinishNotRecorded(t *testing.T) {
	llm := &seqLLM{replies: []Response{{
		Message:      Message{Role: RoleAssistant, Content: "半截"},
		FinishReason: FinishReasonLength,
	}}}
	rec := &spyRecorder{}
	a := New(llm, tools.NewRegistry(), 4)
	a.Rec = rec
	if _, err := a.Run(WithProactiveTurn(context.Background()),
		[]Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}}); err == nil {
		t.Fatal("abnormal finish in proactive turn must fail the turn")
	}
	for _, m := range rec.msgs {
		if m.Role == RoleAssistant {
			t.Fatalf("abnormal proactive output must not be recorded: %+v", rec.msgs)
		}
	}
}
