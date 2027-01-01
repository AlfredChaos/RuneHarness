package wake

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/cron"
	"runeharness/internal/runner"
	"runeharness/internal/session/sqlite"
)

func wakeKey() runner.ChatKey {
	return runner.ChatKey{
		TenantID: testTenant, Channel: testChannel, ChatID: testChat, SubjectID: testSubject,
	}
}

// loadFreshHistory 在同一个 sqlite 文件上重开连接读 LoadHistory（模拟重启后
// 的加载）：回滚过的行不得再出现。
func loadFreshHistory(t *testing.T, rf *runnerFixture) []agent.Message {
	t.Helper()
	fresh, err := sqlite.Open(rf.path)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	msgs, err := fresh.LoadHistory(rf.scopeCtx(), rf.sid)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

// 失败/空输出/取消/畸形响应的主动轮：隐藏 <proactive_wake> inject 行与任何
// 残留 assistant/tool 行从会话库删除，重启 LoadHistory 不再加载；wake_log
// 记 rollback 事件 + full_turn/silent，退避不推进。
func TestSilentProactiveTurnsRollBackSessionHistory(t *testing.T) {
	cases := []struct {
		name  string
		setup func(rf *runnerFixture)
	}{
		{
			name: "empty_output",
			setup: func(rf *runnerFixture) {
				rf.harnessLLM.push(replyText("", nil), nil)
			},
		},
		{
			name: "provider_error",
			setup: func(rf *runnerFixture) {
				rf.harnessLLM.push(agent.Response{}, &agent.ProviderError{Err: errors.New("503 upstream")})
			},
		},
		{
			name: "malformed_tool_calls",
			setup: func(rf *runnerFixture) {
				rf.harnessLLM.push(agent.Response{
					Message:      agent.Message{Role: agent.RoleAssistant, Content: "半句话"},
					FinishReason: agent.FinishReasonToolCalls,
				}, nil)
			},
		},
		{
			name: "cancelled",
			setup: func(rf *runnerFixture) {
				rf.run.cfg.TurnWait = 60 * time.Millisecond
				rf.run.cfg.CancelWait = time.Second
				rf.harnessLLM.setBlock(true)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rf := newRunnerFixture(t)
			seedMax := maxRowID(rf.rawHistory())
			id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
			rf.gateLLM.push(gateGoReply(), nil)
			tc.setup(rf)
			rf.handle(id)

			// 原始行：本轮不得留下任何非控制行（隐藏 inject 行/assistant/tool 全删）。
			for _, m := range rf.rawHistory() {
				if strings.Contains(m.Content, "<proactive_wake") {
					t.Fatalf("hidden proactive inject row still present: %+v", m)
				}
				if m.ID > seedMax && !m.Kind.IsControl() {
					t.Fatalf("rolled-back turn left a message row: %+v", m)
				}
			}
			// 重启后 LoadHistory 只含 seed 两条消息。
			hist := loadFreshHistory(t, rf)
			if len(hist) != 2 {
				t.Fatalf("LoadHistory after restart = %d msgs, want seed 2: %+v", len(hist), hist)
			}
			for _, m := range hist {
				if strings.Contains(m.Content, "<proactive_wake") {
					t.Fatalf("LoadHistory still contains proactive inject row: %+v", m)
				}
			}
			// wake_log：rollback 事件 + 末尾 full_turn/silent，退避不推进。
			var last LogEntry
			sawRollback := false
			for _, l := range rf.logs() {
				if l.IntentID == id && l.Stage == StageRollback && l.Outcome == OutcomeSilent {
					sawRollback = true
				}
				last = l
			}
			if !sawRollback {
				t.Fatalf("missing rollback wake_log entry: %+v", rf.logs())
			}
			if last.Stage != StageTurn || last.Outcome != OutcomeSilent {
				t.Fatalf("last log = %+v, want full_turn/silent", last)
			}
			if st := rf.intentState(id); st != StateDone {
				t.Fatalf("state = %s, want done", st)
			}
			st, _ := rf.w.Settings(context.Background(), testTenant, testChat)
			if st.Backoff != 0 {
				t.Fatalf("silent turn must not advance backoff: %d", st.Backoff)
			}
		})
	}
}

// 成功的主动轮：历史保留（隐藏 inject 行 + 最终 assistant），重启 LoadHistory
// 可见，下一条用户轮带入；不写 rollback 日志。
func TestSuccessfulProactiveTurnKeepsHistory(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	const reply = "复查结果怎么样啦？"
	rf.harnessLLM.push(replyText(reply, nil), nil)
	rf.handle(id)

	var injectRows, assistantRows int
	for _, m := range rf.rawHistory() {
		if strings.Contains(m.Content, "<proactive_wake") {
			injectRows++
		}
		if m.Role == agent.RoleAssistant && m.Content == reply {
			assistantRows++
		}
	}
	if injectRows != 1 || assistantRows != 1 {
		t.Fatalf("successful turn history rows: inject=%d assistant=%d", injectRows, assistantRows)
	}
	hist := loadFreshHistory(t, rf)
	var joined string
	for _, m := range hist {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "<proactive_wake") || !strings.Contains(joined, reply) {
		t.Fatalf("restarted LoadHistory missing successful proactive turn: %q", joined)
	}
	for _, l := range rf.logs() {
		if l.IntentID == id && l.Stage == StageRollback {
			t.Fatalf("successful turn must not log rollback: %+v", l)
		}
	}

	// 下一条用户轮带入成功主动轮的历史。
	rf.harnessLLM.push(replyText("在的", nil), nil)
	if err := rf.mgr.Submit(context.Background(), wakeKey(), runner.TurnInput{Prompt: "在吗"}); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 2*time.Second, func() bool {
		return !rf.mgr.ActiveChat(testTenant, testChannel, testChat) && rf.harnessLLM.callCount() >= 2
	}) {
		t.Fatal("follow-up user turn did not finish")
	}
	var nextJoined string
	for _, m := range rf.harnessLLM.historyAt(1) {
		nextJoined += m.Content + "\n"
	}
	if !strings.Contains(nextJoined, reply) {
		t.Fatalf("follow-up user turn lost successful proactive history: %q", nextJoined)
	}
}

