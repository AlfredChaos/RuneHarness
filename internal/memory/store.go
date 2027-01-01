// Package memory 实现跨会话记忆：memories 表存当前信念视图，memory_log
// 记 append-only 变更流水，memory_meta 记游标/锁/熔断。读路径是会话第一条
// user 消息里的索引注入；写路径是 memory 工具直写与 dream 消化。
// 设计见 docs/runeharness-memory-plan.html。
package memory

import (
	"context"
	"regexp"
	"strings"
	"time"

	"runeharness/internal/scope"
)

// SpaceKind 是记忆空间的隔离维度，由画像选定。
type SpaceKind string

const (
	SpaceWorkspace SpaceKind = "workspace" // 本目录（coding 默认）
	SpaceSubject   SpaceKind = "subject"   // 当前用户，跨工作区（companion 默认）
	SpaceTenant    SpaceKind = "tenant"    // 租户共享
)

// Row 是一条记忆记录（当前信念视图）。
type Row struct {
	Name          string   // slug，写路径上由 CleanName 清洗
	Type          string   // 画像字典里的类型名
	Descr         string   // 一句话描述，进索引
	Body          string   // Markdown 正文
	Entities      []string // 涉及的实体标签（写时归一）
	Related       []string // 关联的记忆名
	SourceSess    string   // 来源会话
	CreatedAt     time.Time
	UpdatedAt     time.Time
	InvalidAt     time.Time // 非零 = 已软失效（forget/supersede），行保留供 history 追溯
	InvalidReason string    // 失效原因
	ValidFrom     time.Time // 事实生效时刻（取源消息时间，不让 LLM 猜）；零值 = 未知/历史数据
	Supersedes    string    // 本条取代的旧条目名；空 = 未取代其他条目
	// 使用与复验信号（issue #19）：注入/read 记 last_accessed，memory read
	// 命中累加 read_count；复验 pass 记 last_verified。
	LastAccessed time.Time
	ReadCount    int
	LastVerified time.Time
}

// Invalid 报告该条已软失效（不再进索引、正文与候选集）。
func (r Row) Invalid() bool { return !r.InvalidAt.IsZero() }

// Header 是索引渲染用的记忆头（不含正文）；SizeBytes 是正文 UTF-8 字节数，
// 索引行展示用（"3,041 B"）。
type Header struct {
	Name      string
	Type      string
	Descr     string
	SizeBytes int
	UpdatedAt time.Time
	// 使用与复验信号：L1 常驻名单按 read_count/last_accessed 排；复验 pass
	// 按 last_verified 判 30 天未验。
	LastAccessed time.Time
	ReadCount    int
	LastVerified time.Time
	Related      []string // 关联记忆名（轻链：索引行与 read 末尾渲染为「相关：…」）
	ValidFrom    time.Time
	Chronicle    bool   // 编年型类型：索引行给「编年 · 最新 YYYY-MM-DD」
	LatestDate   string // 编年型正文里的最新事件日期（YYYY-MM-DD，可空）
}

// Change 是 memory_log 里的一条变更记录；流水即审计与回放数据源。
type Change struct {
	ID          int64  // memory_log.id——revert 的精确定位锚点
	Op          string // upsert | update | supersede | invalidate | delete | merge-into | revert
	Name        string
	OldBody     string
	NewBody     string
	Reason      string
	Sess        string
	SourceMsgID int64 // memory_log.source_msg_id：dream 批次末行消息 id（0=无）
	At          time.Time
	// ValidFrom 是这次变更的实际有效时刻（memory_log.valid_from，取源消息
	// 时间或 supersede 生效时间）；零值 = 老日志没有记录，展示回落 At。
	ValidFrom time.Time
}

// Op 是一次记忆写操作；dream 产出、工具产出，经校验后进 ApplyOps。
type Op struct {
	Kind        string   `json:"op"`   // upsert | update | supersede | invalidate | delete | merge-into
	Name        string   `json:"name"` // merge-into 时是来源名
	Type        string   `json:"type"`
	Descr       string   `json:"description"`
	Body        string   `json:"body"`
	Entities    []string `json:"entities"`
	Related     []string `json:"related"`
	Target      string   `json:"target"`        // merge-into 的目标名
	Reason      string   `json:"reason"`        // supersede/merge-into 必填
	Supersedes  string   `json:"supersedes"`    // 新条取代的旧条目名（不同名更替）；同名覆盖留空
	SourceMsgID int64    `json:"-"`             // 来源消息 id；由 dream 批次注入，模型不可指定
	SourceSess  string   `json:"-"`             // 来源会话 id；跨会话合并批次按 src 标签解析后回填
	SourceTag   string   `json:"src,omitempty"` // 合并批次里模型标的会话标号，解析后清空
	// ValidFrom 是事实生效时刻：取源消息时间，由 dream/装配层注入，
	// 模型不可指定（json:"-"）。零值由 ApplyOps 回落为写入时刻。
	ValidFrom time.Time `json:"-"`
}

// Stats 是一次 dream 的统计结果。
type Stats struct {
	Sessions   int         // 消化过的会话数
	Rows       int         // 消化过的原始行数
	OpsApplied int         // 应用的记忆操作数（不含整理）
	TidyMerged int         // 整理阶段删除的条目数
	Verify     VerifyStats // 本轮复验结果（Sampled=0 表示未跑）
	Preview    []string    // dry-run 预览行（只打印不落库）
	DryRun     bool        // 本次是干跑（无任何持久化副作用）
	Skipped    string      // 未执行的原因（非空表示被门拦下）
}

