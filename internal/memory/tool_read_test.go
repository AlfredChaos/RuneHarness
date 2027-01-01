package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"runeharness/internal/scope"
)

// ── 工具面拆分 ──

func TestReadToolExposesOnlyReadOps(t *testing.T) {
	m, _ := newTestMem(t)
	tool := m.ReadTool()
	spec := tool.Spec()
	if spec.Name != ToolName {
		t.Fatalf("tool name = %q, want %q", spec.Name, ToolName)
	}
	props := spec.Parameters["properties"].(map[string]any)
	ops := props["op"].(map[string]any)["enum"].([]string)
	want := []string{"read", "list", "about", "history"}
	if strings.Join(ops, ",") != strings.Join(want, ",") {
		t.Fatalf("read tool ops = %v, want %v", ops, want)
	}
	for _, w := range []string{"save", "forget", "revert"} {
		if strings.Contains(strings.Join(ops, ","), w) {
			t.Fatalf("read tool must not expose %q: %v", w, ops)
		}
	}
	for _, w := range []string{"body", "type", "description", "log_id"} {
		if _, ok := props[w]; ok {
			t.Fatalf("read tool spec must not carry write parameter %q", w)
		}
	}
	// 写 op 即使被调用也在入口拒绝。
	if _, err := tool.Run(context.Background(), json.RawMessage(
		`{"op":"save","name":"x","type":"user","description":"d","body":"b"}`)); err == nil {
		t.Fatal("read tool must reject op=save")
	}

	// 写工具（coding 画像）：仍含全部 op。
	write := m.WriteTool()
	if write == nil {
		t.Fatal("coding profile should expose a write memory tool")
	}
	wops := write.Spec().Parameters["properties"].(map[string]any)["op"].(map[string]any)["enum"].([]string)
	for _, wantOp := range []string{"read", "list", "about", "history", "save", "forget", "revert"} {
		if !strings.Contains(strings.Join(wops, ","), wantOp) {
			t.Fatalf("write tool missing op %q: %v", wantOp, wops)
		}
	}
}

// ── read 正文与分页 ──

