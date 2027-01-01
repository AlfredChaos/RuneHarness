package agent

import (
	"context"
	"encoding/json"
	"slices"

	"runeharness/internal/tools"
)

// proactiveKey 标记主动唤醒轮（由 runner.TurnInput.Proactive 注入 ctx）。
type proactiveKey struct{}

// WithProactiveTurn 把 ctx 标记为主动唤醒轮：agent 层据此把工具面收窄到
// 只读白名单，并让空输出/异常终止不落库（不产生任何用户可见消息）。
func WithProactiveTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, proactiveKey{}, true)
}

// IsProactiveTurn 报告 ctx 是否是主动唤醒轮。
func IsProactiveTurn(ctx context.Context) bool {
	v, _ := ctx.Value(proactiveKey{}).(bool)
	return v
}

// ProactiveTools 是主动轮暴露给模型并允许执行的工具白名单（全部只读）。
// 主动轮不能建 cron、写记忆、跑命令、读文件或给自己续排程。
var ProactiveTools = []string{"get_current_time", "memory"}

// proactiveMemoryReadOps 是 memory 工具在主动轮允许的只读 op。
var proactiveMemoryReadOps = map[string]bool{
	"read": true, "list": true, "about": true, "history": true,
}

// proactiveToolAllowed 判定一次调用是否在白名单内；memory 另验 op 只读——
// 即使注册了带写能力的 memory 工具，主动轮的 save/forget/revert 也被拒。
func proactiveToolAllowed(name string, args json.RawMessage) bool {
	if name == "get_current_time" {
		return true
	}
	if name != "memory" {
		return false
	}
	var a struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return false
	}
	return proactiveMemoryReadOps[a.Op]
}

// proactiveSpecs 只保留白名单工具的 schema：主动轮请求里模型看不到其它工具。
func proactiveSpecs(specs []tools.Spec) []tools.Spec {
	if specs == nil {
		return nil // 循环熔断已收口工具面：保持 nil，不额外放开
	}
	out := make([]tools.Spec, 0, len(ProactiveTools))
	for _, s := range specs {
		if slices.Contains(ProactiveTools, s.Name) {
			out = append(out, s)
		}
	}
	return out
}
