package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"runeharness/internal/agent"
	"runeharness/internal/scope"
	"runeharness/internal/session"
)

// memory_meta 键与节奏常量。
const (
	metaFailures  = "dream_failures" // 连续失败计数，≥maxConsecFail 熔断
	metaLastDream = "last_dream_at"  // 上次 dream 完成时刻（RFC3339Nano）
	cursorPrefix  = "cursor:"        // 每会话消化水位：cursor:<sessionID>

	maxConsecFail   = 3
	lockTTL         = 90 * time.Second
	tickerEvery     = 12 * time.Minute // 心跳：只管检查欠账，节奏由门决定
	exitTimeout     = 30 * time.Second
	tidyMinRows     = 30 // 记忆条数达到此值后 dream 附整理阶段
	tidyMinOps      = 10 // 单次 dream 改动量达到此值也触发整理
	tombstoneLimit  = 50 // dream 输入携带的近期删除清单长度
	shrinkDenyPct   = 80 // 常驻条目 upsert 收缩守卫阈值：新正文不得低于旧正文 80%
	idleDreamMin    = 15 // 空闲触发 dream：所有欠账会话静默满该分钟数
	idleCooldownMin = 30 // 空闲路径把冷却从 IntervalMin 降到该分钟数
)

// DreamOpts 控制一次 dream：手动 / 干跑 / 强制复验 / 是否允许 delete。
type DreamOpts struct {
	Manual      bool // /dream 手动路径：跳过自动门（退出收尾同样走 manual）
	DryRun      bool // 只产出 ops 预览，不落库、不动游标与元数据
	Verify      bool // 本次强制复验 pass（/dream --verify）
	AllowDelete bool // 允许模型产出 delete：仅手动 /dream 置 true；自动、退出收尾、干跑一律 false
}

// Dream 消化本空间的记忆欠账（全部会话里尚未消化的原始行）。
// manual=true（/dream）只过锁并允许 delete；自动路径再过熔断/冷却/物料三门。
// 结果经 OnChange 上报；Skipped 非空表示被门拦下，不算失败。
func (m *Memory) Dream(ctx context.Context, manual bool) (Stats, error) {
	return m.DreamOpts(ctx, DreamOpts{Manual: manual, AllowDelete: manual})
}

// DreamOpts 是 Dream 的带选项版本：/dream --dry-run 与 /dream --verify。
func (m *Memory) DreamOpts(ctx context.Context, opts DreamOpts) (Stats, error) {
	return m.dream(ctx, opts)
}

// dream 是 Dream 的内部实现。AllowDelete 是独立开关（不随 Manual 自动开）：
// 退出收尾走 manual 跳过门但不许 delete；干跑永不落库、不推游标、不动任何
// memory_meta。opts.DryRun 在每条返回路径都回填到 Stats.DryRun。
func (m *Memory) dream(ctx context.Context, opts DreamOpts) (Stats, error) {
	if m.sess == nil || m.llm == nil {
		return Stats{DryRun: opts.DryRun}, fmt.Errorf("memory: dream needs session store and LLM")
	}
	sc, err := scope.FromContext(ctx)
	if err != nil {
		return Stats{DryRun: opts.DryRun}, err
	}
	allowDelete := opts.AllowDelete && !opts.DryRun
	if !opts.DryRun {
		unlock, ok, err := m.store.Lock(ctx, lockTTL)
		if err != nil {
			return Stats{DryRun: opts.DryRun}, err
		}
		if !ok {
			return Stats{Skipped: "another dream is running", DryRun: opts.DryRun}, nil
		}
		defer unlock()
	}

	arrears, total, err := m.arrears(ctx, sc)
	if err != nil {
		return Stats{DryRun: opts.DryRun}, err
	}
	// 真实记忆空间：SystemScope 下从会话行枚举（后台 ticker 用 system 伪
	// 租户枚举，但使用信号/复验必须落到用户真实空间）。普通 scope 就是自己。
	real := m.realScopes(ctx, sc)
	if total == 0 {
		var stats Stats
		stats.DryRun = opts.DryRun
		for _, rsc := range real {
			gctx := scope.WithScope(ctx, rsc)
			if !(opts.Verify || m.verifyDue(gctx)) {
				continue
			}
			vs, verr := m.verifySpace(gctx, opts.Verify, opts.DryRun)
			if verr != nil {
				if opts.Verify {
					return stats, verr
				}
				slog.Warn("memory: verify failed", "space", rsc.TenantID+"/"+spaceKey(rsc, m.prof), "err", verr)
				continue
			}
			accumulateVerify(&stats, vs)
			if vs.Corrected > 0 && !opts.DryRun {
				stats.OpsApplied += vs.Corrected
				m.markDirty(rsc)
			}
		}
		if stats.Verify.Sampled > 0 {
			if m.OnChange != nil && !opts.DryRun && stats.OpsApplied > 0 {
				m.OnChange(stats)
			}
			return stats, nil
		}
		stats.Skipped = "no unprocessed rows"
		return stats, nil
	}
	if !opts.Manual {
		// 空闲路径：欠账会话全部静默满 idleDreamMin 时，冷却降到
		// idleCooldownMin 且免 MinRows——她纠正完去洗澡，15-30 分钟内
		// 规则就该进 system，而不是等满 2 小时（plan §3.6）。
		// 活跃度门不再需要：非空闲本身就意味着有会话在近期活跃。
		idleFor := m.idleDuration(arrears)
		idle := idleFor >= time.Duration(idleDreamMin)*time.Minute
		if skip, why := m.autoGates(ctx, idle, real); skip {
			return Stats{Skipped: why, DryRun: opts.DryRun}, nil
		}
		if !idle && total < m.prof.Dream.MinRows {
			return Stats{Skipped: fmt.Sprintf("only %d unprocessed rows", total), DryRun: opts.DryRun}, nil
		}
		// 预判门：正式消化前让 LLM 先扫一遍摘要，判断这批有没有值得
		// 沉淀的新信息；答 no 就推 cursor 标已消化、跳过完整提取。
		// 干跑不能让预判推游标，跳过这道门。
		if !opts.DryRun {
			if skip, why := m.preflight(ctx, arrears); skip {
				return Stats{Skipped: why, DryRun: opts.DryRun}, nil
			}
		}
		if idle {
			slog.Info("memory: idle dream", "rows", total,
				"idle_minutes", int(idleFor.Minutes()))
		}
	}
	var stats Stats
	stats.DryRun = opts.DryRun
	for space, group := range arrears {
		// 按归属 space 逐组消化：extract/落库/cursor 都用会话真实 scope，
		// system 伪租户只负责枚举不负责写。
		gsc := group[0].sc // 组内所有会话同 space → 同归属 scope
		gctx := scope.WithScope(ctx, gsc)
		gs, err := m.digest(gctx, group, allowDelete, opts.DryRun)
		stats.Sessions += gs.Sessions
		stats.Rows += gs.Rows
		stats.OpsApplied += gs.OpsApplied
		stats.Preview = append(stats.Preview, gs.Preview...)
		if err != nil {
			if !opts.DryRun {
				m.bumpFailures(ctx)
			}
			return stats, err
		}
		if !opts.DryRun {
			m.markDirty(gsc) // 下一条 user 消息重注新索引（按真实归属）
		}
		if n, _ := m.store.Count(gctx); n >= tidyMinRows || gs.OpsApplied >= tidyMinOps {
			n, prev := m.tidy(gctx, opts.DryRun)
			stats.TidyMerged += n
			stats.Preview = append(stats.Preview, prev...)
		}
		// 复验 pass：每周一次、常驻条目 30 天未验、手动 /dream 或 --verify。
		if opts.Verify || m.verifyDue(gctx) {
			vs, verr := m.verifySpace(gctx, opts.Verify, opts.DryRun)
			if verr != nil {
				if opts.Verify {
					return stats, verr
				}
				slog.Warn("memory: verify failed", "err", verr)
			}
			accumulateVerify(&stats, vs)
			if vs.Corrected > 0 && !opts.DryRun {
				stats.OpsApplied += vs.Corrected
				m.markDirty(gsc)
			}
		}
		_ = space // 组键即 spaceKey，仅供诊断阅读
	}
	if !opts.DryRun {
		m.clearFailures(ctx)
		_ = m.store.SetMeta(ctx, metaLastDream, time.Now().Format(time.RFC3339Nano))
	}
	if m.OnChange != nil && !opts.DryRun && stats.OpsApplied+stats.TidyMerged > 0 {
		m.OnChange(stats)
	}
	return stats, nil
}

