// Package wake 实现主动唤醒（proactive wakeup）P1 MVP：结构化 wake intent、
// 代码层硬过滤、便宜 gate 与静默完整轮。设计见
// docs/proactive-wakeup-analysis.md §3.2 方案 B / §4 / §8.2。
//
// 存储落在 sessions.db 的同库新表（wake_intents / chat_settings / wake_log）：
// 不改变 cron_tasks.json 的用户契约，写路径由 SQLite 单写者 + busy_timeout
// 串行化，跨进程安全。
package wake

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/scope"

	_ "modernc.org/sqlite" // 纯 Go 驱动，database/sql 名为 "sqlite"
)

// State 是 wake intent 的生命周期状态。
type State string

const (
	StatePending    State = "pending"    // 等待到期（评估器只看这个状态）
	StateQueued     State = "queued"     // 已被某个进程原子认领、事件在队列里
	StateDelivering State = "delivering" // 已通过投递前复查、完整轮在跑（清扫不碰）
	StateDone       State = "done"       // 完整轮已跑完（sent 或 silent）
	StateSkipped    State = "skipped"    // gate 判 SKIP（或 gate 异常按 SKIP）
	StateDropped    State = "dropped"    // 硬过滤终止（过期/静音/投递前复查失败等）
)

// ErrNotFound 表示目标 wake intent 不存在。
var ErrNotFound = errors.New("wake: intent not found")

// Intent 是一条 wake intent：模型在用户轮通过 wake_note 写下的"晚点想找她
// 说话"的念头。到点只成为候选，是否真开口仍由硬过滤 + gate 决定。
type Intent struct {
	ID          string
	TenantID    string
	ChatID      string
	SubjectID   string
	SessionID   string
	Reason      string
	Evidence    string
	SourceMsgID int64
	CreatedAt   time.Time
	NotBefore   time.Time
	ExpiresAt   time.Time
	State       State
	Attempts    int
}

// Settings 是 per-chat 的主动唤醒设置；零值字段表示沿用 Limits 的默认值。
type Settings struct {
	Muted      bool
	QuietStart string // "HH:MM"（本地时区）
	QuietEnd   string
	MaxPerDay  int    // 0 = 用 Limits.MaxPerDay
	MinGapSec  int    // 0 = 用 Limits.MinGap
	Backoff    int    // 连续未回复的主动消息数（由发送路径维护）
	TZ         string // IANA 时区；空 = Limits.TZ
}

// LogEntry 是一条 wake_log 审计记录。字段只放决策/计数/短文本（gate 的
// why/angle 已被调用方截断），绝不存消息正文。
type LogEntry struct {
	At               time.Time
	TenantID         string
	ChatID           string
	IntentID         string
	Source           string // wake | cron
	Stage            string // candidate | evaluate | delivery | gate | full_turn | cron
	HardFilterReason string
	GateResult       string // go | skip | error
	GateReason       string
	GateAngle        string
	GateLatencyMS    int
	GateTokens       int
	TurnTokens       int
	Outcome          string // queued | deferred | dropped | skipped | sent | silent
	Backoff          int
}

// Stage 取值。
const (
	StageCandidate = "candidate"
	StageFilter    = "filter"
	StageGate      = "gate"
	StageTurn      = "full_turn"
	StageRollback  = "rollback"
	StageCron      = "cron"
)

// Outcome 取值。
const (
	OutcomeQueued   = "queued"
	OutcomeDeferred = "deferred"
	OutcomeDropped  = "dropped"
	OutcomeSkipped  = "skipped"
	OutcomeSent     = "sent"
	OutcomeSilent   = "silent"
	// OutcomeFailureNotice 是模型自建 cron 投递失败后补发的可见失败说明：
	// 它是一次主动触达（计入未回复退避与回复判定），但不占每日 sent 配额。
	OutcomeFailureNotice = "failure_notice"
)

// Store 是 wake 数据的持久化入口（sessions.db 同库新表）。
type Store struct {
	db *sql.DB
}

