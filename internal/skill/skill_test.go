package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func writeSkill(t *testing.T, root, dir, content string) {
	t.Helper()
	d := filepath.Join(root, dir)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, manifestName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanMissingDir(t *testing.T) {
	if got := Scan(filepath.Join(t.TempDir(), "nonexistent")); got != nil {
		t.Fatalf("Scan(nonexistent) = %v, want nil", got)
	}
}

func TestScanParsesFrontmatter(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "code-review", `---
name: code-review
description: Review diffs for bugs and style issues
---
# Code Review
body here`)
	got := Scan(root)
	if len(got) != 1 {
		t.Fatalf("Scan returned %d skills, want 1", len(got))
	}
	s := got[0]
	if s.Name != "code-review" || s.Description != "Review diffs for bugs and style issues" {
		t.Fatalf("Meta = %+v", s)
	}
	want := filepath.Join(root, "code-review", manifestName)
	if s.Path != want {
		t.Fatalf("Path = %q, want %q", s.Path, want)
	}
}

func TestScanFallbacks(t *testing.T) {
	root := t.TempDir()
	// 无 frontmatter：name 退回目录名，desc 退回正文首个非空行（剥 #）
	writeSkill(t, root, "plain", "\n# Legacy Guide\nstep 1\n")
	// frontmatter 只写一半：缺的字段各自走兜底
	writeSkill(t, root, "half", `---
description: "quoted desc"
---
body`)
	got := Scan(root)
	if len(got) != 2 {
		t.Fatalf("Scan returned %d skills, want 2", len(got))
	}
	if got[0].Name != "half" || got[0].Description != "quoted desc" {
		t.Fatalf("half = %+v", got[0])
	}
	if got[1].Name != "plain" || got[1].Description != "Legacy Guide" {
		t.Fatalf("plain = %+v", got[1])
	}
}