// accumulateVerify 把一次复验结果并进 Stats（多 space 分组时逐组累加）。
func accumulateVerify(stats *Stats, vs VerifyStats) {
	stats.Verify.absorb(vs)
	stats.Preview = append(stats.Preview, vs.Preview...)
}

// realScopes 返回本次 dream/verify 该作用的真实记忆空间：普通 scope 就是
// 自己；SystemScope 从会话行枚举并按 tenant+space 去重（后台 ticker 用
// system 伪租户枚举会话，使用信号/复验必须落到用户真实空间，不能查
// "system" 伪空间）。m.sess 为空（纯存储单测）时 SystemScope 无真实空间。
func (m *Memory) realScopes(ctx context.Context, sc scope.Scope) []scope.Scope {
	if !sc.System {
		return []scope.Scope{sc}
	}
	if m.sess == nil {
		return nil
	}
	list, err := m.sess.ListSessions(ctx, 0)
	if err != nil {
		slog.Warn("memory: list sessions for real spaces failed", "err", err)
		return nil
	}
	seen := map[string]bool{}
	var out []scope.Scope
	for _, sess := range list {
		if sess.Kind != session.KindMain {
			continue
		}
		ssc := scope.Scope{TenantID: sess.TenantID, Workspace: sess.Workspace, SubjectID: sess.SubjectID}
		if ssc.TenantID == "" {
			ssc.TenantID = sc.TenantID
		}
		if ssc.Workspace == "" {
			ssc.Workspace = sc.Workspace
		}
		key := ssc.TenantID + "|" + spaceKey(ssc, m.prof)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ssc)
	}
	return out
}

// usageHot 报告这些真实空间中是否有 24h 内被 memory read 命中的条目：
// 高价值易变信息在用 → 冷却减半，规则更快生效。逐个空间查，SystemScope
// 下不会落到 system 伪空间。
func (m *Memory) usageHot(ctx context.Context, scopes []scope.Scope) bool {
	for _, rsc := range scopes {
		rows, err := m.store.BodiesOf(scope.WithScope(ctx, rsc), nil)
		if err != nil {
			continue
		}
		for _, r := range rows {
			if r.ReadCount > 0 && !r.LastAccessed.IsZero() &&
				time.Since(r.LastAccessed) < 24*time.Hour {
				return true
			}
		}
	}
	return false
}

// autoGates 是自动 dream 的前两道门（锁已由调用方检查）：熔断与冷却。
// idle 时冷却从 IntervalMin 降到 idleCooldownMin；使用信号热（真实空间
// 24h 内有 memory read 命中）时冷却再减半。熔断/上次 dream 时刻是进程级
// 状态，仍记在调用方 ctx 的空间。
func (m *Memory) autoGates(ctx context.Context, idle bool, scopes []scope.Scope) (bool, string) {
	if s, _ := m.store.Meta(ctx, metaFailures); s != "" {
		if n, _ := strconv.Atoi(s); n >= maxConsecFail {
			return true, "breaker open after consecutive failures"
		}
	}
	cooldown := time.Duration(m.prof.Dream.IntervalMin) * time.Minute
	if idle {
		cooldown = time.Duration(idleCooldownMin) * time.Minute
	}
	if m.usageHot(ctx, scopes) && cooldown > 2*time.Duration(idleCooldownMin)*time.Minute {
		cooldown /= 2
	}
	if s, _ := m.store.Meta(ctx, metaLastDream); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil && time.Since(t) < cooldown {
			return true, "cooldown"
		}
	}
	return false, ""
}

// idleDuration 返回欠账涉及的会话中最短静默时长——任何一条还在进行的
// 会话都会压低它，让 dream 走常规门。
func (m *Memory) idleDuration(arrears map[string][]arrear) time.Duration {
	min := time.Duration(math.MaxInt64)
	for _, group := range arrears {
		for _, a := range group {
			if d := time.Since(a.sess.UpdatedAt); d < min {
				min = d
			}
		}
	}
	return min
}

// arrear 是一条会话的欠账：待消化原始行 + 这条会话的记忆归属 scope。
// System scope 下逐会话枚举得来——digest 用归属 scope 落库，记忆写进
// 真实用户的空间而不是 system 伪空间。
type arrear struct {
	sess session.Session
	sc   scope.Scope // 会话真实归属（tenant/subject 取自 session 行）
	rows []agent.Message
}