func TestReadToolPagesLongBody(t *testing.T) {
	m, ctx := newTestMem(t)
	// 5000 个中文字符（不受 8KB 字节上限约束的存库路径），验证按 rune 分页。
	body := strings.Repeat("字", 5000)
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "long-note", Type: "project",
		Descr: "long note", Body: body,
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	tool := m.ReadTool()
	reMore := regexp.MustCompile(`\[more: offset=(\d+) of 5000 chars\]`)

	out1, err := tool.Run(ctx, json.RawMessage(`{"op":"read","name":"long-note"}`))
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(out1); n > readResultRunes {
		t.Fatalf("read result = %d runes, want <= %d", n, readResultRunes)
	}
	if !utf8.ValidString(out1) {
		t.Fatal("read result split a UTF-8 rune")
	}
	mm := reMore.FindStringSubmatch(out1)
	if mm == nil {
		t.Fatalf("first page missing paging footer:\n%s", out1)
	}
	next, _ := strconv.Atoi(mm[1])
	row, err := m.store.Get(ctx, "long-note")
	if err != nil {
		t.Fatal(err)
	}
	head := readHeader(row, false, row.Body)
	if !strings.HasPrefix(out1, head) {
		t.Fatalf("first page missing header:\n%s", out1)
	}
	part1 := strings.TrimSuffix(strings.TrimPrefix(out1, head), "\n\n"+mm[0])

	out2, err := tool.Run(ctx, json.RawMessage(
		`{"op":"read","name":"long-note","offset":`+strconv.Itoa(next)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(out2); n > readResultRunes {
		t.Fatalf("second page = %d runes, want <= %d", n, readResultRunes)
	}
	if !strings.HasPrefix(out2, head) {
		t.Fatalf("second page missing header:\n%s", out2)
	}
	if strings.Contains(out2, "[more:") {
		t.Fatalf("second page should reach end of body:\n%s", out2)
	}
	if part1+strings.TrimPrefix(out2, head) != body {
		t.Fatalf("paged body mismatch: %d + %d runes, want %d",
			utf8.RuneCountInString(part1),
			utf8.RuneCountInString(strings.TrimPrefix(out2, head)), len([]rune(body)))
	}
}

func TestReadToolMissIsExplicit(t *testing.T) {
	m, ctx := newTestMem(t)
	out, err := m.ReadTool().Run(ctx, json.RawMessage(`{"op":"read","name":"ghost"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no such memory: ghost") || !strings.Contains(out, "do not guess") {
		t.Fatalf("miss output must be explicit: %q", out)
	}
}

// ── 总账留痕（op / name / bytes / turn；miss 也记） ──

func TestMemoryCallLedger(t *testing.T) {
	m, ctx := newTestMem(t)
	ctx = scope.WithTurnID(ctx, "t_7_12345")
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "reply-style", Type: "project",
		Descr: "回复偏好", Body: "正文内容",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	tool := m.ReadTool()
	hit, err := tool.Run(ctx, json.RawMessage(`{"op":"read","name":"reply-style"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(ctx, json.RawMessage(`{"op":"read","name":"ghost"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(ctx, json.RawMessage(`{"op":"list"}`)); err != nil {
		t.Fatal(err)
	}

	var calls []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		if rec["msg"] == "memory: call" {
			calls = append(calls, rec)
		}
	}
	if len(calls) != 3 {
		t.Fatalf("ledger lines = %d, want 3: %s", len(calls), buf.String())
	}
	byName := map[string]map[string]any{}
	for _, c := range calls {
		if c["turn"] != "t_7_12345" {
			t.Fatalf("ledger turn = %v, want t_7_12345", c["turn"])
		}
		if c["op"] == "" {
			t.Fatalf("ledger missing op: %v", c)
		}
		byName[c["name"].(string)] = c
	}
	h := byName["reply-style"]
	if h == nil {
		t.Fatalf("missing hit ledger line: %v", calls)
	}
	if int(h["bytes"].(float64)) != len(hit) {
		t.Fatalf("hit bytes = %v, want %d", h["bytes"], len(hit))
	}
	if h["miss"] != false {
		t.Fatalf("hit miss = %v, want false", h["miss"])
	}
	ghost := byName["ghost"]
	if ghost == nil {
		t.Fatalf("missing miss ledger line: %v", calls)
	}
	if ghost["miss"] != true || ghost["bytes"].(float64) != 0 {
		t.Fatalf("miss line = %v, want miss=true bytes=0", ghost)
	}
}

// ── 索引行：大小 / 日期 / read 指引，随版本实时渲染 ──

func TestIndexLineCarriesSizeDateAndReadHint(t *testing.T) {
	m, ctx := newCompanionMem(t, "")
	// 相对当下取时间，避免 staleness（>30 天）随时间推移把本用例变成时炸弹。
	updated := time.Now().Add(-3 * 24 * time.Hour).Unix()
	var entries []seedEntry
	// 10 条新的 bond 先占满 L1，把 reply-style 挤到 L2 索引。
	for i := range 10 {
		entries = append(entries, seedEntry{
			name: "bond-new-" + strconv.Itoa(i), typ: "bond", descr: "新经历",
			body: bodyTag("NEW-BOND", 1300), updated: updated + int64(i+1),
		})
	}
	entries = append(entries, seedEntry{
		name: "reply-style", typ: "expression", descr: "回复偏好",
		body: bodyTag("STYLE", 3041), updated: updated,
	})
	seedEntries(t, m, ctx, entries)

	r, err := m.renderInject(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantLine := "- [expression] reply-style — 回复偏好 · 3,041 B · 现行 · " +
		time.Unix(updated, 0).Format("2006-01-02") + " 起 → memory read name=reply-style"
	if !strings.Contains(r.Text, wantLine) {
		t.Fatalf("index line missing size/date/read hint, want %q:\n%s", wantLine, r.Text)
	}
	// 索引不是单独文件：记忆变更后重新渲染，大小随版本更新。
	if err := m.store.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "reply-style", Type: "expression",
		Descr: "回复偏好", Body: bodyTag("STYLE", 3500),
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	r2, err := m.renderInject(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r2.Text, "3,500 B") {
		t.Fatalf("re-render must reflect new size:\n%s", r2.Text)
	}
}

// ── ## 记忆 段文案 ──

func TestMemoryGuideReadInstructions(t *testing.T) {
	companion, err := New(nil, nil, Config{DBPath: ":memory:", Profile: Lookup("companion")})
	if err != nil {
		t.Fatal(err)
	}
	defer companion.Close()
	guide := companion.SystemGuide()
	for _, want := range []string{"op=read", "name=<索引里的名字>", "以索引为准", "不要猜",
		"op=propose", "记下了", "confirm=true", "op=forget"} {
		if !strings.Contains(guide, want) {
			t.Fatalf("guide missing %q:\n%s", want, guide)
		}
	}
	if strings.Contains(guide, "你不需要也不能手动写") || strings.Contains(guide, "写入不通过对话工具") {
		t.Fatalf("guide must drop the old prohibition:\n%s", guide)
	}
	if strings.Contains(guide, "op=save") {
		t.Fatalf("chat profile guide must not mention save:\n%s", guide)
	}

	coding, err := New(nil, nil, Config{DBPath: ":memory:", Profile: Lookup("coding")})
	if err != nil {
		t.Fatal(err)
	}
	defer coding.Close()
	if !strings.Contains(coding.SystemGuide(), "op=save") {
		t.Fatalf("write-capable profile guide should mention save:\n%s", coding.SystemGuide())
	}
	chat := coding.ChatGuide()
	if strings.Contains(chat, "op=save") || strings.Contains(chat, "你不需要也不能手动写") {
		t.Fatalf("chat guide leaked write ops or old prohibition:\n%s", chat)
	}
	for _, want := range []string{"op=read", "op=propose", "confirm=true"} {
		if !strings.Contains(chat, want) {
			t.Fatalf("chat guide missing %q:\n%s", want, chat)
		}
	}
}
