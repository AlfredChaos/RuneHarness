package compact

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"

	"runeharness/internal/agent"
)

// Ledger 是一轮请求前上下文视图的总账（提案 v2 §2.4 口径，issue #17）：
// system / memory / history / tool / total 是 token 估算，dropped / read /
// offloaded 是本轮发生的事实清单。每次 Maintain 记一条（每轮总账）。
type Ledger struct {
	System    int      `json:"system"`    // system 正文（不含记忆块）估算 token
	Memory    int      `json:"memory"`    // system 里的 <memory> 常驻正文 + 索引
	History   int      `json:"history"`   // 非 system、非工具消息（user/assistant/摘要）
	Tool      int      `json:"tool"`      // 工具结果消息
	Total     int      `json:"total"`     // Estimate 口径总量（含工具清单开销与余量）
	Dropped   []string `json:"dropped"`   // 本轮清除的工具结果 + 记忆注入被预算丢弃的条目名
	Read      []string `json:"read"`      // 本轮 memory 工具读过的操作/名字（read:x）
	Offloaded []string `json:"offloaded"` // 本轮卸载到 blob 的工具结果（callID:tool）
}

// String 输出单行 JSON，日志与回放核对共用。
func (l Ledger) String() string {
	b, _ := json.Marshal(l)
	return string(b)
}

// BuildLedger 计算视图的上下文总账。stats 是本次卸载/清除的流水（可为零值）。
func (c *Compactor) BuildLedger(ctx context.Context, view []agent.Message, stats offloadStats) Ledger {
	l := Ledger{
		Dropped:   []string{},
		Read:      memoryReads(view),
		Offloaded: append([]string{}, stats.Offloaded...),
	}
	for _, m := range view {
		switch m.Role {
		case agent.RoleSystem:
			sys, mem := splitSystemMemory(m.Content)
			l.System += sys
			l.Memory += mem
		case agent.RoleTool:
			l.Tool += Rough([]agent.Message{m})
		default:
			l.History += Rough([]agent.Message{m})
		}
	}
	l.Dropped = append(l.Dropped, stats.Cleared...)
	if c.cfg.DroppedMemory != nil {
		l.Dropped = append(l.Dropped, c.cfg.DroppedMemory(ctx)...)
	}
	l.Total = Estimate(view, c.cfg.Overhead)
	return l
}

// splitSystemMemory 把 system 正文切成 (非记忆 token, 记忆块 token)。
// 只认真正的记忆块起点：行首的 `<memory ` 常驻块或 `<memory-index ` 索引块
// （BuildBot 把 MemoryBody 原样拼在 system 末尾，Render 的输出从行首标签开始）。
// 记忆说明段（MemoryGuide）在 MemoryBody 之前、正文里行内提到
// `<memory-index>/<memory>` 字面量，那属于 system 而不算记忆块。
func splitSystemMemory(content string) (sys, mem int) {
	i := -1
	for start := 0; start < len(content); {
		line := content[start:]
		if end := strings.IndexByte(line, '\n'); end >= 0 {
			line = line[:end]
		}
		if strings.HasPrefix(line, "<memory ") || line == "<memory>" ||
			strings.HasPrefix(line, "<memory-index ") || line == "<memory-index>" {
			i = start
			break
		}
		if end := strings.IndexByte(content[start:], '\n'); end >= 0 {
			start += end + 1
		} else {
			break
		}
	}
	if i < 0 {
		return TextTokens(content), 0
	}
	return TextTokens(content[:i]), TextTokens(content[i:])
}

// memoryReads 返回本轮通过 memory 工具读过的操作/名字（"read:<name>"），
// 供总账 read=[…] 与回放。扫描最后一个真实用户轮以来的工具调用。
func memoryReads(view []agent.Message) []string {
	start := 0
	for i := len(view) - 1; i >= 0; i-- {
		if realUser(view[i]) {
			start = i
			break
		}
	}
	out := []string{}
	for _, m := range view[start:] {
		if m.Role != agent.RoleAssistant {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.Name != "memory" {
				continue
			}
			var a struct {
				Op   string `json:"op"`
				Name string `json:"name"`
			}
			if json.Unmarshal(tc.Arguments, &a) != nil || a.Op == "" {
				continue
			}
			key := a.Op
			if a.Name != "" {
				key += ":" + a.Name
			}
			if !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
	}
	return out
}

// logLedger 每轮记录一次总账日志（TUI 与 runebot 共用；runebot 落 ~/.rune/rune.log）。
func (c *Compactor) logLedger(ctx context.Context, view []agent.Message, stats offloadStats) Ledger {
	l := c.BuildLedger(ctx, view, stats)
	slog.Info("context ledger", "session", sessionOf(ctx),
		"system", l.System, "memory", l.Memory, "history", l.History, "tool", l.Tool,
		"total", l.Total, "dropped", l.Dropped, "read", l.Read, "offloaded", l.Offloaded,
		"ledger", l.String())
	return l
}
