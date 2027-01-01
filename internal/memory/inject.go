package memory

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// indexMarker 是索引块的起始标签；回放与提取输入都靠它辨认系统注入。
const indexMarker = "<memory-index"

// 分层注入默认预算（提案 v2 §2.1 / §2.5）：L0 必达 + L1 pinned + L2 索引。
// 没有 L3——memory read 的返回是普通 tool result，可重读、可卸载。
const (
	defaultMaxL0Bytes      = 8192
	defaultMaxPinnedBytes  = 11264
	defaultMaxIndexBytes   = 8192
	defaultProfileMaxBytes = 2048
)

// staleAfter 是 staleness 标记阈值（提案 v2 §2.2）：超过 30 天未更新的条目
// 在索引行标 `stale`（只标记，不参与评分/排序）。
const staleAfter = 30 * 24 * time.Hour

// 检索升级阈值（提案 v2 §2.2 / §2.6 P2）：按名寻址（L2 索引 + memory read）
// 在小规模够用；条目 >200 或未截断渲染索引 >8KB 才引入 FTS5/BM25（+ 可选
// 向量）。索引大小按未截断的全量行计算（截断后恒 ≤8KB，会让阈值不可达）。
// 到阈值前不建 FTS 虚表、不暴露 search op。dreaming 生成 type=wiki 记忆条目
// 的触发条件同为条目 >200 或回归门多跳失败（P2 仅记录阈值，未实现）。
const (
	SearchUpgradeEntries    = 200
	SearchUpgradeIndexBytes = 8192
)

// SearchDue 报告当前规模是否越过检索升级阈值：条目 >200 或索引 >8KB。
func SearchDue(entries, indexBytes int) bool {
	return entries > SearchUpgradeEntries || indexBytes > SearchUpgradeIndexBytes
}

// bodyBlock 是一条要常驻进 system 的记忆正文（L0 或 L1）。
type bodyBlock struct {
	name string
	typ  string
	body string
}

func (m *Memory) injectCfg() InjectCfg {
	c := m.prof.Inject
	if c.MaxL0Bytes <= 0 {
		c.MaxL0Bytes = defaultMaxL0Bytes
	}
	if c.MaxPinnedBytes <= 0 {
		c.MaxPinnedBytes = defaultMaxPinnedBytes
	}
	if c.MaxIndexBytes <= 0 {
		c.MaxIndexBytes = defaultMaxIndexBytes
	}
	if c.ProfileMaxBytes <= 0 {
		c.ProfileMaxBytes = defaultProfileMaxBytes
	}
	return c
}