const wakeSchema = `
CREATE TABLE IF NOT EXISTS wake_intents (
	id TEXT PRIMARY KEY,
	tenant_id TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	subject_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL,
	evidence TEXT NOT NULL DEFAULT '',
	source_msg_id INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	not_before INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	state TEXT NOT NULL DEFAULT 'pending',
	attempts INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_wake_intents_due ON wake_intents(state, not_before);
CREATE TABLE IF NOT EXISTS chat_settings (
	tenant_id TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	muted INTEGER NOT NULL DEFAULT 0,
	quiet_start TEXT NOT NULL DEFAULT '',
	quiet_end TEXT NOT NULL DEFAULT '',
	max_per_day INTEGER NOT NULL DEFAULT 0,
	min_gap_sec INTEGER NOT NULL DEFAULT 0,
	backoff INTEGER NOT NULL DEFAULT 0,
	tz TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (tenant_id, chat_id)
);
CREATE TABLE IF NOT EXISTS wake_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	at INTEGER NOT NULL,
	tenant_id TEXT NOT NULL DEFAULT '',
	chat_id TEXT NOT NULL DEFAULT '',
	intent_id TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL DEFAULT 'wake',
	stage TEXT NOT NULL,
	hard_filter_reason TEXT NOT NULL DEFAULT '',
	gate_result TEXT NOT NULL DEFAULT '',
	gate_reason TEXT NOT NULL DEFAULT '',
	gate_angle TEXT NOT NULL DEFAULT '',
	gate_latency_ms INTEGER NOT NULL DEFAULT 0,
	gate_tokens INTEGER NOT NULL DEFAULT 0,
	turn_tokens INTEGER NOT NULL DEFAULT 0,
	outcome TEXT NOT NULL DEFAULT '',
	backoff INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_wake_log_chat ON wake_log(tenant_id, chat_id, at);
`

// Open 打开（必要时建表）wake 表；path 是 sessions.db 的路径（与 sqlite.Open
// 指向同一文件）。写路径单连接 + busy_timeout 串行化，WAL 读不阻塞写。
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", path)
	if path != ":memory:" {
		dsn += "&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	stmts := splitSchema(wakeSchema)
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, fmt.Errorf("wake schema: %w", err)
		}
	}
	return &Store{db: db}, nil
}

// splitSchema 把多语句 schema 拆成单条 Exec（modernc 驱动不执行多语句）。
func splitSchema(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ";") {
		q := strings.TrimSpace(part)
		if q == "" {
			continue
		}
		out = append(out, q)
	}
	return out
}

// Close 关闭底层连接。
func (s *Store) Close() error { return s.db.Close() }

