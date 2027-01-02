package runner

import (
	"context"
	"errors"
	"testing"
	"time"
)

type pushCall struct {
	key     ChatKey
	content string
}

func waitPush(t *testing.T, ch <-chan pushCall) pushCall {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(time.Second):
		t.Fatal("push callback not invoked within 1s")
	}
	return pushCall{}
}

func assertNoPush(t *testing.T, ch <-chan pushCall) {
	t.Helper()
	select {
	case c := <-ch:
		t.Fatalf("unexpected push callback: %+v", c)
	case <-time.After(80 * time.Millisecond):
	}
}

// cron（Hidden 非 Proactive）与主动唤醒（Proactive）轮成功产出可见回复
// 才触发 OnPushReply；普通用户轮不推；失败/空输出轮不推。
func TestPushReplyTriggersOnCronAndProactiveNotUser(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "记得吃午饭～"}
	mgr := NewManager(Config{Workspace: "/tmp/rune-push-ws"}, h.harness(), store, store)
	pushes := make(chan pushCall, 8)
	mgr.OnPushReply = func(key ChatKey, content string) {
		pushes <- pushCall{key: key, content: content}
	}
	k := ChatKey{TenantID: "local", Channel: "bear", ChatID: "main", SubjectID: "alice"}
	ctx := context.Background()

	// 用户轮：正常回复但不推。
	if err := mgr.Submit(ctx, k, TurnInput{Prompt: "在吗"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, mgr, k)
	assertNoPush(t, pushes)

	// cron 轮（Hidden:true，非 Proactive）：推，带 chat_id（key）与正文。
	if err := mgr.Submit(ctx, k, TurnInput{Prompt: "cron prompt", Hidden: true}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, mgr, k)
	got := waitPush(t, pushes)
	if got.key.TenantID != "local" || got.key.ChatID != "main" || got.content != "记得吃午饭～" {
		t.Fatalf("cron push = %+v", got)
	}

	// 主动唤醒轮（Hidden+Proactive）：推。
	done := make(chan ProactiveResult, 1)
	if err := mgr.Submit(ctx, k, TurnInput{Prompt: "wake prompt", Hidden: true, Proactive: true, ProactiveDone: done}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, mgr, k)
	got = waitPush(t, pushes)
	if got.content != "记得吃午饭～" || got.key.ChatID != "main" {
		t.Fatalf("proactive push = %+v", got)
	}
	select {
	case res := <-done:
		if !res.Committed {
			t.Fatalf("proactive turn should be committed: %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("proactive turn did not report result")
	}
	assertNoPush(t, pushes)
}

// 失败轮与空输出轮不推；主动轮空输出已回滚也不推。
func TestPushReplyNotTriggeredOnFailedOrEmptyTurns(t *testing.T) {
	t.Run("cron failure", func(t *testing.T) {
		store := newChatStore()
		h := &cronHarness{store: store, fail: errors.New("llm down")}
		mgr := NewManager(Config{Workspace: "/tmp/rune-push-ws"}, h.harness(), store, store)
		pushes := make(chan pushCall, 4)
		mgr.OnPushReply = func(key ChatKey, content string) { pushes <- pushCall{key, content} }
		k := ChatKey{TenantID: "local", Channel: "bear", ChatID: "main", SubjectID: "alice"}
		if err := mgr.Submit(context.Background(), k, TurnInput{Prompt: "cron", Hidden: true}); err != nil {
			t.Fatal(err)
		}
		waitIdle(t, mgr, k)
		assertNoPush(t, pushes)
	})
	t.Run("cron empty", func(t *testing.T) {
		store := newChatStore()
		h := &cronHarness{store: store, empty: true}
		mgr := NewManager(Config{Workspace: "/tmp/rune-push-ws"}, h.harness(), store, store)
		pushes := make(chan pushCall, 4)
		mgr.OnPushReply = func(key ChatKey, content string) { pushes <- pushCall{key, content} }
		k := ChatKey{TenantID: "local", Channel: "bear", ChatID: "main", SubjectID: "alice"}
		if err := mgr.Submit(context.Background(), k, TurnInput{Prompt: "cron", Hidden: true}); err != nil {
			t.Fatal(err)
		}
		waitIdle(t, mgr, k)
		assertNoPush(t, pushes)
	})
	t.Run("proactive empty rolled back", func(t *testing.T) {
		store := newChatStore()
		h := &cronHarness{store: store, empty: true}
		mgr := NewManager(Config{Workspace: "/tmp/rune-push-ws"}, h.harness(), store, store)
		pushes := make(chan pushCall, 4)
		mgr.OnPushReply = func(key ChatKey, content string) { pushes <- pushCall{key, content} }
		k := ChatKey{TenantID: "local", Channel: "bear", ChatID: "main", SubjectID: "alice"}
		done := make(chan ProactiveResult, 1)
		if err := mgr.Submit(context.Background(), k, TurnInput{Prompt: "wake", Hidden: true, Proactive: true, ProactiveDone: done}); err != nil {
			t.Fatal(err)
		}
		waitIdle(t, mgr, k)
		assertNoPush(t, pushes)
		select {
		case res := <-done:
			if res.Committed {
				t.Fatal("empty proactive turn must not be committed")
			}
		case <-time.After(time.Second):
			t.Fatal("missing proactive result")
		}
	})
}

// 只有本轮新增的 assistant 正文才推：历史里的旧 assistant 不重复推。
func TestPushReplyUsesOnlyCurrentTurnReply(t *testing.T) {
	store := newChatStore()
	h := &cronHarness{store: store, reply: "新的回复"}
	mgr := NewManager(Config{Workspace: "/tmp/rune-push-ws"}, h.harness(), store, store)
	pushes := make(chan pushCall, 4)
	mgr.OnPushReply = func(key ChatKey, content string) { pushes <- pushCall{key, content} }
	k := ChatKey{TenantID: "local", Channel: "bear", ChatID: "main", SubjectID: "alice"}
	ctx := context.Background()
	// 先跑一轮用户轮写入旧 assistant。
	if err := mgr.Submit(ctx, k, TurnInput{Prompt: "old"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, mgr, k)
	assertNoPush(t, pushes)
	// 再跑 cron 轮：只推新回复。
	h.mu.Lock()
	h.reply = "cron 新回复"
	h.mu.Unlock()
	if err := mgr.Submit(ctx, k, TurnInput{Prompt: "cron", Hidden: true}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, mgr, k)
	got := waitPush(t, pushes)
	if got.content != "cron 新回复" {
		t.Fatalf("push content = %q, want 新回复", got.content)
	}
	assertNoPush(t, pushes)
}
