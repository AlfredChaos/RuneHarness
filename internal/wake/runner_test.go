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
)

func gateSkipReply() agent.Response {
	return replyText(`{"go":false,"why":"时机不合适","angle":""}`, nil)
}

func gateGoReply() agent.Response {
	return replyText(`{"go":true,"why":"可以自然问问","angle":"关心复查结果"}`,
		&agent.Usage{Prompt: 500, Completion: 30})
}

// 每条硬过滤都必须证明：不调 gate、不跑完整轮、不落 assistant 消息、
// 日志记录过滤原因、意图终止（dropped）。
func TestHardFiltersPreventSend(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(rf *runnerFixture) (intentID string)
		reason string
	}{
		{
			name: "expired",
			setup: func(rf *runnerFixture) string {
				return rf.queuedIntent(rf.now.Add(-10*time.Minute), rf.now.Add(-time.Minute)).ID
			},
			reason: ReasonExpired,
		},
		{
			name: "quiet_hours",
			setup: func(rf *runnerFixture) string {
				loc := testLocation(t)
				rf.now = time.Date(2027, 3, 1, 23, 30, 0, 0, loc)
				rf.setLastUserAt(rf.sid, rf.now.Add(-10*24*time.Hour))
				return rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(90*time.Minute)).ID
			},
			reason: ReasonQuietHours,
		},
		{
			name: "muted",
			setup: func(rf *runnerFixture) string {
				if err := rf.w.PutSettings(context.Background(), testTenant, testChat, Settings{Muted: true}); err != nil {
					rf.t.Fatal(err)
				}
				return rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
			},
			reason: ReasonMuted,
		},
		{
			name: "daily_cap",
			setup: func(rf *runnerFixture) string {
				for range 3 {
					rf.t.Helper()
					if err := rf.w.Log(context.Background(), LogEntry{
						At: rf.now.Add(-3 * time.Hour), TenantID: testTenant, ChatID: testChat,
						Stage: StageTurn, Outcome: OutcomeSent,
					}); err != nil {
						rf.t.Fatal(err)
					}
				}
				return rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
			},
			reason: ReasonDailyCap,
		},
		{
			name: "min_gap",
			setup: func(rf *runnerFixture) string {
				if err := rf.w.Log(context.Background(), LogEntry{
					At: rf.now.Add(-time.Hour), TenantID: testTenant, ChatID: testChat,
					Stage: StageTurn, Outcome: OutcomeSent,
				}); err != nil {
					rf.t.Fatal(err)
				}
				return rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
			},
			reason: ReasonMinGap,
		},
		{
			name: "active_conversation",
			setup: func(rf *runnerFixture) string {
				rf.setLastUserAt(rf.sid, rf.now.Add(-30*time.Minute))
				return rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
			},
			reason: ReasonActiveConv,
		},
		{
			name: "no_reply_backoff",
			setup: func(rf *runnerFixture) string {
				if err := rf.w.PutSettings(context.Background(), testTenant, testChat, Settings{Backoff: 2}); err != nil {
					rf.t.Fatal(err)
				}
				if err := rf.w.Log(context.Background(), LogEntry{
					At: rf.now.Add(-3 * time.Hour), TenantID: testTenant, ChatID: testChat,
					Stage: StageTurn, Outcome: OutcomeSent,
				}); err != nil {
					rf.t.Fatal(err)
				}
				return rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
			},
			reason: ReasonBackoff,
		},
		{
			name: "gate_daily_cap",
			setup: func(rf *runnerFixture) string {
				for range 4 {
					if err := rf.w.Log(context.Background(), LogEntry{
						At: rf.now.Add(-time.Hour), TenantID: testTenant, ChatID: testChat,
						Stage: StageGate, GateResult: "skip",
					}); err != nil {
						rf.t.Fatal(err)
					}
				}
				return rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
			},
			reason: ReasonGateDailyCap,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rf := newRunnerFixture(t)
			id := tc.setup(rf)
			rf.handle(id)
			if n := rf.gateLLM.callCount(); n != 0 {
				t.Fatalf("hard filter must not call gate LLM, calls=%d", n)
			}
			if n := rf.runs.Load(); n != 0 {
				t.Fatalf("hard filter must not run a full turn, runs=%d", n)
			}
			if rows := rf.assistantRows(); len(rows) != 0 {
				t.Fatalf("no assistant message may be written, got %+v", rows)
			}
			if st := rf.intentState(id); st != StateDropped {
				t.Fatalf("intent state = %s, want dropped", st)
			}
			logs := rf.logs()
			last := logs[len(logs)-1]
			if last.Stage != StageDelivery || last.HardFilterReason != tc.reason ||
				last.Outcome != OutcomeDropped {
				t.Fatalf("delivery log = %+v, want reason %q", last, tc.reason)
			}
		})
	}
}