// arrears 汇总全部会话的未消化原始行（游标在 memory_meta，按归属 space 分桶）。
// System scope 时跨租户枚举；普通 scope 只看见本租户。
func (m *Memory) arrears(ctx context.Context, sc scope.Scope) (map[string][]arrear, int, error) {
	list, err := m.sess.ListSessions(ctx, 0)
	if err != nil {
		return nil, 0, err
	}
	out := map[string][]arrear{}
	total := 0
	for _, sess := range list {
		if sess.Kind != session.KindMain {
			continue
		}
		// 会话归属：tenant/subject/workspace 取自 session 行本身——
		// 这样写记忆时落到真实用户空间，与会话来源一致。session 行
		// 缺 tenant（测试桩/遗留数据）时回落调用方 scope，不致空崩。
		ssc := scope.Scope{TenantID: sess.TenantID, Workspace: sess.Workspace,
			SubjectID: sess.SubjectID}
		if ssc.TenantID == "" {
			ssc.TenantID = sc.TenantID
		}
		if ssc.Workspace == "" {
			ssc.Workspace = sc.Workspace
		}
		want := spaceKey(ssc, m.prof)
		// workspace 画像严格按目录分桶：非 system 的普通 dream 只消化
		// 同 workspace 的会话；system scope（后台消化）照常枚举全部。
		if !sc.System && m.prof.Space != SpaceSubject && m.prof.Space != SpaceTenant &&
			want != spaceKey(sc, m.prof) {
			continue
		}
		// system scope 跨租户枚举：分桶键带上租户，跨会话合并/落库只在
		// 同租户同空间内发生（gsc 取组首会话的 scope）。
		if sc.System {
			want = ssc.TenantID + "|" + want
		}
		raw, err := m.sess.LoadRawHistory(ctx, sess.ID)
		if err != nil {
			// 单个会话读失败只跳过它——不能让一条坏会话堵住其他会话的欠账。
			slog.Warn("memory: skip unreadable session", "session", sess.ID, "err", err)
			continue
		}
		sessCtx := scope.WithScope(ctx, ssc)
		v, _ := m.store.Meta(sessCtx, cursorPrefix+sess.ID)
		cursor, _ := strconv.ParseInt(v, 10, 64)
		var rows []agent.Message
		for _, r := range raw {
			if r.ID <= cursor || r.Kind.IsControl() {
				continue
			}
			rows = append(rows, r)
		}
		if len(rows) == 0 {
			continue
		}
		out[want] = append(out[want], arrear{sess: sess, sc: ssc, rows: rows})
		total += len(rows)
	}
	return out, total, nil
}

// digest 逐会话逐批消化：side-query 出 ops → 校验 → 事务落库 → 推水位。
// 单批失败整体返回错误，水位停在最后一个成功批——下次 dream 接着还。
// 同 space 多个会话未读行合计 ≤BatchRows 时合并成一次 extract（issue #19），
// 让反复出现的跨会话纠正模式可见。dryRun=true 时不落库、不推水位，
// ops 进 Preview。
func (m *Memory) digest(ctx context.Context, arrears []arrear, allowDelete, dryRun bool) (Stats, error) {
	sort.Slice(arrears, func(i, j int) bool { return arrears[i].sess.ID < arrears[j].sess.ID })
	total := 0
	for _, a := range arrears {
		total += len(a.rows)
	}
	if len(arrears) > 1 && total <= m.prof.Dream.BatchRows {
		return m.digestMerged(ctx, arrears, allowDelete, dryRun)
	}
	var stats Stats
	for _, a := range arrears {
		sid := a.sess.ID
		rows := a.rows
		for len(rows) > 0 {
			batch := rows
			if len(batch) > m.prof.Dream.BatchRows {
				batch = rows[:m.prof.Dream.BatchRows]
			}
			rows = rows[len(batch):]
			// 每批重新组装 system：前一批落库的新记忆要进后一批的已有记忆视图。
			sys, err := m.dreamSystem(ctx, batchText(batch), allowDelete)
			if err != nil {
				return stats, err
			}
			ops, err := m.extract(ctx, sys, batch)
			if err != nil {
				return stats, err
			}
			// valid_from 取来源消息时间（与 SourceMsgID 同一条消息的
			// CreatedAt），不让 LLM 猜；模型输出里的 valid_from 字段被忽略。
			src := batch[len(batch)-1]
			at := messageTime(src)
			for i := range ops {
				ops[i].SourceMsgID = src.ID
				ops[i].SourceSess = sid
				ops[i].ValidFrom = at
			}
			ops = m.validateOps(ctx, ops, allowDelete)
			if err := m.commitOps(ctx, ops, dryRun, &stats); err != nil {
				return stats, err
			}
			stats.Rows += len(batch)
			if !dryRun {
				_ = m.store.SetMeta(ctx, cursorPrefix+sid,
					strconv.FormatInt(batch[len(batch)-1].ID, 10))
			}
		}
		stats.Sessions++
	}
	return stats, nil
}

