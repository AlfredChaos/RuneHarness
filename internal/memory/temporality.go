package memory

// 时效与因果（issue #20，提案 v2 §2.7）：
//   - 状态型（当前事实）：索引只出现当前版本，显示「现行 · YYYY-MM-DD 起」；
//   - 编年型（事件/故事）：正文一行一件「- YYYY-MM-DD: …」，服务端按日期
//     升序稳定排序（不改写日期、不丢行）；
//   - memory read 头部带更新时间/现行或已取代/取代关系，已被取代时末尾追加
//     强制告警；冲突不并列，旧版只在 history 与带告警的 read 里出现。

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// chronicleDateRe 匹配编年正文的日期行首：可选列表符号 + YYYY-MM-DD，
// 日期后不得紧跟数字（避免把 2026-01-011 这类串当日期）。
var chronicleDateRe = regexp.MustCompile(`^\s*(?:[-*]\s*)?(\d{4}-\d{2}-\d{2})(?:[^0-9]|$)`)

// chronicleDate 返回一行开头的日期；不是日期行返回 ""。
func chronicleDate(line string) string {
	m := chronicleDateRe.FindStringSubmatch(line)
	if m == nil {
		return ""
	}
	return m[1]
}

// sortChronicleBody 把编年型正文按日期块升序稳定排序：每一行以日期开头的
// 行开启一个块，后续非日期行（缩进的起因/结果/状态等续行）跟着该块走；
// 首个日期行之前的非日期行（标题等）留在最前。没有日期行时原样返回。
// 只重排块，不增删行、不改写日期，长度保持不变。
func sortChronicleBody(body string) string {
	if body == "" {
		return body
	}
	trailingNL := strings.HasSuffix(body, "\n")
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	type block struct {
		date  string
		lines []string
	}
	var pre []string
	var blocks []block
	for _, line := range lines {
		if d := chronicleDate(line); d != "" {
			blocks = append(blocks, block{date: d, lines: []string{line}})
			continue
		}
		if len(blocks) == 0 {
			pre = append(pre, line)
			continue
		}
		blocks[len(blocks)-1].lines = append(blocks[len(blocks)-1].lines, line)
	}
	if len(blocks) == 0 {
		return body
	}
	sort.SliceStable(blocks, func(i, j int) bool { return blocks[i].date < blocks[j].date })
	out := make([]string, 0, len(lines))
	out = append(out, pre...)
	for _, bl := range blocks {
		out = append(out, bl.lines...)
	}
	s := strings.Join(out, "\n")
	if trailingNL {
		s += "\n"
	}
	return s
}

// latestChronicleDate 返回编年正文里最新的日期（YYYY-MM-DD）；没有返回 ""。
func latestChronicleDate(body string) string {
	latest := ""
	for _, line := range strings.Split(body, "\n") {
		if d := chronicleDate(line); d != "" && d > latest {
			latest = d
		}
	}
	return latest
}

// effectiveValidFrom 返回用于展示的生效日期：优先 valid_from（源消息时间），
// 老数据（valid_from=0）回落 updated_at。
func effectiveValidFrom(validFrom, updated time.Time) time.Time {
	if !validFrom.IsZero() {
		return validFrom
	}
	return updated
}

// dateOrUnknown 格式化日期；零值显示「未知」。
func dateOrUnknown(t time.Time) string {
	if t.IsZero() {
		return "未知"
	}
	return t.Format("2006-01-02")
}

// bodyText 返回按类型渲染的正文：编年型按日期升序，其余原样。
func (m *Memory) bodyText(r Row) string {
	if m.prof.IsChronicle(r.Type) {
		return sortChronicleBody(r.Body)
	}
	return r.Body
}

// readHeader 渲染 memory read 的元数据头：
//
//	[type] name — descr
//	更新：YYYY-MM-DD · 生效：YYYY-MM-DD 起 · 现行（或 已取代（日期））
//	取代：old-name（仅当本条取代了另一条）
//
// 编年型第二行改为「更新 / 编年 / 最新事件日期 / 状态」。
func readHeader(r Row, chronicle bool, body string) string {
	var b strings.Builder
	from := effectiveValidFrom(r.ValidFrom, r.UpdatedAt)
	if from.IsZero() {
		from = r.CreatedAt
	}
	status := "现行"
	if r.Invalid() {
		status = "已取代（" + dateOrUnknown(r.InvalidAt) + "）"
	}
	b.WriteString("[" + r.Type + "] " + r.Name + " — " + r.Descr + "\n")
	if chronicle {
		latest := latestChronicleDate(body)
		if latest == "" {
			latest = dateOrUnknown(from)
		}
		b.WriteString("更新：" + dateOrUnknown(r.UpdatedAt) + " · 编年 · 最新 " + latest + " · " + status + "\n")
	} else {
		b.WriteString("更新：" + dateOrUnknown(r.UpdatedAt) + " · 生效：" + dateOrUnknown(from) + " 起 · " + status + "\n")
	}
	if r.Supersedes != "" {
		b.WriteString("取代：" + r.Supersedes + "\n")
	}
	b.WriteString("\n")
	return b.String()
}

// supersededWarning 返回已被取代条目的末尾强制告警；未被取代返回 ""。
func supersededWarning(r Row, by string) string {
	if by == "" {
		return ""
	}
	return "\n\n⚠ 本条已于 " + dateOrUnknown(r.InvalidAt) + " 被 " + by +
		" 取代，当前有效版本：" + by
}

// clipOneLine 把多行正文压成一行并截到至多 n 字，用于 history 的旧→新摘要。
func clipOneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "（无）"
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