// renderInject 渲染记忆注入块，按三层路由：
//
//	L0 必达   —— profile.Inject.L0 列出的规则名（SOUL 显式引用），整块正文，≤MaxL0Bytes
//	L1 pinned —— 画像主条（第一位，≤ProfileMaxBytes）→ 具名常驻条目（Pinned，按序）
//	             → 其余 AlwaysInject 类型条目按 tier → updated_at 倒序填充，≤MaxPinnedBytes
//	L2 索引   —— 其余条目只出索引行，≤MaxIndexBytes
//
// 任何一条放不下都跳过并记入 Dropped（continue，不再 break——旧行为在第一条
// 放不下时 break，会把后面更小或更高优先级的规则一起饿掉）。
// L0 校验（SOUL 引用必须出现在 L0、配置的 L0 必须存在）告警并记入 MissingL0，
// 不静默丢。空空间返回空块，但 L0 校验照做。
func (m *Memory) renderInject(ctx context.Context) (Rendered, error) {
	heads, err := m.store.List(ctx)
	if err != nil {
		return Rendered{}, err
	}
	rows, err := m.store.BodiesOf(ctx, nil)
	if err != nil {
		return Rendered{}, err
	}
	rowByName := make(map[string]Row, len(rows))
	for _, r := range rows {
		rowByName[r.Name] = r
	}
	cfg := m.injectCfg()

	// L0 校验：记忆名来自本空间的行，只能在加载空间（渲染）时比对。
	// 两种情况都告警并记 MissingL0：
	//  1) profile 声明为 L0 的规则在空间里找不到；
	//  2) SOUL 正文提到的记忆名不在 L0 名单里。
	l0Set := make(map[string]bool, len(cfg.L0))
	for _, n := range cfg.L0 {
		l0Set[n] = true
	}
	var missing []string
	seenMissing := map[string]bool{}
	noteMissing := func(name, why string) {
		if seenMissing[name] {
			return
		}
		seenMissing[name] = true
		missing = append(missing, name)
		slog.Warn("memory: L0 validation", "name", name, "reason", why)
	}
	for _, n := range cfg.L0 {
		if _, ok := rowByName[n]; !ok {
			noteMissing(n, "L0 rule missing from space")
		}
	}
	if m.soul != "" {
		for _, h := range heads {
			if !l0Set[h.Name] && referencesName(m.soul, h.Name) {
				noteMissing(h.Name, "referenced by SOUL but not in L0")
			}
		}
	}

	if len(heads) == 0 {
		return Rendered{MissingL0: missing}, nil
	}

	var dropped []string
	var injectedOrder []string // 进注入块的条目名（使用信号：注入即 last_accessed）
	seenDropped := map[string]bool{}
	addDropped := func(name string) {
		if seenDropped[name] {
			return
		}
		seenDropped[name] = true
		dropped = append(dropped, name)
	}
	injected := map[string]bool{}

	// skipFill 记录在 L0 / 具名 pinned 层失败（超预算或超单条上限）的条目：
	// 它们只进 L2 索引，不许被后面的「填充」逻辑换个层再塞进 L1。
	skipFill := map[string]bool{}

	// ── L0 必达 ──
	var l0Blocks []bodyBlock
	l0Bytes := 0
	for _, name := range cfg.L0 {
		r, ok := rowByName[name]
		if !ok || injected[name] {
			continue
		}
		body := m.bodyText(r)
		if l0Bytes+len(body) > cfg.MaxL0Bytes {
			skipFill[r.Name] = true
			addDropped(r.Name)
			continue
		}
		l0Blocks = append(l0Blocks, bodyBlock{name: r.Name, typ: r.Type, body: body})
		injected[r.Name] = true
		injectedOrder = append(injectedOrder, r.Name)
		l0Bytes += len(body)
	}

	// ── L1 pinned ──
	var pinnedBlocks []bodyBlock
	pinnedBytes := 0
	// 画像主条：预算第一位，必须常驻（压缩/卸载不得动它）。超过 ProfileMaxBytes
	// 按字节截断并告警，不丢条目——每轮都要知道在回复谁。
	for _, name := range cfg.ProfileNames {
		r, ok := rowByName[name]
		if !ok {
			continue
		}
		if injected[r.Name] {
			break
		}
		body := m.bodyText(r)
		limit := min(cfg.ProfileMaxBytes, cfg.MaxPinnedBytes)
		if len(body) > limit {
			slog.Warn("memory: profile entry clipped", "name", r.Name,
				"bytes", len(body), "limit", limit)
			body = clipBytes(body, limit)
		}
		pinnedBlocks = append(pinnedBlocks, bodyBlock{name: r.Name, typ: r.Type, body: body})
		injected[r.Name] = true
		injectedOrder = append(injectedOrder, r.Name)
		pinnedBytes += len(body)
		break // 只取第一个存在的画像主条
	}
	// 具名常驻条目（voice-ticks、硬边界……）按配置顺序占位。
	for _, pe := range cfg.Pinned {
		r, ok := rowByName[pe.Name]
		if !ok || injected[r.Name] {
			continue
		}
		body := m.bodyText(r)
		if pe.MaxBytes > 0 && len(body) > pe.MaxBytes {
			skipFill[r.Name] = true
			addDropped(r.Name)
			continue
		}
		if pinnedBytes+len(body) > cfg.MaxPinnedBytes {
			skipFill[r.Name] = true
			addDropped(r.Name)
			continue
		}
		pinnedBlocks = append(pinnedBlocks, bodyBlock{name: r.Name, typ: r.Type, body: body})
		injected[r.Name] = true
		injectedOrder = append(injectedOrder, r.Name)
		pinnedBytes += len(body)
	}
	// 其余常驻类型条目按 tier → 使用信号（read_count / last_accessed）→
	// updated_at 倒序填 L1；装不下跳过并记 dropped。
	var candidates []Header
	for _, h := range heads {
		if injected[h.Name] || skipFill[h.Name] {
			continue
		}
		if !m.prof.Types[h.Type].AlwaysInject {
			continue
		}
		candidates = append(candidates, h)
	}
	sortL1(candidates, m.prof.Order)
	for _, h := range candidates {
		r, ok := rowByName[h.Name]
		if !ok {
			continue
		}
		body := m.bodyText(r)
		if pinnedBytes+len(body) > cfg.MaxPinnedBytes {
			addDropped(h.Name)
			continue
		}
		pinnedBlocks = append(pinnedBlocks, bodyBlock{name: r.Name, typ: r.Type, body: body})
		injected[r.Name] = true
		injectedOrder = append(injectedOrder, r.Name)
		pinnedBytes += len(body)
	}

	// ── L2 索引：其余条目（L0/L1 已注入的不再重复） ──
	var remaining []Header
	for _, h := range heads {
		if !injected[h.Name] {
			remaining = append(remaining, h)
		}
	}
	sortByTier(remaining, m.prof.Order)
	for _, h := range remaining {
		injectedOrder = append(injectedOrder, h.Name)
	}
	indexBlock, truncated, fullIndexBytes := renderIndex(remaining, cfg.MaxIndexBytes)
	for _, name := range truncated {
		addDropped(name)
	}
	// 阈值按未截断索引的字节数判定：默认 8KB 截断下，截断后的 len(indexBlock)
	// 永远到不了 8KB，用全量大小才能让"索引超阈值"信号可达。
	if SearchDue(len(heads), fullIndexBytes) {
		slog.Warn("memory: retrieval upgrade threshold reached",
			"entries", len(heads), "index_bytes", len(indexBlock),
			"full_index_bytes", fullIndexBytes,
			"entries_threshold", SearchUpgradeEntries, "index_bytes_threshold", SearchUpgradeIndexBytes)
	}

	// 前缀稳定：L0 → L1 → L2 索引（索引最易变，放最后）。
	var b strings.Builder
	for _, blk := range l0Blocks {
		fmt.Fprintf(&b, "<memory name=%q type=%q>\n%s\n</memory>\n", blk.name, blk.typ, blk.body)
	}
	for _, blk := range pinnedBlocks {
		fmt.Fprintf(&b, "<memory name=%q type=%q>\n%s\n</memory>\n", blk.name, blk.typ, blk.body)
	}
	b.WriteString(indexBlock)

	if len(dropped) > 0 {
		slog.Warn("memory: entries dropped", "names", strings.Join(dropped, ","),
			"l0_bytes", l0Bytes, "pinned_bytes", pinnedBytes)
	}
	return Rendered{
		Text:           b.String(),
		IndexBytes:     len(indexBlock),
		IndexFullBytes: fullIndexBytes,
		BodyBytes:      l0Bytes + pinnedBytes,
		L0Bytes:        l0Bytes,
		PinnedBytes:    pinnedBytes,
		Dropped:        dropped,
		MissingL0:      missing,
		Injected:       injectedOrder,
	}, nil
}

