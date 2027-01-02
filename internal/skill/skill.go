// Package skill 在启动时扫描技能目录，把每个 SKILL.md 的 frontmatter
// 元数据（name/description）聚合为目录文本，供注入 system prompt。
// 这是渐进式披露的第一层：目录常驻、正文按需。两套消费方：
//   - CLI/TUI：Catalog 在目录里附 SKILL.md 路径，模型用既有 read_file 自取全文；
//   - runebot：BotCatalog 不暴露路径（bot 没有 read_file），模型用 skill
//     工具按名读取正文（Tool）。
package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"runeharness/internal/tools"
)

// manifestName 是每个技能子目录中的清单文件名。
const manifestName = "SKILL.md"

// descLimit 是目录里单条描述的字符上限（按 rune 计），对齐 CC 的 listing
// 截断（description ≤1536）：防止单条超长描述把常驻 prompt 撑爆。
const descLimit = 1536

// Meta 是一个技能的元数据：SKILL.md frontmatter 摘要 + 正文入口路径。
type Meta struct {
	Name        string // frontmatter name；缺省退回目录名
	Description string // frontmatter description；缺省退回正文首个非空行
	Path        string // SKILL.md 绝对路径——模型按需加载正文的入口
}

// Scan 扫描 dir 的直接子目录，为每个含 SKILL.md 的子目录生成一条 Meta，
// 顺序按目录名（os.ReadDir 保序）。dir 缺失或不可读时返回 nil——技能
// 目录是可选增强而非启动前提；单个条目损坏只跳过该条目，不影响其余。
func Scan(dir string) []Meta {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Meta
	for _, e := range entries {
		// 不能用 e.IsDir()：DirEntry 的类型位不跟随符号链接，
		// 链接到目录的 skill（~/.agents/skills 的常见形态）会被漏掉。
		// os.Stat 跟随链接；坏链/链环报错即跳过。
		if info, err := os.Stat(filepath.Join(dir, e.Name())); err != nil || !info.IsDir() {
			continue
		}
		manifest := filepath.Join(dir, e.Name(), manifestName)
		raw, err := os.ReadFile(manifest)
		if err != nil {
			continue
		}
		m := parseMeta(string(raw), e.Name())
		m.Path = manifest
		out = append(out, m)
	}
	return out
}

// Catalog 把技能目录渲染为 system prompt 片段；空列表返回空串。
// 每行一个技能并附正文路径：描述用于模型判断相关性，路径用于命中后
// 按需加载，正文不进 system prompt。
func Catalog(skills []Meta) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("任务与下列某项技能匹配时，必须先用 read_file 读取其 SKILL.md 获取完整说明，再开始执行：")
	for _, s := range skills {
		fmt.Fprintf(&b, "\n- %s: %s (%s)", s.Name, clipRunes(s.Description, descLimit), s.Path)
	}
	return b.String()
}

// BotCatalog 把技能目录渲染为 runebot 用的 system prompt 片段；空列表
// 返回空串。bot 没有 read_file，目录不暴露路径：命中后由 skill 工具按名
// 读取 SKILL.md 正文。
func BotCatalog(skills []Meta) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("任务与下列某项技能匹配时，必须先用 skill 工具读取其完整说明（op=read，name=<技能名>），再开始执行：")
	for _, s := range skills {
		fmt.Fprintf(&b, "\n- %s: %s", s.Name, clipRunes(s.Description, descLimit))
	}
	return b.String()
}

// ToolName 是 bot 侧加载技能的工具名。
const ToolName = "skill"

// readLimit 是 skill read 单次结果的上限（字），与 memory read 口径一致。
const readLimit = 4096

// Tool 是 bot 侧读取技能的 tools.Tool：op=list 列目录，op=read 按名返回
// SKILL.md 正文（剥掉 frontmatter），单次 ≤readLimit 字，超长按 offset 续读。
type Tool struct {
	Skills []Meta
}

type toolArgs struct {
	Op     string `json:"op"`
	Name   string `json:"name"`
	Offset int    `json:"offset"`
}

func (Tool) Spec() tools.Spec {
	return tools.Spec{
		Name: ToolName,
		Description: "Load skill instructions. Ops: list (available skills), " +
			"read (fetch a skill's full SKILL.md body by name, at most 4,096 chars per call; " +
			"page with offset when longer).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"op":     map[string]any{"type": "string", "enum": []string{"list", "read"}},
				"name":   map[string]any{"type": "string", "description": "skill name for op=read, e.g. story"},
				"offset": map[string]any{"type": "integer", "description": "for op=read: character offset for paging; default 0"},
			},
			"required": []string{"op"},
		},
	}
}