func TestCronSourcedSentCountsTowardDailyCap(t *testing.T) {
	rf := newRunnerFixture(t)
	ctx := context.Background()
	// 3 条今日 sent：2 条主动 + 1 条模型自建 cron 送达
	for _, src := range []struct{ source, stage string }{
		{"wake", StageTurn}, {"wake", StageTurn}, {"cron", StageCron},
	} {
		if err := rf.w.Log(ctx, LogEntry{
			At: rf.now.Add(-time.Hour), TenantID: testTenant, ChatID: testChat,
			Source: src.source, Stage: src.stage, Outcome: OutcomeSent,
		}); err != nil {
			t.Fatal(err)
		}
	}
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.handle(id)
	logs := rf.logs()
	if last := logs[len(logs)-1]; last.HardFilterReason != ReasonDailyCap {
		t.Fatalf("self cron send must count toward daily cap, got %+v", last)
	}
	if rf.gateLLM.callCount() != 0 || rf.runs.Load() != 0 {
		t.Fatal("capped intent must not reach gate/turn")
	}
}

// 配额边界：模型自建 cron（origin=self）计入 sent 配额；用户明确要求的
// 提醒（默认 origin）不计。
func TestRecordCronDeliveryQuotaBoundary(t *testing.T) {
	rf := newRunnerFixture(t)
	ctx := context.Background()
	if err := RecordCronDelivery(ctx, rf.w, testTenant, testChat, "task-user", ""); err != nil {
		t.Fatal(err)
	}
	if err := RecordCronDelivery(ctx, rf.w, testTenant, testChat, "task-user2", cron.OriginUser); err != nil {
		t.Fatal(err)
	}
	since := DayStart(time.Now(), "Asia/Shanghai")
	n, last, err := rf.w.SentSince(ctx, testTenant, testChat, since)
	if err != nil || n != 0 || !last.IsZero() {
		t.Fatalf("user-requested reminders must not count toward quota: n=%d last=%s err=%v", n, last, err)
	}
	if err := RecordCronDelivery(ctx, rf.w, testTenant, testChat, "task-self", cron.OriginSelf); err != nil {
		t.Fatal(err)
	}
	n, _, err = rf.w.SentSince(ctx, testTenant, testChat, since)
	if err != nil || n != 1 {
		t.Fatalf("self-origin cron must count toward quota: n=%d err=%v", n, err)
	}
}

func TestGateSkipRunsNoFullTurnAndNoMessage(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateSkipReply(), nil)
	rf.handle(id)

	if n := rf.gateLLM.callCount(); n != 1 {
		t.Fatalf("gate calls = %d, want 1", n)
	}
	if len(rf.gateLLM.specsAt(0)) != 0 {
		t.Fatalf("gate must be called without tools: %v", rf.gateLLM.specsAt(0))
	}
	if n := rf.runs.Load(); n != 0 {
		t.Fatalf("gate skip must not run full turn, runs=%d", n)
	}
	if n := rf.harnessLLM.callCount(); n != 0 {
		t.Fatalf("full-turn llm calls = %d, want 0", n)
	}
	if rows := rf.assistantRows(); len(rows) != 0 {
		t.Fatalf("gate skip must not write assistant message: %+v", rows)
	}
	if st := rf.intentState(id); st != StateSkipped {
		t.Fatalf("state = %s, want skipped", st)
	}
	var gateLog *LogEntry
	logs := rf.logs()
	for i := range logs {
		if logs[i].Stage == StageGate {
			gateLog = &logs[i]
		}
	}
	if gateLog == nil || gateLog.GateResult != "skip" || gateLog.Outcome != OutcomeSkipped ||
		gateLog.GateReason != "时机不合适" || gateLog.GateTokens != 0 {
		t.Fatalf("gate log = %+v", gateLog)
	}
}

