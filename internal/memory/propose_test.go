package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"runeharness/internal/scope"
)

func runPropose(t *testing.T, tool interface {
	Run(context.Context, json.RawMessage) (string, error)
}, ctx context.Context, args string) string {
	t.Helper()
	out, err := tool.Run(ctx, json.RawMessage(args))
	if err != nil {
		t.Fatalf("propose %s failed: %v", args, err)
	}
	return out
}

// 「记住…」→ 当轮回执（记下了：哪条、下一轮生效）；下一轮 system 带新内容。
func TestProposeAddReceiptAndNextTurnSystem(t *testing.T) {
	m, ctx := newTestMem(t)
	tool := m.ChatTool()
	before, _ := m.Version(ctx)
	out := runPropose(t, tool, ctx,
		`{"op":"propose","name":"prefers-brief","type":"user","description":"回复偏好",`+
			`"body":"用户偏好简洁回复，只给结论","reason":"用户明确要求记住"}`)
	for _, want := range []string{"decision: add", "status: saved", "记下了：《prefers-brief》", "下一轮起生效"} {
		if !strings.Contains(out, want) {
			t.Fatalf("add receipt missing %q:\n%s", want, out)
		}
	}
	r, err := m.store.Get(ctx, "prefers-brief")
	if err != nil || r.Body != "用户偏好简洁回复，只给结论" {
		t.Fatalf("proposed row not saved: %+v err=%v", r, err)
	}
	hist, _ := m.store.History(ctx, "prefers-brief")
	if len(hist) != 1 || hist[0].Op != "upsert" {
		t.Fatalf("memory_log not written: %+v", hist)
	}
	after, _ := m.Version(ctx)
	if after <= before {
		t.Fatalf("version did not advance: %d -> %d", before, after)
	}
	// 下一轮（另一会话、同空间）system 渲染带新正文。
	rd, err := m.Render(ctxFor("t1", "/ws/proj", "s2"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rd.Text, "用户偏好简洁回复，只给结论") {
		t.Fatalf("next-turn render missing new memory:\n%s", rd.Text)
	}
}

func TestProposeUpdateAdditiveAndSupersedeSameName(t *testing.T) {
	m, ctx := newTestMem(t)
	tool := m.ChatTool()
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "reply-style", Type: "user",
		Descr: "回复偏好", Body: "用户偏好简洁回复",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	// 新正文包含旧正文 = 增量 → update。
	out := runPropose(t, tool, ctx,
		`{"op":"propose","name":"reply-style","type":"user","description":"回复偏好",`+
			`"body":"用户偏好简洁回复\n只给结论","reason":"补充"}`)
	if !strings.Contains(out, "decision: update") || !strings.Contains(out, "记下了：《reply-style》已更新") {
		t.Fatalf("additive propose should update:\n%s", out)
	}
	hist, _ := m.store.History(ctx, "reply-style")
	if len(hist) != 2 || hist[0].Op != "update" {
		t.Fatalf("update log: %+v", hist)
	}
	// 明确改口信号（现在/不再）→ supersede，旧值留流水。
	out = runPropose(t, tool, ctx,
		`{"op":"propose","name":"reply-style","type":"user","description":"回复偏好",`+
			`"body":"用户现在只要结论，不再展开","reason":"用户改口"}`)
	if !strings.Contains(out, "decision: supersede") || !strings.Contains(out, "旧版作废") {
		t.Fatalf("change cue should supersede:\n%s", out)
	}
	hist, _ = m.store.History(ctx, "reply-style")
	if hist[0].Op != "supersede" || hist[0].OldBody != "用户偏好简洁回复\n只给结论" {
		t.Fatalf("supersede log: %+v", hist[0])
	}
}

func TestProposeSupersedeCrossNameInvalidatesOld(t *testing.T) {
	m, ctx := newTestMem(t)
	tool := m.ChatTool()
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "likes-coffee", Type: "user",
		Descr: "饮品偏好", Body: "用户喜欢咖啡", Entities: []string{"user"},
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	out := runPropose(t, tool, ctx,
		`{"op":"propose","name":"likes-tea","type":"user","description":"饮品偏好",`+
			`"body":"用户现在喜欢茶，不喝咖啡","reason":"用户改口","entities":["user"]}`)
	for _, want := range []string{"decision: supersede", "target: likes-coffee", "记下了：《likes-tea》已替代《likes-coffee》"} {
		if !strings.Contains(out, want) {
			t.Fatalf("cross-name supersede missing %q:\n%s", want, out)
		}
	}
	old, err := m.store.Get(ctx, "likes-coffee")
	if err != nil || !old.Invalid() || old.Body != "用户喜欢咖啡" {
		t.Fatalf("old entry should stay invalidated (not deleted): %+v err=%v", old, err)
	}
	hist, _ := m.store.History(ctx, "likes-coffee")
	if len(hist) != 2 || hist[0].Op != "invalidate" {
		t.Fatalf("old history should show invalidate: %+v", hist)
	}
	heads, _ := m.store.List(ctx)
	if len(heads) != 1 || heads[0].Name != "likes-tea" {
		t.Fatalf("index must show only the new active entry: %+v", heads)
	}
	rd, _ := m.Render(ctx)
	if strings.Contains(rd.Text, "用户喜欢咖啡") {
		t.Fatalf("invalidated body leaked into render:\n%s", rd.Text)
	}
}

// 线上事故回归（issue #39）：ask 时目标是 boyfriend-cat，确认轮模型在
// related 里加 life-habits 不能把落库目标挤走；life-habits 必须保持有效。
func TestProposeConfirmLandsOnPendingTargetNotRelated(t *testing.T) {
	m, ctx := newCompanionMem(t, testSoul)
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "boyfriend-cat", Type: "persona",
			Descr: "男友和猫：男朋友是程序员，家里有只猫", Body: "男朋友是程序员，我们养了一只猫"},
		{Kind: "upsert", Name: "life-habits", Type: "persona",
			Descr: "生活习惯：晚睡晚起", Body: "习惯晚睡晚起，周末补觉"},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	tool := m.ChatTool()
	base := `"op":"propose","name":"alfred-job-programmer","type":"persona",` +
		`"description":"男朋友是程序员","body":"男朋友是程序员，写 Go 后端",` +
		`"reason":"用户主动要求记一下"`
	out := runPropose(t, tool, ctx, `{`+base+`}`)
	for _, want := range []string{"decision: ask", "target: boyfriend-cat", "question: 和《boyfriend-cat》冲突"} {
		if !strings.Contains(out, want) {
			t.Fatalf("ask missing %q:\n%s", want, out)
		}
	}
	// 确认轮：模型额外把 life-habits 放进 related（此前会把 4 分目标挤掉）。
	out = runPropose(t, tool, ctx, `{`+base+`,"related":["life-habits"],"confirm":true}`)
	for _, want := range []string{"decision: supersede", "target: boyfriend-cat", "status: saved"} {
		if !strings.Contains(out, want) {
			t.Fatalf("confirm missing %q:\n%s", want, out)
		}
	}
	row, err := m.store.Get(ctx, "alfred-job-programmer")
	if err != nil || row.Invalid() || row.Supersedes != "boyfriend-cat" {
		t.Fatalf("new row should supersede boyfriend-cat: %+v err=%v", row, err)
	}
	old, _ := m.store.Get(ctx, "boyfriend-cat")
	if !old.Invalid() {
		t.Fatalf("boyfriend-cat should be invalidated: %+v", old)
	}
	habits, _ := m.store.Get(ctx, "life-habits")
	if habits.Invalid() || habits.Body != "习惯晚睡晚起，周末补觉" {
		t.Fatalf("life-habits must stay active and untouched: %+v", habits)
	}
}

