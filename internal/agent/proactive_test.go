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

// 主动轮工具面：get_current_time 原样、memory 收窄为只读；skill 等其它
// 工具一律剔除（#43 起普通轮新增 skill 工具，主动轮不得暴露）。
func TestProactiveSpecsExcludesSkill(t *testing.T) {
	specs := []tools.Spec{
		{Name: "get_current_time", Description: "time"},
		{Name: "memory", Description: "mem", Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"op":   map[string]any{"type": "string", "enum": []string{"read", "list", "about", "history", "propose", "forget"}},
				"type": map[string]any{"type": "string"},
			},
		}},
		{Name: "skill", Description: "load skills", Parameters: map[string]any{"type": "object"}},
	}
	got := ProactiveSpecs(specs)
	names := make([]string, len(got))
	for i, s := range got {
		names[i] = s.Name
	}
	if strings.Join(names, ",") != "get_current_time,memory" {
		t.Fatalf("ProactiveSpecs = %v, want get_current_time,memory", names)
	}
	for _, s := range got {
		if s.Name != "memory" {
			continue
		}
		props := s.Parameters["properties"].(map[string]any)
		ops := props["op"].(map[string]any)["enum"].([]string)
		if strings.Join(ops, ",") != "read,list,about,history" {
			t.Fatalf("proactive memory ops = %v, want read,list,about,history", ops)
		}
		if _, ok := props["type"]; ok {
			t.Fatalf("proactive memory schema kept write property: %v", props)
		}
	}
	if proactiveToolAllowed("skill", json.RawMessage(`{"op":"read","name":"story"}`)) {
		t.Fatal("proactive turn must reject skill tool calls")
	}
	if ProactiveSpecs(nil) != nil {
		t.Fatal("nil specs must stay nil")
	}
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

