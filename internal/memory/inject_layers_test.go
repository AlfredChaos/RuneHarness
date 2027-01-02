package memory

// 分层路由测试（issue #11）：L0 必达 / L1 pinned（画像常驻）/ L2 索引，
// 取消 break——放不下跳过并记 dropped，高优先级条目永远不饿死。

import (
	"context"
	"strings"
	"testing"
)

// 生产 SOUL 曾用的引用写法（story-rules 已迁到 story 技能，#43）。
// 保留用于覆盖 SOUL 引用校验的告警路径。
const testSoul = "# 人设\n讲故事的详细规则以记忆里的 story-rules 为准。核心：只写她指定的角色。"

type seedEntry struct {
	name, typ, descr, body string
	updated                int64
}

func bodyTag(tag string, size int) string {
	if len(tag)+1 >= size {
		return tag
	}
	return tag + "\n" + strings.Repeat("x", size-len(tag)-1)
}

// newCompanionMem 用生产 companion 画像建测试记忆；生产 L0 已清空
// （#43 故事规则迁至 story 技能），L0 必达语义用 companionWithL0 覆盖。
func newCompanionMem(t *testing.T, soul string) (*Memory, context.Context) {
	t.Helper()
	return newCompanionMemProfile(t, soul, Lookup("companion"))
}

// companionWithL0 返回测试局部 L0 名单的 companion 画像。
func companionWithL0(names ...string) Profile {
	p := Lookup("companion")
	p.Inject.L0 = append([]string(nil), names...)
	return p
}