func TestGateErrorTreatedAsSkip(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(agent.Response{}, errors.New("gate down"))
	rf.handle(id)

	if n := rf.runs.Load(); n != 0 {
		t.Fatalf("gate error must not run full turn, runs=%d", n)
	}
	if rows := rf.assistantRows(); len(rows) != 0 {
		t.Fatalf("gate error must leave no assistant message: %+v", rows)
	}
	if st := rf.intentState(id); st != StateSkipped {
		t.Fatalf("state = %s, want skipped", st)
	}
	logs := rf.logs()
	last := logs[len(logs)-1]
	if last.Stage != StageGate || last.GateResult != "error" || last.Outcome != OutcomeSkipped {
		t.Fatalf("gate error log = %+v", last)
	}
}

func TestGateGoSendsOneTurnAndAuditsWithoutMessageBody(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	const reply = "复查结果怎么样啦？"
	rf.harnessLLM.push(replyText(reply, &agent.Usage{Prompt: 1000, Completion: 50}), nil)
	rf.handle(id)

	if n := rf.runs.Load(); n != 1 {
		t.Fatalf("full turn runs = %d, want 1", n)
	}
	texts := rf.visibleAssistantTexts()
	if len(texts) != 1 || texts[0] != reply {
		t.Fatalf("assistant messages = %v", texts)
	}
	if st := rf.intentState(id); st != StateDone {
		t.Fatalf("state = %s, want done", st)
	}
	// 完整轮 prompt：隐藏注入（KindInject）+ 时间锚 + 证据 + 单条短消息约束 + 边界提醒
	turnHist := rf.harnessLLM.historyAt(0)
	last := turnHist[len(turnHist)-1]
	if last.Role != agent.RoleUser || last.Kind != agent.KindInject {
		t.Fatalf("proactive prompt must be hidden inject: %+v", last)
	}
	for _, want := range []string{"2027-03-01 15:00", "想问问她复查结果", "她说今天会去复查", "只发一条", "边界提醒"} {
		if !strings.Contains(last.Content, want) {
			t.Errorf("proactive prompt missing %q", want)
		}
	}
	// gate 输入含最近消息与候选
	gatePrompt := rf.gateLLM.historyAt(0)[1].Content
	for _, want := range []string{"身体很不舒服", "想问问她复查结果"} {
		if !strings.Contains(gatePrompt, want) {
			t.Errorf("gate prompt missing %q", want)
		}
	}
	// 日志：gate go + full_turn sent + token/退避计数
	var gateLog, turnLog *LogEntry
	logs := rf.logs()
	for i := range logs {
		switch logs[i].Stage {
		case StageGate:
			gateLog = &logs[i]
		case StageTurn:
			turnLog = &logs[i]
		}
	}
	// 假 LLM 亚毫秒返回，latency_ms 允许为 0；真实调用由 llm 客户端计时上级统计
	if gateLog == nil || gateLog.GateResult != "go" || gateLog.GateTokens != 530 ||
		gateLog.GateLatencyMS < 0 || gateLog.GateAngle != "关心复查结果" {
		t.Fatalf("gate log = %+v", gateLog)
	}
	if turnLog == nil || turnLog.Outcome != OutcomeSent || turnLog.TurnTokens != 1050 || turnLog.Backoff != 1 {
		t.Fatalf("full-turn log = %+v", turnLog)
	}
	st, _ := rf.w.Settings(context.Background(), testTenant, testChat)
	if st.Backoff != 1 {
		t.Fatalf("backoff = %d, want 1", st.Backoff)
	}
	// 日志不含消息正文（用户原话与熊发出的消息都不许出现）
	for _, col := range rf.logTextColumns() {
		if strings.Contains(col, reply) || strings.Contains(col, "身体很不舒服") {
			t.Fatalf("wake_log must not contain message bodies, found %q", col)
		}
	}
	// 主动轮不触发命名
	if n := rf.named.Load(); n != 0 {
		t.Fatalf("proactive turn must not trigger naming, named=%d", n)
	}
}

func TestEmptyOutputIsSilentNoVisibleMessage(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	rf.harnessLLM.push(replyText("", &agent.Usage{Prompt: 800, Completion: 0}), nil)
	rf.handle(id)

	if n := rf.runs.Load(); n != 1 {
		t.Fatalf("full turn should have run once, runs=%d", n)
	}
	if rows := rf.assistantRows(); len(rows) != 0 {
		t.Fatalf("empty output must not persist any assistant message: %+v", rows)
	}
	if st := rf.intentState(id); st != StateDone {
		t.Fatalf("state = %s, want done", st)
	}
	logs := rf.logs()
	last := logs[len(logs)-1]
	if last.Stage != StageTurn || last.Outcome != OutcomeSilent {
		t.Fatalf("empty output log = %+v", last)
	}
	st, _ := rf.w.Settings(context.Background(), testTenant, testChat)
	if st.Backoff != 0 {
		t.Fatalf("silent turn must not increment backoff: %d", st.Backoff)
	}
}