func TestScanFollowsSymlinkedDirs(t *testing.T) {
	root := t.TempDir()
	// 真身放在 skills 目录之外，目录里只放符号链接——
	// ~/.agents/skills 集中管理外部技能的常见形态。
	outside := t.TempDir()
	writeSkill(t, outside, "linked", "---\ndescription: via symlink\n---\nbody")
	if err := os.Symlink(filepath.Join(outside, "linked"), filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	// 坏链只跳过不报错
	if err := os.Symlink(filepath.Join(outside, "gone"), filepath.Join(root, "broken")); err != nil {
		t.Fatal(err)
	}
	got := Scan(root)
	if len(got) != 1 || got[0].Name != "linked" || got[0].Description != "via symlink" {
		t.Fatalf("Scan = %+v, want only the linked skill", got)
	}
	// Path 走链接侧路径，read_file 可正常穿透
	want := filepath.Join(root, "linked", manifestName)
	if got[0].Path != want {
		t.Fatalf("Path = %q, want %q", got[0].Path, want)
	}
}

func TestScanSkipsNonSkills(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "ok", "---\ndescription: fine\n---\nbody")
	// 子目录里没有 SKILL.md
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 目录顶层散落的文件不是技能
	if err := os.WriteFile(filepath.Join(root, "stray.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := Scan(root)
	if len(got) != 1 || got[0].Name != "ok" {
		t.Fatalf("Scan = %+v, want only the ok skill", got)
	}
}

func TestParseMetaIgnoresNestedAndBlockScalars(t *testing.T) {
	// 缩进的 name 属于 metadata 子结构，不是顶层字段；
	// ">" 是 YAML 折叠标量标记，按缺省处理而非吃掉 ">"。
	m := parseMeta(`---
metadata:
  name: nested-trap
description: >
  folded text
---
Real body line`, "dir-name")
	if m.Name != "dir-name" {
		t.Fatalf("Name = %q, want dir fallback (nested name ignored)", m.Name)
	}
	if m.Description != "Real body line" {
		t.Fatalf("Description = %q, want body fallback", m.Description)
	}
}

func TestCatalog(t *testing.T) {
	if got := Catalog(nil); got != "" {
		t.Fatalf("Catalog(nil) = %q, want empty", got)
	}
	skills := []Meta{
		{Name: "a", Description: "desc a", Path: "/skills/a/SKILL.md"},
		{Name: "b", Description: "desc b", Path: "/skills/b/SKILL.md"},
	}
	got := Catalog(skills)
	for _, want := range []string{"read_file", "a: desc a", "/skills/b/SKILL.md"} {
		if !strings.Contains(got, want) {
			t.Fatalf("Catalog missing %q in:\n%s", want, got)
		}
	}
}

func runSkillTool(t *testing.T, tool Tool, args string) (string, error) {
	t.Helper()
	return tool.Run(context.Background(), json.RawMessage(args))
}

func TestBotCatalog(t *testing.T) {
	if got := BotCatalog(nil); got != "" {
		t.Fatalf("BotCatalog(nil) = %q, want empty", got)
	}
	got := BotCatalog([]Meta{{
		Name: "story", Description: "写睡前故事", Path: "/data/skills/story/SKILL.md",
	}})
	for _, want := range []string{
		"skill 工具", "op=read", "name=<技能名>", "- story: 写睡前故事",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("BotCatalog missing %q in:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{"read_file", "/data/skills"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("BotCatalog must not mention %q:\n%s", forbidden, got)
		}
	}
}

func TestToolSpec(t *testing.T) {
	spec := (Tool{}).Spec()
	if spec.Name != "skill" || ToolName != "skill" {
		t.Fatalf("tool name = %q, want skill", spec.Name)
	}
	props := spec.Parameters["properties"].(map[string]any)
	ops := props["op"].(map[string]any)["enum"].([]string)
	if strings.Join(ops, ",") != "list,read" {
		t.Fatalf("ops = %v, want list,read", ops)
	}
	for _, name := range []string{"name", "offset"} {
		if _, ok := props[name]; !ok {
			t.Fatalf("schema missing property %q: %v", name, props)
		}
	}
}

func TestToolList(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "story", "---\ndescription: 写睡前故事\n---\nbody")
	writeSkill(t, root, "review", "---\ndescription: 审查代码\n---\nbody")
	tool := Tool{Skills: Scan(root)}
	out, err := runSkillTool(t, tool, `{"op":"list"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"- review: 审查代码", "- story: 写睡前故事"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, root) {
		t.Fatalf("list must not leak skill paths:\n%s", out)
	}
	if got, err := runSkillTool(t, Tool{}, `{"op":"list"}`); err != nil || got != "no skills available" {
		t.Fatalf("empty list = %q, err=%v", got, err)
	}
}

func TestToolReadStripsFrontmatter(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "story", "---\nname: story\ndescription: 写故事\n---\n\n# 标题\n正文内容")
	tool := Tool{Skills: Scan(root)}
	out, err := runSkillTool(t, tool, `{"op":"read","name":"story"}`)
	if err != nil {
		t.Fatal(err)
	}
	if out != "# 标题\n正文内容" {
		t.Fatalf("read = %q, want body without frontmatter", out)
	}
	if strings.Contains(out, "description:") || strings.Contains(out, "---") {
		t.Fatalf("frontmatter leaked into read result:\n%s", out)
	}
}

func TestToolReadPagesLongBody(t *testing.T) {
	root := t.TempDir()
	body := strings.Repeat("故", 5000)
	writeSkill(t, root, "story", "---\nname: story\ndescription: 长故事规则\n---\n\n"+body)
	tool := Tool{Skills: Scan(root)}

	out, err := runSkillTool(t, tool, `{"op":"read","name":"story"}`)
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(out); n > readLimit {
		t.Fatalf("page length = %d, want <= %d", n, readLimit)
	}
	const marker = "\n\n[more: offset="
	i := strings.Index(out, marker)
	if i < 0 {
		t.Fatalf("long body page missing continuation hint:\n%s", out)
	}
	first := out[:i]
	var next, total int
	if _, err := fmt.Sscanf(out[i+len(marker):], "%d of %d chars]", &next, &total); err != nil {
		t.Fatalf("parse footer: %v (%q)", err, out[i:])
	}
	if total != 5000 {
		t.Fatalf("total = %d, want 5000", total)
	}
	if next != utf8.RuneCountInString(first) {
		t.Fatalf("next offset = %d, want page length %d", next, utf8.RuneCountInString(first))
	}
	rest, err := runSkillTool(t, tool, fmt.Sprintf(`{"op":"read","name":"story","offset":%d}`, next))
	if err != nil {
		t.Fatal(err)
	}
	if first+rest != body {
		t.Fatalf("pages must reconstruct the body: first=%d rest=%d total=%d",
			utf8.RuneCountInString(first), utf8.RuneCountInString(rest), utf8.RuneCountInString(body))
	}
	tail, err := runSkillTool(t, tool, fmt.Sprintf(`{"op":"read","name":"story","offset":%d}`, total))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tail, "end of body") || !strings.Contains(tail, "5000") {
		t.Fatalf("past-end read = %q, want end marker", tail)
	}
	if _, err := runSkillTool(t, tool, `{"op":"read","name":"story","offset":-1}`); err == nil {
		t.Fatal("negative offset must error")
	}
}

func TestToolReadErrors(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "story", "---\ndescription: 写故事\n---\nbody")
	writeSkill(t, root, "review", "---\ndescription: 审查\n---\nbody")
	tool := Tool{Skills: Scan(root)}

	_, err := runSkillTool(t, tool, `{"op":"read","name":"nope"}`)
	if err == nil {
		t.Fatal("unknown skill must error")
	}
	for _, want := range []string{"unknown skill", "nope", "story", "review"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("unknown skill error missing %q: %v", want, err)
		}
	}
	if _, err := runSkillTool(t, tool, `{"op":"read"}`); err == nil || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("missing name err = %v", err)
	}
	if _, err := runSkillTool(t, tool, `{"op":"write","name":"story"}`); err == nil || !strings.Contains(err.Error(), "unknown op") {
		t.Fatalf("unknown op err = %v", err)
	}
}
