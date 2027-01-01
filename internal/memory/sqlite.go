package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite" // 纯 Go 驱动，database/sql 名为 "sqlite"

	"runeharness/internal/scope"
)

// schemaVersion 是当前 schema 版本；结构演进时在 migrate 追加分支并 +1。
const schemaVersion = 5

// ErrNotFound 表示目标记忆不存在。
var ErrNotFound = errors.New("memory: not found")

// store 是 Store 的 SQLite 实现。每张表都带 tenant_id+space 列，
// 租户从 ctx scope 取、空间由画像+scope 推导——跨空间读写无从谈起。
type store struct {
	db   *sql.DB
	prof Profile
}

var _ Store = (*store)(nil)

// Open 打开（必要时创建）记忆库并迁移到最新 schema。path 传 ":memory:"
// 得到进程内库（测试用）。
func Open(path string, prof Profile) (*store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", path)
	if path != ":memory:" {
		dsn += "&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite 单写者，串行化写
	s := &store{db: db, prof: prof}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// migrate 在单事务内把库迁到 schemaVersion，且每次加列前检查列是否存在：
// 中断后重跑幂等，不会因 duplicate column 卡死。
func (s *store) migrate() error {
	var v int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v >= schemaVersion {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS memories (
				tenant_id  TEXT NOT NULL,
				space      TEXT NOT NULL,
				name       TEXT NOT NULL,
				type       TEXT NOT NULL DEFAULT '',
				descr      TEXT NOT NULL DEFAULT '',
				body       TEXT NOT NULL DEFAULT '',
				entities   TEXT NOT NULL DEFAULT '[]',
				related    TEXT NOT NULL DEFAULT '[]',
				source_sess TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (tenant_id, space, name)
			)`,
		`CREATE INDEX IF NOT EXISTS idx_memories_space
				ON memories(tenant_id, space, updated_at)`,
		`CREATE TABLE IF NOT EXISTS memory_log (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				tenant_id  TEXT NOT NULL,
				space      TEXT NOT NULL,
				name       TEXT NOT NULL,
				op         TEXT NOT NULL,
				old_body   TEXT NOT NULL DEFAULT '',
				new_body   TEXT NOT NULL DEFAULT '',
				reason     TEXT NOT NULL DEFAULT '',
				sess       TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL
			)`,
		`CREATE INDEX IF NOT EXISTS idx_memlog_space
				ON memory_log(tenant_id, space, id)`,
		`CREATE TABLE IF NOT EXISTS memory_meta (
				tenant_id TEXT NOT NULL,
				space     TEXT NOT NULL,
				key       TEXT NOT NULL,
				value     TEXT NOT NULL DEFAULT '',
				PRIMARY KEY (tenant_id, space, key)
			)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	// v2：memory_log 增来源消息 id（首次写入与每次 supersede 都记），
	// 供复验 pass 取回原会话行。
	if err := addColumnIfMissing(tx, "memory_log", "source_msg_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	// v3：软失效（invalidate-not-delete）。forget 只置 invalid_at，行保留，
	// memory_log 落 op='invalidate'，history 可见、dream 不再看到。
	for _, c := range [][3]string{
		{"memories", "invalid_at", "INTEGER NOT NULL DEFAULT 0"},
		{"memories", "invalidated_reason", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := addColumnIfMissing(tx, c[0], c[1], c[2]); err != nil {
			return err
		}
	}
	// v4：使用/复验信号（issue #19）。memories 增 last_accessed/read_count/
	// last_verified；memory_verify 记复验判定与原文证据（可回放）。
	for _, c := range [][3]string{
		{"memories", "last_accessed", "INTEGER NOT NULL DEFAULT 0"},
		{"memories", "read_count", "INTEGER NOT NULL DEFAULT 0"},
		{"memories", "last_verified", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := addColumnIfMissing(tx, c[0], c[1], c[2]); err != nil {
			return err
		}
	}
	// v5：时效与因果（issue #20）。valid_from 是事实生效时刻（取源消息时间，
	// 不让 LLM 猜）；supersedes 是本条取代的旧条目名。invalid_at（0=现行）在
	// v3 已加，旧版失效时间与取代关系由此可查。memory_log.valid_from 让
	// history 展示每版的实际有效时刻，而非日志写入时刻。
	for _, c := range [][3]string{
		{"memories", "valid_from", "INTEGER NOT NULL DEFAULT 0"},
		{"memories", "supersedes", "TEXT NOT NULL DEFAULT ''"},
		{"memory_log", "valid_from", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := addColumnIfMissing(tx, c[0], c[1], c[2]); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS memory_verify (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			tenant_id  TEXT NOT NULL,
			space      TEXT NOT NULL,
			name       TEXT NOT NULL,
			verdict    TEXT NOT NULL,
			evidence   TEXT NOT NULL DEFAULT '',
			reason     TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_verify_space
			ON memory_verify(tenant_id, space, name, id)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// addColumnIfMissing 幂等加列：列已存在就跳过（中断重跑不报 duplicate column）。
func addColumnIfMissing(tx *sql.Tx, table, col, ddl string) error {
	ok, err := hasColumn(tx, table, col)
	if err != nil || ok {
		return err
	}
	_, err = tx.Exec("ALTER TABLE " + table + " ADD COLUMN " + col + " " + ddl)
	return err
}

func hasColumn(tx *sql.Tx, table, col string) (bool, error) {
	rows, err := tx.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

// keyOf 解析 (tenant, space) 写入键：tenant 是隔离边界（ctx 信任根），
// space 是画像决定的寻址维度。调用方拿不到这两个值，模型更是无从指定。
func (s *store) keyOf(ctx context.Context) (tenant, space string, err error) {
	sc, err := scope.FromContext(ctx)
	if err != nil {
		return "", "", err
	}
	return sc.TenantID, spaceKey(sc, s.prof), nil
}

func (s *store) List(ctx context.Context) ([]Header, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, type, descr, COALESCE(LENGTH(CAST(body AS BLOB)), 0), related, updated_at,
		        last_accessed, read_count, last_verified, valid_from, body FROM memories
		 WHERE tenant_id=? AND space=? AND invalid_at=0 ORDER BY updated_at DESC`, t, sp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Header
	for rows.Next() {
		var h Header
		var rels, body string
		var at, la, lv, vf int64
		if err := rows.Scan(&h.Name, &h.Type, &h.Descr, &h.SizeBytes, &rels, &at,
			&la, &h.ReadCount, &lv, &vf, &body); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(rels), &h.Related)
		h.UpdatedAt = time.Unix(at, 0)
		h.LastAccessed, h.LastVerified = unixTime(la), unixTime(lv)
		h.ValidFrom = unixTime(vf)
		h.Chronicle = s.prof.IsChronicle(h.Type)
		if h.Chronicle {
			h.LatestDate = latestChronicleDate(body)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// unixTime 把 0 当"从未"（零值 time.Time），非 0 转 Unix 秒。
func unixTime(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

const rowCols = `name, type, descr, body, entities, related, source_sess, created_at, updated_at, invalid_at, invalidated_reason, last_accessed, read_count, last_verified, valid_from, supersedes`

func scanRow(sc interface{ Scan(...any) error }) (Row, error) {
	var r Row
	var ents, rels string
	var cAt, uAt, invAt, la, lv, vf int64
	if err := sc.Scan(&r.Name, &r.Type, &r.Descr, &r.Body, &ents, &rels,
		&r.SourceSess, &cAt, &uAt, &invAt, &r.InvalidReason,
		&la, &r.ReadCount, &lv, &vf, &r.Supersedes); err != nil {
		return Row{}, err
	}
	_ = json.Unmarshal([]byte(ents), &r.Entities)
	_ = json.Unmarshal([]byte(rels), &r.Related)
	r.CreatedAt, r.UpdatedAt = time.Unix(cAt, 0), time.Unix(uAt, 0)
	if invAt > 0 {
		r.InvalidAt = time.Unix(invAt, 0)
	}
	r.LastAccessed, r.LastVerified = unixTime(la), unixTime(lv)
	r.ValidFrom = unixTime(vf)
	return r, nil
}

func (s *store) Get(ctx context.Context, name string) (Row, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return Row{}, err
	}
	r, err := scanRow(s.db.QueryRowContext(ctx,
		`SELECT `+rowCols+` FROM memories
		 WHERE tenant_id=? AND space=? AND name=?`, t, sp, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Row{}, ErrNotFound
	}
	return r, err
}

// SupersededBy 返回直接取代 name 的条目名（supersedes 反向边，结构化字段，
// 不解析自由文本 reason）。取代者自己后来被更替时仍返回它——调用方沿链
// 走到现行版本。没有条目指向 name 时返回 ""。
func (s *store) SupersededBy(ctx context.Context, name string) (string, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return "", err
	}
	var by string
	err = s.db.QueryRowContext(ctx,
		`SELECT name FROM memories
		 WHERE tenant_id=? AND space=? AND supersedes=?
		 ORDER BY CASE WHEN invalid_at=0 THEN 0 ELSE 1 END, updated_at DESC, name
		 LIMIT 1`, t, sp, name).Scan(&by)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return by, err
}

func (s *store) BodiesOf(ctx context.Context, types []string) ([]Row, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return nil, err
	}
	q := `SELECT ` + rowCols + ` FROM memories WHERE tenant_id=? AND space=? AND invalid_at=0`
	args := []any{t, sp}
	if len(types) > 0 {
		q += ` AND type IN (` + strings.TrimSuffix(strings.Repeat("?,", len(types)), ",") + `)`
		for _, ty := range types {
			args = append(args, ty)
		}
	}
	q += ` ORDER BY updated_at DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *store) About(ctx context.Context, entity string) ([]Row, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return nil, err
	}
	// entities 列存 JSON 字符串数组；用带引号的精确 token 匹配避免子串误伤，
	// 并转义 LIKE 通配符。
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(entity)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+rowCols+` FROM memories
		 WHERE tenant_id=? AND space=? AND invalid_at=0 AND entities LIKE ? ESCAPE '\'
		 ORDER BY updated_at DESC`,
		t, sp, `%"`+esc+`"%`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ApplyOps 单事务内应用一批操作：每次写都同时在 memory_log 落一条
// 变更流水（旧值/新值/理由/会话），可重放的根基。
func (s *store) ApplyOps(ctx context.Context, ops []Op, sess string) error {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	logIt := func(op Op, oldBody, srcSess string, validFrom int64) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO memory_log
			 (tenant_id, space, name, op, old_body, new_body, reason, sess,
			  source_msg_id, created_at, valid_from)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			t, sp, op.Name, op.Kind, oldBody, op.Body, op.Reason, srcSess,
			op.SourceMsgID, now, validFrom)
		return err
	}
	oldBody := func(name string) string {
		var b string
		_ = tx.QueryRowContext(ctx,
			`SELECT body FROM memories WHERE tenant_id=? AND space=? AND name=?`,
			t, sp, name).Scan(&b)
		return b
	}
	for _, op := range ops {
		name := CleanName(op.Name)
		if name == "" {
			continue
		}
		op.Name = name
		// 跨会话合并批次的 op 带自己的来源会话；单会话路径沿用参数 sess。
		srcSess := sess
		if op.SourceSess != "" {
			srcSess = op.SourceSess
		}
		switch op.Kind {
		case "upsert", "supersede", "update":
			old := oldBody(name)
			ents, _ := json.Marshal(op.Entities)
			rels, _ := json.Marshal(op.Related)
			// valid_from 取源消息时间（op.ValidFrom，由 dream 注入）；缺省回落
			// 写入时刻。同名 supersede 的旧版留在 memory_log，不同名更替用
			// supersedes 列指向被取代的旧条目（同名为空）。
			vf := now
			if !op.ValidFrom.IsZero() {
				vf = op.ValidFrom.Unix()
			}
			sup := CleanName(op.Supersedes)
			if sup == name {
				sup = ""
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO memories
				 (tenant_id, space, name, type, descr, body, entities, related,
				  source_sess, created_at, updated_at, valid_from, supersedes)
				 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
				 ON CONFLICT(tenant_id, space, name) DO UPDATE SET
				  type=excluded.type, descr=excluded.descr, body=excluded.body,
				  entities=excluded.entities, related=excluded.related,
				  source_sess=excluded.source_sess, updated_at=excluded.updated_at,
				  valid_from=excluded.valid_from,
				  supersedes=CASE WHEN excluded.supersedes<>'' THEN excluded.supersedes ELSE supersedes END,
				  invalid_at=0, invalidated_reason=''`,
				t, sp, name, op.Type, op.Descr, op.Body,
				string(ents), string(rels), srcSess, now, now, vf, sup); err != nil {
				return err
			}
			// 不同名更替：新条 supersedes 指向旧条，旧条在同一事务内软失效
			// 并落一条 invalidate 流水（因果链：旧→新、何时失效都在库）。
			// 目标缺失或已非现行（UPDATE 影响 0 行）一律报错回滚，不接受
			// 悬空 supersedes 或重复失效。
			if sup != "" {
				oldSup := oldBody(sup)
				res, err := tx.ExecContext(ctx,
					`UPDATE memories SET invalid_at=?, invalidated_reason=?, updated_at=?
					 WHERE tenant_id=? AND space=? AND name=? AND invalid_at=0`,
					vf, "superseded by "+name+": "+op.Reason, now, t, sp, sup)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if n == 0 {
					return fmt.Errorf("memory: supersede %q by %q: target missing or not current", sup, name)
				}
				inv := Op{Kind: "invalidate", Name: sup,
					Reason: "superseded by " + name + ": " + op.Reason}
				if err := logIt(inv, oldSup, srcSess, vf); err != nil {
					return err
				}
			}
			if err := logIt(op, old, srcSess, vf); err != nil {
				return err
			}
		case "invalidate":
			old := oldBody(name)
			res, err := tx.ExecContext(ctx,
				`UPDATE memories SET invalid_at=?, invalidated_reason=?, updated_at=?
				 WHERE tenant_id=? AND space=? AND name=? AND invalid_at=0`,
				now, op.Reason, now, t, sp, name)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 {
				return fmt.Errorf("memory: invalidate %q: %w", name, ErrNotFound)
			}
			op.Body = ""
			if err := logIt(op, old, srcSess, now); err != nil {
				return err
			}
		case "delete", "merge-into":
			old := oldBody(name)
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM memories WHERE tenant_id=? AND space=? AND name=?`,
				t, sp, name); err != nil {
				return err
			}
			if err := logIt(op, old, srcSess, now); err != nil {
				return err
			}
		default:
			return fmt.Errorf("memory: unknown op %q", op.Kind)
		}
	}
	return tx.Commit()
}

func (s *store) History(ctx context.Context, name string) ([]Change, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, op, name, old_body, new_body, reason, sess, source_msg_id, created_at, valid_from
		 FROM memory_log WHERE tenant_id=? AND space=? AND name=?
		 ORDER BY id DESC`, t, sp, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var c Change
		var at, vf int64
		if err := rows.Scan(&c.ID, &c.Op, &c.Name, &c.OldBody, &c.NewBody,
			&c.Reason, &c.Sess, &c.SourceMsgID, &at, &vf); err != nil {
			return nil, err
		}
		c.At = time.Unix(at, 0)
		c.ValidFrom = unixTime(vf)
		out = append(out, c)
	}
	return out, rows.Err()
}

// RecentDeletes 返回近期删除的记忆名：dream 的 tombstone 清单——用户删掉
// 的记忆不能被同一批未消化行重新提取出来。
func (s *store) RecentDeletes(ctx context.Context, limit int) ([]string, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return nil, err
	}
	// 删除/失效后又重建的名字不算 tombstone——活记忆不进清单。
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM (
		   SELECT name, MAX(id) AS last_id FROM memory_log
		   WHERE tenant_id=? AND space=? AND op IN ('delete','merge-into','invalidate')
		   GROUP BY name
		 ) WHERE name NOT IN (
		   SELECT name FROM memories WHERE tenant_id=? AND space=? AND invalid_at=0
		 ) ORDER BY last_id DESC LIMIT ?`, t, sp, t, sp, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *store) Meta(ctx context.Context, key string) (string, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return "", err
	}
	var v string
	err = s.db.QueryRowContext(ctx,
		`SELECT value FROM memory_meta WHERE tenant_id=? AND space=? AND key=?`,
		t, sp, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *store) SetMeta(ctx context.Context, key, val string) error {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO memory_meta (tenant_id, space, key, value)
		 VALUES (?,?,?,?)
		 ON CONFLICT(tenant_id, space, key) DO UPDATE SET value=excluded.value`,
		t, sp, key, val)
	return err
}

func (s *store) Count(ctx context.Context) (int, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return 0, err
	}
	var n int
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memories WHERE tenant_id=? AND space=? AND invalid_at=0`, t, sp).Scan(&n)
	return n, err
}

// touchColumn 用一条 UPDATE ... IN (...) 刷新多个条目的一个时刻列，
// 不存在的名字自然匹配 0 行（模型传的名字不会造行）。
func (s *store) touchColumn(ctx context.Context, col string, extra string,
	names []string, at time.Time) error {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var clean []any
	for _, n := range names {
		n = CleanName(n)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		clean = append(clean, n)
	}
	if len(clean) == 0 {
		return nil
	}
	q := `UPDATE memories SET ` + col + `=?` + extra +
		` WHERE tenant_id=? AND space=? AND name IN (` +
		strings.TrimSuffix(strings.Repeat("?,", len(clean)), ",") + `)`
	args := append([]any{at.Unix(), t, sp}, clean...)
	_, err = s.db.ExecContext(ctx, q, args...)
	return err
}

// TouchUsage 记录条目被使用（注入或 memory read）：last_accessed 刷成 now，
// read=true 时 read_count+1。只更新已存在的行。
func (s *store) TouchUsage(ctx context.Context, names []string, read bool) error {
	extra := ""
	if read {
		extra = ", read_count=read_count+1"
	}
	return s.touchColumn(ctx, "last_accessed", extra, names, time.Now())
}

// MarkVerified 记录 names 的复验时刻（不论判定 confirm/correct/stale）。
func (s *store) MarkVerified(ctx context.Context, names []string, at time.Time) error {
	return s.touchColumn(ctx, "last_verified", "", names, at)
}

// RecordVerify 落一条复验判定与原文证据（memory_verify），供回放审计。
func (s *store) RecordVerify(ctx context.Context, v VerifyRecord) error {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return err
	}
	at := v.At
	if at.IsZero() {
		at = time.Now()
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO memory_verify (tenant_id, space, name, verdict, evidence, reason, created_at)
		 VALUES (?,?,?,?,?,?,?)`,
		t, sp, v.Name, v.Verdict, v.Evidence, v.Reason, at.Unix())
	return err
}

// VerifyLog 返回一条记忆的复验流水（新在前）。
func (s *store) VerifyLog(ctx context.Context, name string, limit int) ([]VerifyRecord, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, verdict, evidence, reason, created_at FROM memory_verify
		 WHERE tenant_id=? AND space=? AND name=? ORDER BY id DESC LIMIT ?`,
		t, sp, name, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VerifyRecord
	for rows.Next() {
		var v VerifyRecord
		var at int64
		if err := rows.Scan(&v.ID, &v.Name, &v.Verdict, &v.Evidence, &v.Reason, &at); err != nil {
			return nil, err
		}
		v.At = time.Unix(at, 0)
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *store) Version(ctx context.Context) (int64, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return 0, err
	}
	var n int64
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(id),0) FROM memory_log WHERE tenant_id=? AND space=?`, t, sp).Scan(&n)
	return n, err
}

// lockMetaKey 是 dream 互斥锁在 memory_meta 里的键。
const lockMetaKey = "dream_lock"

// Lock 用 meta 行做带 TTL 的互斥锁：值是到期时刻（unix nano）。
// MaxOpenConns(1) 已把进程内并发串行化，锁的受众是跨进程/跨实例。
func (s *store) Lock(ctx context.Context, ttl time.Duration) (func() error, bool, error) {
	cur, err := s.Meta(ctx, lockMetaKey)
	if err != nil {
		return nil, false, err
	}
	if cur != "" {
		var exp int64
		if _, err := fmt.Sscanf(cur, "%d", &exp); err == nil &&
			time.Now().UnixNano() < exp {
			return nil, false, nil // 锁还活着
		}
	}
	if err := s.SetMeta(ctx, lockMetaKey,
		fmt.Sprintf("%d", time.Now().Add(ttl).UnixNano())); err != nil {
		return nil, false, err
	}
	return func() error { return s.SetMeta(ctx, lockMetaKey, "") }, true, nil
}

func (s *store) Close() error { return s.db.Close() }

// LastGood 返回 name 在 logID（含）之前最近一条有内容的状态（new_body 非空）。
// 用来找"被 delete/被写坏之前的样子"；没有返回 ErrNotFound。
func (s *store) LastGood(ctx context.Context, name string, beforeLogID int64) (Change, error) {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return Change{}, err
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT id, op, old_body, new_body, reason, sess, created_at
		 FROM memory_log
		 WHERE tenant_id=? AND space=? AND name=? AND id<=? AND new_body<>''
		 ORDER BY id DESC LIMIT 1`, t, sp, name, beforeLogID)
	var c Change
	var at int64
	if err := row.Scan(&c.ID, &c.Op, &c.OldBody, &c.NewBody, &c.Reason, &c.Sess, &at); err != nil {
		return Change{}, err
	}
	c.Name = name
	c.At = time.Unix(at, 0)
	return c, nil
}

// Revert 把 name 回退到指定流水（logID 0 = 上一次变更前）的状态：
// 用 LastGood 找目标 new_body 写回 memories；回退本身也落 memory_log
// （op='revert'，reason 记来源 logID），所以回退可以再次被回退。
// 目标状态是空（该记忆当时不存在）则执行 delete——语义等价，不静默。
func (s *store) Revert(ctx context.Context, name string, logID int64) error {
	t, sp, err := s.keyOf(ctx)
	if err != nil {
		return err
	}
	// 找回退点：logID>0 表示回到那条记录的新状态；=0 表示回退一步
	//（最新一条变更之前的状态）。
	var target Change
	var at int64
	if logID > 0 {
		row := s.db.QueryRowContext(ctx,
			`SELECT id, op, old_body, new_body, reason, sess, created_at
			 FROM memory_log WHERE tenant_id=? AND space=? AND name=? AND id=?`,
			t, sp, name, logID)
		if err := row.Scan(&target.ID, &target.Op, &target.OldBody, &target.NewBody,
			&target.Reason, &target.Sess, &at); err != nil {
			return fmt.Errorf("memory: no log #%d for %q: %w", logID, name, err)
		}
		target.Name = name
		target.At = time.Unix(at, 0)
		if target.Op == "invalidate" {
			// 回到 invalidate 之后的态：保持软失效，不物理删除。
			return s.ApplyOps(ctx, []Op{{
				Kind: "invalidate", Name: name,
				Reason: fmt.Sprintf("revert to log #%d (invalidated)", target.ID),
			}}, "revert")
		}
	} else {
		// 最近一次变更的 old_body 即回退目标
		row := s.db.QueryRowContext(ctx,
			`SELECT id, op, old_body, new_body, reason, sess, created_at
			 FROM memory_log WHERE tenant_id=? AND space=? AND name=?
			 ORDER BY id DESC LIMIT 1`, t, sp, name)
		if err := row.Scan(&target.ID, &target.Op, &target.OldBody, &target.NewBody,
			&target.Reason, &target.Sess, &at); err != nil {
			return fmt.Errorf("memory: no history for %q: %w", name, err)
		}
		target.Name = name
		target.At = time.Unix(at, 0)
		// 回退一步：写回 old_body
		target.NewBody = target.OldBody
	}
	if target.NewBody == "" {
		// 目标态是"不存在"：回退=删除（也落 revert 流水，old_body 留底）。
		return s.ApplyOps(ctx, []Op{{
			Kind: "delete", Name: name,
			Reason: fmt.Sprintf("revert to log #%d (pre-state was absent)", target.ID),
		}}, "revert")
	}
	// 目标态是旧 new_body：upsert 回写，revert 流水记 old_body=当前。
	// 元数据（type/description/entities/related）以当前行为基线——invalidate
	// 不删行，forget→revert 因此能完整恢复；只写 body 会把它们归零。
	op := Op{
		Kind: "upsert", Name: name, Body: target.NewBody,
		Reason: fmt.Sprintf("revert to log #%d", target.ID),
	}
	if cur, err := s.Get(ctx, name); err == nil {
		op.Type, op.Descr = cur.Type, cur.Descr
		op.Entities, op.Related = cur.Entities, cur.Related
		// Supersedes 留空：ApplyOps 在 excluded.supersedes='' 时保留行上已有
		// 值；显式重放 supersedes 会再次失效已失效的旧条而被拒绝。
		op.ValidFrom = cur.ValidFrom
	}
	return s.ApplyOps(ctx, []Op{op}, "revert")
}