func TestFailedOutputIsSilentNoNotice(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	rf.harnessLLM.push(agent.Response{}, errors.New("llm exploded"))
	rf.handle(id)

	if n := rf.runs.Load(); n != 1 {
		t.Fatalf("runs = %d, want 1", n)
	}
	if rows := rf.assistantRows(); len(rows) != 0 {
		t.Fatalf("failed turn must not leave any assistant message/notice: %+v", rows)
	}
	for _, m := range rf.rawHistory() {
		if strings.Contains(m.Content, "定时任务") {
			t.Fatalf("proactive turn must not write cron-style notice: %q", m.Content)
		}
	}
	logs := rf.logs()
	last := logs[len(logs)-1]
	if last.Stage != StageTurn || last.Outcome != OutcomeSilent {
		t.Fatalf("failed turn log = %+v", last)
	}
}

func TestProactiveTurnToolWhitelistOnlyReadOnly(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	rf.gateLLM.push(gateGoReply(), nil)
	// 每轮工具预算 4 次（issue #14）：第一批 3 个调用，第二批 2 个（第 5 个
	// 先被预算拒绝，第 4 个 cron_create 被主动轮白名单拒绝）。
	rf.harnessLLM.push(replyTools(
		agent.ToolCall{ID: "c1", Name: "memory", Arguments: json.RawMessage(`{"op":"read","name":"bond-alice"}`)},
		agent.ToolCall{ID: "c2", Name: "memory", Arguments: json.RawMessage(`{"op":"save","name":"x","body":"y"}`)},
		agent.ToolCall{ID: "c3", Name: "get_current_time", Arguments: json.RawMessage(`{}`)},
	), nil)
	rf.harnessLLM.push(replyTools(
		agent.ToolCall{ID: "c4", Name: "cron_create", Arguments: json.RawMessage(`{"cron":"* * * * *","prompt":"x"}`)},
		agent.ToolCall{ID: "c5", Name: "run_command", Arguments: json.RawMessage(`{"command":"rm -rf /"}`)},
	), nil)
	rf.harnessLLM.push(replyText("想问下你复查结果怎么样？", &agent.Usage{Prompt: 900, Completion: 20}), nil)
	rf.handle(id)

	if n := rf.harnessLLM.callCount(); n != 3 {
		t.Fatalf("expected 3 llm steps (tools, tools, answer), calls=%d", n)
	}
	// 模型在主动轮只看到白名单工具的 schema
	specs := rf.harnessLLM.specsAt(0)
	if len(specs) != 2 || specs[0] != "get_current_time" || specs[1] != "memory" {
		t.Fatalf("proactive turn specs = %v, want [get_current_time memory]", specs)
	}
	// 只读 memory op 被执行；写 op 与其它工具被硬拒绝（未到达 registry）
	if got := rf.spies["memory"].count(); got != 1 {
		t.Fatalf("memory spy calls = %d, want 1 (only read)", got)
	}
	if raw := rf.spies["memory"].callsRaw(); len(raw) != 1 || !strings.Contains(string(raw[0]), `"read"`) {
		t.Fatalf("memory spy args = %s", raw)
	}
	if got := rf.spies["get_current_time"].count(); got != 1 {
		t.Fatalf("get_current_time calls = %d, want 1", got)
	}
	if got := rf.spies["cron_create"].count(); got != 0 {
		t.Fatalf("cron_create must be blocked in proactive turn, calls=%d", got)
	}
	if got := rf.spies["run_command"].count(); got != 0 {
		t.Fatalf("run_command must be blocked in proactive turn, calls=%d", got)
	}
	if texts := rf.visibleAssistantTexts(); len(texts) != 1 || texts[0] != "想问下你复查结果怎么样？" {
		t.Fatalf("assistant texts = %v", texts)
	}
	logs := rf.logs()
	last := logs[len(logs)-1]
	if last.Stage != StageTurn || last.Outcome != OutcomeSent || last.TurnTokens != 920 {
		t.Fatalf("full-turn log = %+v", last)
	}
}