// digestMerged 把同 space 多个小会话合并成一次 extract：每段带会话标号，
// 模型用 "src":"<标号>" 标出来源；provenance 落到对应会话的末行。
func (m *Memory) digestMerged(ctx context.Context, arrears []arrear, allowDelete, dryRun bool) (Stats, error) {
	var stats Stats
	var all []agent.Message
	var text strings.Builder
	tags := map[string]int{}
	var tagList []string
	for i, a := range arrears {
		tag := fmt.Sprintf("s%d", i+1)
		tags[tag] = i
		tagList = append(tagList, tag)
		fmt.Fprintf(&text, "<session tag=%q title=%q>\n%s</session>\n\n",
			tag, a.sess.Title, renderRows(a.rows))
		all = append(all, a.rows...)
	}
	sys, err := m.dreamSystem(ctx, batchText(all), allowDelete)
	if err != nil {
		return stats, err
	}
	sys += "\n" + fmt.Sprintf(sourceTagPrompt, strings.Join(tagList, ", "))
	ops, err := m.extractText(ctx, sys, "以下是待消化的多个会话记录（合并批次）：\n\n"+text.String())
	if err != nil {
		return stats, err
	}
	for i := range ops {
		idx, ok := tags[strings.ToLower(strings.TrimSpace(ops[i].SourceTag))]
		if !ok {
			// 模型没给或给错 src：不猜来源（错 provenance 会被复验当事实），
			// 记告警并去掉来源锚点——操作照常校验落库，只是不进复验候选。
			slog.Warn("memory: merged op without valid src; provenance dropped",
				"op", ops[i].Kind, "name", ops[i].Name, "src", ops[i].SourceTag)
			ops[i].SourceSess = ""
			ops[i].SourceMsgID = 0
			ops[i].SourceTag = ""
			continue
		}
		a := arrears[idx]
		src := a.rows[len(a.rows)-1]
		ops[i].SourceSess = a.sess.ID
		ops[i].SourceMsgID = src.ID
		ops[i].ValidFrom = messageTime(src)
		ops[i].SourceTag = ""
	}
	ops = m.validateOps(ctx, ops, allowDelete)
	if err := m.commitOps(ctx, ops, dryRun, &stats); err != nil {
		return stats, err
	}
	stats.Rows, stats.Sessions = len(all), len(arrears)
	if !dryRun {
		for _, a := range arrears {
			_ = m.store.SetMeta(ctx, cursorPrefix+a.sess.ID,
				strconv.FormatInt(a.rows[len(a.rows)-1].ID, 10))
		}
	}
	return stats, nil
}

// commitOps 落库一批 dream ops（dryRun 时只收集预览行）。落库前先取旧尺寸
// 留日志：op 应用日志带 old→new 字节，整条替换丢规则的事故（memory_log
// id 33/43）靠这行排查。
func (m *Memory) commitOps(ctx context.Context, ops []Op, dryRun bool, stats *Stats) error {
	if len(ops) == 0 {
		return nil
	}
	if dryRun {
		stats.Preview = append(stats.Preview, previewOps(ops)...)
		return nil
	}
	oldLen := map[string]int{}
	if bodies, e := m.store.BodiesOf(ctx, nil); e == nil {
		for _, r := range bodies {
			oldLen[r.Name] = len(r.Body)
		}
	}
	if err := m.store.ApplyOps(ctx, ops, ""); err != nil {
		return err
	}
	stats.OpsApplied += len(ops)
	for _, op := range ops {
		slog.Info("memory: op applied", "op", op.Kind, "name", op.Name,
			"session", op.SourceSess, "old_bytes", oldLen[op.Name], "new_bytes", len(op.Body))
	}
	return nil
}

// previewOps 把 ops 渲染成 dry-run 预览行（只打印，不落库）。
func previewOps(ops []Op) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, previewOp(op))
	}
	return out
}

// previewOp 是一条 op 的单行预览。
func previewOp(op Op) string {
	why := op.Reason
	if why == "" {
		why = op.Descr
	}
	return fmt.Sprintf("%s %s — %s", op.Kind, op.Name, clip(why, 120))
}

// extract 是一轮提取 side-query：system 承载契约与已有记忆，
// user 承载渲染后的会话行。失败即整批失败（不进落库，水位不动）。
func (m *Memory) extract(ctx context.Context, sys string, rows []agent.Message) ([]Op, error) {
	return m.extractText(ctx, sys, "以下是待消化的会话记录：\n\n"+renderRows(rows))
}

// extractText 是 extract 的原始文本形态（跨会话合并批次自带会话分段）。
func (m *Memory) extractText(ctx context.Context, sys, user string) ([]Op, error) {
	resp, err := m.llm.Chat(ctx, []agent.Message{
		{Role: agent.RoleSystem, Content: sys},
		{Role: agent.RoleUser, Content: user},
	}, nil, nil)
	if err != nil {
		return nil, err
	}
	ops := parseOps(resp.Message.Content)
	// 解析不出 ops 但模型确实输出了内容——把预览留进日志，
	// 否则"产出全被丢弃"在诊断上就是黑洞。
	if len(ops) == 0 && strings.TrimSpace(resp.Message.Content) != "" {
		slog.Warn("memory: extract produced no parseable ops",
			"preview", clip(resp.Message.Content, 200))
	}
	return ops, nil
}

// opsContract 是手动提取路径的输出契约段（含 delete——自动路径与退出收尾
// 走 opsContractNoDelete，并在 validateOps 层再拦一道）。
const opsContract = `输出契约：只输出一个 JSON 数组，每个元素是一条操作：
{"op":"upsert|supersede|delete|merge-into","name":"slug","type":"<辞典内类型>","description":"一句话索引","body":"正文","entities":["实体"],"related":["关联记忆名"],"target":"merge-into 的目标名","supersedes":"被取代的旧条目名（仅新名取代旧条时）","reason":"supersede/delete/merge-into 的理由"}
- upsert 写新条目或更新同名条目；supersede 处理矛盾更替（新信念替旧信念），reason 必填。
- 同名 supersede 覆盖旧版（旧正文留在 history）；新名字取代另一条时填 "supersedes":"旧条目名"，旧条自动软失效进 history。
- description 只写主题不写敏感值。没有值得记的，输出 []。`

// opsContractNoDelete 是自动提取与 tidy 用的输出契约：不列出 delete。
const opsContractNoDelete = `输出契约：只输出一个 JSON 数组，每个元素是一条操作：
{"op":"upsert|supersede|merge-into","name":"slug","type":"<辞典内类型>","description":"一句话索引","body":"正文","entities":["实体"],"related":["关联记忆名"],"target":"merge-into 的目标名","supersedes":"被取代的旧条目名（仅新名取代旧条时）","reason":"supersede/merge-into 的理由"}
- upsert 写新条目或更新同名条目；supersede 处理矛盾更替（新信念替旧信念），reason 必填。
- 同名 supersede 覆盖旧版（旧正文留在 history）；新名字取代另一条时填 "supersedes":"旧条目名"，旧条自动软失效进 history。
- description 只写主题不写敏感值；不要输出 delete 操作。没有值得记的，输出 []。`

