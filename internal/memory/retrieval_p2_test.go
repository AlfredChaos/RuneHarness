package memory

// 检索小件（issue #21）的单元与回归测试：
//   - staleness 标记（>30 天未更新标 stale，只标记不排序）
//   - 索引排序（tier → updated_at 倒序；L1 已注入不重复进索引）
//   - related 轻链（read 末尾与索引行渲染「相关：…」，可顺链 1–2 跳）
//   - FTS5 阈值（>200 条或索引 >8KB 才升级，阈值前无 search）

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type p2Entry struct {
	name, typ, descr, body string
	related                []string
	updated                time.Time
}

// seedP2 写入带 related 的条目并固定 updated_at（零值 = 现在）。
func seedP2(t *testing.T, m *Memory, ctx context.Context, entries []p2Entry) {
	t.Helper()
	ops := make([]Op, len(entries))
	for i, e := range entries {
		ops[i] = Op{
			Kind: "upsert", Name: e.name, Type: e.typ, Descr: e.descr,
			Body: e.body, Related: e.related,
		}
	}
	if err := m.store.ApplyOps(ctx, ops, "s1"); err != nil {
		t.Fatal(err)
	}
	st, ok := m.store.(*store)
	if !ok {
		t.Fatalf("unexpected store type %T", m.store)
	}
	for _, e := range entries {
		at := e.updated
		if at.IsZero() {
			at = time.Now()
		}
		if _, err := st.db.Exec(`UPDATE memories SET updated_at=?, valid_from=? WHERE name=?`,
			at.Unix(), at.Unix(), e.name); err != nil {
			t.Fatal(err)
		}
	}
}

// indexPart 返回注入块里的 L2 索引段。
func indexPart(block string) string {
	i := strings.Index(block, indexMarker)
	if i < 0 {
		return ""
	}
	return block[i:]
}

// isStale 边界：恰好 30 天不算 stale，超过 1 秒才算。
func TestStaleBoundary(t *testing.T) {
	now := time.Now()
	if isStale(now.Add(-30*24*time.Hour), now) {
		t.Fatal("exactly 30 days must not be stale")
	}
	if !isStale(now.Add(-30*24*time.Hour-time.Second), now) {
		t.Fatal("30 days + 1s must be stale")
	}
}