// 用户在上次主动消息之后说过话：本次送达前退避计数必须先归零再 +1，
// 不能把旧的未回复计数叠加到新的一轮。
func TestSendResetsStaleBackoffBeforeIncrement(t *testing.T) {
	rf := newRunnerFixture(t)
	ctx := context.Background()
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	if err := rf.w.PutSettings(ctx, testTenant, testChat, Settings{Backoff: 2}); err != nil {
		t.Fatal(err)
	}
	if err := rf.w.Log(ctx, LogEntry{
		At: rf.now.Add(-3 * time.Hour), TenantID: testTenant, ChatID: testChat,
		Stage: StageTurn, Outcome: OutcomeSent,
	}); err != nil {
		t.Fatal(err)
	}
	// 用户 2 小时前说过话（上次主动消息在 3 小时前）：既不活跃（>90m）也已回复
	rf.setLastUserAt(rf.sid, rf.now.Add(-2*time.Hour))
	rf.gateLLM.push(gateGoReply(), nil)
	rf.harnessLLM.push(replyText("最近还好吗？", nil), nil)
	rf.handle(id)

	if n := rf.runs.Load(); n != 1 {
		t.Fatalf("turn should run once (backoff reset by user reply), runs=%d", n)
	}
	st, _ := rf.w.Settings(ctx, testTenant, testChat)
	if st.Backoff != 1 {
		t.Fatalf("backoff after send = %d, want 1 (reset then +1)", st.Backoff)
	}
}

func TestNormalTurnStillNamesAndSeesFullTools(t *testing.T) {
	rf := newRunnerFixture(t)
	key := runner.ChatKey{TenantID: testTenant, Channel: testChannel, ChatID: testChat, SubjectID: testSubject}
	rf.harnessLLM.push(replyText("你好", nil), nil)
	if err := rf.mgr.Submit(context.Background(), key, runner.TurnInput{Prompt: "在吗"}); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 2*time.Second, func() bool { return !rf.mgr.Active(context.Background(), key) && rf.named.Load() == 1 }) {
		t.Fatalf("normal turn should trigger OnTurnComplete/naming, named=%d", rf.named.Load())
	}
	specs := rf.harnessLLM.specsAt(0)
	if len(specs) != 4 {
		t.Fatalf("normal turn should see all registered tools, got %v", specs)
	}
}

func TestDeliveryRecheckDropsWhenUserReturns(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	// 入队后、投递前用户发来新消息 → 投递前复查必须丢弃
	rf.setLastUserAt(rf.sid, rf.now.Add(-time.Minute))
	rf.handle(id)

	if n := rf.gateLLM.callCount(); n != 0 {
		t.Fatalf("delivery recheck must skip gate, calls=%d", n)
	}
	if n := rf.runs.Load(); n != 0 {
		t.Fatalf("delivery recheck must skip full turn, runs=%d", n)
	}
	if rows := rf.assistantRows(); len(rows) != 0 {
		t.Fatalf("dropped intent must leave no message: %+v", rows)
	}
	if st := rf.intentState(id); st != StateDropped {
		t.Fatalf("state = %s, want dropped", st)
	}
	logs := rf.logs()
	last := logs[len(logs)-1]
	if last.Stage != StageDelivery || last.HardFilterReason != ReasonActiveConv || last.Outcome != OutcomeDropped {
		t.Fatalf("delivery recheck log = %+v", last)
	}
}

func TestDeliverySkipsWhenGateCapReachedBetweenEvaluateAndDelivery(t *testing.T) {
	rf := newRunnerFixture(t)
	id := rf.queuedIntent(rf.now.Add(-time.Minute), rf.now.Add(time.Hour)).ID
	for range 4 {
		if err := rf.w.Log(context.Background(), LogEntry{
			At: rf.now.Add(-time.Hour), TenantID: testTenant, ChatID: testChat,
			Stage: StageGate, GateResult: "skip",
		}); err != nil {
			t.Fatal(err)
		}
	}
	rf.handle(id)
	if n := rf.gateLLM.callCount(); n != 0 {
		t.Fatalf("gate cap must skip gate call, calls=%d", n)
	}
	if st := rf.intentState(id); st != StateDropped {
		t.Fatalf("state = %s, want dropped", st)
	}
}