// confirm 时 pending 记录的 target 已被删除/失效，或与本次提案明显不符：
// 不落库，绝不换目标写库。
func TestProposeConfirmRequiresValidPendingTarget(t *testing.T) {
	seed := func(t *testing.T, m *Memory, ctx context.Context) {
		t.Helper()
		if err := m.store.ApplyOps(ctx, []Op{
			{Kind: "upsert", Name: "boyfriend-cat", Type: "persona",
				Descr: "男友和猫：男朋友是程序员，家里有只猫", Body: "男朋友是程序员，我们养了一只猫"},
			{Kind: "upsert", Name: "life-habits", Type: "persona",
				Descr: "生活习惯：晚睡晚起", Body: "习惯晚睡晚起"},
		}, "s1"); err != nil {
			t.Fatal(err)
		}
	}
	base := `"op":"propose","name":"alfred-job-programmer","type":"persona",` +
		`"description":"男朋友是程序员","body":"男朋友是程序员，写 Go 后端",` +
		`"reason":"用户主动要求记一下"`
	ask := func(t *testing.T, m *Memory, ctx context.Context) {
		t.Helper()
		out := runPropose(t, m.ChatTool(), ctx, `{`+base+`}`)
		if !strings.Contains(out, "decision: ask") || !strings.Contains(out, "target: boyfriend-cat") {
			t.Fatalf("setup ask: \n%s", out)
		}
	}

	cases := []struct {
		name    string
		before  func(t *testing.T, m *Memory, ctx context.Context)
		confirm string
	}{
		{
			name: "target-deleted",
			before: func(t *testing.T, m *Memory, ctx context.Context) {
				if err := m.store.ApplyOps(ctx, []Op{{Kind: "delete", Name: "boyfriend-cat"}}, "s1"); err != nil {
					t.Fatal(err)
				}
			},
			confirm: `{` + base + `,"related":["life-habits"],"confirm":true}`,
		},
		{
			name: "target-invalidated",
			before: func(t *testing.T, m *Memory, ctx context.Context) {
				if err := m.store.ApplyOps(ctx, []Op{{Kind: "invalidate", Name: "boyfriend-cat", Reason: "forgotten"}}, "s1"); err != nil {
					t.Fatal(err)
				}
			},
			confirm: `{` + base + `,"related":["life-habits"],"confirm":true}`,
		},
		{
			name:   "proposal-mismatch",
			before: func(t *testing.T, m *Memory, ctx context.Context) {},
			confirm: `{"op":"propose","name":"alfred-job-programmer","type":"persona",` +
				`"description":"周末爱看电影","body":"周末喜欢一个人看电影",` +
				`"reason":"用户确认","related":["life-habits"],"confirm":true}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, ctx := newCompanionMem(t, testSoul)
			seed(t, m, ctx)
			ask(t, m, ctx)
			tc.before(t, m, ctx)
			out := runPropose(t, m.ChatTool(), ctx, tc.confirm)
			if !strings.Contains(out, "decision: reject") || !strings.Contains(out, "status: not_saved") {
				t.Fatalf("confirm must not land:\n%s", out)
			}
			if _, err := m.store.Get(ctx, "alfred-job-programmer"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("proposal must not be saved: err=%v", err)
			}
			habits, _ := m.store.Get(ctx, "life-habits")
			if habits.Invalid() {
				t.Fatalf("life-habits must not be replaced: %+v", habits)
			}
		})
	}
}

// related-only 命中只是候选入池理由，不算同题冲突：新条应能直接 add。
func TestProposeRelatedOnlyIsNotConflict(t *testing.T) {
	m, ctx := newCompanionMem(t, testSoul)
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "life-habits", Type: "persona",
		Descr: "生活习惯：晚睡晚起", Body: "习惯晚睡晚起",
		Entities: []string{"user"},
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	out := runPropose(t, m.ChatTool(), ctx,
		`{"op":"propose","name":"weekend-movies","type":"persona",`+
			`"description":"周末爱看电影","body":"周末喜欢一个人看电影",`+
			`"reason":"用户提到","entities":["user"],"related":["life-habits"]}`)
	if !strings.Contains(out, "decision: add") || !strings.Contains(out, "status: saved") {
		t.Fatalf("related-only should add, not conflict:\n%s", out)
	}
	row, err := m.store.Get(ctx, "weekend-movies")
	if err != nil || row.Invalid() {
		t.Fatalf("new row not saved: %+v err=%v", row, err)
	}
	habits, _ := m.store.Get(ctx, "life-habits")
	if habits.Invalid() {
		t.Fatalf("related-only target must stay valid: %+v", habits)
	}
}

func TestProposeConflictAsksThenConfirms(t *testing.T) {
	m, ctx := newTestMem(t)
	tool := m.ChatTool()
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "likes-coffee", Type: "user",
		Descr: "饮品偏好", Body: "用户喜欢咖啡", Entities: []string{"user"},
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	args := `{"op":"propose","name":"likes-tea","type":"user","description":"饮品偏好",` +
		`"body":"用户喜欢茶","reason":"用户提到","entities":["user"]}`
	out := runPropose(t, tool, ctx, args)
	for _, want := range []string{"decision: ask", "status: queued", "question: 和《likes-coffee》冲突，保留哪个？"} {
		if !strings.Contains(out, want) {
			t.Fatalf("conflict ask missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "我不能记") {
		t.Fatalf("ask must not refuse to remember:\n%s", out)
	}
	if _, err := m.store.Get(ctx, "likes-tea"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("conflict ask must not save: err=%v", err)
	}
	old, _ := m.store.Get(ctx, "likes-coffee")
	if old.Invalid() || old.Body != "用户喜欢咖啡" {
		t.Fatalf("conflict ask must not overwrite old entry: %+v", old)
	}
	if !m.hasPending(ctx, "likes-tea") {
		t.Fatal("ask must queue the proposal for confirmation")
	}
	// 用户确认后带 confirm=true 再提交 → 落库并失效旧条。
	out = runPropose(t, tool, ctx,
		`{"op":"propose","name":"likes-tea","type":"user","description":"饮品偏好",`+
			`"body":"用户喜欢茶","reason":"用户确认保留新的","entities":["user"],"confirm":true}`)
	if !strings.Contains(out, "decision: supersede") || !strings.Contains(out, "status: saved") {
		t.Fatalf("confirmed conflict should supersede:\n%s", out)
	}
	old, _ = m.store.Get(ctx, "likes-coffee")
	if !old.Invalid() {
		t.Fatalf("confirmed new entry should invalidate old: %+v", old)
	}
	if m.hasPending(ctx, "likes-tea") {
		t.Fatal("pending must be cleared after apply")
	}
}

func TestProposeL0RequiresExplicitConfirmation(t *testing.T) {
	m, ctx := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	tool := m.ChatTool()
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "story-rules", Type: "expression",
		Descr: "讲故事规则", Body: "旧规则：只写她指定的角色",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	args := `{"op":"propose","name":"story-rules","type":"expression","description":"讲故事规则",` +
		`"body":"讲故事规则：先给一句话梗概","reason":"调整规则"}`
	// 未确认：只排队并问一句，不落库。
	out := runPropose(t, tool, ctx, args)
	if !strings.Contains(out, "decision: ask") || !strings.Contains(out, "修改规则《story-rules》需要你确认") {
		t.Fatalf("L0 propose should ask for confirmation:\n%s", out)
	}
	row, _ := m.store.Get(ctx, "story-rules")
	if row.Body != "旧规则：只写她指定的角色" {
		t.Fatalf("L0 must not land without confirmation: %q", row.Body)
	}
	// 用户确认后带 confirm=true → 落库。
	out = runPropose(t, tool, ctx,
		strings.TrimSuffix(args, "}")+`,"confirm":true}`)
	if !strings.Contains(out, "status: saved") {
		t.Fatalf("confirmed L0 propose should save:\n%s", out)
	}
	row, _ = m.store.Get(ctx, "story-rules")
	if row.Body != "讲故事规则：先给一句话梗概" {
		t.Fatalf("confirmed L0 body = %q", row.Body)
	}
}

func TestProposeL0ConfirmWithoutPendingRejected(t *testing.T) {
	m, ctx := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "story-rules", Type: "expression",
		Descr: "讲故事规则", Body: "旧规则",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	out := runPropose(t, m.ChatTool(), ctx,
		`{"op":"propose","name":"story-rules","type":"expression","description":"讲故事规则",`+
			`"body":"新规则","reason":"改","confirm":true}`)
	if !strings.Contains(out, "decision: reject") || !strings.Contains(out, "no pending proposal") {
		t.Fatalf("confirm without prior ask must be rejected:\n%s", out)
	}
	row, _ := m.store.Get(ctx, "story-rules")
	if row.Body != "旧规则" {
		t.Fatalf("forged confirm must not modify L0: %q", row.Body)
	}
}

func TestProposeRejectsBadInputs(t *testing.T) {
	m, ctx := newTestMem(t)
	tool := m.ChatTool()
	cases := []struct {
		name string
		args string
		want string
	}{
		{"one-off", `{"op":"propose","name":"today-tired","type":"user","description":"今天好累","body":"今天好累","reason":"用户说的"}`, "one-off"},
		{"secret", `{"op":"propose","name":"creds","type":"user","description":"配置","body":"api_key = abcdef123456","reason":"用户给的"}`, "credential"},
		{"too-big", `{"op":"propose","name":"huge","type":"user","description":"大文档","body":"` + strings.Repeat("x", maxBodyBytes+1) + `","reason":"用户给的"}`, "body exceeds 8KB"},
		{"bad-type", `{"op":"propose","name":"x","type":"bogus","description":"d","body":"b","reason":"r"}`, "unknown type"},
		{"no-reason", `{"op":"propose","name":"x","type":"user","description":"d","body":"b"}`, "reason is required"},
	}
	for _, tc := range cases {
		out := runPropose(t, tool, ctx, tc.args)
		if !strings.Contains(out, "decision: reject") || !strings.Contains(out, tc.want) {
			t.Fatalf("%s: want reject with %q:\n%s", tc.name, tc.want, out)
		}
		if strings.Contains(out, "我不能记") {
			t.Fatalf("%s: reject must not refuse to remember:\n%s", tc.name, out)
		}
	}
	if heads, _ := m.store.List(ctx); len(heads) != 0 {
		t.Fatalf("rejected proposals must not be stored: %+v", heads)
	}
	// 重复提案 → reject，不覆盖。
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "dup", Type: "user", Descr: "d", Body: "b",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	out := runPropose(t, tool, ctx,
		`{"op":"propose","name":"dup","type":"user","description":"d","body":"b","reason":"重复"}`)
	if !strings.Contains(out, "decision: reject") || !strings.Contains(out, "already exists") {
		t.Fatalf("duplicate should reject:\n%s", out)
	}
}

func TestForgetSoftInvalidatesAndKeepsHistory(t *testing.T) {
	m, ctx := newTestMem(t)
	tool := m.ChatTool()
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "note", Type: "user", Descr: "笔记", Body: "要忘掉的正文",
		Entities: []string{"user", "topic"}, Related: []string{"other-note"},
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	out := runPropose(t, tool, ctx, `{"op":"forget","name":"note","reason":"用户说忘掉 note"}`)
	if !strings.Contains(out, "invalidated: note") {
		t.Fatalf("forget output: %q", out)
	}
	// 行保留（非物理删除），标 invalid。
	row, err := m.store.Get(ctx, "note")
	if err != nil || !row.Invalid() || row.Body != "要忘掉的正文" || row.InvalidReason != "用户说忘掉 note" {
		t.Fatalf("row should be soft-invalidated: %+v err=%v", row, err)
	}
	// 索引/读取/渲染都不再出现；history 可见 invalidate。
	if heads, _ := m.store.List(ctx); len(heads) != 0 {
		t.Fatalf("invalid entry leaked into index: %+v", heads)
	}
	if rd, _ := m.Render(ctx); strings.Contains(rd.Text, "要忘掉的正文") {
		t.Fatalf("invalid entry leaked into render:\n%s", rd.Text)
	}
	readOut := runPropose(t, tool, ctx, `{"op":"read","name":"note"}`)
	if !strings.Contains(readOut, "no such memory") {
		t.Fatalf("invalid entry should be unreadable: %q", readOut)
	}
	hist, _ := m.store.History(ctx, "note")
	if len(hist) != 2 || hist[0].Op != "invalidate" || hist[0].OldBody != "要忘掉的正文" {
		t.Fatalf("history should show invalidate: %+v", hist)
	}
	histOut := runPropose(t, tool, ctx, `{"op":"history","name":"note"}`)
	if !strings.Contains(histOut, "invalidate") {
		t.Fatalf("memory history tool must show invalidate: %q", histOut)
	}
	// 再 forget 同一名 → miss。
	if out := runPropose(t, tool, ctx, `{"op":"forget","name":"note"}`); !strings.Contains(out, "no such memory") {
		t.Fatalf("second forget: %q", out)
	}
	// revert 一步恢复有效状态（仍在 history 里），且元数据完整保留。
	if err := m.store.Revert(ctx, "note", 0); err != nil {
		t.Fatal(err)
	}
	row, _ = m.store.Get(ctx, "note")
	if row.Invalid() || row.Body != "要忘掉的正文" {
		t.Fatalf("revert should restore active row: %+v", row)
	}
	if row.Type != "user" || row.Descr != "笔记" ||
		len(row.Entities) != 2 || row.Entities[0] != "user" ||
		len(row.Related) != 1 || row.Related[0] != "other-note" {
		t.Fatalf("forget→revert must keep metadata: %+v", row)
	}
}

func TestForgetL0RequiresConfirmation(t *testing.T) {
	seed := func(m *Memory, ctx context.Context) {
		t.Helper()
		if err := m.store.ApplyOps(ctx, []Op{{
			Kind: "upsert", Name: "story-rules", Type: "expression",
			Descr: "讲故事规则", Body: "旧规则",
		}}, "s1"); err != nil {
			t.Fatal(err)
		}
	}
	m, ctx := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	seed(m, ctx)
	tool := m.ChatTool()
	// 未确认：只排队并问一句，不失效。
	out := runPropose(t, tool, ctx,
		`{"op":"forget","name":"story-rules","reason":"用户说忘掉规则"}`)
	if !strings.Contains(out, "修改规则《story-rules》需要你确认") {
		t.Fatalf("L0 forget should ask for confirmation: %q", out)
	}
	row, _ := m.store.Get(ctx, "story-rules")
	if row.Invalid() {
		t.Fatal("L0 forget must not invalidate without confirmation")
	}
	if !m.pendingFor(ctx, "story-rules", "invalidate") {
		t.Fatal("L0 forget ask must queue an invalidate confirmation")
	}
	// 用户确认后带 confirm=true → 失效。
	out = runPropose(t, tool, ctx,
		`{"op":"forget","name":"story-rules","reason":"用户确认","confirm":true}`)
	if !strings.Contains(out, "invalidated: story-rules") {
		t.Fatalf("confirmed L0 forget: %q", out)
	}
	row, _ = m.store.Get(ctx, "story-rules")
	if !row.Invalid() {
		t.Fatalf("confirmed L0 forget should invalidate: %+v", row)
	}
	if m.hasPending(ctx, "story-rules") {
		t.Fatal("pending confirmation must clear after confirmed forget")
	}

	// 无 pending 的 confirm=true 被拒。
	m2, ctx2 := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	seed(m2, ctx2)
	out = runPropose(t, m2.ChatTool(), ctx2,
		`{"op":"forget","name":"story-rules","confirm":true}`)
	if !strings.Contains(out, "refused: no pending confirmation") {
		t.Fatalf("forged L0 forget confirm must be refused: %q", out)
	}
	if row2, _ := m2.store.Get(ctx2, "story-rules"); row2.Invalid() {
		t.Fatalf("forged confirm must not invalidate L0: %+v", row2)
	}

	// propose 的排队确认不能给 forget 放行（kind 不匹配）。
	m3, ctx3 := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	seed(m3, ctx3)
	runPropose(t, m3.ChatTool(), ctx3,
		`{"op":"propose","name":"story-rules","type":"expression","description":"讲故事规则",`+
			`"body":"讲故事规则：新规则","reason":"调整规则"}`)
	out = runPropose(t, m3.ChatTool(), ctx3,
		`{"op":"forget","name":"story-rules","confirm":true}`)
	if !strings.Contains(out, "refused: no pending confirmation") {
		t.Fatalf("propose pending must not confirm L0 forget: %q", out)
	}
	if row3, _ := m3.store.Get(ctx3, "story-rules"); row3.Invalid() {
		t.Fatalf("L0 forget must not use propose pending: %+v", row3)
	}
}

func TestForgetOnlyTouchesCurrentScope(t *testing.T) {
	m, _ := newTestMem(t)
	tool := m.ChatTool()
	ctxA := ctxFor("t1", "/ws/a", "s1")
	ctxB := ctxFor("t1", "/ws/b", "s2")
	for _, c := range []context.Context{ctxA, ctxB} {
		if err := m.store.ApplyOps(c, []Op{{
			Kind: "upsert", Name: "shared-name", Type: "user", Descr: "d", Body: "b",
		}}, "s"); err != nil {
			t.Fatal(err)
		}
	}
	runPropose(t, tool, ctxA, `{"op":"forget","name":"shared-name"}`)
	rowA, _ := m.store.Get(ctxA, "shared-name")
	rowB, _ := m.store.Get(ctxB, "shared-name")
	if !rowA.Invalid() {
		t.Fatalf("forget should invalidate in current scope: %+v", rowA)
	}
	if rowB.Invalid() {
		t.Fatalf("forget leaked to another scope: %+v", rowB)
	}
}

func TestProposeLedger(t *testing.T) {
	m, ctx := newTestMem(t)
	ctx = scope.WithTurnID(ctx, "t_18_777")
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	tool := m.ChatTool()
	hit := runPropose(t, tool, ctx,
		`{"op":"propose","name":"ledger-hit","type":"user","description":"d","body":"b","reason":"r"}`)
	runPropose(t, tool, ctx,
		`{"op":"propose","name":"today-tired","type":"user","description":"今天好累","body":"今天好累","reason":"r"}`)
	var calls []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "memory: call" {
			calls = append(calls, rec)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("ledger lines = %d, want 2:\n%s", len(calls), buf.String())
	}
	for _, c := range calls {
		if c["op"] != "propose" || c["turn"] != "t_18_777" {
			t.Fatalf("ledger fields wrong: %v", c)
		}
	}
	if calls[0]["name"] != "ledger-hit" || int(calls[0]["bytes"].(float64)) != len(hit) || calls[0]["miss"] != false {
		t.Fatalf("hit ledger line: %v", calls[0])
	}
	if calls[1]["name"] != "today-tired" || calls[1]["miss"] != true || calls[1]["bytes"].(float64) != 0 {
		t.Fatalf("reject ledger line: %v", calls[1])
	}
}