// causalBodyPrompt 是写死的因果事件正文模板（issue #20 §2.7）：决定 /
// 起因 / 结果 / 状态四段；被推翻时状态改写为「已于 YYYY-MM-DD 被 … 取代」。
// 同时固定两类记忆的时间规则：状态型只留现行版本，编年型不得改写日期或
// 合并掉时间（服务端按日期升序渲染）。
const causalBodyPrompt = `时间与因果（必须遵守）：
- 日期是结构化数据：不得改写正文里的日期，不得把带日期的条目合并掉时间；相对日期按消息时间戳转成绝对日期。
- 状态型记忆（现行事实）：只写当前有效版本；被新事实推翻时用 supersede 更替（同名旧版进 history），不得在正文里并列新旧两说。
- 编年型记忆（事件/故事，如 bond）：正文一行一件，以「- YYYY-MM-DD: …」开头；服务端按日期升序渲染，不得改写日期或合并掉时间。
- 决定/事件类正文用因果四段模板：
- YYYY-MM-DD 决定：<一句话决定>
  起因：<为什么这么做>
  结果：<产生了什么>
  状态：生效中（被推翻时改写为「已于 YYYY-MM-DD 被 <新名> 取代」）
- supersede 新版本时在正文状态段写明取代关系与日期；不得编造会话里没有的日期。`

// messageTime 返回来源消息的时间：CreatedAt（毫秒）→ time.Time；
// 缺失时回落当前时刻。dream 用它填 Op.ValidFrom，不让 LLM 猜日期。
func messageTime(m agent.Message) time.Time {
	if m.CreatedAt > 0 {
		return time.UnixMilli(m.CreatedAt)
	}
	return time.Now()
}

// batchText 把一批新行拼成候选匹配文本（截断到 candidateTextCap 字符）。
func batchText(rows []agent.Message) string {
	const candidateTextCap = 4000
	var b strings.Builder
	n := 0
	for _, r := range rows {
		if r.Content == "" {
			continue
		}
		rs := []rune(r.Content)
		if n+len(rs) > candidateTextCap {
			rs = rs[:candidateTextCap-n]
		}
		b.WriteString(string(rs))
		b.WriteByte('\n')
		n += len(rs)
		if n >= candidateTextCap {
			break
		}
	}
	return b.String()
}

// lexicalTokens 把字符串切成可匹配词元：ASCII 词 + CJK 长段的 bigram。
func lexicalTokens(s string) []string {
	s = strings.ToLower(s)
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) < 2 {
			cur = cur[:0]
			return
		}
		out = append(out, string(cur))
		if hasCJK(cur) && len(cur) > 2 {
			for i := 0; i+1 < len(cur); i++ {
				out = append(out, string(cur[i:i+2]))
			}
		}
		cur = cur[:0]
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func hasCJK(rs []rune) bool {
	for _, r := range rs {
		if unicode.In(r, unicode.Han) {
			return true
		}
	}
	return false
}

// lexicalScore 计算新批次文本与一条记忆 name/description/entities 的词法相关度。
func lexicalScore(batchLower string, r Row) int {
	meta := append([]string{r.Name, r.Descr}, r.Entities...)
	metaLower := strings.ToLower(strings.Join(meta, " "))
	score := 0
	for _, tok := range lexicalTokens(metaLower) {
		if strings.Contains(batchLower, tok) {
			score++
		}
	}
	for _, tok := range lexicalTokens(batchLower) {
		if strings.Contains(metaLower, tok) {
			score++
		}
	}
	for _, e := range r.Entities {
		e = strings.ToLower(strings.TrimSpace(e))
		if e != "" && strings.Contains(batchLower, e) {
			score += 2
		}
	}
	return score
}

// selectCandidateBodies 按新批次文本挑候选正文并装进 BodyBudget：
// AlwaysInject 置顶，其次词法相关度高者，剩余预算按最近更新补满；
// 一条放不下就跳过继续试后面的（continue 而非 break）；其余条目只有索引行。
func (m *Memory) selectCandidateBodies(batch string, rows []Row) []Row {
	batchLower := strings.ToLower(batch)
	type cand struct {
		row    Row
		always bool
		score  int
	}
	cands := make([]cand, 0, len(rows))
	for _, r := range rows {
		cands = append(cands, cand{
			row:    r,
			always: m.prof.Types[r.Type].AlwaysInject,
			score:  lexicalScore(batchLower, r),
		})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.always != b.always {
			return a.always
		}
		if a.score != b.score {
			return a.score > b.score
		}
		if !a.row.UpdatedAt.Equal(b.row.UpdatedAt) {
			return a.row.UpdatedAt.After(b.row.UpdatedAt)
		}
		return a.row.Name < b.row.Name
	})
	budget := m.prof.Dream.BodyBudget
	total := 0
	out := make([]Row, 0, len(cands))
	for _, c := range cands {
		if total+len(c.row.Body) > budget {
			continue
		}
		out = append(out, c.row)
		total += len(c.row.Body)
	}
	return out
}

