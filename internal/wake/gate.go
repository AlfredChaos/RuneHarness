package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/tools"
)

// GateInput 是便宜 gate 的全部输入：规则摘要（含记忆索引）+ 最近消息截断 +
// 候选/证据。所有截断在组装前完成，保证 gate 请求小而便宜。
type GateInput struct {
	Rules    string          // 记忆规则摘要（L0/L1 边界 + L2 索引），已截断
	Messages []agent.Message // 最近若干条消息，发送前逐条截断
	Intent   Intent
	Now      time.Time
	TZ       string
}

// GateDecision 是一次 gate 判定。
type GateDecision struct {
	Go      bool
	Why     string
	Angle   string
	Tokens  int
	Latency time.Duration
}

// Gate 是便宜 side-query：无工具、小上下文，只回答"现在说不说"。
// 任何异常（调用失败、输出不可解析）都返回 error，由调用方按 SKIP 处理
// （宁可不说）。
type Gate struct {
	LLM     agent.LLM
	Timeout time.Duration
}

const (
	gateTimeoutDefault = 45 * time.Second
	gateMaxRunes       = 200  // 写进审计的 why/angle 截断长度
	gateRulesRunes     = 3000 // 规则摘要上限
	gateMsgRunes       = 300  // 单条消息截断
	gateMaxMessages    = 12   // 最近消息条数上限
)

const gateSystemPrompt = `你是对话时机评估器（gate）。根据材料判断"现在"是否适合让陪伴角色主动给用户发一条消息。
只输出一个 JSON 对象，不要解释、不要 markdown 代码块：
{"go": true 或 false, "why": "一句话理由", "angle": "若 go 为 true，建议的开口角度（一句话，可空）"}

判断标准：
- 只有材料里存在明确理由/证据、且现在开口自然、不打扰时才 go=true。
- 拿不准、证据不足、理由牵强、用户可能正在忙或刚聊完 → go=false（沉默优于打扰）。
- 不要因为"到点了"就放行；不要编造材料里没有的事实。
- 遵守材料里的边界规则（称呼、话题禁区、不连续追问等）。`

// Decide 调用 LLM 做一次 gate 判定。specs=nil（无工具）。
func (g *Gate) Decide(ctx context.Context, in GateInput) (GateDecision, error) {
	if g.LLM == nil {
		return GateDecision{}, errors.New("wake gate: no llm configured")
	}
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = gateTimeoutDefault
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: gateSystemPrompt},
		{Role: agent.RoleUser, Content: gateUserContent(in)},
	}
	started := time.Now()
	resp, err := g.LLM.Chat(callCtx, msgs, nil, nil)
	lat := time.Since(started)
	if err != nil {
		return GateDecision{Latency: lat}, err
	}
	dec, err := parseGateResponse(resp.Message.Content)
	if err != nil {
		return GateDecision{Latency: lat}, err
	}
	dec.Latency = lat
	if u := resp.Message.Usage; u != nil {
		dec.Tokens = u.Prompt + u.Completion
	}
	return dec, nil
}

// gateUserContent 组装 gate 的 user 消息：候选在最后，规则在前，
// 所有来自对话/记忆的文本都过 XML 转义，防块被截断。
func gateUserContent(in GateInput) string {
	var b strings.Builder
	b.WriteString("<rules>\n")
	if in.Rules == "" {
		b.WriteString("(none)")
	} else {
		b.WriteString(tools.EscapeXML(clipRunes(in.Rules, gateRulesRunes)))
	}
	b.WriteString("\n</rules>\n\n<recent_messages>\n")
	if len(in.Messages) == 0 {
		b.WriteString("(none)")
	} else {
		loc := locationOf(in.TZ)
		for _, m := range in.Messages {
			content := strings.TrimSpace(m.Content)
			if content == "" || m.Role == agent.RoleTool || m.Role == agent.RoleSystem {
				continue
			}
			who := "用户"
			if m.Role == agent.RoleAssistant {
				who = "熊"
			}
			stamp := ""
			if m.CreatedAt > 0 {
				stamp = time.UnixMilli(m.CreatedAt).In(loc).Format("01-02 15:04") + " "
			}
			fmt.Fprintf(&b, "[%s%s] %s\n", stamp, who, tools.EscapeXML(clipRunes(content, gateMsgRunes)))
		}
	}
	b.WriteString("</recent_messages>\n\n<candidate>\n")
	fmt.Fprintf(&b, "not_before: %s\nexpires_at: %s\nreason: %s\n",
		in.Intent.NotBefore.In(locationOf(in.TZ)).Format("2006-01-02 15:04"),
		in.Intent.ExpiresAt.In(locationOf(in.TZ)).Format("2006-01-02 15:04"),
		tools.EscapeXML(clipRunes(in.Intent.Reason, gateMaxRunes)))
	if in.Intent.Evidence != "" {
		fmt.Fprintf(&b, "evidence: %s\n", tools.EscapeXML(clipRunes(in.Intent.Evidence, gateMsgRunes)))
	}
	fmt.Fprintf(&b, "</candidate>\n\n<now>%s（%s）</now>",
		in.Now.In(locationOf(in.TZ)).Format("2006-01-02 15:04"), in.TZ)
	return b.String()
}

// parseGateResponse 从模型输出里取出 JSON 决策；容忍 ```json 围栏与前后废话。
func parseGateResponse(out string) (GateDecision, error) {
	s := strings.TrimSpace(out)
	if i := strings.Index(s, "{"); i >= 0 {
		if j := strings.LastIndex(s, "}"); j > i {
			s = s[i : j+1]
		}
	}
	var raw struct {
		Go    bool   `json:"go"`
		Why   string `json:"why"`
		Angle string `json:"angle"`
	}
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return GateDecision{}, fmt.Errorf("wake gate: unparsable output: %w", err)
	}
	return GateDecision{
		Go:    raw.Go,
		Why:   clipRunes(strings.TrimSpace(raw.Why), gateMaxRunes),
		Angle: clipRunes(strings.TrimSpace(raw.Angle), gateMaxRunes),
	}, nil
}

// clipRunes 按字符截断（UTF-8 安全）。
func clipRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