// 验收：超过 30 天未更新的条目在索引标 stale，新条目不带标记；stale 只标记，
// 不改变 tier → updated_at 倒序的排序。
func TestIndexStalenessMark(t *testing.T) {
	m, ctx := newTestMem(t) // coding：project 类型不进 AlwaysInject，落 L2 索引
	now := time.Now()
	seedP2(t, m, ctx, []p2Entry{
		{name: "old-note", typ: "project", descr: "旧条目", body: "旧正文",
			updated: now.Add(-31 * 24 * time.Hour)},
		{name: "fresh-note", typ: "project", descr: "新条目", body: "新正文",
			updated: now.Add(-2 * 24 * time.Hour)},
	})
	r, err := m.Render(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idx := indexPart(r.Text)
	if idx == "" {
		t.Fatalf("missing L2 index:\n%s", r.Text)
	}
	oldLine := ""
	freshLine := ""
	for _, line := range strings.Split(idx, "\n") {
		switch {
		case strings.Contains(line, "] old-note —"):
			oldLine = line
		case strings.Contains(line, "] fresh-note —"):
			freshLine = line
		}
	}
	if !strings.Contains(oldLine, " · stale ") {
		t.Fatalf("old entry must be marked stale: %q", oldLine)
	}
	if strings.Contains(freshLine, "stale") {
		t.Fatalf("fresh entry must not be marked stale: %q", freshLine)
	}
	// stale 只是标记：排序仍是 updated_at 倒序（新的在前）。
	if io, ifr := strings.Index(idx, "] fresh-note —"), strings.Index(idx, "] old-note —"); io < 0 || ifr < 0 || io > ifr {
		t.Fatalf("index order must remain updated_at desc, fresh before old:\n%s", idx)
	}
}

// 验收：索引按 tier（画像 Order）→ updated_at 倒序；L1 已注入的条目不再进索引。
func TestIndexOrderTierThenUpdatedDescNoRepeat(t *testing.T) {
	m, ctx := newTestMem(t) // coding Order: user, feedback, project, reference
	now := time.Now()
	seedP2(t, m, ctx, []p2Entry{
		{name: "user-pinned", typ: "user", descr: "常驻用户画像", body: "常驻正文",
			updated: now.Add(-time.Hour)},
		{name: "proj-old", typ: "project", descr: "旧项目", body: "p-old",
			updated: now.Add(-3 * time.Hour)},
		{name: "proj-new", typ: "project", descr: "新项目", body: "p-new",
			updated: now.Add(-2 * time.Hour)},
		{name: "ref-new", typ: "reference", descr: "新引用", body: "r-new",
			updated: now.Add(-time.Minute)},
	})
	r, err := m.Render(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idx := indexPart(r.Text)
	if idx == "" {
		t.Fatalf("missing L2 index:\n%s", r.Text)
	}
	// user 类型 AlwaysInject → 已进 L1 正文，不出现在索引。
	if bodyOf(r.Text, "user-pinned") == "" {
		t.Fatalf("user-pinned must be injected as L1 body:\n%s", r.Text)
	}
	if strings.Contains(idx, "user-pinned —") {
		t.Fatalf("L1-injected entry must not repeat in index:\n%s", idx)
	}
	// tier 优先于时间：reference 再新也排在 project 之后；同 tier 内新在前。
	iNew := strings.Index(idx, "] proj-new —")
	iOld := strings.Index(idx, "] proj-old —")
	iRef := strings.Index(idx, "] ref-new —")
	if iNew < 0 || iOld < 0 || iRef < 0 {
		t.Fatalf("index missing expected rows:\n%s", idx)
	}
	if !(iNew < iOld && iOld < iRef) {
		t.Fatalf("index must order tier ascending then updated_at desc, got new=%d old=%d ref=%d:\n%s",
			iNew, iOld, iRef, idx)
	}
}

// parseRelated 从 read 结果末尾解析「相关：a, b」链接名。
func parseRelated(out string) []string {
	i := strings.LastIndex(out, "\n\n相关：")
	if i < 0 {
		return nil
	}
	line := strings.TrimSpace(out[i+len("\n\n相关："):])
	if line == "" {
		return nil
	}
	parts := strings.Split(line, ", ")
	outNames := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			outNames = append(outNames, p)
		}
	}
	return outNames
}

