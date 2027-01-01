package gateway

// WS 订阅 live ErrLag 回归：账本环被慢订阅者甩在后面时，followLedger
// 以 ErrLag 关闭订阅 channel；WS 泵必须向客户端下发既有 reset 帧
// （reason=seq_fell_behind）让其全量重拉，而不是静默停泵、连接看似正常
// 却永远收不到该 chat 的事件。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"runeharness/internal/agent"
	"runeharness/internal/runner"
)

type wsFrame struct {
	Type  string          `json:"type"`
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
}

type wsTestEnv struct {
	mgr  *runner.Manager
	srv  *Server
	key  runner.ChatKey
	wc   *wsConn
	conn *websocket.Conn
}

// newWSTestEnv 起一个已升级的 WS 连接并把服务端 wsConn 交给测试直接操作
// （便于卡住写出口准确模拟慢订阅者，不依赖 socket 缓冲大小）。
func newWSTestEnv(t *testing.T, cfg runner.Config, h runner.Harness) *wsTestEnv {
	t.Helper()
	toks, err := StaticTokens("tk1=local:alice")
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{msgs: map[string][]agent.Message{}}
	mgr := runner.NewManager(cfg, h, store, store)
	srv := NewServer(mgr, StaticAuth(toks), store, "bear")

	wcCh := make(chan *wsConn, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		wcCh <- &wsConn{conn: conn, subs: map[string]*wsSub{}, tenant: "local", subject: "alice"}
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, strings.Replace(ts.URL, "http", "ws", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })

	var wc *wsConn
	select {
	case wc = <-wcCh:
	case <-ctx.Done():
		t.Fatal("ws handler did not hand over wsConn")
	}
	return &wsTestEnv{
		mgr:  mgr,
		srv:  srv,
		key:  runner.ChatKey{TenantID: "local", SubjectID: "alice", Channel: "bear", ChatID: "demo"},
		wc:   wc,
		conn: conn,
	}
}

func (e *wsTestEnv) readFrame(t *testing.T, timeout time.Duration) (wsFrame, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, data, err := e.conn.Read(ctx)
	if err != nil {
		return wsFrame{}, err
	}
	var f wsFrame
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("bad ws frame %q: %v", data, err)
	}
	return f, nil
}

func TestWSLiveLagSendsReset(t *testing.T) {
	const ledgerCap = 16
	const deltas = 500
	env := newWSTestEnv(t, runner.Config{LedgerCap: ledgerCap}, runner.Harness{
		New: func(ctx context.Context, emit func(runner.Event), ask func(agent.ToolCall, string, int, int) <-chan bool) (runner.TurnRunner, error) {
			return func(ctx context.Context, hist []agent.Message) ([]agent.Message, error) {
				for range deltas {
					emit(runner.Event{Event: runner.EvDelta, Data: json.RawMessage(`{"content":"x"}`)})
				}
				return append(hist, agent.Message{Role: agent.RoleAssistant, Content: "done"}), nil
			}, nil
		},
	})
	env.wc.attach(context.Background(), env.srv, env.key, 0)
	f, err := env.readFrame(t, 3*time.Second)
	if err != nil || f.Type != "attached" {
		t.Fatalf("first frame = %+v err=%v, want attached", f, err)
	}

	// 卡住写出口模拟慢订阅者，再跑完一轮（事件量远超环容量）。
	env.wc.sendMu.Lock()
	if err := env.mgr.Submit(context.Background(), env.key, runner.TurnInput{Prompt: "hi"}); err != nil {
		env.wc.sendMu.Unlock()
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for env.mgr.Active(context.Background(), env.key) {
		if time.Now().After(deadline) {
			env.wc.sendMu.Unlock()
			t.Fatal("turn never finished")
		}
		time.Sleep(time.Millisecond)
	}
	env.wc.sendMu.Unlock()

	// 泵恢复后送完缓冲事件，游标已被环覆盖 → 应收到 reset 而非静默停泵。
	for {
		f, err := env.readFrame(t, 3*time.Second)
		if err != nil {
			t.Fatalf("no reset frame after live lag (last frame %+v): %v", f, err)
		}
		if f.Type == "event" && f.Event == runner.EvReset {
			var d struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(f.Data, &d); err != nil || d.Reason != "seq_fell_behind" {
				t.Fatalf("reset data = %s (err=%v), want reason seq_fell_behind", f.Data, err)
			}
			return
		}
	}
}
