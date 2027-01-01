package compact

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"runeharness/internal/agent"
	"runeharness/internal/session"
	"runeharness/internal/tools"
)

// 每轮工具结果治理数值（提案 v2 §2.4 第 1 档 / issue #17）。
const (
	offloadMin    = 1_000 // 预算卸载的最小结果：不足 1K 换成索引也省不了多少
	taskKeep      = 8_000 // ≤8K 的 task 结果不卸载：子任务的浓缩结论不可重建
	argsThreshold = 2_000 // tool_calls 参数里超过 2K 的字符串字段换成索引
	taskToolName  = "task"
)

const (
	offloadedPrefix = "[tool result offloaded: "
	argsPrefix      = "<offloaded "
	clearedPrefix   = "[tool result cleared: "
)

// offloadStats 是一次每轮工具结果治理的流水，写进每轮总账。
type offloadStats struct {
	// Changed 表示本轮写了 view_clear（视图已变）。调用方必须采用 offload
	// 返回的 next，不能按 Saved > 0 判断：短过期结果换成更长的索引时
	// Saved ≤ 0，但落库的 view_clear 已经生效。
	Changed   bool
	Saved     int      // 估算省下的 token（可为负）
	Offloaded []string // 落 blob 换索引的结果（"callID:tool"）
	Cleared   []string // 直接清除的结果（"callID:tool"，重复且无信息损失）
}

// action 是每个工具结果在本轮治理里的处置。
type action int

const (
	actNone action = iota
	actOffload
	actClear
)

