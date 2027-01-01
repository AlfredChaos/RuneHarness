package memory

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
)

// FlushMaxChars 是压缩前记忆 flush 的输入上限（字 = rune，提案 v2 §2.4）。
const FlushMaxChars = 8_000

// Flush 把即将被摘要压缩掉的事件同步消化为长期记忆（压缩前 flush）：
//   - 输入按 renderRows 渲染后截到 8,000 字；
//   - 复用 dream 的提取提示、解析、校验（自动路径禁 delete）与落库管线；
//   - 不推进 dream 游标：flush 只做摘要前保险，欠账仍由后台 dream 按批消化；
//   - 拿不到锁（dream 正在跑）时跳过，不阻塞压缩。
func (m *Memory) Flush(ctx context.Context, events []agent.Message) (Stats, error) {
	var stats Stats
	if m.llm == nil {
		return stats, fmt.Errorf("memory: flush needs an LLM")
	}
	sc, err := scope.FromContext(ctx)
	if err != nil {
		return stats, err
	}
	text := capRunes(renderRows(events), FlushMaxChars)
	if strings.TrimSpace(text) == "" {
		return stats, nil
	}
	unlock, ok, err := m.store.Lock(ctx, lockTTL)
	if err != nil {
		return stats, err
	}
	if !ok {
		return Stats{Skipped: "another dream is running"}, nil
	}
	defer unlock()
	sys, err := m.dreamSystem(ctx, text, false)
	if err != nil {
		return stats, err
	}
	resp, err := m.llm.Chat(ctx, []agent.Message{
		{Role: agent.RoleSystem, Content: sys},
		{Role: agent.RoleUser, Content: flushPromptPrefix + text},
	}, nil, nil)
	if err != nil {
		return stats, err
	}
	ops := m.validateOps(ctx, parseOps(resp.Message.Content), false)
	if len(ops) == 0 {
		return stats, nil
	}
	if err := m.store.ApplyOps(ctx, ops, sc.SessionID); err != nil {
		return stats, err
	}
	stats.OpsApplied = len(ops)
	m.markDirty(sc)
	for _, op := range ops {
		slog.Info("memory: flush op applied", "op", op.Kind, "name", op.Name, "session", sc.SessionID)
	}
	return stats, nil
}

// flushPromptPrefix 是 flush 提取请求的固定开头（与 dream extract 同口径）。
const flushPromptPrefix = "以下是待消化的会话记录：\n\n"

// capRunes 把字符串截到不超过 n 个 rune（字）。
func capRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