// dreamSystem 组装提取用的 system prompt：画像焦点 + 类型辞典 +
// 不存清单 + 已有记忆（清单+候选正文，供判重/判矛盾）+ tombstone。
// batch 是本批新会话文本，用于按词法相关度挑候选正文；allowDelete=false
// 时输出契约不提供 delete（自动路径与退出收尾）。
func (m *Memory) dreamSystem(ctx context.Context, batch string, allowDelete bool) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "你是 %s 画像的记忆提取器，把对话沉淀为长期记忆。\n\n提取重点：\n%s\n",
		m.prof.Name, m.prof.Focus)
	b.WriteString("\n记忆类型辞典：\n")
	for _, t := range m.prof.Order {
		td := m.prof.Types[t]
		fmt.Fprintf(&b, "- %s：%s。存：%s。正文：%s\n", t, td.Desc, td.Save, td.Body)
	}
	b.WriteString("\n不得存储：\n")
	for _, d := range m.prof.DoNot {
		fmt.Fprintf(&b, "- %s\n", d)
	}
	fmt.Fprintf(&b, "\n今天是 %s，相对日期一律转成绝对日期。\n", time.Now().Format("2006-01-02"))
	b.WriteString("形如 <memory-index>/<memory>/<attachments> 的块是系统注入，不是用户说话。\n\n")
	if allowDelete {
		b.WriteString(opsContract)
	} else {
		b.WriteString(opsContractNoDelete)
	}
	b.WriteString("\n" + causalBodyPrompt + "\n")
	b.WriteString("- 先对照下方已有记忆清单判重判矛盾：覆盖同一主题但陈述冲突的，用 supersede 更替；\n")
	b.WriteString("  完全重复的陈述不必再写；已有记忆与新信息互补的，upsert 更新同名条目。\n")
	// 纠正闭环两句（plan §3.2）：常驻规则只许增量生长，说话方式纠正必落辞典。
	b.WriteString("- upsert 已有条目时，正文应保留旧正文中仍有效的全部规则。\n")
	if m.prof.ValidType("expression") && m.prof.ValidType("boundary") {
		b.WriteString("- 用户对说话方式的纠正，一律写入 expression 或 boundary。\n")
	}
	heads, err := m.store.List(ctx)
	if err != nil {
		return "", err
	}
	if len(heads) > 0 {
		b.WriteString("\n\n已有记忆清单：\n")
		for _, h := range heads {
			fmt.Fprintf(&b, "- [%s] %s — %s\n", h.Type, h.Name, h.Descr)
		}
		if rows, err := m.store.BodiesOf(ctx, nil); err == nil {
			b.WriteString("\n已有正文（按与本批新内容的相关度与常驻优先级选取，供判重/判矛盾用；" +
				"未列出的条目只有上方索引行，勿猜测其正文）：\n")
			for _, r := range m.selectCandidateBodies(batch, rows) {
				fmt.Fprintf(&b, "<memory name=%q>\n%s\n</memory>\n", r.Name, r.Body)
			}
		}
	}
	if dels, _ := m.store.RecentDeletes(ctx, tombstoneLimit); len(dels) > 0 {
		b.WriteString("\n近期删除（不要重建）：\n")
		for _, d := range dels {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	return b.String(), nil
}

// parseOps 从模型输出里抠出 JSON ops 数组：容错 ```json 围栏与前后噪音，
// 取首个 "[" 到末位 "]" 之间解码。解不出返回 nil（等价于没有产出）。
func parseOps(content string) []Op {
	i := strings.Index(content, "[")
	j := strings.LastIndex(content, "]")
	if i < 0 || j <= i {
		return nil
	}
	var ops []Op
	if err := json.Unmarshal([]byte(content[i:j+1]), &ops); err != nil {
		return nil
	}
	return ops
}

// 写操作配额：description 是一句话索引，超长截断；body 超过上限拒收
// （上限之上的是文档，不是记忆）。
const (
	maxDescrRunes = 200
	maxBodyBytes  = 8192
)

// capContent 统一校验写操作的内容配额：descr 超长就地截断；
// body 超上限拒收（返回 false 与原因）。
func capContent(op *Op) (bool, string) {
	if r := []rune(op.Descr); len(r) > maxDescrRunes {
		op.Descr = string(r[:maxDescrRunes])
	}
	if len(op.Body) > maxBodyBytes {
		return false, "body exceeds 8KB"
	}
	return true, ""
}

// validateOps 在落库前过一遍模型产出的 op：类型在辞典内、目标存在、
// 理由非空、内容不像密钥，且 AlwaysInject 条目的 upsert/supersede/delete
// 都受收缩守卫保护。allowDelete=false 时（自动路径与 tidy）一律拒收 delete。
// 非法 op 丢弃并留日志，不拖垮整批。
func (m *Memory) validateOps(ctx context.Context, ops []Op, allowDelete bool) []Op {
	heads, _ := m.store.List(ctx)
	exists := map[string]bool{}
	for _, h := range heads {
		exists[h.Name] = true
	}
	// 旧行：收缩守卫的基准（正文长度 + 是否 AlwaysInject）。
	oldRows := map[string]Row{}
	if rows, err := m.store.BodiesOf(ctx, nil); err == nil {
		for _, r := range rows {
			oldRows[r.Name] = r
		}
	}
	alwaysRow := func(r Row) bool { return m.prof.Types[r.Type].AlwaysInject }
	var out []Op
	reject := func(op Op, why string) {
		slog.Warn("memory: dream op rejected", "op", op.Kind, "name", op.Name, "reason", why)
	}
	for _, op := range ops {
		op.Name = CleanName(op.Name)
		if op.Name == "" {
			reject(op, "empty or illegal name")
			continue
		}
		op.Supersedes = CleanName(op.Supersedes)
		if op.Supersedes == op.Name {
			op.Supersedes = ""
		}
		old, hasOld := oldRows[op.Name]
		switch op.Kind {
		case "upsert":
			if !m.prof.ValidType(op.Type) {
				reject(op, "type not in profile dictionary")
				continue
			}
			if op.Descr == "" || op.Body == "" {
				reject(op, "missing description/body")
				continue
			}
			if op.Supersedes != "" && !exists[op.Supersedes] {
				reject(op, "supersedes target does not exist")
				continue
			}
		case "supersede":
			// 同名 supersede 覆盖旧版；不同名更替必须显式给 supersedes
			//（指向一条存在且不同于自己的旧条目）。非空 supersedes 无条件
			// 校验存在——不因 op.Name 已存在（更新同名条目又声称取代另一条）
			// 而放过悬空目标。
			if op.Supersedes != "" && !exists[op.Supersedes] {
				reject(op, "supersedes target does not exist")
				continue
			}
			if !exists[op.Name] && op.Supersedes == "" {
				reject(op, "supersede target does not exist")
				continue
			}
			if !m.prof.ValidType(op.Type) || op.Body == "" || op.Reason == "" {
				reject(op, "supersede needs type/body/reason")
				continue
			}
		case "delete":
			if !exists[op.Name] {
				reject(op, "delete target does not exist")
				continue
			}
			if !allowDelete {
				reject(op, "delete not allowed on automatic path")
				continue
			}
			if hasOld && alwaysRow(old) && len(old.Body) > 0 {
				reject(op, "always-inject delete blocked by shrink guard")
				continue
			}
		case "merge-into":
			op.Target = CleanName(op.Target)
			if !exists[op.Name] || op.Target == "" || !exists[op.Target] {
				reject(op, "merge-into needs existing source and target")
				continue
			}
			if hasOld && alwaysRow(old) && len(old.Body) > 0 {
				reject(op, "always-inject source cannot be merged away")
				continue
			}
		default:
			reject(op, "unknown op kind")
			continue
		}
		if op.Kind == "upsert" || op.Kind == "supersede" {
			if ok, why := capContent(&op); !ok {
				reject(op, why)
				continue
			}
		}
		if LooksLikeSecret(op.Descr) || LooksLikeSecret(op.Body) {
			reject(op, "content looks like a credential")
			continue
		}
		// 收缩守卫：AlwaysInject 条目（常驻规则）upsert/supersede 的新正文
		// 短于旧正文 80% 即拒收——规则更新只允许增量；delete 已在上面拦截。
		// 对齐 ADR-2026-001 的"失效不删"。
		if op.Kind == "upsert" || op.Kind == "supersede" {
			newAlways := m.prof.Types[op.Type].AlwaysInject
			// 守卫基准：同名旧行，以及不同名更替时被 supersedes 指向的旧行。
			base, hasBase := old, hasOld
			if op.Supersedes != "" {
				if so, ok := oldRows[op.Supersedes]; ok {
					base, hasBase = so, true
				}
			}
			baseAlways := hasBase && alwaysRow(base)
			if (newAlways || baseAlways) && hasBase && len(base.Body) > 0 &&
				len(op.Body) < len(base.Body)*shrinkDenyPct/100 {
				slog.Warn("memory: op rejected by shrink guard", "op", op.Kind, "name", op.Name,
					"old_bytes", len(base.Body), "new_bytes", len(op.Body),
					"ratio", fmt.Sprintf("%.2f", float64(len(op.Body))/float64(len(base.Body))))
				continue
			}
		}
		out = append(out, op)
		switch op.Kind {
		case "upsert", "supersede":
			exists[op.Name] = true
			if op.Supersedes != "" {
				exists[op.Supersedes] = false
			}
		case "delete", "merge-into":
			exists[op.Name] = false
		}
	}
	return out
}

// tidyContract 是 tidy 的整理口径：带元数据判断先后，不知道先后就保留两条
// 标 CONFLICT，不删事实行、不编造。
const tidyContract = `整理规则（必须遵守）：
- 每条记忆带 updated_at（最后更新时刻）、valid_from（事实生效日期）、type、always_inject，据此判断新旧。
- 能判断先后（updated_at 不同）：保留较新的当前值；supersede 时在正文里记录旧值与其日期（如 "YYYY-MM-DD 旧值：…"），reason 写明依据。
- 不得改写正文里的日期，不得把编年型（事件/故事）的条目合并掉时间：编年条目按日期保留，不能合并掉任何一天。
- 不能判断先后（updated_at 相同或证据不足）：两条都保留，不要 supersede/merge-into；在两条正文里各追加一行 "CONFLICT: 与 <另一条 name> 冲突（<日期>）"。
- 不得删除任何事实行，不得编造原文没有的事实；merge-into 只在目标正文完整保留来源的全部事实（含日期）时使用。
- 不要输出 delete 操作。`

// tidy 是 dream 的第二段：把全部正文（带 updated_at/type/always_inject 元数据）
// 交给模型找重复/矛盾/过时条目，产出 supersede + merge-into 合并操作。
// 自动路径禁 delete（allowDelete=false）；返回实际并入删除的条数与
// dry-run 预览行；失败只记日志（整理是优化项，失败不拖累提取结果）。
func (m *Memory) tidy(ctx context.Context, dryRun bool) (int, []string) {
	rows, err := m.store.BodiesOf(ctx, nil)
	if err != nil || len(rows) < 2 {
		return 0, nil
	}
	var b strings.Builder
	b.WriteString("以下是当前全部记忆（每条带 updated_at / valid_from / type / always_inject 元数据）。" +
		"找出重复、互相矛盾或已过时的条目：\n" +
		"supersede 把合并后的内容写进保留条目（reason 说明合并了什么），\n" +
		"merge-into 删除被并入的来源条目（target 指保留条目）。无需合并就输出 []。\n\n")
	for _, r := range rows {
		body := m.bodyText(r)
		fmt.Fprintf(&b, "<memory name=%q type=%q always_inject=%t updated_at=%q valid_from=%q>\n%s\n</memory>\n\n",
			r.Name, r.Type, m.prof.Types[r.Type].AlwaysInject,
			r.UpdatedAt.Format(time.RFC3339), dateOrUnknown(effectiveValidFrom(r.ValidFrom, r.UpdatedAt)), body)
	}
	resp, err := m.llm.Chat(ctx, []agent.Message{
		{Role: agent.RoleSystem, Content: "你是记忆整理器。今天是 " + time.Now().Format("2006-01-02") + "。\n\n" +
			tidyContract + "\n" + causalBodyPrompt + "\n" + opsContractNoDelete},
		{Role: agent.RoleUser, Content: b.String()},
	}, nil, nil)
	if err != nil {
		slog.Warn("memory: tidy call failed", "err", err)
		return 0, nil
	}
	ops := m.validateOps(ctx, parseOps(resp.Message.Content), false)
	if len(ops) == 0 {
		return 0, nil
	}
	// 整理没有新的源消息：生效时刻继承原条目（不能让零值在 ApplyOps 回落
	// 成整理当天，否则「现行 · YYYY-MM-DD 起」与旧条失效日期被改写）。
	inheritTidyValidFrom(ops, rows)
	n := 0
	for _, op := range ops {
		if op.Kind == "merge-into" || op.Kind == "delete" {
			n++
		}
	}
	if dryRun {
		return n, previewOps(ops)
	}
	if err := m.store.ApplyOps(ctx, ops, ""); err != nil {
		slog.Warn("memory: tidy apply failed", "err", err)
		return 0, nil
	}
	return n, nil
}

// inheritTidyValidFrom 为 tidy 的写操作补回原条目的有效时间：整理是对已有
// 条目的合并/清洗，没有新的源消息，不能把「现行 · YYYY-MM-DD 起」或旧条
// 的失效日期重置成整理当天。优先取同名原条目的 valid_from，跨名 supersede
// 时取被取代条目的；老数据 valid_from=0 时回落展示口径的 updated_at（与
// effectiveValidFrom 一致），避免零值在 ApplyOps 里回落成现在。真正新建
// 且没有来源的条目留给 ApplyOps 回落写入时刻。
func inheritTidyValidFrom(ops []Op, rows []Row) {
	byName := make(map[string]Row, len(rows))
	for _, r := range rows {
		byName[r.Name] = r
	}
	for i := range ops {
		op := &ops[i]
		if op.Kind != "upsert" && op.Kind != "supersede" && op.Kind != "update" {
			continue
		}
		if !op.ValidFrom.IsZero() {
			continue
		}
		src, ok := byName[op.Name]
		if !ok && op.Supersedes != "" {
			src, ok = byName[op.Supersedes]
		}
		if !ok {
			continue
		}
		op.ValidFrom = effectiveValidFrom(src.ValidFrom, src.UpdatedAt)
	}
}

func (m *Memory) bumpFailures(ctx context.Context) {
	s, _ := m.store.Meta(ctx, metaFailures)
	n, _ := strconv.Atoi(s)
	_ = m.store.SetMeta(ctx, metaFailures, strconv.Itoa(n+1))
}

func (m *Memory) clearFailures(ctx context.Context) {
	_ = m.store.SetMeta(ctx, metaFailures, "")
}

// DreamTicker 是定时 dream 心跳：固定间隔检查欠账，跑不跑由门决定。
// 阻塞运行，由调用方 go 出去；ctx 取消即返回。
func (m *Memory) DreamTicker(ctx context.Context) {
	t := time.NewTicker(tickerEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			st, err := m.Dream(ctx, false)
			switch {
			case err != nil:
				slog.Warn("memory: ticker dream failed", "err", err)
			case st.Skipped != "":
				slog.Info("memory: ticker dream skipped", "reason", st.Skipped)
			default:
				slog.Info("memory: ticker dream done",
					"sessions", st.Sessions, "rows", st.Rows, "ops", st.OpsApplied)
			}
		}
	}
}

