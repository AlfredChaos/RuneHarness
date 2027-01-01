package wake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/runner"
)

// queueUserTurn 在主动轮仍在跑时提交一轮用户消息（Manager 需 QueueDepth>=1，
// 否则 busy 时被拒）；用户轮会在主动轮释放槽位后立即接着运行——落进 wake
// 等待本轮窗口（waitTurn 轮询间隙 / CancelWait）里。等用户轮产出可见回复
// 后 done 返回。started 由主动轮 LLM 调用关闭；queued 在 Submit 返回后关闭，
// 供 hook 确认"用户轮已入队"再继续主动轮。
func queueUserTurn(t *testing.T, rf *runnerFixture, started <-chan struct{}, userReply string) (done <-chan error, queued <-chan struct{}) {
	t.Helper()
	queuedCh := make(chan struct{})
	doneCh := make(chan error, 1)
	go func() {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			close(queuedCh)
			doneCh <- errors.New("proactive turn never started")
			return
		}
		err := rf.mgr.Submit(context.Background(), wakeKey(), runner.TurnInput{Prompt: "用户提问"})
		close(queuedCh)
		if err != nil {
			doneCh <- fmt.Errorf("submit user turn: %w", err)
			return
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			if !rf.mgr.ActiveChat(testTenant, testChannel, testChat) {
				for _, m := range rf.rawHistory() {
					if m.Role == agent.RoleAssistant && strings.Contains(m.Content, userReply) {
						doneCh <- nil
						return
					}
				}
			}
			if time.Now().After(deadline) {
				doneCh <- errors.New("user turn did not finish with visible reply")
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return doneCh, queuedCh
}

func logsForIntent(rf *runnerFixture, id string) []LogEntry {
	var out []LogEntry
	for _, l := range rf.logs() {
		if l.IntentID == id {
			out = append(out, l)
		}
	}
	return out
}

func assertSilentNoSentLogs(t *testing.T, rf *runnerFixture, id, userReply string) {
	t.Helper()
	var sawRollback, sawTurn, sawSent bool
	for _, l := range logsForIntent(rf, id) {
		if l.Stage == StageRollback && l.Outcome == OutcomeSilent {
			sawRollback = true
		}
		if l.Stage == StageTurn {
			if l.Outcome == OutcomeSent {
				sawSent = true
			}
			if l.Outcome == OutcomeSilent {
				sawTurn = true
				if l.TurnTokens != 0 || l.Backoff != 0 {
					t.Fatalf("silent turn log = %+v, want tokens=0 backoff=0", l)
				}
			}
		}
	}
	if !sawRollback {
		t.Fatalf("missing rollback log: %+v", logsForIntent(rf, id))
	}
	if !sawTurn {
		t.Fatalf("missing full_turn/silent log: %+v", logsForIntent(rf, id))
	}
	if sawSent {
		t.Fatalf("failed proactive turn must not be logged as sent: %+v", logsForIntent(rf, id))
	}
	st, err := rf.w.Settings(context.Background(), testTenant, testChat)
	if err != nil {
		t.Fatal(err)
	}
	if st.Backoff != 0 {
		t.Fatalf("failed proactive turn must not advance backoff: %d", st.Backoff)
	}
	// 用户轮回复确实落库（证明用户轮在窗口内完成，而非测试没触发）。
	foundUser := false
	for _, m := range rf.rawHistory() {
		if m.Role == agent.RoleAssistant && strings.Contains(m.Content, userReply) {
			foundUser = true
		}
	}
	if !foundUser {
		t.Fatalf("user reply %q not persisted", userReply)
	}
}

// #37 阻塞竞态（正常路径）：主动轮 LLM 失败回滚后，用户轮在超时等待的轮询
// 间隙内启动并完成——wake_log 只能有 rollback + full_turn/silent，不能记 sent，
// backoff 保持 0（旧实现按全局行号水位会把用户轮回复算成主动送达）。
func TestProactiveFailureNotSentWhenUserTurnRunsInGap(t *testing.T) {
	rf := newRunnerFixtureWithConfig(t, runner.Config{Workspace: testWS, QueueDepth: 1})
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	rf.harnessLLM.push(agent.Response{}, errors.New("llm exploded"))
	rf.harnessLLM.push(replyText("用户轮回复", &agent.Usage{Prompt: 900, Completion: 90}), nil)

	started := make(chan struct{})
	var calls atomic.Int32
	var userQueued <-chan struct{}
	var userDone <-chan error
	rf.harnessLLM.setHook(func() {
		if calls.Add(1) == 1 {
			close(started)
			<-userQueued
			time.Sleep(5 * time.Millisecond) // 用户轮已排队后主动轮才失败
		}
	})
	userDone, userQueued = queueUserTurn(t, rf, started, "用户轮回复")
	rf.handle(id)
	if err := <-userDone; err != nil {
		t.Fatalf("user turn in gap: %v", err)
	}
	assertSilentNoSentLogs(t, rf, id, "用户轮回复")
}

// #37 阻塞竞态（超时/CancelWait 路径）：主动轮无视取消延迟失败，用户轮在
// CancelWait 窗口内完成——同样只能记 rollback + full_turn/silent、无 sent、
// backoff=0。
func TestProactiveTimeoutFailureNotSentWhenUserTurnRunsInCancelWait(t *testing.T) {
	rf := newRunnerFixtureWithConfig(t, runner.Config{Workspace: testWS, QueueDepth: 1})
	rf.run.cfg.TurnWait = 40 * time.Millisecond
	rf.run.cfg.CancelWait = 500 * time.Millisecond
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	rf.harnessLLM.push(agent.Response{}, errors.New("llm exploded after cancel"))
	rf.harnessLLM.push(replyText("用户轮回复", &agent.Usage{Prompt: 900, Completion: 90}), nil)

	started := make(chan struct{})
	var calls atomic.Int32
	var userQueued <-chan struct{}
	var userDone <-chan error
	rf.harnessLLM.setHook(func() {
		if calls.Add(1) == 1 {
			close(started)
			<-userQueued
			time.Sleep(120 * time.Millisecond) // 用户轮已排队后主动轮无视取消、TurnWait 之后才失败
		}
	})
	userDone, userQueued = queueUserTurn(t, rf, started, "用户轮回复")
	rf.handle(id)
	if err := <-userDone; err != nil {
		t.Fatalf("user turn in cancel wait: %v", err)
	}
	assertSilentNoSentLogs(t, rf, id, "用户轮回复")
}

// 成功主动轮仍按 sent 记账，token 只归属本轮（不被窗口内用户轮的 usage 覆盖）。
func TestProactiveSuccessTokensNotPollutedByUserTurnInGap(t *testing.T) {
	rf := newRunnerFixtureWithConfig(t, runner.Config{Workspace: testWS, QueueDepth: 1})
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	const proactiveReply = "主动轮回复"
	rf.harnessLLM.push(replyText(proactiveReply, &agent.Usage{Prompt: 111, Completion: 22}), nil)
	rf.harnessLLM.push(replyText("用户轮回复", &agent.Usage{Prompt: 900, Completion: 90}), nil)

	started := make(chan struct{})
	var calls atomic.Int32
	var userQueued <-chan struct{}
	var userDone <-chan error
	rf.harnessLLM.setHook(func() {
		if calls.Add(1) == 1 {
			close(started)
			<-userQueued
			time.Sleep(5 * time.Millisecond)
		}
	})
	userDone, userQueued = queueUserTurn(t, rf, started, "用户轮回复")
	rf.handle(id)
	if err := <-userDone; err != nil {
		t.Fatalf("user turn in gap: %v", err)
	}
	var turn *LogEntry
	for _, l := range logsForIntent(rf, id) {
		if l.Stage == StageRollback {
			t.Fatalf("successful proactive turn must not log rollback: %+v", l)
		}
		if l.Stage == StageTurn {
			cp := l
			turn = &cp
		}
	}
	if turn == nil || turn.Outcome != OutcomeSent || turn.TurnTokens != 133 || turn.Backoff != 1 {
		t.Fatalf("full_turn log = %+v, want sent tokens=133 backoff=1", turn)
	}
	st, _ := rf.w.Settings(context.Background(), testTenant, testChat)
	if st.Backoff != 1 {
		t.Fatalf("backoff = %d, want 1", st.Backoff)
	}
}

// sent 日志的 At 用实际送达时刻（结果落定后读取 Now），不是 Handle 开始时刻。
func TestSentLogUsesActualDeliveryTime(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	rf.harnessLLM.push(replyText("送达了", nil), nil)

	var mu sync.Mutex
	cur := rf.now
	rf.run.cfg.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	const delay = 3 * time.Minute
	var calls atomic.Int32
	rf.harnessLLM.setHook(func() {
		if calls.Add(1) == 1 {
			mu.Lock()
			cur = rf.now.Add(delay)
			mu.Unlock()
		}
	})
	rf.handle(id)
	last := rf.logs()[len(rf.logs())-1]
	if last.Stage != StageTurn || last.Outcome != OutcomeSent {
		t.Fatalf("last log = %+v, want full_turn/sent", last)
	}
	if !last.At.Equal(rf.now.Add(delay)) {
		t.Fatalf("sent log At = %s, want delivery time %s (not handle start %s)",
			last.At, rf.now.Add(delay), rf.now)
	}
}

// gate 期间意图被 SweepQueuedExpired 终结（queued→dropped 并写 dropped 审计）：
// gate 返回 skip 或 error 后不得再追加 gate/skip|error，避免矛盾审计。
func TestGateOutcomeAfterIntentSweptDoesNotAppendGateLog(t *testing.T) {
	cases := []struct {
		name string
		resp agent.Response
		err  error
	}{
		{name: "skip", resp: gateSkipReply()},
		{name: "error", err: errors.New("gate timeout")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rf := newRunnerFixture(t)
			id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Minute)).ID
			rf.gateLLM.push(tc.resp, tc.err)
			sweepErr := make(chan error, 1)
			rf.gateLLM.setHook(func() {
				sweepErr <- rf.w.SweepQueuedExpired(context.Background(), rf.now.Add(2*time.Minute))
			})
			rf.handle(id)
			if err := <-sweepErr; err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if st := rf.intentState(id); st != StateDropped {
				t.Fatalf("state = %s, want dropped", st)
			}
			logs := logsForIntent(rf, id)
			if len(logs) != 1 || logs[0].Stage != StageDelivery || logs[0].Outcome != OutcomeDropped {
				t.Fatalf("logs = %+v, want only sweep delivery/dropped (no gate log)", logs)
			}
		})
	}
}