// offload 每轮工具结果治理（提案 §2.4 第 1 档；每轮都会跑、不等压缩线）：
//   - 覆盖整个视图（含 tail），不再只卸中段；
//   - 最近 keepTurns 个用户轮保留原文（3–5 轮）；
//   - 工具结果总预算 toolBudget tokens（20–30K）：从最新往回累，超预算的
//     旧结果落 blob + 索引；
//   - 被较新的同键调用（同路径读、同命令）取代的旧结果无论大小都卸载；
//   - 与较新同键结果逐字节相同的重复结果直接清除（不写 blob）；
//   - 豁免只有不可重建的 task 结论（≤8K）与 compact 工具结果；memory read
//     可重读，按普通结果处理；
//   - 参数 >2K 的旧 tool_calls 同样换索引（受保护的最近轮保持原文）。
//
// 有变化时写一条 view_clear 控制行，返回新视图与治理流水。
func (c *Compactor) offload(ctx context.Context, view []agent.Message) ([]agent.Message, offloadStats, error) {
	var stats offloadStats
	// 结果与调用按位置配对（tool_call id 跨轮可能重复，不能当唯一键）。
	resultCall := make([]agent.ToolCall, len(view))
	pending := map[string]agent.ToolCall{}
	for j, m := range view {
		switch m.Role {
		case agent.RoleAssistant:
			for _, tc := range m.ToolCalls {
				pending[tc.ID] = tc
			}
		case agent.RoleTool:
			if tc, ok := pending[m.ToolCallID]; ok {
				resultCall[j] = tc
				delete(pending, m.ToolCallID)
			}
		}
	}
	// 过期判定：同一键（read_file / list_dir 的路径、run_command 的命令串）
	// 在视图后面再次出现，较早的结果就被取代了。较新的可能在尾部，不影响判定。
	newer := map[int]int{}        // 较旧结果下标 → 较新结果下标
	lastByKey := map[string]int{} // 键 → 最新结果下标
	for j := len(view) - 1; j >= 0; j-- {
		if view[j].Role != agent.RoleTool {
			continue
		}
		key := staleKey(resultCall[j])
		if key == "" {
			continue
		}
		if k, ok := lastByKey[key]; ok {
			newer[j] = k
		} else {
			lastByKey[key] = j
		}
	}

	protectFrom := protectedFrom(view, c.cfg.keepTurns())
	protect := func(j int) bool { return protectFrom >= 0 && j >= protectFrom }

	// 第 1 步：从最新往回算预算，决定每条工具结果的处置。
	plans := map[int]action{}
	supersededBy := map[int]int{} // 下标 → 取代它的较新结果下标
	budget := c.cfg.toolBudget()
	acc := 0
	for j := len(view) - 1; j >= 0; j-- {
		m := view[j]
		if m.Role != agent.RoleTool || m.ID == 0 {
			continue
		}
		tool := resultCall[j].Name
		if strings.HasPrefix(m.Content, offloadedPrefix) || tool == agent.CompactToolName {
			continue
		}
		if tool == taskToolName && len(m.Content) <= taskKeep {
			continue // 不可重建的子任务结论：豁免
		}
		acc += TextTokens(m.Content)
		if k, ok := newer[j]; ok {
			// 被较新同键结果覆盖：无论大小都处理；内容逐字节相同则直接清除。
			if view[k].Content == m.Content {
				plans[j], supersededBy[j] = actClear, k
			} else {
				plans[j], supersededBy[j] = actOffload, k
			}
			continue
		}
		if protect(j) {
			continue // 最近 keepTurns 轮保留原文
		}
		if acc > budget && len(m.Content) >= offloadMin {
			plans[j] = actOffload
		}
	}

	out := slices.Clone(view)
	meta := session.ViewClearMeta{Results: map[int64]string{}, Args: map[int64][]agent.ToolCall{}}
	// 第 2 步：按视图顺序执行处置，view_clear 的键序因此稳定。
	for j := range view {
		act, ok := plans[j]
		if !ok {
			continue
		}
		m := out[j]
		tool := resultCall[j].Name
		if tool == "" {
			tool = "tool"
		}
		label := m.ToolCallID + ":" + tool
		newerID := ""
		if k, ok := supersededBy[j]; ok {
			newerID = view[k].ToolCallID
		}
		switch act {
		case actClear:
			idx := fmt.Sprintf("%sduplicate of %s]", clearedPrefix, newerID)
			if len(idx) >= len(m.Content) {
				// 索引比原结果还长：退回卸载，至少保留可读指针。
				act = actOffload
				break
			}
			stats.Saved += TextTokens(m.Content) - TextTokens(idx)
			out[j].Content = idx
			meta.Results[m.ID] = idx
			stats.Cleared = append(stats.Cleared, label)
			continue
		}
		if act == actOffload {
			idx, err := c.offloadResult(ctx, m, tool, newerID)
			if err != nil {
				return nil, stats, err
			}
			if idx == "" {
				continue
			}
			stats.Saved += TextTokens(m.Content) - TextTokens(idx)
			out[j].Content = idx
			meta.Results[m.ID] = idx
			stats.Offloaded = append(stats.Offloaded, label)
		}
	}
	// 第 3 步：旧 tool_calls 的超长参数换索引（受保护的最近轮保持原文）。
	for j := range view {
		m := out[j]
		if m.Role != agent.RoleAssistant || m.ID == 0 || len(m.ToolCalls) == 0 || protect(j) {
			continue
		}
		tcs, changed, err := c.offloadArgs(ctx, m.ToolCalls)
		if err != nil {
			return nil, stats, err
		}
		if changed {
			stats.Saved += Rough([]agent.Message{{ToolCalls: m.ToolCalls}}) - Rough([]agent.Message{{ToolCalls: tcs}})
			out[j].ToolCalls = tcs
			meta.Args[m.ID] = tcs
		}
	}
	if len(meta.Results) == 0 && len(meta.Args) == 0 {
		return view, offloadStats{}, nil
	}
	stats.Changed = true
	row, err := session.ControlRow(agent.KindViewClear, meta)
	if err != nil {
		return nil, stats, err
	}
	if _, err := c.store.Append(ctx, row); err != nil {
		return nil, stats, fmt.Errorf("record view_clear: %w", err)
	}
	return out, stats, nil
}

// protectedFrom 返回最近 keep 个带工具调用的 assistant 轮（调用组）里第一组的
// 下标；之后的消息（含该组的结果）保留原文。没有工具调用组时返回 -1（没有
// 可保护区间）。按调用组而不是用户轮计数：单轮内多次工具调用（工具风暴）同样
// 受总预算约束，只保留最近 keep 组原文。
func protectedFrom(view []agent.Message, keep int) int {
	var groups []int
	for i, m := range view {
		if m.Role == agent.RoleAssistant && len(m.ToolCalls) > 0 {
			groups = append(groups, i)
		}
	}
	if len(groups) == 0 {
		return -1
	}
	if len(groups) > keep {
		groups = groups[len(groups)-keep:]
	}
	return groups[0]
}

