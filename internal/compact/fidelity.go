package compact

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"runeharness/internal/agent"
)

// 防编造校验（issue #17 / 调查报告 §9 P1）：摘要里出现的引文、路径、blob
// 引用必须能在输入（旧摘要 + 新事件）里找到原文；[permanent]/[correction]
// 事实行必须有会话原文依据。校验只拦"说了输入里没有的话"，不做语义判断。
//
// 结果分两级：
//   - hard：不存在的 blob 引用 / 路径文件（明确编造）→ 失败并计入熔断；
//   - soft：引文未逐字命中、事实行零词面依据（模型常用引号包转述，实测按
//     硬失败会误杀合法摘要）→ 重试纠正一次，仍不中则接受并告警。

var (
	blobRefPattern  = regexp.MustCompile(`blob://[A-Za-z0-9_-]+`)
	backtickPattern = regexp.MustCompile("`([^`\\n]+)`")
)

// fidelityProblems 返回摘要的保真问题（hard / soft 两级）；两者都空表示通过。
// chunk 是本次摘要的新事件，oldSummary 是上一版摘要（滚动摘要的既有事实来源）。
func fidelityProblems(summary string, chunk []agent.Message, oldSummary string) (hard, soft []string) {
	var raw strings.Builder
	raw.WriteString(oldSummary)
	raw.WriteByte('\n')
	for _, m := range chunk {
		raw.WriteString(m.Content)
		raw.WriteByte('\n')
		for _, p := range m.Parts {
			raw.WriteString(p.Text)
			raw.WriteByte('\n')
		}
		for _, tc := range m.ToolCalls {
			raw.WriteString(tc.Name)
			raw.WriteByte(' ')
			raw.Write(tc.Arguments)
			raw.WriteByte('\n')
		}
	}
	rawText := raw.String()
	corpus := normMatch(rawText)

	// 1) 引文：成对引号内的片段必须逐字（忽略标点与空白）出现在输入里。
	// 模型也常用引号包转述/标签，所以不命中的引文只算 soft。
	for _, q := range quotedSpans(summary) {
		for _, piece := range splitEllipsis(q) {
			norm := normMatch(piece)
			if len([]rune(norm)) < 4 {
				continue
			}
			if !strings.Contains(corpus, norm) {
				soft = append(soft, fmt.Sprintf("quote not found in input: %q", clip(piece, 60)))
			}
		}
	}
	// 2) blob 引用与反引号里的路径/命令必须来自输入（不编造引用与文件）。
	for _, ref := range blobRefPattern.FindAllString(summary, -1) {
		if !strings.Contains(rawText, ref) {
			hard = append(hard, fmt.Sprintf("unknown blob ref: %s", ref))
		}
	}
	for _, m := range backtickPattern.FindAllStringSubmatch(summary, -1) {
		span := strings.TrimSpace(m[1])
		if !looksLikePathOrCommand(span) {
			continue
		}
		// 路径必须逐字出现在输入原文里：normMatch 会抹掉 . _ / 等分隔符，
		// 用归一化子串匹配会把 files/storymd 误判成 files/story.md。
		if !strings.Contains(rawText, span) {
			hard = append(hard, fmt.Sprintf("path/reference not found in input: %q", clip(span, 60)))
		}
	}
	// 3) [correction] / [permanent] 行不能凭空捏造：词元（汉字二元组与英文词）
	// 至少有一个出现在输入（旧摘要 + 新事件，含工具读到的记忆正文）里。这里是
	// 下限检查——转述会压低词面重合，按比例卡会误杀合法摘要（实测把"用户认为
	// 助手以前很会讲故事…"和读自记忆库的"简历红线"判成编造），所以只有完全
	// 零依据的整行才判失败；规则性编造（把助手行为写成规则）由提示词约束兜底，
	// 回归门逐次检查摘要。
	for _, line := range strings.Split(summary, "\n") {
		low := strings.ToLower(line)
		if !strings.Contains(low, "[correction]") && !strings.Contains(low, "[permanent]") {
			continue
		}
		body := line
		if i := strings.Index(low, "[correction]"); i >= 0 {
			body = line[i+len("[correction]"):]
		} else if i := strings.Index(low, "[permanent]"); i >= 0 {
			body = line[i+len("[permanent]"):]
		}
		if normMatch(body) == "" {
			continue // 纯标签/空行，没有可校验的事实行
		}
		toks := groundingTokens(body)
		if len(toks) == 0 {
			// 短行（单个汉字、单字符词）：二元组为空，退回单字/单字符词元，
			// 也必须有输入依据，不能静默跳过。
			toks = shortGroundingTokens(body)
		}
		grounded := false
		for _, t := range toks {
			if strings.Contains(corpus, t) {
				grounded = true
				break
			}
		}
		if !grounded {
			soft = append(soft, fmt.Sprintf("fact line not grounded in conversation: %q", clip(strings.TrimSpace(line), 80)))
		}
	}
	return hard, soft
}

