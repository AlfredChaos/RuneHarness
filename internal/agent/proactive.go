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

// proactiveMemoryReadOpsList 是 memory 工具在主动轮允许的只读 op（顺序与
// internal/memory 的 readOps 一致）；schema 枚举与运行时守卫共用同一份。
var proactiveMemoryReadOpsList = []string{"read", "list", "about", "history"}

// proactiveMemoryReadOps 是 memory 工具在主动轮允许的只读 op。
var proactiveMemoryReadOps = map[string]bool{
	"read": true, "list": true, "about": true, "history": true,
}

// proactiveMemoryProps 是主动轮 memory schema 保留的参数名：只读 op 用到
// 的四个；propose/forget/save/revert 的属性（type/body/confirm/log_id/…）
// 全部不进主动轮 schema。
var proactiveMemoryProps = []string{"op", "name", "entity", "offset"}

const proactiveMemoryDesc = "Read long-term memory (read-only). Ops: read (fetch body by name, " +
	"at most 4,096 chars per call; page with offset when longer), list (index), about " +
	"(memories about an entity), history (change log for one memory). On a read miss, " +
	"trust the index and do not guess. Never store secrets, tokens or credentials."

// proactiveToolAllowed 判定一次调用是否在白名单内；memory 另验 op 只读——
// 即使模型绕过 schema 点名 propose/forget/save/revert，也会被硬拒。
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

// ProactiveSpecs 把工具清单收窄为主动唤醒轮可见的集合：get_current_time
// 原样保留；memory 显式重建为只读 schema（op 枚举裁到 read/list/about/
// history，去掉写/propose 属性）；其它工具全部剔除。specs == nil（循环熔断
// 已收口工具面）时保持 nil，不额外放开。
func ProactiveSpecs(specs []tools.Spec) []tools.Spec {
	if specs == nil {
		return nil
	}
	out := make([]tools.Spec, 0, len(ProactiveTools))
	for _, s := range specs {
		switch s.Name {
		case "get_current_time":
			out = append(out, s)
		case "memory":
			out = append(out, narrowMemorySpec(s))
		}
	}
	return out
}

// narrowMemorySpec 显式构造只读 memory schema：不依赖注册的是 ReadTool 还是
// ChatTool（#30 起 runebot 注册的 ChatTool 暴露 propose/forget）。
func narrowMemorySpec(s tools.Spec) tools.Spec {
	props := map[string]any{}
	if orig, ok := s.Parameters["properties"].(map[string]any); ok {
		for _, k := range proactiveMemoryProps {
			if v, ok := orig[k]; ok {
				props[k] = v
			}
		}
	}
	opProp, ok := props["op"].(map[string]any)
	if !ok {
		opProp = map[string]any{}
	} else {
		clone := make(map[string]any, len(opProp))
		for k, v := range opProp {
			clone[k] = v
		}
		opProp = clone
	}
	opProp["type"] = "string"
	opProp["enum"] = slices.Clone(proactiveMemoryReadOpsList)
	props["op"] = opProp
	return tools.Spec{
		Name:        "memory",
		Description: proactiveMemoryDesc,
		Parameters: map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []string{"op"},
		},
	}
}