// 主动轮点名 compact 必须被硬拒（白名单先于 compact 特判）：模型绕过 schema
// 请求压缩时 Compactor.Compact 不被调用、不写摘要/session_state；普通轮照旧。
func TestProactiveTurnRejectsCompactToolCall(t *testing.T) {
	reg := tools.NewRegistry()
	llm := &stubLLM{script: []Response{
		toolCallResp(ToolCall{ID: "1", Name: CompactToolName, Arguments: json.RawMessage(`{}`)}),
		stopResp("done"),
	}}
	comp := &spyCompactor{}
	a := New(llm, reg, 8)
	a.Rec = &spyRecorder{}
	a.Compactor = comp
	hist, err := a.Run(WithProactiveTurn(context.Background()),
		[]Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if comp.compact != 0 || comp.offload != 0 || comp.backfill != 0 || comp.maintain != 0 {
		t.Fatalf("proactive compact tool call must not touch compactor, got %+v", comp)
	}
	foundReject := false
	for _, m := range hist {
		if m.Role == RoleTool && m.ToolCallID == "1" {
			if !m.IsError || !strings.Contains(m.Content, "not allowed in proactive turn") {
				t.Fatalf("compact call should be rejected as non-whitelisted, got %+v", m)
			}
			foundReject = true
		}
	}
	if !foundReject {
		t.Fatal("missing compact tool result in history")
	}

	// 普通轮：compact 特判照旧生效，Compactor.Compact 被调用一次。
	comp2 := &spyCompactor{}
	llm2 := &stubLLM{script: []Response{
		toolCallResp(ToolCall{ID: "1", Name: CompactToolName, Arguments: json.RawMessage(`{}`)}),
		stopResp("done"),
	}}
	a2 := New(llm2, reg, 8)
	a2.Compactor = comp2
	if _, err := a2.Run(context.Background(),
		[]Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if comp2.compact != 1 {
		t.Fatalf("normal turn compact call should still compact, compact=%d", comp2.compact)
	}
}

// 主动轮中间步（带 tool_calls）的 preamble 文本不落库：先输出"让我先看看
// 记忆。"再调工具，随后空输出或 LLM 失败时，任何 assistant 消息都不带可见
// 文本（后续 runner 才能按 silent 记账、不产生半句话）。
func TestProactiveTurnPreambleTextDroppedWhenEmptyOrFailed(t *testing.T) {
	preamble := func() Response {
		return Response{
			Message: Message{
				Role:    RoleAssistant,
				Content: "让我先看看记忆。",
				ToolCalls: []ToolCall{{ID: "1", Name: "get_current_time",
					Arguments: json.RawMessage(`{}`)}},
			},
			FinishReason: FinishReasonToolCalls,
		}
	}
	cases := []struct {
		name    string
		script  []Response
		wantErr bool
	}{
		{"empty_after_tool", []Response{preamble(), stopResp("")}, false},
		// 脚本耗尽模拟第二次 LLM 调用失败（stubLLM 返回错误）。
		{"failure_after_tool", []Response{preamble()}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran := 0
			reg := tools.NewRegistry(stubTool{
				spec: tools.Spec{Name: "get_current_time"}, ran: &ran, out: "2027-03-01 15:00",
			})
			rec := &spyRecorder{}
			a := New(&stubLLM{script: tc.script}, reg, 6)
			a.Rec = rec
			_, err := a.Run(WithProactiveTurn(context.Background()),
				[]Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}})
			if tc.wantErr && err == nil {
				t.Fatal("expected turn failure")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected turn failure: %v", err)
			}
			if ran != 1 {
				t.Fatalf("tool should have executed once, ran=%d", ran)
			}
			for _, m := range rec.msgs {
				if m.Role == RoleAssistant && strings.TrimSpace(m.Content) != "" {
					t.Fatalf("proactive preamble must not be persisted: %+v", rec.msgs)
				}
			}
		})
	}

	// 对照：主动轮最终消息（stop + 文本）仍然落库，只有中间步 preamble 被清掉。
	ran := 0
	reg := tools.NewRegistry(stubTool{
		spec: tools.Spec{Name: "get_current_time"}, ran: &ran, out: "2027-03-01 15:00",
	})
	rec := &spyRecorder{}
	a := New(&stubLLM{script: []Response{preamble(), stopResp("想问下你复查结果怎么样？")}}, reg, 6)
	a.Rec = rec
	if _, err := a.Run(WithProactiveTurn(context.Background()),
		[]Message{{Role: RoleUser, Kind: KindMessage, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, m := range rec.msgs {
		if m.Role == RoleAssistant && strings.TrimSpace(m.Content) != "" {
			texts = append(texts, m.Content)
		}
	}
	if len(texts) != 1 || texts[0] != "想问下你复查结果怎么样？" {
		t.Fatalf("only the final message should be visible, got %v", texts)
	}
}

// ---- issue #36 回归 ----

// streamStep 是一次 Chat 的流式脚本：先回调若干累积快照，再返回响应/错误。
type streamStep struct {
	partials []Partial
	resp     Response
	err      error
}

// streamLLM 在 Chat 内按步骤调用 onPartial（模拟真实适配器的流式回调），
// 并记录每次收到的回调是否非 nil。
type streamLLM struct {
	steps        []streamStep
	histories    [][]Message
	gotCallbacks []bool
	calls        int
}

func (s *streamLLM) Chat(_ context.Context, history []Message, _ []tools.Spec, onPartial func(Partial)) (Response, error) {
	s.histories = append(s.histories, append([]Message(nil), history...))
	s.gotCallbacks = append(s.gotCallbacks, onPartial != nil)
	step := s.steps[s.calls]
	s.calls++
	if onPartial != nil {
		for _, p := range step.partials {
			onPartial(p)
		}
	}
	return step.resp, step.err
}

// 主动轮成功前不广播任何文本/thinking delta：中间步 preamble 与思考都不
// 泄漏；只有在最终确认落库后才交付一条只含正文的快照，且 thinking 不落库。
func TestProactiveTurnSuppressesPartialUntilFinalSuccess(t *testing.T) {
	ran := 0
	reg := tools.NewRegistry(stubTool{
		spec: tools.Spec{Name: "get_current_time"}, ran: &ran, out: "2027-03-01 15:00",
	})
	llm := &streamLLM{steps: []streamStep{
		{
			partials: []Partial{{Thinking: "先看看记忆", Content: "让我先看看。"}},
			resp:     toolCallResp(ToolCall{ID: "1", Name: "get_current_time", Arguments: json.RawMessage(`{}`)}),
		},
		{
			partials: []Partial{{Thinking: "想好了", Content: "复查结果怎么样？"}},
			resp: Response{
				Message:      Message{Role: RoleAssistant, Content: "复查结果怎么样？", Thinking: "想好了"},
				FinishReason: FinishReasonStop,
			},
		},
	}}
	var got []Partial
	rec := &spyRecorder{}
	a := New(llm, reg, 6)
	a.Rec = rec
	a.OnPartial = func(p Partial) { got = append(got, p) }

	out, err := a.Run(WithProactiveTurn(context.Background()),
		[]Message{{Role: RoleUser, Kind: KindInject, Content: "<proactive_wake>"}})
	if err != nil {
		t.Fatal(err)
	}
	// LLM 两次调用都拿不到流式回调：成功前绝不能有任何 delta。
	for i, nonNil := range llm.gotCallbacks {
		if nonNil {
			t.Fatalf("proactive chat call %d got OnPartial callback; must be nil until final success", i)
		}
	}
	// 成功后只交付一条：正文、无 thinking。
	if len(got) != 1 || got[0].Content != "复查结果怎么样？" || got[0].Thinking != "" {
		t.Fatalf("proactive deltas = %+v, want single final content without thinking", got)
	}
	// 落库：thinking 不持久化，中间步 preamble 不落文本。
	for _, m := range rec.msgs {
		if m.Role == RoleAssistant && m.Thinking != "" {
			t.Fatalf("proactive assistant thinking must not be persisted: %+v", m)
		}
		if m.Role == RoleAssistant && strings.Contains(m.Content, "让我先看看") {
			t.Fatalf("proactive preamble leaked into records: %+v", m)
		}
	}
	if out[len(out)-1].Role != RoleAssistant || out[len(out)-1].Content != "复查结果怎么样？" {
		t.Fatalf("final assistant message missing: %+v", out)
	}

	// 普通用户轮不变：实时流式回调照旧（含 thinking），thinking 照常落库。
	nllm := &streamLLM{steps: []streamStep{{
		partials: []Partial{{Thinking: "想", Content: "你"}, {Thinking: "想", Content: "你好"}},
		resp: Response{
			Message:      Message{Role: RoleAssistant, Content: "你好", Thinking: "想"},
			FinishReason: FinishReasonStop,
		},
	}}}
	var ngot []Partial
	nrec := &spyRecorder{}
	a2 := New(nllm, tools.NewRegistry(), 4)
	a2.Rec = nrec
	a2.OnPartial = func(p Partial) { ngot = append(ngot, p) }
	if _, err := a2.Run(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if len(nllm.gotCallbacks) != 1 || !nllm.gotCallbacks[0] {
		t.Fatalf("normal turn must keep streaming callback, got %v", nllm.gotCallbacks)
	}
	if len(ngot) != 2 || ngot[0].Content != "你" || ngot[1].Thinking != "想" {
		t.Fatalf("normal stream deltas changed: %+v", ngot)
	}
	if len(nrec.msgs) == 0 || nrec.msgs[len(nrec.msgs)-1].Thinking != "想" {
		t.Fatalf("normal turn must persist thinking as before: %+v", nrec.msgs)
	}
}

// 主动轮失败/空输出/取消/畸形响应：无可见文本、无可见 thinking、不落任何
// assistant 行。
func TestProactiveTurnNoVisibleOutputOnFailurePaths(t *testing.T) {
	cases := []struct {
		name    string
		step    streamStep
		wantErr bool
	}{
		{
			name: "empty_output",
			step: streamStep{
				partials: []Partial{{Thinking: "想", Content: "半句话"}},
				resp:     stopResp("   "),
			},
		},
		{
			name:    "mid_stream_error",
			step:    streamStep{partials: []Partial{{Thinking: "想", Content: "半句"}}, err: &ProviderError{Err: errors.New("stream broken")}},
			wantErr: true,
		},
		{
			name: "malformed_tool_calls",
			step: streamStep{
				partials: []Partial{{Thinking: "想", Content: "半句"}},
				resp: Response{
					Message:      Message{Role: RoleAssistant, Content: "我要调工具", Thinking: "想"},
					FinishReason: FinishReasonToolCalls,
				},
			},
			wantErr: true,
		},
		{
			name: "abnormal_finish",
			step: streamStep{
				partials: []Partial{{Thinking: "想", Content: "半截"}},
				resp: Response{
					Message:      Message{Role: RoleAssistant, Content: "半截", Thinking: "想"},
					FinishReason: FinishReasonLength,
				},
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			llm := &streamLLM{steps: []streamStep{tc.step}}
			var got []Partial
			rec := &spyRecorder{}
			a := New(llm, tools.NewRegistry(), 4)
			a.Rec = rec
			a.OnPartial = func(p Partial) { got = append(got, p) }
			_, err := a.Run(WithProactiveTurn(context.Background()),
				[]Message{{Role: RoleUser, Kind: KindInject, Content: "<proactive_wake>"}})
			if tc.wantErr && err == nil {
				t.Fatal("expected turn failure")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 0 {
				t.Fatalf("failed proactive turn leaked visible deltas: %+v", got)
			}
			for _, m := range rec.msgs {
				if m.Role == RoleAssistant {
					t.Fatalf("failed proactive turn persisted assistant row: %+v", m)
				}
			}
		})
	}

	// 取消：模型无视取消仍返回文本，同样不得广播/落库。
	ctx, cancel := context.WithCancel(context.Background())
	llm := &cancelStreamLLM{cancel: cancel, content: "不该出现的消息"}
	var got []Partial
	rec := &spyRecorder{}
	a := New(llm, tools.NewRegistry(), 4)
	a.Rec = rec
	a.OnPartial = func(p Partial) { got = append(got, p) }
	_, err := a.Run(WithProactiveTurn(ctx),
		[]Message{{Role: RoleUser, Kind: KindInject, Content: "<proactive_wake>"}})
	var ie *InterruptedError
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v, want *InterruptedError", err)
	}
	if len(got) != 0 {
		t.Fatalf("cancelled proactive turn leaked deltas: %+v", got)
	}
	for _, m := range rec.msgs {
		if m.Role == RoleAssistant {
			t.Fatalf("cancelled proactive turn persisted assistant row: %+v", m)
		}
	}
}

type cancelStreamLLM struct {
	cancel  context.CancelFunc
	content string
}

func (c *cancelStreamLLM) Chat(_ context.Context, _ []Message, _ []tools.Spec, onPartial func(Partial)) (Response, error) {
	if onPartial != nil {
		onPartial(Partial{Content: c.content, Thinking: "想"})
	}
	c.cancel()
	return Response{
		Message:      Message{Role: RoleAssistant, Content: c.content, Thinking: "想"},
		FinishReason: FinishReasonStop,
	}, nil
}

// finish_reason=tool_calls 但 tool_calls 为空：必须在 push 之前拒绝，失败路径
// 不落任何带 content/thinking 的 assistant 行；异常 finish_reason 同样不落。
func TestToolCallsWithoutCallsRejectedBeforePush(t *testing.T) {
	for _, proactive := range []bool{false, true} {
		name := "normal"
		if proactive {
			name = "proactive"
		}
		t.Run(name, func(t *testing.T) {
			reg := tools.NewRegistry()
			llm := &stubLLM{script: []Response{{
				Message:      Message{Role: RoleAssistant, Content: "我要调工具", Thinking: "想"},
				FinishReason: FinishReasonToolCalls,
			}}}
			rec := &spyRecorder{}
			a := New(llm, reg, 4)
			a.Rec = rec
			var got []Partial
			a.OnPartial = func(p Partial) { got = append(got, p) }
			ctx := context.Background()
			if proactive {
				ctx = WithProactiveTurn(ctx)
			}
			hist, err := a.Run(ctx, []Message{{Role: RoleUser, Content: "hi"}})
			if err == nil || !strings.Contains(err.Error(), "no tool calls") {
				t.Fatalf("err = %v, want missing-tool-calls rejection", err)
			}
			if hist != nil {
				t.Fatalf("fatal error must return nil history, got %+v", hist)
			}
			if len(rec.msgs) != 0 {
				t.Fatalf("rejected response must not persist any row: %+v", rec.msgs)
			}
			if proactive && len(got) != 0 {
				t.Fatalf("malformed proactive turn leaked deltas: %+v", got)
			}
		})
	}

	// 普通轮异常 finish_reason（length/content_filter）：失败路径不落库。
	llm := &stubLLM{script: []Response{{
		Message:      Message{Role: RoleAssistant, Content: "被截断的半句", Thinking: "想"},
		FinishReason: FinishReasonLength,
	}}}
	rec := &spyRecorder{}
	a := New(llm, tools.NewRegistry(), 4)
	a.Rec = rec
	if _, err := a.Run(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}); err == nil {
		t.Fatal("abnormal finish must fail the turn")
	}
	if len(rec.msgs) != 0 {
		t.Fatalf("abnormal finish must not persist assistant content: %+v", rec.msgs)
	}
}