// normMatch 去掉空白与标点，只保留汉字、字母、数字（ASCII 小写），让引文
// 匹配不受全半角标点与省略号写法差异影响。
func normMatch(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// quotedSpans 提取常见成对引号里的片段：“…”「…」『…』"…"。
func quotedSpans(s string) []string {
	var out []string
	pairs := [][2]rune{{'“', '”'}, {'「', '」'}, {'『', '』'}, {'"', '"'}}
	runes := []rune(s)
	for _, p := range pairs {
		open := -1
		for i, r := range runes {
			switch {
			case p[0] == p[1]:
				if r == p[0] {
					if open < 0 {
						open = i
					} else {
						out = append(out, string(runes[open+1:i]))
						open = -1
					}
				}
			case r == p[0] && open < 0:
				open = i
			case r == p[1] && open >= 0:
				out = append(out, string(runes[open+1:i]))
				open = -1
			}
		}
	}
	return out
}

// splitEllipsis 把引文按省略号（… 或 ...）切成片段：模型引用长句时常省略中段。
func splitEllipsis(s string) []string {
	s = strings.ReplaceAll(s, "...", "…")
	parts := strings.Split(s, "…")
	out := parts[:0]
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// looksLikePathOrCommand 判断反引号片段是否属于"应当逐字来自输入"的
// 路径或 blob 引用：含路径分隔符、scheme 或文件扩展名。
func looksLikePathOrCommand(s string) bool {
	if s == "" {
		return false
	}
	if strings.ContainsAny(s, "/\\") || strings.Contains(s, "://") {
		return true
	}
	return fileExt(s)
}

// fileExt 报告 s 是否像带扩展名的文件名（最后一个点后 1–5 个字母数字）。
func fileExt(s string) bool {
	i := strings.LastIndex(s, ".")
	if i <= 0 || i == len(s)-1 || len(s)-i-1 > 5 {
		return false
	}
	for _, r := range s[i+1:] {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// shortGroundingTokens 是短事实行的兜底词元：逐个汉字 + 英文数字词（≥2）。
// 只在 groundingTokens 为空（整行不足两个连续汉字/两个字母）时使用。
func shortGroundingTokens(s string) []string {
	var out []string
	var word []rune
	flushWord := func() {
		if len(word) >= 2 {
			out = append(out, string(word))
		}
		word = word[:0]
	}
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			out = append(out, string(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			word = append(word, unicode.ToLower(r))
		default:
			flushWord()
		}
	}
	flushWord()
	return out
}

// groundingTokens 把一行事实切成可比对的词元：英文/数字词（≥2 字符）与
// 连续汉字串的相邻二元组。
func groundingTokens(s string) []string {
	var out []string
	var word []rune
	var han []rune
	flushWord := func() {
		if len(word) >= 2 {
			out = append(out, string(word))
		}
		word = word[:0]
	}
	flushHan := func() {
		for i := 0; i+1 < len(han); i++ {
			out = append(out, string(han[i:i+2]))
		}
		han = han[:0]
	}
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word = append(word, unicode.ToLower(r))
		default:
			flushWord()
			flushHan()
		}
	}
	flushWord()
	flushHan()
	return out
}
