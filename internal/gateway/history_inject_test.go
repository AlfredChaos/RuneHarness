package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/runner"
)

// APP 历史接口不得把 cron 注入的 prompt 原文当用户消息下发。
func TestHistoryHidesInjectedCronPrompt(t *testing.T) {
	toks, err := StaticTokens("tk1=local:alice")
	if err != nil {
		t.Fatal(err)
	}
	st := &fakeStore{msgs: map[string][]agent.Message{
		"s1": {
			{ID: 1, Role: agent.RoleUser, Kind: agent.KindInject, Content: "<scheduled_task id=\"job1\">\n现在是傍晚六点，找我聊两句\n</scheduled_task>"},
			{ID: 2, Role: agent.RoleAssistant, Content: "傍晚好，下班了吗？"},
		},
	}}
	srv := NewServer(&runner.Manager{}, StaticAuth(toks), st, "bear")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	req, _ := http.NewRequest("GET", ts.URL+"/v1/chats/main/history", nil)
	req.Header.Set("Authorization", "Bearer tk1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("history = %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	items, _ := out["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %#v, want only the assistant reply", items)
	}
	row := items[0].(map[string]any)
	if row["role"] != "assistant" || row["content"] != "傍晚好，下班了吗？" {
		t.Fatalf("visible row = %#v", row)
	}
	for _, it := range items {
		content, _ := it.(map[string]any)["content"].(string)
		if strings.Contains(content, "scheduled_task") || strings.Contains(content, "找我聊两句") {
			t.Fatalf("prompt leaked into history: %q", content)
		}
	}
}
