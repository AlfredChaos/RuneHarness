package push

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type memTokens struct {
	tokens []string
	err    error
	tenant string
}

func (m *memTokens) ListPushTokens(ctx context.Context, tenant string) ([]string, error) {
	m.tenant = tenant
	return m.tokens, m.err
}

func TestNotifyPayload(t *testing.T) {
	var got []Message
	var method, path, contentType string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, contentType = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode payload: %v", err)
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer ts.Close()

	store := &memTokens{tokens: []string{"ExponentPushToken[a]", "ExponentPushToken[b]"}}
	s := New(Config{Enabled: true, Endpoint: ts.URL + "/--/api/v2/push/send", Store: store})
	s.Notify(context.Background(), "tenant-1", "chat_42", "**今天**\n\n别忘了喝水～")
	if method != http.MethodPost || path != "/--/api/v2/push/send" || contentType != "application/json" {
		t.Fatalf("request = %s %s ct=%q", method, path, contentType)
	}
	if store.tenant != "tenant-1" {
		t.Fatalf("token lookup tenant = %q", store.tenant)
	}
	if len(got) != 2 {
		t.Fatalf("payload len = %d, want 2: %+v", len(got), got)
	}
	for i, m := range got {
		if m.To != store.tokens[i] {
			t.Fatalf("msg[%d].to = %q", i, m.To)
		}
		if m.Title != "大大熊" {
			t.Fatalf("title = %q", m.Title)
		}
		if m.Body != "今天 别忘了喝水～" {
			t.Fatalf("body = %q", m.Body)
		}
		if m.Data["chat_id"] != "chat_42" {
			t.Fatalf("data.chat_id = %v", m.Data["chat_id"])
		}
		if m.ChannelID != ChannelID || m.Sound != "default" {
			t.Fatalf("channel/sound = %q/%q", m.ChannelID, m.Sound)
		}
	}
}

func TestNotifyDisabledByDefaultNoRequest(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer ts.Close()
	store := &memTokens{tokens: []string{"tok"}}
	s := New(Config{Endpoint: ts.URL, Store: store})
	s.Notify(context.Background(), "t1", "chat", "hi")
	if calls.Load() != 0 {
		t.Fatalf("disabled sender made %d requests", calls.Load())
	}
	// nil Sender 也不得 panic。
	(*Sender)(nil).Notify(context.Background(), "t1", "chat", "hi")
}

func TestNotifyNoTokensNoRequest(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer ts.Close()
	s := New(Config{Enabled: true, Endpoint: ts.URL, Store: &memTokens{tokens: nil}})
	s.Notify(context.Background(), "t1", "chat", "hi")
	if calls.Load() != 0 {
		t.Fatalf("empty tokens sent %d requests", calls.Load())
	}
}

func TestNotifyFailureDoesNotPanic(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	s := New(Config{Enabled: true, Endpoint: ts.URL, Store: &memTokens{tokens: []string{"tok"}}})
	s.Notify(context.Background(), "t1", "chat", "hi")
}

func TestNotifyTimeout(t *testing.T) {
	block := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer func() {
		close(block)
		ts.Close()
	}()
	s := New(Config{Enabled: true, Endpoint: ts.URL, Timeout: 50 * time.Millisecond, Store: &memTokens{tokens: []string{"tok"}}})
	start := time.Now()
	s.Notify(context.Background(), "t1", "chat", "hi")
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Notify blocked %v, want bounded by timeout", d)
	}
}

func TestSummarize(t *testing.T) {
	long := strings.Repeat("熊", 100)
	cases := []struct {
		name, in string
		limit    int
		want     string
	}{
		{"strip newlines and markdown", "## 标题\n\n**早上好**\n- 记得吃早饭", 80, "标题 早上好 记得吃早饭"},
		{"collapse spaces", "  今天\n\t  天气  很好  ", 80, "今天 天气 很好"},
		{"truncate runes", long, 80, strings.Repeat("熊", 80) + "…"},
		{"short unchanged", "在的，怎么了？", 80, "在的，怎么了？"},
		{"empty", " \n ```\n``` \n", 80, ""},
	}
	for _, c := range cases {
		if got := Summarize(c.in, c.limit); got != c.want {
			t.Errorf("%s: Summarize(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
	if got := Summarize("hi", 0); got != "hi" {
		t.Errorf("zero limit should use default, got %q", got)
	}
}