// DreamOnExit 是退出收尾：进程结束前把剩余欠账消化掉。限时执行，
// 超时只损失本轮提取（水位不动，下次启动续消化）。退出路径跳过自动门
// 但明确禁 delete（AllowDelete=false，非常驻条目也不能删）。
func (m *Memory) DreamOnExit(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, exitTimeout)
	defer cancel()
	st, err := m.dream(ctx, DreamOpts{Manual: true})
	switch {
	case err != nil:
		slog.Warn("memory: exit dream failed", "err", err)
	case st.Skipped != "":
		slog.Info("memory: exit dream skipped", "reason", st.Skipped)
	default:
		slog.Info("memory: exit dream done",
			"sessions", st.Sessions, "ops", st.OpsApplied)
	}
}

// 纠正关键词：命中即强制纳入 preflight 采样——纠正常藏在会话中段，
// 只看开头会让 worth:false 把后段纠正整批跳过。
var correctionKeywords = []string{"不要", "别", "以后", "记住", "改"}

func isCorrection(content string) bool {
	for _, k := range correctionKeywords {
		if strings.Contains(content, k) {
			return true
		}
	}
	return false
}

// preflight 是消化前的轻量判断：给 LLM 每条会话采样消息摘要（前 3 条 user、
// 后 3 条 user、命中纠正关键词的 user 行），问"这些有没有值得沉淀进长期
// 记忆的新信息"。答 no 时 cursor 只推进到连续已采样前缀的末尾（遇到第一条
// 未采样 user 行即停），未采样的中段/尾部留给下次判断；只跑一次，省掉
// 全文提取的 token 与延迟。
func (m *Memory) preflight(ctx context.Context, arrears map[string][]arrear) (bool, string) {
	var sample strings.Builder
	advanceTo := map[string]int64{}
	for _, group := range arrears {
		for _, a := range group {
			var users []int
			for i, r := range a.rows {
				if r.Role == agent.RoleUser {
					users = append(users, i)
				}
			}
			pick := map[int]bool{}
			for i := 0; i < len(users) && i < 3; i++ {
				pick[users[i]] = true
			}
			for i := len(users) - 3; i < len(users); i++ {
				if i >= 0 {
					pick[users[i]] = true
				}
			}
			for _, idx := range users {
				if isCorrection(a.rows[idx].Content) {
					pick[idx] = true
				}
			}
			for i, r := range a.rows {
				if !pick[i] {
					continue
				}
				preview := clip(r.Content, 120)
				fmt.Fprintf(&sample, "- [%s] %s\n", a.sess.Title, preview)
			}
			// cursor 只能推进到连续已采样前缀的末尾：找到第一条未采样的
			// user 行就停，它和之后的未采样中段留给下一次 preflight。
			limit := int64(0)
			if len(a.rows) > 0 {
				limit = a.rows[len(a.rows)-1].ID
			}
			for i, r := range a.rows {
				if r.Role == agent.RoleUser && !pick[i] {
					if i > 0 {
						limit = a.rows[i-1].ID
					} else {
						limit = 0
					}
					break
				}
			}
			if limit > 0 {
				advanceTo[a.sess.ID] = limit
			}
		}
	}
	if sample.Len() == 0 {
		// 没有 user 侧内容可判：把欠账标为已消化，避免被纯 assistant/tool 行卡住。
		m.advanceCursors(ctx, arrears, advanceTo)
		return true, "no user-side content to judge"
	}
	resp, err := m.llm.Chat(ctx, []agent.Message{
		{Role: agent.RoleSystem, Content: `你是记忆策展助理。判断下面这批近期聊天片段里，有没有值得写入长期记忆的新信息（新事实、新偏好、重要决定、情绪转折点、关系里程碑）。用户对助手说话方式的纠正一律值得沉淀；带纠正字样的行必须重点看。只答一个 JSON：{"worth":true|false,"why":"一句话理由"}。日常寒暄、已知信息的复述、纯情绪输出不算值得。`},
		{Role: agent.RoleUser, Content: "以下是各会话的采样消息预览（会话开头、结尾与命中纠正关键词的行）：\n\n" + sample.String()},
	}, nil, nil)
	if err != nil {
		return false, "" // 预判失败不阻塞消化
	}
	var verdict struct {
		Worth bool   `json:"worth"`
		Why   string `json:"why"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(resp.Message.Content)), &verdict); err != nil {
		return false, "" // 解析不出不阻塞
	}
	if !verdict.Worth {
		// 只推进到连续已采样前缀的末尾；未采样的中段/尾部留到下次再评。
		m.advanceCursors(ctx, arrears, advanceTo)
		return true, fmt.Sprintf("preflight: not worth remembering (%s)", verdict.Why)
	}
	return false, ""
}

// advanceCursors 按预计算的每会话目标推进 cursor；没有 user 行的会话目标
// 是末尾（避免反复空判），第一条 user 行未采样时目标为 0 不推进。
func (m *Memory) advanceCursors(ctx context.Context, arrears map[string][]arrear, advanceTo map[string]int64) {
	for _, group := range arrears {
		for _, a := range group {
			id := advanceTo[a.sess.ID]
			if id == 0 {
				continue
			}
			_ = m.store.SetMeta(scope.WithScope(ctx, a.sc),
				cursorPrefix+a.sess.ID, strconv.FormatInt(id, 10))
		}
	}
}
