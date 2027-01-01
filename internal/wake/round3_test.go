package wake

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
)

func appendControlRow(t *testing.T, sf *storeFixture, kind agent.Kind) int64 {
	t.Helper()
	id, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Kind: kind, Content: `{"status":"completed"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func noteToolFor(sf *storeFixture, now time.Time) NoteTool {
	return NoteTool{S: sf.w, Limits: DefaultLimits(), Now: func() time.Time { return now }}
}

// Reviewer probe (a)：turn_end(3) + crashed msg(4) + cron inject(5)。
// 权威路径：runner slot 把本轮发起行 (5,inject) 写进 ctx，wake_note 被拒；
// 遗留路径按固定启发式也选最新 inject，避免崩溃残留让 cron 轮误调 wake_note。
func TestSourceMessageProbeA_TurnEndCrashedMsgThenInject(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)

	if id := appendControlRow(t, sf, agent.KindTurnEnd); id != 3 {
		t.Fatalf("turn_end id = %d, want 3", id)
	}
	msgID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindMessage, Content: "崩溃的用户轮", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	if msgID != 4 {
		t.Fatalf("msg id = %d, want 4", msgID)
	}
	injectID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindInject, Content: "[cron] 下一轮注入", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	if injectID != 5 {
		t.Fatalf("inject id = %d, want 5", injectID)
	}

	// 生产路径：ctx 带本轮发起行 (5,inject)。
	turnCtx := scope.WithTurnInitiator(sf.wakeCtx(), injectID, scope.TurnInitiatorInject)
	if gotID, gotKind, err := sf.w.SourceMessage(turnCtx, sf.sid); err != nil || gotID != injectID || gotKind != "inject" {
		t.Fatalf("ctx SourceMessage = (%d, %q, %v), want (%d, inject)", gotID, gotKind, err, injectID)
	}
	if _, err := noteToolFor(sf, now).Run(turnCtx, toolArgs(t, map[string]any{
		"reason": "x", "not_before": "2027-03-01 18:00",
	})); err == nil || !strings.Contains(err.Error(), "real user turns") {
		t.Fatalf("wake_note on cron inject turn with ctx initiator = %v, want rejection", err)
	}

	// 遗留路径（无 ctx 发起行）遵循文档化启发式：也选 (5,inject)。
	if gotID, gotKind, err := sf.w.SourceMessage(context.Background(), sf.sid); err != nil || gotID != injectID || gotKind != "inject" {
		t.Fatalf("legacy SourceMessage = (%d, %q, %v), want (%d, inject)", gotID, gotKind, err, injectID)
	}
	if _, err := noteToolFor(sf, now).Run(sf.wakeCtx(), toolArgs(t, map[string]any{
		"reason": "x", "not_before": "2027-03-01 18:00",
	})); err == nil || !strings.Contains(err.Error(), "real user turns") {
		t.Fatalf("legacy wake_note on cron inject turn = %v, want rejection", err)
	}
}

// Reviewer probe (b)：turn_end(3) + msg(4) + assistant tool_calls(5) +
// tool(6) + cron inject(7)。崩溃残留工具步之后的 inject 是新一轮发起行，
// wake_note 在该 cron 轮被拒。
func TestSourceMessageProbeB_CrashToolStepThenInject(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)

	if id := appendControlRow(t, sf, agent.KindTurnEnd); id != 3 {
		t.Fatalf("turn_end id = %d, want 3", id)
	}
	msgID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindMessage, Content: "崩溃的用户轮", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	if msgID != 4 {
		t.Fatalf("msg id = %d, want 4", msgID)
	}
	asstID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleAssistant, Content: "先看看",
		ToolCalls: []agent.ToolCall{{ID: "c1", Name: "get_current_time",
			Arguments: json.RawMessage(`{}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if asstID != 5 {
		t.Fatalf("assistant id = %d, want 5", asstID)
	}
	toolID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleTool, ToolCallID: "c1", Content: "2027-03-01 15:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	if toolID != 6 {
		t.Fatalf("tool id = %d, want 6", toolID)
	}
	injectID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindInject, Content: "[cron] 下一轮注入", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	if injectID != 7 {
		t.Fatalf("inject id = %d, want 7", injectID)
	}

	turnCtx := scope.WithTurnInitiator(sf.wakeCtx(), injectID, scope.TurnInitiatorInject)
	if gotID, gotKind, err := sf.w.SourceMessage(turnCtx, sf.sid); err != nil || gotID != injectID || gotKind != "inject" {
		t.Fatalf("ctx SourceMessage = (%d, %q, %v), want (%d, inject)", gotID, gotKind, err, injectID)
	}
	if _, err := noteToolFor(sf, now).Run(turnCtx, toolArgs(t, map[string]any{
		"reason": "x", "not_before": "2027-03-01 18:00",
	})); err == nil || !strings.Contains(err.Error(), "real user turns") {
		t.Fatalf("wake_note on cron inject turn after crashed tool step = %v, want rejection", err)
	}
	// 遗留路径同样保守地选 inject。
	if gotID, gotKind, err := sf.w.SourceMessage(context.Background(), sf.sid); err != nil || gotID != injectID || gotKind != "inject" {
		t.Fatalf("legacy SourceMessage = (%d, %q, %v), want (%d, inject)", gotID, gotKind, err, injectID)
	}
	if _, err := noteToolFor(sf, now).Run(sf.wakeCtx(), toolArgs(t, map[string]any{
		"reason": "x", "not_before": "2027-03-01 18:00",
	})); err == nil || !strings.Contains(err.Error(), "real user turns") {
		t.Fatalf("legacy wake_note on cron inject turn = %v, want rejection", err)
	}
}