// renderIndex 渲染 L2 索引块；装不下的行跳过并返回名字（调用方记 dropped）。
// 预算按整块字节算，并为截断标记预留位置。第三个返回值是未截断索引
// （全部行 + 头尾）的字节数，供检索升级阈值判定——截断后的块永远 ≤maxBytes。
func renderIndex(heads []Header, maxBytes int) (string, []string, int) {
	if len(heads) == 0 {
		return "", nil, 0
	}
	now := time.Now()
	head := fmt.Sprintf("<memory-index updated=%q>\n", now.Format(time.RFC3339))
	const tail = "</memory-index>"
	const truncLine = "- …[index truncated, use memory list/read for full view]\n"
	var b strings.Builder
	b.WriteString(head)
	limit := maxBytes - len(tail) - len(truncLine)
	var truncated []string
	cut := false
	fullBytes := len(head) + len(tail)
	for _, h := range heads {
		line := indexLine(h, now)
		fullBytes += len(line)
		if b.Len()+len(line) > limit {
			truncated = append(truncated, h.Name)
			cut = true
			continue
		}
		b.WriteString(line)
	}
	if cut {
		b.WriteString(truncLine)
	}
	b.WriteString(tail)
	return b.String(), truncated, fullBytes
}

// indexLine 渲染一行 L2 索引：类型 + 名字 + 一句 hook（descr）+ 大小 +
// 现行/编年状态与日期（状态型「现行 · YYYY-MM-DD 起」取 valid_from，编年型
// 「编年 · 最新 YYYY-MM-DD」取正文最新事件日期）+ stale 标记 + 相关链接 +
// read 指引。只有现行条目进索引——冲突的旧版只在 history 出现。
func indexLine(h Header, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- [%s] %s — %s · %s · ",
		h.Type, h.Name, h.Descr, formatBytes(h.SizeBytes))
	if h.Chronicle {
		latest := h.LatestDate
		if latest == "" {
			latest = dateOrUnknown(effectiveValidFrom(h.ValidFrom, h.UpdatedAt))
		}
		b.WriteString("编年 · 最新 " + latest)
	} else {
		b.WriteString("现行 · " + dateOrUnknown(effectiveValidFrom(h.ValidFrom, h.UpdatedAt)) + " 起")
	}
	if isStale(h.UpdatedAt, now) {
		b.WriteString(" · stale")
	}
	if rels := cleanRelated(h.Related); len(rels) > 0 {
		b.WriteString(" · 相关：" + strings.Join(rels, ", "))
	}
	fmt.Fprintf(&b, " → memory read name=%s\n", h.Name)
	return b.String()
}

