package memory

// issue #15 P0 回归测试：候选正文选择、provenance、tidy 带元数据/禁删、
// preflight 采样与游标推进。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
	"runeharness/internal/session"
)

// ── 候选正文：29 条规模下相关旧正文不被前缀截断丢掉 ──

func TestDreamSystemCandidateBodiesScale(t *testing.T) {
	sess := &fakeSess{
		sessions: []session.Session{{
			ID: "s1", Kind: session.KindMain,
			TenantID: "bear", SubjectID: "app", UpdatedAt: time.Now(),
		}},
		rows: map[string][]agent.Message{
			"s1": {{ID: 1, Role: agent.RoleUser,
				Content: "以后讲故事按 story-rules 和 bond-stories 来写，不要换角色"}},
		},
	}
	llm := &fakeLLM{replies: []string{`[]`}}
	m, err := New(sess, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxSub("bear", "app", "cur")

	filler := strings.Repeat("filler ", 260) // ~1,820 B
	ops := make([]Op, 0, 29)
	for i := range 27 {
		ops = append(ops, Op{
			Kind: "upsert", Name: fmt.Sprintf("filler-%02d", i), Type: "bond",
			Descr: fmt.Sprintf("无关条目 %d", i), Body: filler,
		})
	}
	ops = append(ops,
		Op{Kind: "upsert", Name: "story-rules", Type: "expression",
			Descr: "讲故事的规则清单", Body: "STORY_RULES_BODY " + strings.Repeat("规则。", 600),
			Entities: []string{"story-rules", "小小狗"}},
		Op{Kind: "upsert", Name: "bond-stories", Type: "bond",
			Descr: "标杆故事", Body: "BOND_STORIES_BODY " + strings.Repeat("故事。", 500),
			Entities: []string{"bond-stories"}},
	)
	if err := m.store.ApplyOps(ctx, ops, "s1"); err != nil {
		t.Fatal(err)
	}
	// 两条规则是旧条目：更新时刻远早于 27 条新 filler。
	st := m.store.(*store)
	old := time.Now().Add(-30 * 24 * time.Hour).Unix()
	if _, err := st.db.ExecContext(ctx,
		`UPDATE memories SET updated_at=? WHERE name IN ('story-rules','bond-stories')`, old); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Dream(ctx, true); err != nil {
		t.Fatal(err)
	}
	sys := llm.lastSys
	for _, want := range []string{"STORY_RULES_BODY", "BOND_STORIES_BODY", "- [bond] filler-00"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("dream system missing %q (candidate selection truncated relevant bodies)", want)
		}
	}
	total, _ := m.store.Count(ctx)
	if total != 29 {
		t.Fatalf("fixture should have 29 memories, got %d", total)
	}
	if n := strings.Count(sys, "<memory name="); n >= total {
		t.Fatalf("body budget should omit some of the 29 bodies, got %d", n)
	}
}

// ── 候选正文：一条放不下就 continue，后面更小的候选仍能进来 ──

func TestDreamSystemContinueOnOversize(t *testing.T) {
	prof := Lookup("coding")
	prof.Dream.BodyBudget = 300
	sess := &fakeSess{
		sessions: []session.Session{{ID: "s1", Kind: session.KindMain,
			Workspace: "/ws/proj", UpdatedAt: time.Now()}},
		rows: map[string][]agent.Message{
			"s1": {{ID: 1, Role: agent.RoleUser, Content: "alpha rule"}},
		},
	}
	llm := &fakeLLM{replies: []string{`[]`}}
	m, err := New(sess, llm, Config{DBPath: ":memory:", Profile: prof})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxFor("t1", "/ws/proj", "cur")

	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "big-rule", Type: "user", Descr: "alpha rule",
			Body: "BIG_MARKER " + strings.Repeat("x", 500)},
		{Kind: "upsert", Name: "small-rule", Type: "user", Descr: "alpha rule",
			Body: "SMALL_RULE_MARKER"},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dream(ctx, true); err != nil {
		t.Fatal(err)
	}
	sys := llm.lastSys
	if strings.Contains(sys, "BIG_MARKER") {
		t.Fatal("oversized candidate must not consume the budget")
	}
	if !strings.Contains(sys, "SMALL_RULE_MARKER") {
		t.Fatal("loop must continue after an oversized candidate (break→continue)")
	}
}