// collectEvents 读取该 chat 账本里回放的事件（since=0），短暂等待后返回。
func collectEvents(t *testing.T, rf *runnerFixture) []runner.Event {
	t.Helper()
	ch, _, err := rf.mgr.Subscribe(context.Background(), wakeKey(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var evs []runner.Event
	deadline := time.After(80 * time.Millisecond)
	for {
		select {
		case ev := <-ch:
			evs = append(evs, ev)
		case <-deadline:
			return evs
		}
	}
}

// 主动轮 preamble + 只读工具调用后 provider 失败：APP 端零可见事件——
// 无 delta/thinking、无 tool_call/tool_result、无 turn_start、也没有会触发
// 「这一轮没回完」toast 的 error turn_end；服务端照常回滚历史并记日志。
func TestProactiveProviderFailureSilentOnEvents(t *testing.T) {
	rf := newRunnerFixture(t)
	seedMax := maxRowID(rf.rawHistory())
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	// 中间步带 preamble 与只读工具调用；随后 provider 失败。
	rf.harnessLLM.push(agent.Response{
		Message: agent.Message{Role: agent.RoleAssistant, Content: "让我先看看。",
			ToolCalls: []agent.ToolCall{{ID: "c1", Name: "get_current_time", Arguments: json.RawMessage(`{}`)}}},
		FinishReason: agent.FinishReasonToolCalls,
	}, nil)
	rf.harnessLLM.push(agent.Response{}, &agent.ProviderError{Err: errors.New("429 quota secret-detail")})
	rf.handle(id)

	// 工具确实执行过：证明事件静默不是空转（旧实现在这里会广播 tool_call/tool_result）。
	if n := rf.spies["get_current_time"].count(); n != 1 {
		t.Fatalf("tool calls = %d, want 1", n)
	}
	evs := collectEvents(t, rf)
	if len(evs) != 0 {
		t.Fatalf("silent proactive failure leaked events: %+v", evs)
	}
	for _, l := range rf.logs() {
		if strings.Contains(l.GateReason, "secret-detail") || strings.Contains(l.IntentID, "secret-detail") {
			t.Fatalf("provider detail leaked into wake_log: %+v", l)
		}
	}
	sawRollback := false
	for _, l := range rf.logs() {
		if l.IntentID == id && l.Stage == StageRollback && l.Outcome == OutcomeSilent {
			sawRollback = true
		}
	}
	if !sawRollback {
		t.Fatalf("missing rollback wake_log entry: %+v", rf.logs())
	}
	for _, m := range rf.rawHistory() {
		if strings.Contains(m.Content, "<proactive_wake") {
			t.Fatalf("rolled-back turn rows still in store: %+v", m)
		}
		if m.ID > seedMax && m.Role == agent.RoleAssistant {
			t.Fatalf("rolled-back turn assistant row still in store: %+v", m)
		}
	}
}

// 模型自建 cron（origin=self）投递失败推进未回复退避；用户明确要求的提醒
// （origin 非 self）不推进；用户在上一次主动触达（失败说明也算）之后
// 说过话才先归零再计，连续失败累积 [1,2,...]。
func TestRecordCronFailureAdvancesBackoffSelfOnly(t *testing.T) {
	rf := newRunnerFixture(t)
	ctx := context.Background()

	// 用户明确要求的提醒失败：不推进。
	if b, err := RecordCronFailure(ctx, rf.w, testTenant, testChat, rf.sid, "task-user", cron.OriginUser, rf.now); err != nil || b != 0 {
		t.Fatalf("user-origin failure backoff = %d, err=%v; want 0", b, err)
	}
	if st, _ := rf.w.Settings(ctx, testTenant, testChat); st.Backoff != 0 {
		t.Fatalf("user-origin reminder must not advance backoff: %+v", st)
	}
	// 自我 cron 连续失败：失败说明记作主动触达，退避累积 1,2,3。
	for want := 1; want <= 3; want++ {
		at := rf.now.Add(time.Duration(want-4) * time.Hour) // now-3h, now-2h, now-1h
		b, err := RecordCronFailure(ctx, rf.w, testTenant, testChat, rf.sid, "task-self", cron.OriginSelf, at)
		if err != nil || b != want {
			t.Fatalf("self failure #%d backoff = %d, err=%v; want %d", want, b, err, want)
		}
	}
}

// SourceMessage 在本轮边界缺 turn_end 时也必须准确判断发起人：
//   - 旧轮消息（user+assistant）之后的新真实用户轮 → 选中新用户消息（不是首行）；
//   - 真实用户轮之后由 inject 发起的轮次 → 选中 inject（wake_note 被拒）；
//   - 真实用户轮内工具调用后的 PreChat inject → 仍选中真实用户消息。
func TestSourceMessageInitiatorWithoutTurnEnd(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	ctx := context.Background()

	t.Run("real_user_turn_after_old_rows", func(t *testing.T) {
		sf := newStoreFixture(t, now)
		// seed: row1 user + row2 assistant，且没有 turn_end。
		newID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleUser, Kind: agent.KindMessage, Content: "新问题", Channel: testChannel,
		})
		if err != nil {
			t.Fatal(err)
		}
		gotID, gotKind, err := sf.w.SourceMessage(ctx, sf.sid)
		if err != nil || gotID != newID || gotKind != "msg" {
			t.Fatalf("SourceMessage = (%d, %q, %v), want (%d, msg)", gotID, gotKind, err, newID)
		}
		tool := NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}
		if _, err := tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
			"reason": "晚点问问", "not_before": "2027-03-01 18:00",
		})); err != nil {
			t.Fatalf("wake_note should work on real user turn without turn_end: %v", err)
		}
		due, _ := sf.w.DueIntents(ctx, time.Date(2027, 3, 1, 18, 30, 0, 0, loc))
		if len(due) != 1 || due[0].SourceMsgID != newID {
			t.Fatalf("intent source msg = %+v, want %d", due, newID)
		}
	})

	t.Run("inject_initiated_turn_after_old_rows", func(t *testing.T) {
		sf := newStoreFixture(t, now)
		injectID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleUser, Kind: agent.KindInject, Content: "[cron] 提醒她喝水", Channel: testChannel,
		})
		if err != nil {
			t.Fatal(err)
		}
		gotID, gotKind, err := sf.w.SourceMessage(ctx, sf.sid)
		if err != nil || gotID != injectID || gotKind != "inject" {
			t.Fatalf("SourceMessage = (%d, %q, %v), want (%d, inject)", gotID, gotKind, err, injectID)
		}
		tool := NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}
		_, err = tool.Run(sf.wakeCtx(), toolArgs(t, map[string]any{
			"reason": "x", "not_before": "2027-03-01 18:00",
		}))
		if err == nil || !strings.Contains(err.Error(), "real user turns") {
			t.Fatalf("wake_note on inject turn = %v, want real-user-turn rejection", err)
		}
	})

	t.Run("prechat_inject_after_tool_call_step", func(t *testing.T) {
		sf := newStoreFixture(t, now)
		userID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleUser, Kind: agent.KindMessage, Content: "晚点记得问我", Channel: testChannel,
		})
		if err != nil {
			t.Fatal(err)
		}
		// 工具调用中间步 assistant 行带 tool_calls：不是轮次边界。
		if _, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleAssistant,
			ToolCalls: []agent.ToolCall{{ID: "c1", Name: "get_current_time",
				Arguments: json.RawMessage(`{}`)}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
			Role: agent.RoleUser, Kind: agent.KindInject, Content: "[todo nag] 继续", Channel: testChannel,
		}); err != nil {
			t.Fatal(err)
		}
		gotID, gotKind, err := sf.w.SourceMessage(ctx, sf.sid)
		if err != nil || gotID != userID || gotKind != "msg" {
			t.Fatalf("SourceMessage = (%d, %q, %v), want (%d, msg)", gotID, gotKind, err, userID)
		}
	})
}