// Store 是记忆存储面。租户与空间由实现方从 ctx 的 scope 及画像解析——
// 接口签名里没有租户参数，模型生成的参数无法指定读写目标
// （与 session.Store 同一套路）。
type Store interface {
	// List 返回本空间全部记忆头（updated_at 倒序）。
	List(ctx context.Context) ([]Header, error)
	// Get 按名取一条记忆；不存在返回 ErrNotFound。
	Get(ctx context.Context, name string) (Row, error)
	// SupersededBy 返回直接取代 name 的条目名（supersedes 反向边；取代者
	// 自己可能已被更替，调用方沿链走到现行版本）；没有返回 ""。
	SupersededBy(ctx context.Context, name string) (string, error)
	// BodiesOf 返回指定类型的完整记忆行；types 为空返回全部。
	BodiesOf(ctx context.Context, types []string) ([]Row, error)
	// About 返回实体标签含 entity 的记忆行。
	About(ctx context.Context, entity string) ([]Row, error)
	// ApplyOps 在单事务内应用一批操作：写行 + 写流水。sess 是来源会话。
	// upsert/update/supersede 写行并记流水；invalidate 只置 invalid_at（行保留）；
	// delete/merge-into 物理删除（仅 dream 整理/人工路径用）。
	ApplyOps(ctx context.Context, ops []Op, sess string) error
	// History 返回一条记忆的变更流水（新在前）。
	History(ctx context.Context, name string) ([]Change, error)
	// Revert 回退 name 到指定流水状态：logID>0 回到该条记录的新状态；
	// logID=0 回退一步（最近一次变更前的 old_body）。回退本身落流水，
	// 可被再次回退——不存在回不去的死路。
	Revert(ctx context.Context, name string, logID int64) error
	// LastGood 找 name 在 logID（含）之前最近一条 new_body 非空的记录，
	// 即"被写坏/删掉前的最后好状态"。
	LastGood(ctx context.Context, name string, beforeLogID int64) (Change, error)
	// RecentDeletes 返回近期删除的记忆名（tombstone，防 dream 复活）。
	RecentDeletes(ctx context.Context, limit int) ([]string, error)
	// Meta/SetMeta 读写本空间的 KV 状态（游标、锁、熔断计数）。
	Meta(ctx context.Context, key string) (string, error)
	SetMeta(ctx context.Context, key, val string) error
	// TouchUsage 记录条目被使用：last_accessed=now；read=true 时 read_count+1。
	// 未命中的名字忽略（不存在的条目只影响 0 行）。
	TouchUsage(ctx context.Context, names []string, read bool) error
	// MarkVerified 把 names 的 last_verified 记成 at（复验过即更新，不论判定）。
	MarkVerified(ctx context.Context, names []string, at time.Time) error
	// RecordVerify 落一条复验判定（含原文证据，供回放）。
	RecordVerify(ctx context.Context, v VerifyRecord) error
	// VerifyLog 返回一条记忆的复验流水（新在前）。
	VerifyLog(ctx context.Context, name string, limit int) ([]VerifyRecord, error)
	// Version 返回本空间记忆的最新变更序号（memory_log 最大 id）；
	// 无变更时为 0。用作"记忆是否变了"的轻量判据——读侧每轮比价，
	// 变了才重渲染注入块。
	Version(ctx context.Context) (int64, error)
	// Count 返回本空间记忆条数。
	Count(ctx context.Context) (int, error)
	// Lock 取 dream 互斥锁（meta 行 + 过期时间）。返回 (unlock, ok, err)。
	Lock(ctx context.Context, ttl time.Duration) (func() error, bool, error)
	Close() error
}

// spaceKey 解析当前 ctx 归属的记忆空间键。tenant 不放进键——租户隔离
// 由存储层按 scope.TenantID 列级隔离，键只需在租户内唯一。
func spaceKey(sc scope.Scope, p Profile) string {
	switch p.Space {
	case SpaceSubject:
		sub := sc.SubjectID
		if sub == "" {
			sub = "local-user"
		}
		return "subject/" + sub
	case SpaceTenant:
		return "shared"
	default:
		return "ws/" + CleanName(sc.Workspace)
	}
}

var slugChars = regexp.MustCompile(`[^a-z0-9]+`)

// CleanName 把任意字符串规整成 slug：小写、非字母数字折成 "-"、压 120 字节。
// 模型传入的 name 经此清洗，路径逃逸字符在入口处消掉。
func CleanName(s string) string {
	s = slugChars.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-")
	s = strings.Trim(s, "-")
	if len(s) > 120 {
		s = strings.TrimRight(s[:120], "-")
	}
	return s
}

// maxRelatedLinks 是索引行/read 链接段最多渲染的相关条目数，防止超大
// related 列表撑爆索引行或链接段。
const maxRelatedLinks = 32

// cleanRelated 把 related 规整成合法 slug 列表：逐项 CleanName、去空、
// 去重、限流。模型写入的 related 不得带换行/标签；索引行与 read 结果都在
// 渲染处过此函数，无法注入格式或 XML 边界。
func cleanRelated(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(in), maxRelatedLinks))
	seen := make(map[string]bool, len(in))
	for _, r := range in {
		n := CleanName(r)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
		if len(out) == maxRelatedLinks {
			break
		}
	}
	return out
}