// ── schema v1 → 最新：老库升级补 source_msg_id 列（v2）与使用/复验列（v3） ──

func TestMigrateV1ToV2AddsProvenanceColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE memories (
			tenant_id TEXT NOT NULL, space TEXT NOT NULL, name TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT '', descr TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '', entities TEXT NOT NULL DEFAULT '[]',
			related TEXT NOT NULL DEFAULT '[]', source_sess TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
			PRIMARY KEY (tenant_id, space, name))`,
		`CREATE TABLE memory_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL,
			space TEXT NOT NULL, name TEXT NOT NULL, op TEXT NOT NULL,
			old_body TEXT NOT NULL DEFAULT '', new_body TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '', sess TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL)`,
		`CREATE TABLE memory_meta (
			tenant_id TEXT NOT NULL, space TEXT NOT NULL, key TEXT NOT NULL,
			value TEXT NOT NULL DEFAULT '', PRIMARY KEY (tenant_id, space, key))`,
		`PRAGMA user_version = 1`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	prof := Lookup("coding")
	space := spaceKey(scope.Scope{TenantID: "t1", Workspace: "/ws/proj"}, prof)
	if _, err := db.Exec(
		`INSERT INTO memory_log (tenant_id, space, name, op, new_body, created_at)
		 VALUES ('t1', ?, 'legacy', 'upsert', 'old body', 1)`, space); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path, prof)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var v int
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("schema version=%d err=%v, want %d", v, err, schemaVersion)
	}
	// v4 补使用/复验列与 memory_verify 表。
	var cols int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('memories')
		WHERE name IN ('last_accessed','read_count','last_verified')`).Scan(&cols); err != nil || cols != 3 {
		t.Fatalf("v4 usage columns=%d err=%v, want 3", cols, err)
	}
	if _, err := st.db.Exec(`SELECT verdict, evidence FROM memory_verify LIMIT 1`); err != nil {
		t.Fatalf("memory_verify table missing: %v", err)
	}
	hist, err := st.History(ctxFor("t1", "/ws/proj", "s1"), "legacy")
	if err != nil || len(hist) != 1 || hist[0].SourceMsgID != 0 {
		t.Fatalf("legacy history=%+v err=%v", hist, err)
	}
}

// ── provenance：首次写入与每次 supersede 都记来源 msg id ──