// offloadResult 返回一条工具结果卸载后的索引；不需要卸载时返回 ""。
// 已落过 blob 指针（<persisted-output>）的结果复用原 ref，只换更短的索引。
func (c *Compactor) offloadResult(ctx context.Context, m agent.Message, tool, newerID string) (string, error) {
	if strings.HasPrefix(m.Content, offloadedPrefix) {
		return "", nil
	}
	ref := existingRef(m.Content)
	if ref == "" {
		var err error
		if ref, err = newRef("res"); err != nil {
			return "", err
		}
		idx := renderOffloadedIndex(tool, len(m.Content), ref, newerID)
		if newerID == "" && len(idx) >= len(m.Content) {
			return "", nil // 索引不比原文短：不写 blob
		}
		if err := c.store.AppendBlob(ctx, ref, m.Content); err != nil {
			return "", fmt.Errorf("offload %s result: %w", tool, err)
		}
		return idx, nil
	}
	if tool == "" {
		tool = "tool"
	}
	return renderOffloadedIndex(tool, len(m.Content), ref, newerID), nil
}

// renderOffloadedIndex 渲染卸载索引文本：工具名、大小、blob 指针、过期标记。
func renderOffloadedIndex(tool string, size int, ref, newerID string) string {
	if tool == "" {
		tool = "tool"
	}
	idx := fmt.Sprintf("%s%s, %s; read with read_file %s%s", offloadedPrefix, tool,
		FormatSize(size), tools.BlobScheme, ref)
	if newerID != "" {
		idx += "; superseded by later call " + newerID
	}
	return idx + "]"
}

// offloadArgs 把一批 tool_calls 里超过 2K 的顶层字符串参数换成索引；参数原文
// 整段落 blob。字段名与 JSON 结构不变，参数仍是合法 JSON，tool_call id 不变。
func (c *Compactor) offloadArgs(ctx context.Context, calls []agent.ToolCall) ([]agent.ToolCall, bool, error) {
	out := slices.Clone(calls)
	changed := false
	for k, tc := range calls {
		var fields map[string]any
		if json.Unmarshal(tc.Arguments, &fields) != nil {
			continue
		}
		var big []string
		for name, v := range fields {
			if s, ok := v.(string); ok && len(s) > argsThreshold && !strings.HasPrefix(s, argsPrefix) {
				big = append(big, name)
			}
		}
		if len(big) == 0 {
			continue
		}
		ref, err := newRef("args")
		if err != nil {
			return nil, false, err
		}
		if err := c.store.AppendBlob(ctx, ref, string(tc.Arguments)); err != nil {
			return nil, false, fmt.Errorf("offload %s arguments: %w", tc.Name, err)
		}
		for _, name := range big {
			fields[name] = fmt.Sprintf("%s%s: %s%s>", argsPrefix, FormatSize(len(fields[name].(string))), tools.BlobScheme, ref)
		}
		b, err := json.Marshal(fields)
		if err != nil {
			return nil, false, fmt.Errorf("marshal offloaded arguments: %w", err)
		}
		out[k].Arguments = b
		changed = true
	}
	return out, changed, nil
}

// OffloadArgs 是源头第 0 档的参数截断入口（agent.Compactor）：超过 2K 的
// 顶层字符串参数落 blob、原位换索引；无变化时原样返回。
func (c *Compactor) OffloadArgs(ctx context.Context, calls []agent.ToolCall) ([]agent.ToolCall, error) {
	out, changed, err := c.offloadArgs(ctx, calls)
	if err != nil || !changed {
		return calls, err
	}
	return out, nil
}

// staleKey 返回判定"被较新调用取代"的键；不参与过期判定的工具返回 ""。
func staleKey(tc agent.ToolCall) string {
	var args struct {
		Path    string `json:"path"`
		Command string `json:"command"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
		Op      string `json:"op"`
		Name    string `json:"name"`
	}
	if json.Unmarshal(tc.Arguments, &args) != nil {
		return ""
	}
	switch {
	case tc.Name == "read_file" && args.Path != "":
		// 同一路径、同一范围才算取代：读另一页不让前一页过期。
		return fmt.Sprintf("read_file\x00%s\x00%d\x00%d", args.Path, args.Offset, args.Limit)
	case tc.Name == "list_dir":
		return "list_dir\x00" + args.Path
	case tc.Name == "run_command" && args.Command != "":
		return "run_command\x00" + args.Command
	case tc.Name == "memory" && args.Op == "read" && args.Name != "":
		// memory read 可重读：同一名字再读一次，旧结果即被取代。
		return "memory\x00read\x00" + args.Name
	}
	return ""
}

// existingRef 从 spill 指针里取出已有的 blob ref；不是指针形态时返回 ""。
func existingRef(content string) string {
	if !strings.HasPrefix(content, "<persisted-output ") {
		return ""
	}
	_, rest, ok := strings.Cut(content, `src="`+tools.BlobScheme)
	if !ok {
		return ""
	}
	ref, _, _ := strings.Cut(rest, `"`)
	return ref
}