// isStale 报告 updated_at 是否早于 now 超过 staleAfter（30 天）。
func isStale(updated, now time.Time) bool {
	return now.Sub(updated) > staleAfter
}

// formatBytes 按千分位格式化字节数，例如 3041 → "3,041 B"。
func formatBytes(n int) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s + " B"
	}
	var b strings.Builder
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(s[i])
	}
	b.WriteString(" B")
	return b.String()
}

// sortL1 是 L1 常驻名单的排序：tier 升序，同 tier 内先按使用信号
// （read_count 高者、last_accessed 近者优先——常用的条目留在常驻名单），
// 再按 updated_at 倒序。使用信号全为零时与 sortByTier 完全一致。
func sortL1(heads []Header, order []string) {
	tier := func(typ string) int {
		for i, t := range order {
			if t == typ {
				return i
			}
		}
		return len(order)
	}
	sort.SliceStable(heads, func(i, j int) bool {
		a, b := heads[i], heads[j]
		if ta, tb := tier(a.Type), tier(b.Type); ta != tb {
			return ta < tb
		}
		if a.ReadCount != b.ReadCount {
			return a.ReadCount > b.ReadCount
		}
		if !a.LastAccessed.Equal(b.LastAccessed) {
			return a.LastAccessed.After(b.LastAccessed)
		}
		return a.UpdatedAt.After(b.UpdatedAt)
	})
}

// sortByTier 按画像 Order 的 tier 升序、同 tier 内 updated_at 倒序排列
// （稳定排序：时间戳相同的条目保持存储返回的 rowid 顺序）。
func sortByTier(heads []Header, order []string) {
	tier := func(typ string) int {
		for i, t := range order {
			if t == typ {
				return i
			}
		}
		return len(order)
	}
	sort.SliceStable(heads, func(i, j int) bool {
		ti, tj := tier(heads[i].Type), tier(heads[j].Type)
		if ti != tj {
			return ti < tj
		}
		return heads[i].UpdatedAt.After(heads[j].UpdatedAt)
	})
}

// referencesName 报告 text 是否以整词形式提到 name（slug 边界不粘连
// 字母数字/连字符/下划线），避免把 runtime-context 这类标签误判成记忆名。
func referencesName(text, name string) bool {
	if name == "" {
		return false
	}
	for i := 0; ; {
		j := strings.Index(text[i:], name)
		if j < 0 {
			return false
		}
		at := i + j
		end := at + len(name)
		beforeOK := at == 0 || !isNameByte(text[at-1])
		afterOK := end == len(text) || !isNameByte(text[end])
		if beforeOK && afterOK {
			return true
		}
		i = at + 1
	}
}

func isNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
		b >= '0' && b <= '9' || b == '_' || b == '-'
}

// clipBytes 把 s 截到至多 n 字节（不切坏 UTF-8 rune），截断时以 … 结尾。
func clipBytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	const marker = "…"
	limit := n - len(marker)
	if limit <= 0 {
		return ""
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + marker
}