func (t Tool) Run(_ context.Context, rawArgs json.RawMessage) (string, error) {
	var in toolArgs
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	switch in.Op {
	case "list":
		return t.list(), nil
	case "read":
		return t.read(in.Name, in.Offset)
	default:
		return "", fmt.Errorf("unknown op %q (want list/read)", in.Op)
	}
}

func (t Tool) names() string {
	names := make([]string, len(t.Skills))
	for i, s := range t.Skills {
		names[i] = s.Name
	}
	return strings.Join(names, ", ")
}

func (t Tool) list() string {
	if len(t.Skills) == 0 {
		return "no skills available"
	}
	var b strings.Builder
	b.WriteString("可用技能（用 op=read，name=<技能名> 读取完整说明）：")
	for _, s := range t.Skills {
		fmt.Fprintf(&b, "\n- %s: %s", s.Name, clipRunes(s.Description, descLimit))
	}
	return b.String()
}

func (t Tool) read(name string, offset int) (string, error) {
	if name == "" {
		return "", fmt.Errorf("name is required (available: %s)", t.names())
	}
	for _, s := range t.Skills {
		if s.Name != name {
			continue
		}
		raw, err := os.ReadFile(s.Path)
		if err != nil {
			return "", fmt.Errorf("read skill %q failed: %w", name, err)
		}
		return pageBody(bodyWithoutFrontmatter(string(raw)), offset)
	}
	return "", fmt.Errorf("unknown skill %q (available: %s)", name, t.names())
}

// bodyWithoutFrontmatter 剥掉 SKILL.md 头部 frontmatter 并去掉首尾空白；
// 无 frontmatter（或未闭合）时原样返回。
func bodyWithoutFrontmatter(raw string) string {
	lines := strings.Split(raw, "\n")
	start := 0
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				start = i + 1
				break
			}
		}
	}
	return strings.TrimSpace(strings.Join(lines[start:], "\n"))
}

// pageBody 按 readLimit 字分页：offset 是起始 rune 下标；非末页末尾附
// [more: offset=N of M chars] 续读提示（总长含提示不超过 readLimit 字）。
// offset 越界返回末尾标记而不是报错，与 memory read 口径一致。
func pageBody(text string, offset int) (string, error) {
	if offset < 0 {
		return "", fmt.Errorf("offset must be >= 0")
	}
	body := []rune(text)
	total := len(body)
	if offset >= total {
		if total == 0 {
			return "(empty skill body)", nil
		}
		return fmt.Sprintf("(end of body; total %d chars)", total), nil
	}
	if total-offset <= readLimit {
		return string(body[offset:]), nil
	}
	end := offset + readLimit
	for {
		footer := fmt.Sprintf("\n\n[more: offset=%d of %d chars]", end, total)
		maxBody := readLimit - utf8.RuneCountInString(footer)
		if maxBody <= 0 {
			return "", fmt.Errorf("pagination footer leaves no room for body")
		}
		next := min(offset+maxBody, total)
		if next >= end {
			return string(body[offset:end]) + footer, nil
		}
		end = next
	}
}

// clipRunes 把 s 截断到 max 个 rune，超出时补省略号。
func clipRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// parseMeta 从 SKILL.md 原文提取 name/description。
// frontmatter 需以首行 "---" 开始、下一个 "---" 行结束；只识别顶格的
// "key: value" 标量行并剥掉成对引号——嵌套缩进行与多行标量标记（>|）
// 一律跳过，按缺省处理。这是刻意的最小解析，不是完整 YAML。
func parseMeta(raw, dirName string) Meta {
	lines := strings.Split(raw, "\n")
	bodyStart := 0
	var name, desc string
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			line := lines[i]
			if strings.TrimSpace(line) == "---" {
				bodyStart = i + 1
				break
			}
			if line == "" || line[0] == ' ' || line[0] == '\t' {
				continue // 空行与缩进行（上层键的子结构）不算顶层字段
			}
			key, val, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			val = strings.TrimSpace(val)
			if val == "" || val[0] == '>' || val[0] == '|' {
				continue // 空值或 YAML 多行标量标记，按缺省处理
			}
			switch key {
			case "name":
				name = unquote(val)
			case "description":
				desc = unquote(val)
			}
		}
	}
	if name == "" {
		name = dirName
	}
	if desc == "" {
		desc = firstLine(lines[bodyStart:])
	}
	return Meta{Name: name, Description: desc}
}

// firstLine 返回正文首个非空行，剥掉 markdown 标题的 '#' 前缀。
func firstLine(lines []string) string {
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			return strings.TrimSpace(strings.TrimLeft(l, "#"))
		}
	}
	return ""
}

// unquote 剥掉成对的单/双引号；不处理 YAML 转义细节。
func unquote(s string) string {
	if len(s) >= 2 &&
		(s[0] == '"' && s[len(s)-1] == '"' || s[0] == '\'' && s[len(s)-1] == '\'') {
		return s[1 : len(s)-1]
	}
	return s
}