func newCompanionMemProfile(t *testing.T, soul string, prof Profile) (*Memory, context.Context) {
	t.Helper()
	m, err := New(nil, nil, Config{
		DBPath:  ":memory:",
		Profile: prof,
		Soul:    soul,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m, ctxSub("t1", "app", "s1")
}

// seedEntries 写入测试条目并把 updated_at 钉到指定秒（控制排序）。
func seedEntries(t *testing.T, m *Memory, ctx context.Context, entries []seedEntry) {
	t.Helper()
	ops := make([]Op, len(entries))
	for i, e := range entries {
		ops[i] = Op{Kind: "upsert", Name: e.name, Type: e.typ, Descr: e.descr, Body: e.body}
	}
	if err := m.store.ApplyOps(ctx, ops, "s1"); err != nil {
		t.Fatal(err)
	}
	st, ok := m.store.(*store)
	if !ok {
		t.Fatalf("unexpected store type %T", m.store)
	}
	for _, e := range entries {
		if e.updated == 0 {
			continue
		}
		if _, err := st.db.Exec(`UPDATE memories SET updated_at=?, valid_from=? WHERE name=?`,
			e.updated, e.updated, e.name); err != nil {
			t.Fatal(err)
		}
	}
}

// bodyOf 抽出注入块里某条记忆的正文；不在块里返回空串。
func bodyOf(block, name string) string {
	head := `<memory name="` + name + `"`
	i := strings.Index(block, head)
	if i < 0 {
		return ""
	}
	i = strings.Index(block[i:], ">\n")
	if i < 0 {
		return ""
	}
	start := i + 2
	j := strings.Index(block[start:], "\n</memory>")
	if j < 0 {
		return ""
	}
	return block[start : start+j]
}

// 验收①：story-rules（L0）与 ray-profile（L1 画像主条）一定在 system，
// 且排在 10 条更新更晚的低优先级条目之前占位；超预算条目记 dropped 并进 L2 索引。
func TestLayeredInjectCompanionAlwaysIncludesRulesAndProfile(t *testing.T) {
	m, ctx := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	entries := []seedEntry{
		// 最新 10 条：低优先级、体量大，旧实现按 updated_at 倒序会把它们先塞满预算。
		{"reply-style", "expression", "回复偏好", bodyTag("STYLE", 3041), 9009},
		{"bond-stories", "bond", "相处故事", bodyTag("BOND", 6018), 9008},
		{"life-habits", "persona", "生活习惯", bodyTag("HABIT", 5892), 9007},
		{"career-status", "persona", "求职现状", bodyTag("CAREER", 1279), 9006},
		{"address-mama-only-ray", "boundary", "称呼边界", bodyTag("MAMA", 845), 9005},
		{"boyfriend-cat", "persona", "男友与猫", bodyTag("CAT", 2210), 9004},
		{"bond-payslip-check", "bond", "核对工资条", bodyTag("PAYSLIP", 1521), 9003},
		{"ray-employment-payroll", "persona", "在职处境", bodyTag("PAYROLL", 716), 9002},
		{"hobby-games", "persona", "游戏偏好", bodyTag("GAMES", 1759), 9001},
		{"bazi-talk-style", "expression", "命理表达", bodyTag("BAZI", 828), 9000},
		// 旧但高优先级：最旧的 story-rules 与 ray-profile。
		{"story-rules", "expression", "讲故事硬规则", bodyTag("STORY-RULES", 5833), 1000},
		{"ray-profile", "persona", "Ray 的基本盘", bodyTag("RAY-PROFILE", 1299), 2000},
		{"voice-ticks", "expression", "口吻 few-shot", bodyTag("VOICE-TICKS", 1248), 3000},
		{"hard-boundaries", "boundary", "硬边界", bodyTag("HARD", 1477), 3100},
		{"emotional-boundaries", "boundary", "情绪边界", bodyTag("EMOTIONAL", 1058), 3200},
		{"address-calling", "expression", "称呼规则", bodyTag("CALLING", 1256), 3300},
		{"ai-phrase-blacklist", "expression", "禁用话术", bodyTag("PHRASE", 1124), 3400},
		{"story-stop-boundary", "boundary", "停讲边界", bodyTag("STOP", 716), 3500},
		{"kaomoji-usage", "expression", "颜文字规则", bodyTag("KAOMOJI", 1194), 3600},
	}
	seedEntries(t, m, ctx, entries)

	r, err := m.renderInject(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.MissingL0) != 0 {
		t.Fatalf("L0 validation should pass, got missing %v", r.MissingL0)
	}

	// L0 必达：story-rules 完整正文（5,833 B，不得被 4KB 截断）。
	if got := bodyOf(r.Text, "story-rules"); got != bodyTag("STORY-RULES", 5833) {
		t.Fatalf("story-rules must be injected in full, got %d bytes", len(got))
	}
	if r.L0Bytes != 5833 {
		t.Fatalf("L0Bytes = %d, want 5833", r.L0Bytes)
	}
	// L1：画像主条第一位，voice-ticks 与 6 条硬边界常驻。
	for _, name := range []string{
		"ray-profile", "voice-ticks", "hard-boundaries", "emotional-boundaries",
		"address-calling", "ai-phrase-blacklist", "story-stop-boundary", "kaomoji-usage",
	} {
		if bodyOf(r.Text, name) == "" {
			t.Errorf("%s must be pinned in L1, block:\n%s", name, r.Text)
		}
	}
	// 预算上限。
	if r.PinnedBytes > 11264 {
		t.Fatalf("L1 pinned %d bytes exceeds 11,264", r.PinnedBytes)
	}
	if r.IndexBytes > 8192 {
		t.Fatalf("L2 index %d bytes exceeds 8,192", r.IndexBytes)
	}
	if r.BodyBytes != r.L0Bytes+r.PinnedBytes {
		t.Fatalf("BodyBytes = %d, want %d+%d", r.BodyBytes, r.L0Bytes, r.PinnedBytes)
	}

	// 优先级顺序：L0 → L1 → L2 索引（前缀稳定）。
	iStory := strings.Index(r.Text, `<memory name="story-rules"`)
	iProfile := strings.Index(r.Text, `<memory name="ray-profile"`)
	iIndex := strings.Index(r.Text, indexMarker)
	if iStory < 0 || iProfile < 0 || iIndex < 0 {
		t.Fatalf("missing story-rules/ray-profile/index in block:\n%s", r.Text)
	}
	if !(iStory < iProfile && iProfile < iIndex) {
		t.Fatalf("order must be L0 story-rules → L1 ray-profile → L2 index, got %d/%d/%d", iStory, iProfile, iIndex)
	}

	// 放不下的 reply-style（3,041 B）记 dropped、进 L2 索引；索引不重复已注入条目。
	indexPart := r.Text[iIndex:]
	if !strings.Contains(indexPart, "- [expression] reply-style — 回复偏好") {
		t.Fatalf("reply-style must remain visible in L2 index:\n%s", indexPart)
	}
	if strings.Contains(r.Text, `<memory name="reply-style"`) {
		t.Fatal("reply-style body must not be pinned")
	}
	for _, name := range []string{"story-rules", "ray-profile", "voice-ticks", "hard-boundaries"} {
		if strings.Contains(indexPart, "] "+name+" —") {
			t.Errorf("already-injected %s must not repeat in L2 index", name)
		}
	}
	dropped := strings.Join(r.Dropped, ",")
	for _, want := range []string{"reply-style", "bond-stories", "life-habits"} {
		if !strings.Contains(dropped, want) {
			t.Errorf("over-budget %s must be recorded in Dropped, got %v", want, r.Dropped)
		}
	}
	if strings.Contains(dropped, "story-rules") || strings.Contains(dropped, "ray-profile") {
		t.Errorf("required entries must not be dropped: %v", r.Dropped)
	}
}

// 验收②：排在 8 条以上低优先级条目之后的高优先级条目仍能注入
// （旧 break 行为在第 8 条放不下时连旧规则一起丢掉）。
func TestHighPriorityInjectedAfterEightLowerPriority(t *testing.T) {
	m, ctx := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	var entries []seedEntry
	// 10 条更新的 bond（AlwaysInject）条目，把旧预算塞满。
	for i := 0; i < 10; i++ {
		entries = append(entries, seedEntry{
			name: "bond-new-" + string(rune('a'+i)), typ: "bond", descr: "新经历",
			body: bodyTag("NEW-BOND", 1300), updated: int64(5000 + i),
		})
	}
	// 更旧的高优先级：story-rules（L0）与 hard-boundaries（L1 具名）。
	entries = append(entries,
		seedEntry{"story-rules", "expression", "讲故事硬规则", bodyTag("STORY-RULES", 5833), 1000},
		seedEntry{"hard-boundaries", "boundary", "硬边界", bodyTag("HARD", 1477), 900},
	)
	seedEntries(t, m, ctx, entries)

	r, err := m.renderInject(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if bodyOf(r.Text, "story-rules") == "" {
		t.Fatalf("story-rules must be injected even after 10 newer entries:\n%s", r.Text)
	}
	if bodyOf(r.Text, "hard-boundaries") == "" {
		t.Fatalf("hard-boundaries must be injected even after 10 newer entries:\n%s", r.Text)
	}
	if r.PinnedBytes > 11264 {
		t.Fatalf("L1 pinned %d bytes exceeds 11,264", r.PinnedBytes)
	}
}

// 验收③：放不下跳过继续（continue，不是 break）并记 dropped；画像主条超长截断。
func TestDroppedContinueNotBreak(t *testing.T) {
	m, ctx := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	seedEntries(t, m, ctx, []seedEntry{
		// 画像主条超 2,048 B：截断但常驻。
		{"ray-profile", "persona", "Ray 的基本盘", bodyTag("RAY-PROFILE", 3000), 1000},
		// 新且巨大：装不下 L1 → dropped，但不能挡住后面更小的条目。
		{"huge-newest", "bond", "超大新条目", bodyTag("HUGE", 12000), 5000},
		{"small-after", "bond", "后面小条目", bodyTag("SMALL", 500), 4000},
		// voice-ticks 超单条 1,280 B 上限 → 跳过并记 dropped。
		{"voice-ticks", "expression", "口吻 few-shot", bodyTag("VOICE", 1500), 3000},
		// story-rules 超 L0 预算 → dropped，不许换个层塞进 L1。
		{"story-rules", "expression", "讲故事硬规则", bodyTag("STORY-TOO-BIG", 9000), 2000},
	})

	r, err := m.renderInject(ctx)
	if err != nil {
		t.Fatal(err)
	}

	profileBody := bodyOf(r.Text, "ray-profile")
	if profileBody == "" {
		t.Fatal("ray-profile must always be injected")
	}
	if len(profileBody) > 2048 {
		t.Fatalf("profile must be clipped to 2,048 B, got %d", len(profileBody))
	}
	if bodyOf(r.Text, "small-after") == "" {
		t.Fatalf("a small entry after a dropped huge entry must still be injected:\n%s", r.Text)
	}
	for _, dropped := range []string{"huge-newest", "voice-ticks", "story-rules"} {
		if bodyOf(r.Text, dropped) != "" {
			t.Errorf("%s must not be injected as body", dropped)
		}
		if !strings.Contains(strings.Join(r.Dropped, ","), dropped) {
			t.Errorf("%s must be recorded in Dropped, got %v", dropped, r.Dropped)
		}
		indexPart := r.Text[strings.Index(r.Text, indexMarker):]
		if !strings.Contains(indexPart, "] "+dropped+" —") {
			t.Errorf("dropped %s must still be listed in L2 index", dropped)
		}
	}
}

// L0 校验：SOUL 引用的记忆名不在 L0 名单、或 L0 规则在空间里找不到，
// 都告警并记 MissingL0，不静默丢。
func TestSoulRefsValidation(t *testing.T) {
	soul := "讲故事细则以 story-rules 为准；日常回复方式见 reply-style。"
	m, ctx := newCompanionMemProfile(t, soul, companionWithL0("story-rules"))
	seedEntries(t, m, ctx, []seedEntry{
		{"story-rules", "expression", "讲故事硬规则", bodyTag("STORY", 100), 1000},
		{"reply-style", "expression", "回复偏好", bodyTag("STYLE", 100), 2000},
	})
	r, err := m.renderInject(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.MissingL0, ","); got != "reply-style" {
		t.Fatalf("MissingL0 = %q, want reply-style (SOUL-referenced but not in L0)", got)
	}
	if bodyOf(r.Text, "story-rules") == "" {
		t.Fatal("story-rules must still be injected")
	}

	// L0 声明了 story-rules，但空间里没有它（被删/还没写）：告警，不崩。
	empty, ctx2 := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	seedEntries(t, empty, ctx2, []seedEntry{
		{"reply-style", "expression", "回复偏好", bodyTag("STYLE", 100), 2000},
	})
	r2, err := empty.renderInject(ctx2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(r2.MissingL0, ","), "story-rules") {
		t.Fatalf("missing L0 rule must be reported in MissingL0, got %v", r2.MissingL0)
	}

	// 生产 companion 的 L0 已清空（#43）：SOUL 还引用 story-rules 时，
	// 校验必须报出来，不能靠生产 L0 名单兜底。
	if l0 := Lookup("companion").Inject.L0; len(l0) != 0 {
		t.Fatalf("companion L0 = %v, want empty (story-rules moved to skill)", l0)
	}
	m3, ctx3 := newCompanionMem(t, testSoul)
	seedEntries(t, m3, ctx3, []seedEntry{
		{"story-rules", "expression", "讲故事硬规则", bodyTag("STORY", 100), 1000},
	})
	r3, err := m3.renderInject(ctx3)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(r3.MissingL0, ","), "story-rules") {
		t.Fatalf("SOUL ref outside L0 must be reported, got %v", r3.MissingL0)
	}
}

// Render 带出版本号且 L0/L1/L2 账目自洽；InjectOnce 沿用同一渲染。
func TestRenderLayersVersioned(t *testing.T) {
	m, ctx := newCompanionMemProfile(t, testSoul, companionWithL0("story-rules"))
	seedEntries(t, m, ctx, []seedEntry{
		{"story-rules", "expression", "讲故事硬规则", bodyTag("STORY", 4000), 1000},
		{"ray-profile", "persona", "Ray 的基本盘", bodyTag("PROFILE", 900), 2000},
		// 放不进 L1 的条目 → 进 L2 索引（保证索引块存在）。
		{"reply-style", "expression", "回复偏好", bodyTag("STYLE", 12000), 3000},
	})
	r, err := m.Render(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.Version == 0 {
		t.Fatal("Render must report memory version")
	}
	if r.L0Bytes != 4000 {
		t.Fatalf("L0Bytes = %d, want 4000", r.L0Bytes)
	}
	if !strings.Contains(r.Text, indexMarker) {
		t.Fatalf("block missing L2 index:\n%s", r.Text)
	}
	if strings.Index(r.Text, `<memory name="story-rules"`) > strings.Index(r.Text, indexMarker) {
		t.Fatal("L0 must precede L2 index for a stable prefix")
	}
}