// Reviewer probe (c)：真实 msg(3)（无 turn_end）+ 同轮 PreChat inject(4)。
// 发起人是 (3,msg)，wake_note 可用且 SourceMsgID=3（不是 inject 行）。
func TestSourceMessageProbeC_RealMsgThenPreChatInject(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)

	msgID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindMessage, Content: "晚点记得问我复查结果", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	if msgID != 3 {
		t.Fatalf("msg id = %d, want 3", msgID)
	}
	injectID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindInject, Content: "[todo nag] 继续", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	if injectID != 4 {
		t.Fatalf("inject id = %d, want 4", injectID)
	}

	// 生产路径：ctx 带本轮发起行 (3,msg)。
	turnCtx := scope.WithTurnInitiator(sf.wakeCtx(), msgID, scope.TurnInitiatorMsg)
	if gotID, gotKind, err := sf.w.SourceMessage(turnCtx, sf.sid); err != nil || gotID != msgID || gotKind != "msg" {
		t.Fatalf("ctx SourceMessage = (%d, %q, %v), want (%d, msg)", gotID, gotKind, err, msgID)
	}
	if _, err := noteToolFor(sf, now).Run(turnCtx, toolArgs(t, map[string]any{
		"reason": "想问问她复查结果", "not_before": "2027-03-01 18:00",
	})); err != nil {
		t.Fatalf("wake_note must be accepted on real user turn with PreChat inject: %v", err)
	}
	due, err := sf.w.DueIntents(context.Background(), time.Date(2027, 3, 1, 18, 30, 0, 0, loc))
	if err != nil || len(due) != 1 || due[0].SourceMsgID != msgID {
		t.Fatalf("due = %+v, err=%v; want source msg %d (not inject %d)", due, err, msgID, injectID)
	}

	// 遗留路径：会话开头/上一轮最终 assistant 之后的连续 user 行，最早 msg 即发起行。
	sf2 := newStoreFixture(t, now)
	msg2, err := sf2.sess.Append(sf2.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindMessage, Content: "真实用户消息", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sf2.sess.Append(sf2.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindInject, Content: "[todo nag] 继续", Channel: testChannel,
	}); err != nil {
		t.Fatal(err)
	}
	if gotID, gotKind, err := sf2.w.SourceMessage(context.Background(), sf2.sid); err != nil || gotID != msg2 || gotKind != "msg" {
		t.Fatalf("legacy SourceMessage = (%d, %q, %v), want (%d, msg)", gotID, gotKind, err, msg2)
	}
}

// ctx 发起行是权威来源：即使行序列有歧义也直接采用 ctx 值；ctx 指向已
// 回滚/不存在的行时退回遗留推断。
func TestSourceMessageContextInitiatorWinsAndFallsBackWhenMissing(t *testing.T) {
	loc := testLocation(t)
	now := time.Date(2027, 3, 1, 15, 0, 0, 0, loc)
	sf := newStoreFixture(t, now)

	if id := appendControlRow(t, sf, agent.KindTurnEnd); id != 3 {
		t.Fatalf("turn_end id = %d, want 3", id)
	}
	msgID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindMessage, Content: "真实用户轮", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	injectID, err := sf.sess.Append(sf.scopeCtx(), agent.Message{
		Role: agent.RoleUser, Kind: agent.KindInject, Content: "[todo nag] 继续", Channel: testChannel,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 轮前行序列启发式会选 inject，但 ctx 发起行 (msgID,msg) 必须胜出。
	turnCtx := scope.WithTurnInitiator(sf.wakeCtx(), msgID, scope.TurnInitiatorMsg)
	if gotID, gotKind, err := sf.w.SourceMessage(turnCtx, sf.sid); err != nil || gotID != msgID || gotKind != "msg" {
		t.Fatalf("ctx SourceMessage = (%d, %q, %v), want (%d, msg)", gotID, gotKind, err, msgID)
	}
	// 指向不存在行的 ctx（例如已被回滚）→ 退回遗留推断（此形态选 inject）。
	missingCtx := scope.WithTurnInitiator(sf.wakeCtx(), 99999, scope.TurnInitiatorMsg)
	if gotID, gotKind, err := sf.w.SourceMessage(missingCtx, sf.sid); err != nil || gotID != injectID || gotKind != "inject" {
		t.Fatalf("missing ctx row SourceMessage = (%d, %q, %v), want (%d, inject)", gotID, gotKind, err, injectID)
	}
}