func TestMemoryLogProvenance(t *testing.T) {
	m, ctx := newTestMem(t)
	st := m.store
	if err := st.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "prov", Type: "project", Descr: "d", Body: "v1",
		SourceMsgID: 101,
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyOps(ctx, []Op{{
		Kind: "supersede", Name: "prov", Type: "project", Descr: "d",
		Body: "v2 longer body", Reason: "更新", SourceMsgID: 202,
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	hist, err := st.History(ctx, "prov")
	if err != nil || len(hist) != 2 {
		t.Fatalf("history len=%d err=%v", len(hist), err)
	}
	if hist[0].Op != "supersede" || hist[0].SourceMsgID != 202 {
		t.Fatalf("supersede provenance: %+v", hist[0])
	}
	if hist[1].Op != "upsert" || hist[1].SourceMsgID != 101 {
		t.Fatalf("first-write provenance: %+v", hist[1])
	}
}

// ── 自动路径禁 delete ──

func TestAutoDreamRejectsDelete(t *testing.T) {
	sess := &fakeSess{
		sessions: []session.Session{{
			ID: "s1", Kind: session.KindMain,
			TenantID: "bear", SubjectID: "app", UpdatedAt: time.Now(),
		}},
		rows: map[string][]agent.Message{
			"s1": {
				{ID: 1, Role: agent.RoleUser, Content: "我决定辞职了"},
				{ID: 2, Role: agent.RoleUser, Content: "新工作在深圳"},
				{ID: 3, Role: agent.RoleUser, Content: "下周入职"},
				{ID: 4, Role: agent.RoleUser, Content: "有点紧张"},
			},
		},
	}
	llm := &fakeLLM{replies: []string{
		`{"worth":true,"why":"职业变动"}`,
		`[{"op":"delete","name":"keep-me","reason":"旧了"}]`,
	}}
	m, err := New(sess, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxSub("bear", "app", "cur")
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "keep-me", Type: "bond", Descr: "保留", Body: "这是事实。",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}

	st, err := m.Dream(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.OpsApplied != 0 {
		t.Fatalf("auto dream must reject delete, stats=%+v", st)
	}
	if _, err := m.store.Get(ctx, "keep-me"); err != nil {
		t.Fatal("auto dream deleted a memory")
	}
	hist, _ := m.store.History(ctx, "keep-me")
	if len(hist) != 1 {
		t.Fatalf("auto dream wrote a delete log: %+v", hist)
	}
	if strings.Contains(llm.lastSys, "|delete|") {
		t.Fatalf("automatic extract prompt must not offer delete:\n%s", llm.lastSys)
	}
}

// ── 退出收尾同样禁 delete（manual 跳过门但 allowDelete=false）──

func TestDreamOnExitRejectsDelete(t *testing.T) {
	sess := &fakeSess{
		sessions: []session.Session{{
			ID: "s1", Kind: session.KindMain,
			TenantID: "bear", SubjectID: "app", UpdatedAt: time.Now(),
		}},
		rows: map[string][]agent.Message{
			"s1": {{ID: 1, Role: agent.RoleUser, Content: "hi"}},
		},
	}
	llm := &fakeLLM{replies: []string{
		`[{"op":"delete","name":"keep-exit","reason":"旧了"}]`,
	}}
	m, err := New(sess, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxSub("bear", "app", "cur")
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "keep-exit", Type: "bond", Descr: "保留", Body: "这是事实。",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}

	m.DreamOnExit(ctx)
	if _, err := m.store.Get(ctx, "keep-exit"); err != nil {
		t.Fatal("exit dream must reject delete")
	}
	if hist, _ := m.store.History(ctx, "keep-exit"); len(hist) != 1 {
		t.Fatalf("exit dream wrote a delete log: %+v", hist)
	}
}

// ── AlwaysInject 的 merge-into 同样受守卫：非常驻来源仍可合并 ──

func TestValidateOpsAlwaysInjectMergeInto(t *testing.T) {
	m, ctx := newTestMem(t) // coding 画像：user 常驻，project 不常驻
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "rule", Type: "user", Descr: "规则", Body: "回答要简洁。"},
		{Kind: "upsert", Name: "doc-a", Type: "project", Descr: "A", Body: "项目 A 的事实。"},
		{Kind: "upsert", Name: "doc-b", Type: "project", Descr: "B", Body: "项目 B 的事实。"},
	}, "s1"); err != nil {
		t.Fatal(err)
	}
	ops := m.validateOps(ctx, []Op{
		{Kind: "merge-into", Name: "rule", Target: "doc-a", Reason: "冒充合并"},
	}, false)
	if len(ops) != 0 {
		t.Fatalf("merge-into AlwaysInject source must be rejected: %+v", ops)
	}
	ops = m.validateOps(ctx, []Op{
		{Kind: "merge-into", Name: "doc-a", Target: "doc-b", Reason: "重复"},
	}, false)
	if len(ops) != 1 || ops[0].Kind != "merge-into" || ops[0].Name != "doc-a" {
		t.Fatalf("non-AlwaysInject merge-into should still pass: %+v", ops)
	}
}

// ── tidy：带元数据、冲突两条都保留并标 CONFLICT、禁 delete ──

func TestTidyConflictKeepsBothAndMarks(t *testing.T) {
	oldA := "不要用问句结尾。"
	oldB := "结尾要用问句。"
	ops := []Op{
		{Kind: "delete", Name: "style-b", Reason: "冒充合并"},
		{Kind: "merge-into", Name: "style-b", Target: "style-a", Reason: "冒充合并"},
		{Kind: "upsert", Name: "style-a", Type: "expression", Descr: "回复风格 A",
			Body: oldA + "\nCONFLICT: 与 style-b 冲突（2026-01-01）"},
		{Kind: "upsert", Name: "style-b", Type: "expression", Descr: "回复风格 B",
			Body: oldB + "\nCONFLICT: 与 style-a 冲突（2026-01-01）"},
	}
	raw, _ := json.Marshal(ops)
	llm := &fakeLLM{replies: []string{string(raw)}}
	m, err := New(&fakeSess{}, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxSub("bear", "app", "cur")
	// 同一批写入 → updated_at 相同，无法判断先后。
	if err := m.store.ApplyOps(ctx, []Op{
		{Kind: "upsert", Name: "style-a", Type: "expression", Descr: "回复风格 A", Body: oldA},
		{Kind: "upsert", Name: "style-b", Type: "expression", Descr: "回复风格 B", Body: oldB},
	}, "s1"); err != nil {
		t.Fatal(err)
	}

	if merged, _ := m.tidy(ctx, false); merged != 0 {
		t.Fatalf("tidy must not count rejected delete as merged, got %d", merged)
	}
	// 整理提示词：带元数据，写明 CONFLICT / 旧值日期 / 禁删 / 禁编造。
	for _, want := range []string{"updated_at", "CONFLICT", "旧值", "不得删除", "不得编造", "不要输出 delete"} {
		if !strings.Contains(llm.lastSys, want) {
			t.Fatalf("tidy system missing rule %q:", want)
		}
	}
	if strings.Contains(llm.lastSys, "|delete|") {
		t.Fatalf("tidy contract must not offer delete:\n%s", llm.lastSys)
	}
	for _, want := range []string{
		`name="style-a"`, `type="expression"`, `always_inject=true`, `updated_at="`, oldA,
	} {
		if !strings.Contains(llm.lastUser, want) {
			t.Fatalf("tidy input missing metadata %q", want)
		}
	}
	a, err := m.store.Get(ctx, "style-a")
	if err != nil || !strings.Contains(a.Body, "CONFLICT") || !strings.Contains(a.Body, oldA) {
		t.Fatalf("style-a should be kept with CONFLICT marker: %q err=%v", a.Body, err)
	}
	b, err := m.store.Get(ctx, "style-b")
	if err != nil || !strings.Contains(b.Body, "CONFLICT") || !strings.Contains(b.Body, oldB) {
		t.Fatalf("style-b should be kept with CONFLICT marker: %q err=%v", b.Body, err)
	}
}

// ── preflight：前 3 条无信息、中段有纠正仍被采到并触发提取 ──

func TestPreflightSamplesTailCorrection(t *testing.T) {
	sess := &fakeSess{
		sessions: []session.Session{{
			ID: "s1", Kind: session.KindMain,
			TenantID: "bear", SubjectID: "app", UpdatedAt: time.Now(),
		}},
		rows: map[string][]agent.Message{
			"s1": {
				{ID: 1, Role: agent.RoleUser, Content: "在吗"},
				{ID: 2, Role: agent.RoleUser, Content: "吃了吗"},
				{ID: 3, Role: agent.RoleUser, Content: "哈哈哈"},
				{ID: 4, Role: agent.RoleUser, Content: "今天天气不错"},
				// 中段纠正：不在前 3 条也不在后 3 条，只能靠关键词采样捞到。
				{ID: 5, Role: agent.RoleUser, Content: "以后回复不要用问句结尾"},
				{ID: 6, Role: agent.RoleUser, Content: "嗯嗯"},
				{ID: 7, Role: agent.RoleUser, Content: "好的"},
				{ID: 8, Role: agent.RoleUser, Content: "晚安"},
			},
		},
	}
	llm := &fakeLLM{replies: []string{
		`{"worth":true,"why":"用户纠正了说话方式"}`,
		`[{"op":"upsert","name":"reply-style","type":"expression","description":"回复风格","body":"不要用问句结尾。"}]`,
	}}
	m, err := New(sess, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxSub("bear", "app", "cur")

	st, err := m.Dream(ctx, false)
	if err != nil || st.Skipped != "" || st.OpsApplied != 1 {
		t.Fatalf("dream should digest after preflight passes: %+v err=%v", st, err)
	}
	if len(llm.userMsgs) < 1 || !strings.Contains(llm.userMsgs[0], "以后回复不要用问句结尾") {
		t.Fatalf("preflight sample missed mid-conversation correction:\n%v", llm.userMsgs)
	}
	if _, err := m.store.Get(ctx, "reply-style"); err != nil {
		t.Fatal("correction memory was not written")
	}
}

// ── preflight worth:false 只推进到连续已采样前缀，未采样的中段事实不会被跳过 ──

func TestPreflightFalseAdvancesOnlySampledRange(t *testing.T) {
	rows := []agent.Message{
		{ID: 1, Role: agent.RoleUser, Content: "在吗"},
		{ID: 2, Role: agent.RoleUser, Content: "吃了吗"},
		{ID: 3, Role: agent.RoleUser, Content: "哈哈哈"},
		// 中段事实：无纠正关键词，首轮采样（前 3 + 后 3）不会选到它。
		{ID: 4, Role: agent.RoleUser, Content: "我对花生过敏"},
		{ID: 5, Role: agent.RoleUser, Content: "今天天气不错"},
		{ID: 6, Role: agent.RoleUser, Content: "晚安"},
		{ID: 7, Role: agent.RoleUser, Content: "好的"},
		{ID: 8, Role: agent.RoleUser, Content: "嗯嗯"},
		// 最后一条 user 之后的 assistant 行也不应被首轮跳过。
		{ID: 9, Role: agent.RoleAssistant, Content: "收到"},
	}
	sess := &fakeSess{
		sessions: []session.Session{{
			ID: "s1", Kind: session.KindMain,
			TenantID: "bear", SubjectID: "app",
			UpdatedAt: time.Now().Add(-3 * time.Hour), // 空闲路径免 MinRows
		}},
		rows: map[string][]agent.Message{"s1": rows},
	}
	llm := &fakeLLM{replies: []string{
		`{"worth":false,"why":"都是寒暄"}`,
		`{"worth":true,"why":"后段有新的健康事实"}`,
		`[{"op":"upsert","name":"peanut-allergy","type":"persona","description":"花生过敏","body":"用户对花生过敏。"}]`,
	}}
	m, err := New(sess, llm, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := ctxSub("bear", "app", "cur")

	st, err := m.Dream(ctx, false)
	if err != nil || !strings.Contains(st.Skipped, "not worth") {
		t.Fatalf("expected preflight skip, got %+v err=%v", st, err)
	}
	cur, _ := m.store.Meta(ctx, cursorPrefix+"s1")
	if cur != "3" {
		t.Fatalf("cursor=%q, want 3 (contiguous sampled prefix only)", cur)
	}
	if strings.Contains(llm.userMsgs[0], "我对花生过敏") {
		t.Fatal("fixture broken: unsampled middle fact should not be in first sample")
	}
	// 第二轮窗口从 id=4 开始：未采样的中段事实被采到并进入提取。
	st, err = m.Dream(ctx, false)
	if err != nil || st.Skipped != "" || st.OpsApplied != 1 {
		t.Fatalf("second dream should digest unsampled middle: %+v err=%v", st, err)
	}
	if len(llm.userMsgs) < 3 || !strings.Contains(llm.userMsgs[2], "我对花生过敏") {
		t.Fatalf("middle fact did not reach extraction prompt:\n%v", llm.userMsgs)
	}
	r, err := m.store.Get(ctx, "peanut-allergy")
	if err != nil || !strings.Contains(r.Body, "花生过敏") {
		t.Fatalf("middle fact memory=%+v err=%v", r, err)
	}
	if cur, _ := m.store.Meta(ctx, cursorPrefix+"s1"); cur != "9" {
		t.Fatalf("cursor=%q, want 9 after digesting window", cur)
	}
	st, _ = m.Dream(ctx, false)
	if st.Skipped != "no unprocessed rows" {
		t.Fatalf("third dream should be empty, got %+v", st)
	}
}
