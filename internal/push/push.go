// Package push 把「非用户发起」的 assistant 回复经 Expo Push Service 推到
// 已注册设备（#44）。总开关 RUNE_PUSH 默认关；失败只记 slog，不阻塞主流程。
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"
)

const (
	// DefaultEndpoint 是 Expo Push Service 的发送地址。
	DefaultEndpoint = "https://exp.host/--/api/v2/push/send"
	// DefaultTimeout 是单次发送请求的总超时。
	DefaultTimeout = 5 * time.Second
	// Title 是通知标题；App 端渠道名与它同源（notice：标题固定「大大熊」）。
	Title = "大大熊"
	// ChannelID 与 App 端创建的 Android 通知渠道一致（bear-messages）。
	ChannelID = "bear-messages"
	// DefaultBodyLimit 是通知正文截断字数（按 rune 计，约 80 字）。
	DefaultBodyLimit = 80
)

// Store 是推送 token 的来源（*sqlite.Store 满足）。
type Store interface {
	ListPushTokens(ctx context.Context, tenant string) ([]string, error)
}

// Config 是 Sender 的装配项。
type Config struct {
	Enabled  bool
	Endpoint string
	Timeout  time.Duration
	Client   *http.Client
	Store    Store
}

// Sender 按租户读取 token 并 POST Expo Push API（数组形态一次发全部设备）。
type Sender struct {
	enabled  bool
	endpoint string
	timeout  time.Duration
	client   *http.Client
	store    Store
}

// New 构造 Sender；零值字段走默认（Endpoint/Timeout/Client）。
func New(cfg Config) *Sender {
	s := &Sender{
		enabled:  cfg.Enabled,
		endpoint: cfg.Endpoint,
		timeout:  cfg.Timeout,
		client:   cfg.Client,
		store:    cfg.Store,
	}
	if s.endpoint == "" {
		s.endpoint = DefaultEndpoint
	}
	if s.timeout <= 0 {
		s.timeout = DefaultTimeout
	}
	if s.client == nil {
		s.client = &http.Client{}
	}
	return s
}

// Message 是 Expo Push API 的一条消息（字段名按 Expo 文档）。
type Message struct {
	To        string         `json:"to"`
	Title     string         `json:"title"`
	Body      string         `json:"body"`
	Data      map[string]any `json:"data,omitempty"`
	Sound     string         `json:"sound,omitempty"`
	Priority  string         `json:"priority,omitempty"`
	ChannelID string         `json:"channelId,omitempty"`
}

// Notify 给 tenant 下所有已注册设备发送一条通知。开关关闭 / 无 token /
// 发送失败都静默返回（只写 slog），绝不向调用方上抛错误。
func (s *Sender) Notify(ctx context.Context, tenant, chatID, content string) {
	if s == nil || !s.enabled || s.store == nil {
		return
	}
	tokens, err := s.store.ListPushTokens(ctx, tenant)
	if err != nil {
		slog.Warn("push: list tokens failed", "tenant", tenant, "err", err)
		return
	}
	body := Summarize(content, DefaultBodyLimit)
	if body == "" {
		return
	}
	msgs := make([]Message, 0, len(tokens))
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		msgs = append(msgs, Message{
			To:        tok,
			Title:     Title,
			Body:      body,
			Data:      map[string]any{"chat_id": chatID},
			Sound:     "default",
			Priority:  "high",
			ChannelID: ChannelID,
		})
	}
	if len(msgs) == 0 {
		return
	}
	payload, err := json.Marshal(msgs)
	if err != nil {
		slog.Warn("push: marshal payload failed", "err", err)
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.endpoint, bytes.NewReader(payload))
	if err != nil {
		slog.Warn("push: build request failed", "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		slog.Warn("push: send failed", "tenant", tenant, "chat", chatID, "devices", len(msgs), "err", err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Warn("push: expo rejected", "tenant", tenant, "chat", chatID, "status", resp.StatusCode)
		return
	}
	slog.Info("push: sent", "tenant", tenant, "chat", chatID, "devices", len(msgs))
}

// Summarize 把 assistant 回复压成单行通知正文：去 markdown 标记、合并
// 空白与换行，超过 limit 个 rune 截断并加省略号。limit<=0 用 80。
func Summarize(text string, limit int) string {
	if limit <= 0 {
		limit = DefaultBodyLimit
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	parts := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "```") {
			continue
		}
		// 行首 markdown 标记：标题 / 引用 / 无序列表 / 有序列表。
		for {
			switch {
			case strings.HasPrefix(line, "#"):
				line = strings.TrimLeft(strings.TrimPrefix(line, "#"), "# ")
			case strings.HasPrefix(line, "> "), line == ">":
				line = strings.TrimSpace(strings.TrimPrefix(line, ">"))
			case strings.HasPrefix(line, "- "), strings.HasPrefix(line, "* "), strings.HasPrefix(line, "+ "):
				line = strings.TrimSpace(line[2:])
			default:
				line = strings.TrimSpace(line)
			}
			if line == "" || !hasLinePrefix(line) {
				break
			}
		}
		// 行内强调/代码标记与链接语法：只留可读文字。
		line = strings.NewReplacer("**", "", "__", "", "~~", "", "`", "").Replace(line)
		if i, j := strings.Index(line, "["), strings.Index(line, "]("); i >= 0 && j > i {
			if k := strings.Index(line[j:], ")"); k >= 0 {
				line = line[:i] + line[i+1:j] + line[j+1+k:]
			}
		}
		if line != "" {
			parts = append(parts, line)
		}
	}
	flat := strings.Join(parts, " ")
	flat = strings.Join(strings.FieldsFunc(flat, unicode.IsSpace), " ")
	flat = strings.TrimSpace(flat)
	if flat == "" {
		return ""
	}
	runes := []rune(flat)
	if len(runes) <= limit {
		return flat
	}
	return strings.TrimSpace(string(runes[:limit])) + "…"
}

// hasLinePrefix 报告行首是否还有待剥离的 markdown 标记。
func hasLinePrefix(line string) bool {
	if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "> ") || line == ">" {
		return true
	}
	return strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") || strings.HasPrefix(line, "+ ")
}

// String 便于测试/日志展示一条消息的关键字段。
func (m Message) String() string {
	return fmt.Sprintf("to=%s title=%s body=%q chat=%v", m.To, m.Title, m.Body, m.Data["chat_id"])
}