// CreateIntent 写入一条 pending 意图并分配 id。
func (s *Store) CreateIntent(ctx context.Context, in Intent) (Intent, error) {
	id, err := newIntentID()
	if err != nil {
		return Intent{}, err
	}
	now := time.Now()
	if in.CreatedAt.IsZero() {
		in.CreatedAt = now
	}
	in.ID = id
	in.State = StatePending
	in.Attempts = 0
	_, err = s.db.ExecContext(ctx, `INSERT INTO wake_intents
		(id, tenant_id, chat_id, subject_id, session_id, reason, evidence,
		 source_msg_id, created_at, not_before, expires_at, state, attempts, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.ID, in.TenantID, in.ChatID, in.SubjectID, in.SessionID, in.Reason, in.Evidence,
		in.SourceMsgID, in.CreatedAt.UnixMilli(), in.NotBefore.UnixMilli(),
		in.ExpiresAt.UnixMilli(), string(in.State), in.Attempts, now.UnixMilli())
	if err != nil {
		return Intent{}, err
	}
	return in, nil
}

// GetIntent 按 id 读意图。
func (s *Store) GetIntent(ctx context.Context, id string) (Intent, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, tenant_id, chat_id, subject_id, session_id,
		reason, evidence, source_msg_id, created_at, not_before, expires_at, state, attempts
		FROM wake_intents WHERE id = ?`, id)
	it, err := scanIntent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Intent{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return it, err
}

// DueIntents 返回已到 not_before 且仍 pending 的意图（按 not_before 升序）。
func (s *Store) DueIntents(ctx context.Context, now time.Time) ([]Intent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, tenant_id, chat_id, subject_id, session_id,
		reason, evidence, source_msg_id, created_at, not_before, expires_at, state, attempts
		FROM wake_intents WHERE state = 'pending' AND not_before <= ?
		ORDER BY not_before, id`, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Intent
	for rows.Next() {
		it, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanIntent(r rowScanner) (Intent, error) {
	var it Intent
	var reason, evidence, state string
	var created, notBefore, expires int64
	if err := r.Scan(&it.ID, &it.TenantID, &it.ChatID, &it.SubjectID, &it.SessionID,
		&reason, &evidence, &it.SourceMsgID, &created, &notBefore, &expires,
		&state, &it.Attempts); err != nil {
		return Intent{}, err
	}
	it.Reason, it.Evidence, it.State = reason, evidence, State(state)
	it.CreatedAt = time.UnixMilli(created)
	it.NotBefore = time.UnixMilli(notBefore)
	it.ExpiresAt = time.UnixMilli(expires)
	return it, nil
}

// ClaimIntent 原子认领一条 pending 意图（pending → queued，attempts+1）。
// WHERE state='pending' 保证多进程/并发评估同一意图时只有一个赢家。
func (s *Store) ClaimIntent(ctx context.Context, id string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE wake_intents
		SET state = 'queued', attempts = attempts + 1, updated_at = ?
		WHERE id = ? AND state = 'pending'`, now.UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// MarkDelivering 在完整轮提交前把意图从 queued 推进到 delivering，返回是否
// 推进成功。期间若已被 SweepQueuedExpired（过期清理）终结，推进失败，调用
// 方必须放弃投递（不提交完整轮）：这保证在途投递不会被清理路径写成
// "dropped(expired)"，随后又被投递侧翻成 done 的矛盾审计。
func (s *Store) MarkDelivering(ctx context.Context, id string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE wake_intents SET state = 'delivering', updated_at = ?
		WHERE id = ? AND state = 'queued'`, now.UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// SetIntentState 把意图从非终结态（pending/queued/delivering）推进到目标态；
// 已经终结（done/skipped/dropped）的行不会被覆盖——清理与在途投递/评估
// 竞争时，先落定的一方赢，状态与审计日志不会被翻转。返回是否实际更新。
func (s *Store) SetIntentState(ctx context.Context, id string, st State, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE wake_intents SET state = ?, updated_at = ?
		WHERE id = ? AND state IN ('pending', 'queued', 'delivering')`,
		string(st), now.UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// deliveringStaleGrace 是 delivering 状态的宽限期：完整轮最多跑 TurnWait
// （默认 2 分钟）+ 收尾；超过它仍是 delivering 说明投递进程中途崩溃，可以
// 安全清扫（远大于正常投递时长，在途投递不会被误伤）。
const deliveringStaleGrace = 10 * time.Minute

// SweepQueuedExpired 清扫两类遗留意图并逐条写 wake_log（审计链完整）：
//   - queued 且已过期：认领后进程崩溃/事件丢失（过期即弃，不补发）；
//   - delivering 且超过宽限期 deliveringStaleGrace：投递中途进程崩溃。
//
// 在途投递（delivering 且在宽限期内）不会被触碰。pending 的过期意图由
// 评估器逐条记录。状态更新带守卫，重复清扫或与收尾竞争时只有一个赢家。
func (s *Store) SweepQueuedExpired(ctx context.Context, now time.Time) error {
	at := now.UnixMilli()
	staleCutoff := now.Add(-deliveringStaleGrace).UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT id, tenant_id, chat_id, state, expires_at FROM wake_intents
		WHERE (state = 'queued' AND expires_at <= ?)
		   OR (state = 'delivering' AND updated_at <= ?)`, at, staleCutoff)
	if err != nil {
		return err
	}
	type victim struct {
		id, tenant, chat, state string
		expiresAt               int64
	}
	var victims []victim
	for rows.Next() {
		var v victim
		if err := rows.Scan(&v.id, &v.tenant, &v.chat, &v.state, &v.expiresAt); err != nil {
			rows.Close()
			return err
		}
		victims = append(victims, v)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(victims) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, v := range victims {
		var res sql.Result
		if v.state == string(StateQueued) {
			res, err = tx.ExecContext(ctx, `UPDATE wake_intents SET state = 'dropped', updated_at = ?
				WHERE id = ? AND state = 'queued' AND expires_at <= ?`, at, v.id, at)
		} else {
			res, err = tx.ExecContext(ctx, `UPDATE wake_intents SET state = 'dropped', updated_at = ?
				WHERE id = ? AND state = 'delivering' AND updated_at <= ?`, at, v.id, staleCutoff)
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			continue // 另一路径已改状态/已记日志：不重复记
		}
		reason := ReasonExpired
		if v.expiresAt > at {
			// delivering 中途崩溃、但意图本身还没过期：不是过期弃置，是
			// 投递遗留，单独记原因。
			reason = ReasonDeliveryStale
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO wake_log
			(at, tenant_id, chat_id, intent_id, source, stage, hard_filter_reason, outcome)
			VALUES (?,?,?,?,?,?,?,?)`,
			at, v.tenant, v.chat, v.id, "wake", StageDelivery, reason, OutcomeDropped); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Settings 读 per-chat 设置；无记录返回零值（调用方用 Limits 默认值）。
func (s *Store) Settings(ctx context.Context, tenant, chatID string) (Settings, error) {
	var st Settings
	var muted int
	err := s.db.QueryRowContext(ctx, `SELECT muted, quiet_start, quiet_end, max_per_day,
		min_gap_sec, backoff, tz FROM chat_settings WHERE tenant_id = ? AND chat_id = ?`,
		tenant, chatID).Scan(&muted, &st.QuietStart, &st.QuietEnd, &st.MaxPerDay,
		&st.MinGapSec, &st.Backoff, &st.TZ)
	if errors.Is(err, sql.ErrNoRows) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	st.Muted = muted != 0
	return st, nil
}

// PutSettings 覆盖写 per-chat 设置（锁内单条 upsert）。
func (s *Store) PutSettings(ctx context.Context, tenant, chatID string, st Settings) error {
	muted := 0
	if st.Muted {
		muted = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO chat_settings
		(tenant_id, chat_id, muted, quiet_start, quiet_end, max_per_day, min_gap_sec, backoff, tz, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(tenant_id, chat_id) DO UPDATE SET
			muted = excluded.muted, quiet_start = excluded.quiet_start,
			quiet_end = excluded.quiet_end, max_per_day = excluded.max_per_day,
			min_gap_sec = excluded.min_gap_sec, backoff = excluded.backoff,
			tz = excluded.tz, updated_at = excluded.updated_at`,
		tenant, chatID, muted, st.QuietStart, st.QuietEnd, st.MaxPerDay,
		st.MinGapSec, st.Backoff, st.TZ, time.Now().UnixMilli())
	return err
}

// AdjustBackoff 原子增减未回复退避计数（下限 0），返回新值。
func (s *Store) AdjustBackoff(ctx context.Context, tenant, chatID string, delta int) (int, error) {
	now := time.Now().UnixMilli()
	init := max(delta, 0)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO chat_settings (tenant_id, chat_id, backoff, updated_at)
		VALUES (?,?,?,?)
		ON CONFLICT(tenant_id, chat_id) DO UPDATE SET
			backoff = MAX(0, backoff + ?), updated_at = excluded.updated_at`,
		tenant, chatID, init, now, delta); err != nil {
		return 0, err
	}
	var b int
	err := s.db.QueryRowContext(ctx, `SELECT backoff FROM chat_settings
		WHERE tenant_id = ? AND chat_id = ?`, tenant, chatID).Scan(&b)
	return b, err
}

// ResetBackoff 把退避计数归零（用户回复后由调用方触发）。
func (s *Store) ResetBackoff(ctx context.Context, tenant, chatID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_settings SET backoff = 0, updated_at = ?
		WHERE tenant_id = ? AND chat_id = ?`, time.Now().UnixMilli(), tenant, chatID)
	return err
}

// Log 写一条 wake_log 审计记录。
func (s *Store) Log(ctx context.Context, e LogEntry) error {
	at := e.At
	if at.IsZero() {
		at = time.Now()
	}
	if e.Source == "" {
		e.Source = "wake"
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO wake_log
		(at, tenant_id, chat_id, intent_id, source, stage, hard_filter_reason,
		 gate_result, gate_reason, gate_angle, gate_latency_ms, gate_tokens,
		 turn_tokens, outcome, backoff)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		at.UnixMilli(), e.TenantID, e.ChatID, e.IntentID, e.Source, e.Stage,
		e.HardFilterReason, e.GateResult, e.GateReason, e.GateAngle,
		e.GateLatencyMS, e.GateTokens, e.TurnTokens, e.Outcome, e.Backoff)
	return err
}

// Logs 按写入顺序返回某 chat 的审计记录；limit>0 时只取最近 limit 条。
func (s *Store) Logs(ctx context.Context, tenant, chatID string, limit int) ([]LogEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, tenant_id, chat_id, intent_id, source, stage,
		hard_filter_reason, gate_result, gate_reason, gate_angle, gate_latency_ms,
		gate_tokens, turn_tokens, outcome, backoff
		FROM wake_log WHERE tenant_id = ? AND chat_id = ? ORDER BY id`, tenant, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogEntry
	for rows.Next() {
		var e LogEntry
		var at int64
		if err := rows.Scan(&at, &e.TenantID, &e.ChatID, &e.IntentID, &e.Source, &e.Stage,
			&e.HardFilterReason, &e.GateResult, &e.GateReason, &e.GateAngle,
			&e.GateLatencyMS, &e.GateTokens, &e.TurnTokens, &e.Outcome, &e.Backoff); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// SentSince 返回 since 之后已发送的主动消息条数（sent 口径，含模型自建
// cron 的 sent 记录）与最近一次主动消息的时刻（不限窗口，用于最小间隔）。
func (s *Store) SentSince(ctx context.Context, tenant, chatID string, since time.Time) (int, time.Time, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM wake_log
		WHERE tenant_id = ? AND chat_id = ? AND outcome = 'sent' AND at >= ?`,
		tenant, chatID, since.UnixMilli()).Scan(&n); err != nil {
		return 0, time.Time{}, err
	}
	var last int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(at), 0) FROM wake_log
		WHERE tenant_id = ? AND chat_id = ? AND outcome = 'sent'`,
		tenant, chatID).Scan(&last); err != nil {
		return 0, time.Time{}, err
	}
	var t time.Time
	if last > 0 {
		t = time.UnixMilli(last)
	}
	return n, t, nil
}

// GateCallsSince 返回 since 之后 gate 实际被调用过的次数（每日 4 次上限）。
func (s *Store) GateCallsSince(ctx context.Context, tenant, chatID string, since time.Time) (int, error) {
	return s.gateCallsSince(ctx, tenant, chatID, since, "")
}

// GateCallsSinceExcept 同 GateCallsSince，但排除指定意图自己的 gate 记录。
// 投递侧复查要数的是"其它候选花掉的 gate 次数"：本次候选的 gate 刚完成
// 并已落日志，若把自己算进每日上限，当日最后一次允许的 GO（以及上限配成
// 1 时的任何 GO）会在投递前复查被 gate_daily_cap 误杀。
func (s *Store) GateCallsSinceExcept(ctx context.Context, tenant, chatID string, since time.Time, excludeIntentID string) (int, error) {
	return s.gateCallsSince(ctx, tenant, chatID, since, excludeIntentID)
}

func (s *Store) gateCallsSince(ctx context.Context, tenant, chatID string, since time.Time, excludeIntentID string) (int, error) {
	q := `SELECT COUNT(*) FROM wake_log
		WHERE tenant_id = ? AND chat_id = ? AND stage = 'gate' AND at >= ?`
	args := []any{tenant, chatID, since.UnixMilli()}
	if excludeIntentID != "" {
		q += ` AND intent_id != ?`
		args = append(args, excludeIntentID)
	}
	var n int
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&n)
	return n, err
}

// LastProactiveTouch 返回该 chat 最近一次主动触达的时刻：成功主动发送
// （wake 发送 / 模型自建 cron 送达，outcome='sent'）或失败说明
// （outcome='failure_notice'）都算。用于两处：
//   - 发送/失败记账时判断"用户是否在上一次主动触达之后回复过"；
//   - Check 在 LastSentAt 为空（只发生过失败说明、从未成功发送）时仍能
//     识别用户回复并清除退避，不把 wake 永久卡在 ReasonBackoff。
func (s *Store) LastProactiveTouch(ctx context.Context, tenant, chatID string) (time.Time, error) {
	var at int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(at), 0) FROM wake_log
		WHERE tenant_id = ? AND chat_id = ? AND outcome IN (?, ?)`,
		tenant, chatID, OutcomeSent, OutcomeFailureNotice).Scan(&at); err != nil {
		return time.Time{}, err
	}
	if at == 0 {
		return time.Time{}, nil
	}
	return time.UnixMilli(at), nil
}

// LastRealUserMessage 返回该会话最近一条真实用户消息（role=user 且
// kind='msg'）的时刻；没有则返回零值。注入行（inject）与主动轮自身
// 都不算——活跃对话保护的判定只看真实用户消息。
func (s *Store) LastRealUserMessage(ctx context.Context, sessionID string) (time.Time, error) {
	if sessionID == "" {
		return time.Time{}, nil
	}
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at), 0) FROM messages
		WHERE session_id = ? AND role = 'user' AND kind = 'msg'`, sessionID).Scan(&at)
	if err != nil {
		return time.Time{}, err
	}
	if at == 0 {
		return time.Time{}, nil
	}
	return time.UnixMilli(at), nil
}

// SourceMessage 返回发起当前轮的 user 消息 (id, kind)：wake_note 用它校验
// 当前是真实用户轮（kind='msg'），并取走来源消息 id。
//
// 权威来源是 runner slot 写入 ctx 的本轮发起行（scope.WithTurnInitiator）：
// slot 在落库本轮隐藏/真实 user 行之后把该行 id/kind 放进 turnCtx，工具
// 调用链原样继承。这样不依赖从消息行历史猜测发起人——崩溃残留（缺
// turn_end/最终 assistant）、PreChat 注入（todo nag/压缩提醒）都会让行
// 序列本身有歧义。ctx 里的发起行会先回查本会话，确认它仍是一条 msg/
// inject user 行后直接返回；行已被回滚删除则落到下面的兼容推断。
//
// 算法（从最新 user 行往回判断）：
//  1. 最新 user 行是 'msg' → 它就是本轮发起行（真实用户轮）。
//  2. 最新 user 行是 'inject'：看它前面最近一条非 control 行 P。
//     - P 是 turn_end / 最终 assistant（无 tool_calls）→ 注入行是新轮发起行；
//     - P 是带 tool_calls 的 assistant 行（或工具结果行且本轮确有工具调用
//     步）→ PreChat 注入，本轮发起行是本轮边界之后最早出现的 user 行；
//     - P 是另一个 user 行（msg/inject）→ 连续 user 行。若这一串 user 行的
//     最早一行是"干净起轮"（会话首行或紧跟 turn_end），后续 inject 是
//     PreChat 注入，发起行取最早那行；否则最早那行是崩溃残留，最新的
//     inject 才是新轮发起行（显式修正缺失 turn_end 的崩溃残留）。
//     是新轮发起行（崩溃后新轮或定时注入轮）；
//     经 ctx 路径判定；遗留路径从保守侧拒绝，避免崩溃残留让 cron/
//     主动轮误调 wake_note）；
//     最近边界之后最早的 user 行（既有行为）；
//     · Q 之前紧跟 turn_end → 最新 inject 视为新轮发起行（崩溃残留的
//     msg 后紧接 cron/主动注入）；
//     · 否则（会话开头或上一轮最终 assistant 之后）→ Q 是本轮发起行，
//     后续 inject 视为同轮 PreChat 注入。
func (s *Store) SourceMessage(ctx context.Context, sessionID string) (int64, string, error) {
	if sessionID == "" {
		return 0, "", errors.New("wake: no session in context")
	}
	// 1) runner slot 写入的本轮发起行：权威来源，回查确认后直接采用。
	if init, ok := scope.TurnInitiatorFromContext(ctx); ok && init.MessageID > 0 {
		var kind string
		err := s.db.QueryRowContext(ctx, `SELECT kind FROM messages
			WHERE session_id = ? AND id = ? AND role = 'user' AND kind IN ('msg', 'inject')`,
			sessionID, init.MessageID).Scan(&kind)
		switch {
		case err == nil:
			return init.MessageID, kind, nil
		case errors.Is(err, sql.ErrNoRows):
			// 行不存在（例如已被回滚）：继续走兼容推断。
		default:
			return 0, "", err
		}
	}
	// 2) 遗留路径兼容推断（见函数注释）。
	var uid int64
	var ukind string
	err := s.db.QueryRowContext(ctx, `SELECT id, kind FROM messages
		WHERE session_id = ? AND role = 'user' AND kind IN ('msg', 'inject')
		ORDER BY id DESC LIMIT 1`, sessionID).Scan(&uid, &ukind)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", errors.New("wake: no user message in current turn")
	}
	if err != nil {
		return 0, "", err
	}
	if ukind == "msg" {
		return uid, ukind, nil
	}
	p, ok, err := s.prevTurnRow(ctx, sessionID, uid)
	if err != nil {
		return 0, "", err
	}
	if !ok || p.kind == string(agent.KindTurnEnd) {
		return uid, ukind, nil
	}
	if p.role == "user" {
		// 连续 user 行：找这串最早的一行 Q 及 Q 之前的结构行。
		first := p
		for {
			q, qok, qerr := s.prevTurnRow(ctx, sessionID, first.id)
			if qerr != nil {
				return 0, "", qerr
			}
			if qok && q.role == "user" {
				first = q
				continue
			}
			if qok && q.kind == string(agent.KindTurnEnd) {
				// 紧跟在 turn_end 后的 msg 是崩溃残留：最新 inject 才是新轮发起行。
				return uid, ukind, nil
			}
			// 会话开头或上一轮最终 assistant 之后：最早 user 行是本轮发起行，
			// 后续 inject 是同轮 PreChat 注入。
			return first.id, first.kind, nil
		}
	}
	if p.role == "assistant" {
		if !p.hasToolCalls {
			// 上一轮已产出最终 assistant 回复：inject 是新轮发起行。
			return uid, ukind, nil
		}
		// 工具调用中间步之后的同轮 PreChat 注入：发起行是本轮边界后最早的 user 行。
		id, kind, err := s.firstUserAfterBoundary(ctx, sessionID)
		if err != nil {
			return 0, "", err
		}
		return id, kind, nil
	}
	if p.role == "tool" {
		// 工具结果后的注入：遗留路径无法区分"同轮 PreChat 注入"与"崩溃后
		// 新注入轮"，按保守侧把 inject 视为发起行（ctx 路径不受此限制）。
		return uid, ukind, nil
	}
	return uid, ukind, nil
}

// turnRow 是 SourceMessage 扫描用的消息行摘要。
type turnRow struct {
	id           int64
	role         string
	kind         string
	hasToolCalls bool
}

// prevTurnRow 返回 beforeID 之前最近一条与轮次结构相关的行：user 的
// msg/inject 行、assistant 行、tool 行或 turn_end 控制行。其它控制行
// （compact_boundary / view_clear / fork）与摘要行不参与轮次边界判断。
func (s *Store) prevTurnRow(ctx context.Context, sessionID string, beforeID int64) (turnRow, bool, error) {
	var r turnRow
	err := s.db.QueryRowContext(ctx, `SELECT id, COALESCE(role, ''), COALESCE(kind, ''),
			tool_calls != ''
		FROM messages
		WHERE session_id = ? AND id < ?
		  AND (kind = 'turn_end'
		       OR role = 'assistant'
		       OR role = 'tool'
		       OR (role = 'user' AND kind IN ('msg', 'inject')))
		ORDER BY id DESC LIMIT 1`, sessionID, beforeID).Scan(&r.id, &r.role, &r.kind, &r.hasToolCalls)
	if errors.Is(err, sql.ErrNoRows) {
		return turnRow{}, false, nil
	}
	if err != nil {
		return turnRow{}, false, err
	}
	return r, true, nil
}

// turnBoundaryID 返回会话里最近一个轮次边界（turn_end 或最终 assistant 行）。
func (s *Store) turnBoundaryID(ctx context.Context, sessionID string) (int64, error) {
	var boundary int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages
		WHERE session_id = ?
		  AND (kind = 'turn_end' OR (role = 'assistant' AND tool_calls = ''))`,
		sessionID).Scan(&boundary)
	return boundary, err
}

// firstUserAfterBoundary 返回最近边界之后最早出现的 user 行（msg/inject）。
func (s *Store) firstUserAfterBoundary(ctx context.Context, sessionID string) (int64, string, error) {
	boundary, err := s.turnBoundaryID(ctx, sessionID)
	if err != nil {
		return 0, "", err
	}
	var id int64
	var kind string
	err = s.db.QueryRowContext(ctx, `SELECT id, kind FROM messages
		WHERE session_id = ? AND id > ? AND role = 'user' AND kind IN ('msg', 'inject')
		ORDER BY id ASC LIMIT 1`, sessionID, boundary).Scan(&id, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", errors.New("wake: no user message in current turn")
	}
	if err != nil {
		return 0, "", err
	}
	return id, kind, nil
}

// newIntentID 生成 8 位十六进制意图 id（与 cron 任务 id 同形态）。
func newIntentID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("wake id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
