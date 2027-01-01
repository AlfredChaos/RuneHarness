package wake

import (
	"context"
	"strings"
	"testing"
	"time"

	"runeharness/internal/agent"
)

func TestGateDecideGoAndSkip(t *testing.T) {
	llm := &scriptedLLM{}
	g := &Gate{LLM: llm}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	it := Intent{
		ID: "i1", Reason: "想问问复查结果", Evidence: "她说今天去复查",
		NotBefore: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	in := GateInput{
		Rules: "规则：不要连续追问。\nmemory-index: bond-alice — 关系",
		Messages: []agent.Message{
			{Role: agent.RoleUser, Content: "我去复查了", CreatedAt: now.Add(-3 * time.Hour).UnixMilli()},
			{Role: agent.RoleAssistant, Content: "路上小心", CreatedAt: now.Add(-3 * time.Hour).UnixMilli()},
		},
		Intent: it, Now: now, TZ: "Asia/Shanghai",
	}

	llm.push(replyText(`{"go":true,"why":"复查应该有结果了","angle":"问问情况"}`,
		&agent.Usage{Prompt: 500, Completion: 40}), nil)
	dec, err := g.Decide(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Go || dec.Why != "复查应该有结果了" || dec.Angle != "问问情况" {
		t.Fatalf("decision = %+v", dec)
	}
	if dec.Tokens != 540 {
		t.Fatalf("tokens = %d, want 540", dec.Tokens)
	}
	if dec.Latency <= 0 {
		t.Fatalf("latency should be positive: %s", dec.Latency)
	}
	// gate 调用不带工具
	if names := llm.specsAt(0); len(names) != 0 {
		t.Fatalf("gate must not expose tools, got %v", names)
	}
	// 请求里带规则/候选/最近消息
	hist := llm.historyAt(0)
	if len(hist) != 2 || hist[1].Role != agent.RoleUser {
		t.Fatalf("gate history = %+v", hist)
	}
	for _, want := range []string{"不要连续追问", "想问问复查结果", "她说今天去复查", "我去复查了", "2027-03-01 15:00"} {
		if !strings.Contains(hist[1].Content, want) {
			t.Errorf("gate prompt missing %q", want)
		}
	}

	// SKIP（带 ```json 围栏也容忍）
	llm.push(replyText("```json\n{\"go\":false,\"why\":\"刚聊完，别打扰\",\"angle\":\"\"}\n```", nil), nil)
	dec, err = g.Decide(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Go || dec.Why != "刚聊完，别打扰" {
		t.Fatalf("skip decision = %+v", dec)
	}
}

func TestGateTruncatesAndEscapesInputs(t *testing.T) {
	llm := &scriptedLLM{}
	llm.push(replyText(`{"go":false,"why":"x","angle":""}`, nil), nil)
	g := &Gate{LLM: llm}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	long := strings.Repeat("长", 1000)
	in := GateInput{
		Rules:    strings.Repeat("规", 5000),
		Messages: []agent.Message{{Role: agent.RoleUser, Content: long}},
		Intent:   Intent{ID: "i1", Reason: "r", NotBefore: now, ExpiresAt: now.Add(time.Hour)},
		Now:      now, TZ: "Asia/Shanghai",
	}
	if _, err := g.Decide(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	body := llm.historyAt(0)[1].Content
	if strings.Contains(body, long) {
		t.Fatal("long message must be truncated before reaching gate")
	}
	if len([]rune(body)) > 5000 {
		t.Fatalf("gate prompt too large: %d runes", len([]rune(body)))
	}
	if !strings.Contains(body, "长…") || !strings.Contains(body, "规…") {
		t.Fatal("truncated content should keep prefix with ellipsis")
	}
}

func TestGateErrorsOnBadOutputOrLLMFailure(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	in := GateInput{
		Intent: Intent{ID: "i1", Reason: "r", NotBefore: now, ExpiresAt: now.Add(time.Hour)},
		Now:    now, TZ: "Asia/Shanghai",
	}
	// 不可解析
	llm := &scriptedLLM{}
	llm.push(replyText("我觉得可以吧", nil), nil)
	if _, err := (&Gate{LLM: llm}).Decide(context.Background(), in); err == nil {
		t.Fatal("unparsable gate output must error (caller treats as SKIP)")
	}
	// LLM 调用失败
	llm2 := &scriptedLLM{}
	llm2.push(agent.Response{}, errTestLLM)
	if _, err := (&Gate{LLM: llm2}).Decide(context.Background(), in); err == nil {
		t.Fatal("gate llm error must return error")
	}
	// 缺 LLM
	if _, err := (&Gate{}).Decide(context.Background(), in); err == nil {
		t.Fatal("nil llm must error")
	}
}

var errTestLLM = &testError{"scripted failure"}

type testError struct{ s string }

func (e *testError) Error() string { return e.s }
