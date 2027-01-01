package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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

// spyCompactor 记录压缩器各挂点的调用次数（验证主动轮不做任何压缩维护）。
type spyCompactor struct {
	offload, backfill, maintain, compact, noteLimit int
}

func (s *spyCompactor) OffloadArgs(_ context.Context, calls []ToolCall) ([]ToolCall, error) {
	s.offload++
	return calls, nil
}

func (s *spyCompactor) Backfill(_ context.Context, _ []ToolCall, results []Message) ([]Message, error) {
	s.backfill++
	return results, nil
}

func (s *spyCompactor) Maintain(_ context.Context, history []Message) ([]Message, error) {
	s.maintain++
	return history, nil
}

func (s *spyCompactor) Compact(_ context.Context, history []Message, _ string) ([]Message, error) {
	s.compact++
	return history, nil
}

func (s *spyCompactor) NoteLimit(context.Context, int) { s.noteLimit++ }

// 主动轮跳过全部压缩器挂点：OffloadArgs/Backfill 不写 blob、不改写历史，
// Maintain/Compact 不压缩（runebot 始终配置 compactor）。普通轮照旧调用。
func TestProactiveTurnSkipsCompactorHooks(t *testing.T) {
	big := strings.Repeat("长", 3000)
	ran := 0
	// 用 get_current_time（主动轮白名单内且不看参数）承载超长参数/结果。
	reg := tools.NewRegistry(stubTool{
		spec: tools.Spec{Name: "get_current_time"}, ran: &ran, out: big,
	})
	newLLM := func() *stubLLM {
		return &stubLLM{script: []Response{
			toolCallResp(ToolCall{ID: "1", Name: "get_current_time", Arguments: json.RawMessage(`{"blob":"` + big + `"}`)}),
			stopResp("done"),
		}}
	}

	// 主动轮：四个压缩挂点 0 次调用，原始大参数/大结果原样进历史
	comp := &spyCompactor{}
	a := New(newLLM(), reg, 8)
	a.Rec = &spyRecorder{}
	a.Compactor = comp
	hist, err := a.Run(WithProactiveTurn(context.Background()),
		[]Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if comp.offload != 0 || comp.backfill != 0 || comp.maintain != 0 || comp.compact != 0 || comp.noteLimit != 0 {
		t.Fatalf("proactive turn must skip compactor hooks, got %+v", comp)
	}
	if ran != 1 {
		t.Fatalf("tool should still execute, ran=%d", ran)
	}
	// 工具结果原样（未落 blob 替换）
	foundBig := false
	for _, m := range hist {
		if m.Role == RoleTool && m.Content == big {
			foundBig = true
		}
	}
	if !foundBig {
		t.Fatal("proactive tool result should be kept raw (no blob offload)")
	}

	// 普通轮：OffloadArgs / Backfill / Maintain 都被调用（行为不变）
	comp2 := &spyCompactor{}
	ran2 := 0
	reg2 := tools.NewRegistry(stubTool{spec: tools.Spec{Name: "get_current_time"}, ran: &ran2, out: big})
	a2 := New(newLLM(), reg2, 8)
	a2.Rec = &spyRecorder{}
	a2.Compactor = comp2
	if _, err := a2.Run(context.Background(), []Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if comp2.offload == 0 || comp2.backfill == 0 || comp2.maintain == 0 {
		t.Fatalf("normal turn should still use compactor hooks, got %+v", comp2)
	}
}

// ctx 在模型调用期间被取消（主动轮超时撤销）：即使模型无视取消返回了文本，
// 也不得落库/进历史，本轮以 *InterruptedError 结束。
func TestProactiveTurnCancelDuringChatRecordsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	llm := &stubLLM{script: []Response{stopResp("不该出现的消息")}}
	rec := &spyRecorder{}
	a := New(&cancelDuringChatLLM{stub: llm, cancel: cancel}, tools.NewRegistry(), 4)
	a.Rec = rec
	in := []Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}}
	out, err := a.Run(WithProactiveTurn(ctx), in)
	var ie *InterruptedError
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v, want *InterruptedError", err)
	}
	if len(out) != len(in) {
		t.Fatalf("cancelled proactive turn must not append assistant output: %+v", out)
	}
	for _, m := range rec.msgs {
		if m.Role == RoleAssistant {
			t.Fatalf("cancelled proactive turn must not record assistant message: %+v", rec.msgs)
		}
	}
}

// cancelDuringChatLLM 在第一次 Chat 时取消 ctx，然后照常返回脚本响应
// （模拟无视取消的慢模型）。
type cancelDuringChatLLM struct {
	stub   *stubLLM
	cancel context.CancelFunc
	done   bool
}

func (c *cancelDuringChatLLM) Chat(ctx context.Context, history []Message, specs []tools.Spec, p func(Partial)) (Response, error) {
	if !c.done {
		c.done = true
		c.cancel()
	}
	return c.stub.Chat(ctx, history, specs, p)
}