// 验收：索引行与 read 末尾都渲染「相关：…」；顺链读 1–2 跳可拿到事实。
func TestRelatedLinksRenderedAndReadable(t *testing.T) {
	m, ctx := newTestMem(t)
	seedP2(t, m, ctx, []p2Entry{
		{name: "hop-a", typ: "project", descr: "第一跳", body: "A：生日 09-22。",
			related: []string{"hop-b"}},
		{name: "hop-b", typ: "project", descr: "第二跳", body: "B：称呼只归 Ray。",
			related: []string{"hop-c"}},
		{name: "hop-c", typ: "project", descr: "第三跳", body: "C：约定 12:00 与 18:00。",
			related: []string{}},
	})
	r, err := m.Render(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idx := indexPart(r.Text)
	if !strings.Contains(idx, " · 相关：hop-b ") {
		t.Fatalf("index line must render related link:\n%s", idx)
	}

	tool := m.ReadTool()
	read := func(name string) string {
		t.Helper()
		out, err := tool.Run(ctx, json.RawMessage(fmt.Sprintf(`{"op":"read","name":%q}`, name)))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	outA := read("hop-a")
	if !strings.HasSuffix(outA, "\n\n相关：hop-b") {
		t.Fatalf("read result must end with related links, got:\n%s", outA)
	}
	hop1 := parseRelated(outA)
	if len(hop1) != 1 || hop1[0] != "hop-b" {
		t.Fatalf("parseRelated(hop-a) = %v, want [hop-b]", hop1)
	}
	outB := read(hop1[0])
	hop2 := parseRelated(outB)
	if len(hop2) != 1 || hop2[0] != "hop-c" {
		t.Fatalf("2nd hop from hop-b = %v, want [hop-c]", hop2)
	}
	outC := read(hop2[0])
	if !strings.Contains(outA, "09-22") || !strings.Contains(outB, "只归 Ray") ||
		!strings.Contains(outC, "12:00") {
		t.Fatalf("facts must be readable across 2 hops:\nA=%s\nB=%s\nC=%s", outA, outB, outC)
	}
	if parseRelated(outC) != nil {
		t.Fatalf("no outgoing links should render when related is empty: %q", outC)
	}
}

// 分页：相关链接只在最后一页追加；每页总长不超过 readResultRunes。
func TestReadPagingAppendsRelatedOnlyOnLastPage(t *testing.T) {
	m, ctx := newTestMem(t)
	body := strings.Repeat("字", 5000)
	seedP2(t, m, ctx, []p2Entry{
		{name: "long-link", typ: "project", descr: "长正文", body: body,
			related: []string{"hop-b"}},
	})
	tool := m.ReadTool()
	out1, err := tool.Run(ctx, json.RawMessage(`{"op":"read","name":"long-link"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out1, "相关：") {
		t.Fatalf("non-final page must not carry related links:\n%s", out1)
	}
	if n := len([]rune(out1)); n > readResultRunes {
		t.Fatalf("page 1 = %d runes, want <= %d", n, readResultRunes)
	}
	// 用脚注偏移翻到末页。
	const marker = "[more: offset="
	i := strings.LastIndex(out1, marker)
	j := strings.Index(out1[i:], " of ")
	if i < 0 || j < 0 {
		t.Fatalf("page 1 missing paging footer:\n%s", out1)
	}
	offset := out1[i+len(marker) : i+j]
	out2, err := tool.Run(ctx, json.RawMessage(
		fmt.Sprintf(`{"op":"read","name":"long-link","offset":%s}`, offset)))
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(out2)); n > readResultRunes {
		t.Fatalf("last page = %d runes, want <= %d", n, readResultRunes)
	}
	if !strings.HasSuffix(out2, "\n\n相关：hop-b") {
		t.Fatalf("last page must end with related links, got:\n%s", out2)
	}
}

// 验收：FTS5/search 阈值——>200 条或索引 >8KB 才启用，29 条规模不启用。
func TestSearchUpgradeThreshold(t *testing.T) {
	if SearchDue(29, 3200) {
		t.Fatal("29 entries / 3.2KB index must not trigger search")
	}
	if SearchDue(200, 8192) {
		t.Fatal("threshold is strictly greater: 200 entries / 8KB stays on name-addressed retrieval")
	}
	if !SearchDue(201, 0) {
		t.Fatal("201 entries must cross the entries threshold")
	}
	if !SearchDue(29, 8193) {
		t.Fatal("index >8KB must cross the index threshold")
	}
	// 阈值前工具面不含 search op（只读面仅 read/list/about/history）。
	m, _ := newTestMem(t)
	props := m.ReadTool().Spec().Parameters["properties"].(map[string]any)
	ops := props["op"].(map[string]any)["enum"].([]string)
	for _, op := range ops {
		if op == "search" {
			t.Fatalf("search op must not be exposed before threshold: %v", ops)
		}
	}
}

// 索引 ≤8KB：29 条规模（接近生产）渲染不超预算。
func TestIndexFits8KBAt29Entries(t *testing.T) {
	m, ctx := newTestMem(t)
	now := time.Now()
	entries := make([]p2Entry, 0, 29)
	for i := range 29 {
		entries = append(entries, p2Entry{
			name: fmt.Sprintf("note-%02d", i), typ: "project",
			descr:   "一句描述，用来模拟生产条目长度与索引预算",
			body:    strings.Repeat("x", 1200),
			related: []string{fmt.Sprintf("note-%02d", (i+1)%29)},
			updated: now.Add(-time.Duration(i) * time.Hour),
		})
	}
	seedP2(t, m, ctx, entries)
	r, err := m.Render(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.IndexBytes > defaultMaxIndexBytes {
		t.Fatalf("index %d bytes exceeds 8,192", r.IndexBytes)
	}
	if strings.Contains(r.Text, "index truncated") {
		t.Fatalf("29 entries must fit the index without truncation:\n%s", r.Text)
	}
}
