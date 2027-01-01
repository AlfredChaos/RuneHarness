package memory

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"runeharness/internal/scope"
)

// 中断重跑：v3 迁移跑了一半（invalid_at 已加、invalidated_reason 未加，
// user_version 仍为 2）后再次 Open 必须成功且补齐列，不报 duplicate column。
func TestMigrateV3InterruptedRerun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE memories (
			tenant_id TEXT NOT NULL, space TEXT NOT NULL, name TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT '', descr TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '', entities TEXT NOT NULL DEFAULT '[]',
			related TEXT NOT NULL DEFAULT '[]', source_sess TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
			invalid_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (tenant_id, space, name))`,
		`CREATE TABLE memory_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL,
			space TEXT NOT NULL, name TEXT NOT NULL, op TEXT NOT NULL,
			old_body TEXT NOT NULL DEFAULT '', new_body TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '', sess TEXT NOT NULL DEFAULT '',
			source_msg_id INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL)`,
		`CREATE TABLE memory_meta (
			tenant_id TEXT NOT NULL, space TEXT NOT NULL, key TEXT NOT NULL,
			value TEXT NOT NULL DEFAULT '', PRIMARY KEY (tenant_id, space, key))`,
		`PRAGMA user_version = 2`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	prof := Lookup("coding")
	space := spaceKey(scope.Scope{TenantID: "t1", Workspace: "/ws/proj"}, prof)
	if _, err := db.Exec(
		`INSERT INTO memories (tenant_id, space, name, type, descr, body, created_at, updated_at)
		 VALUES ('t1', ?, 'kept', 'user', 'd', 'preexisting body', 1, 1)`, space); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path, prof)
	if err != nil {
		t.Fatalf("rerun after interrupted v3 migration must succeed: %v", err)
	}
	var v int
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("schema version=%d err=%v, want %d", v, err, schemaVersion)
	}
	cols, err := tableCols(st.db, "memories")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"invalid_at", "invalidated_reason", "last_accessed", "read_count", "last_verified"} {
		if !cols[c] {
			t.Fatalf("missing column %q after rerun: %v", c, cols)
		}
	}
	r, err := st.Get(ctxFor("t1", "/ws/proj", "s1"), "kept")
	if err != nil || r.Invalid() || r.Body != "preexisting body" {
		t.Fatalf("preexisting row damaged by migration: %+v err=%v", r, err)
	}
	st.Close()
	// 已迁到最新版本后再开一次：幂等。
	st2, err := Open(path, prof)
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	st2.Close()
}

// v3（#18：invalid_at 软失效）老库升级到 v4（#19：使用/复验信号）：
// 幂等补齐列与 memory_verify，已有失效行与活行都不受损。
func TestMigrateV3ToV4AddsUsageAndVerify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE memories (
			tenant_id TEXT NOT NULL, space TEXT NOT NULL, name TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT '', descr TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '', entities TEXT NOT NULL DEFAULT '[]',
			related TEXT NOT NULL DEFAULT '[]', source_sess TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
			invalid_at INTEGER NOT NULL DEFAULT 0,
			invalidated_reason TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (tenant_id, space, name))`,
		`CREATE TABLE memory_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL,
			space TEXT NOT NULL, name TEXT NOT NULL, op TEXT NOT NULL,
			old_body TEXT NOT NULL DEFAULT '', new_body TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '', sess TEXT NOT NULL DEFAULT '',
			source_msg_id INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL)`,
		`CREATE TABLE memory_meta (
			tenant_id TEXT NOT NULL, space TEXT NOT NULL, key TEXT NOT NULL,
			value TEXT NOT NULL DEFAULT '', PRIMARY KEY (tenant_id, space, key))`,
		`PRAGMA user_version = 3`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	prof := Lookup("coding")
	space := spaceKey(scope.Scope{TenantID: "t1", Workspace: "/ws/proj"}, prof)
	if _, err := db.Exec(
		`INSERT INTO memories (tenant_id, space, name, type, descr, body, created_at, updated_at,
		                       invalid_at, invalidated_reason)
		 VALUES ('t1', ?, 'alive', 'user', 'd', 'v3 body', 1, 1, 0, '')`, space); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO memories (tenant_id, space, name, type, descr, body, created_at, updated_at,
		                       invalid_at, invalidated_reason)
		 VALUES ('t1', ?, 'gone', 'user', 'd', 'old body', 1, 1, 9, 'forget')`, space); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path, prof)
	if err != nil {
		t.Fatalf("v3→v4 migration failed: %v", err)
	}
	defer st.Close()
	var v int
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("schema version=%d err=%v, want %d", v, err, schemaVersion)
	}
	ctx := ctxFor("t1", "/ws/proj", "s1")
	// 活行可按新列读写；失效行仍保留 invalid_at（软失效没被迁移抹掉）。
	if err := st.TouchUsage(ctx, []string{"alive"}, true); err != nil {
		t.Fatal(err)
	}
	r, err := st.Get(ctx, "alive")
	if err != nil || r.Body != "v3 body" || r.ReadCount != 1 || r.LastAccessed.IsZero() {
		t.Fatalf("alive row after v4 migration: %+v err=%v", r, err)
	}
	gone, err := st.Get(ctx, "gone")
	if err != nil || !gone.Invalid() || gone.InvalidReason != "forget" {
		t.Fatalf("invalidated row damaged by v4 migration: %+v err=%v", gone, err)
	}
	// memory_verify 可写可读。
	if err := st.RecordVerify(ctx, VerifyRecord{Name: "alive", Verdict: "confirm", Reason: "ok"}); err != nil {
		t.Fatal(err)
	}
	if logs, err := st.VerifyLog(ctx, "alive", 5); err != nil || len(logs) != 1 {
		t.Fatalf("verify log after migration: %+v err=%v", logs, err)
	}
}

// v4 → v5（#20 时效与因果）：幂等补 memories.valid_from / supersedes 与
// memory_log.valid_from；已有行、失效行与老日志都不受损。模拟中断重跑：
// valid_from 已加但 user_version 仍为 4。
func TestMigrateV4ToV5AddsTemporalColumnsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE memories (
			tenant_id TEXT NOT NULL, space TEXT NOT NULL, name TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT '', descr TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '', entities TEXT NOT NULL DEFAULT '[]',
			related TEXT NOT NULL DEFAULT '[]', source_sess TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
			invalid_at INTEGER NOT NULL DEFAULT 0,
			invalidated_reason TEXT NOT NULL DEFAULT '',
			last_accessed INTEGER NOT NULL DEFAULT 0,
			read_count INTEGER NOT NULL DEFAULT 0,
			last_verified INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (tenant_id, space, name))`,
		`CREATE TABLE memory_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL,
			space TEXT NOT NULL, name TEXT NOT NULL, op TEXT NOT NULL,
			old_body TEXT NOT NULL DEFAULT '', new_body TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '', sess TEXT NOT NULL DEFAULT '',
			source_msg_id INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL)`,
		`CREATE TABLE memory_meta (
			tenant_id TEXT NOT NULL, space TEXT NOT NULL, key TEXT NOT NULL,
			value TEXT NOT NULL DEFAULT '', PRIMARY KEY (tenant_id, space, key))`,
		`CREATE TABLE memory_verify (
			id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL,
			space TEXT NOT NULL, name TEXT NOT NULL, verdict TEXT NOT NULL,
			evidence TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL)`,
		// 中断现场：valid_from 已加，supersedes 未加，user_version 仍停在 4。
		`ALTER TABLE memories ADD COLUMN valid_from INTEGER NOT NULL DEFAULT 0`,
		`PRAGMA user_version = 4`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	prof := Lookup("coding")
	space := spaceKey(scope.Scope{TenantID: "t1", Workspace: "/ws/proj"}, prof)
	if _, err := db.Exec(
		`INSERT INTO memories (tenant_id, space, name, type, descr, body, created_at, updated_at)
		 VALUES ('t1', ?, 'alive', 'user', 'd', 'v4 body', 1, 1)`, space); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO memories (tenant_id, space, name, type, descr, body, created_at, updated_at,
		                       invalid_at, invalidated_reason)
		 VALUES ('t1', ?, 'gone', 'user', 'd', 'old body', 1, 1, 9, 'forget')`, space); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO memory_log (tenant_id, space, name, op, old_body, new_body,
		                         reason, sess, source_msg_id, created_at)
		 VALUES ('t1', ?, 'alive', 'upsert', '', 'v4 body', '', 's1', 0, 7)`, space); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path, prof)
	if err != nil {
		t.Fatalf("interrupted v5 migration rerun must succeed: %v", err)
	}
	defer st.Close()
	var v int
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("schema version=%d err=%v, want %d", v, err, schemaVersion)
	}
	cols, err := tableCols(st.db, "memories")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"valid_from", "supersedes", "invalid_at"} {
		if !cols[c] {
			t.Fatalf("missing column %q after v4→v5: %v", c, cols)
		}
	}
	logCols, err := tableCols(st.db, "memory_log")
	if err != nil {
		t.Fatal(err)
	}
	if !logCols["valid_from"] {
		t.Fatalf("missing memory_log.valid_from after v4→v5: %v", logCols)
	}
	ctx := ctxFor("t1", "/ws/proj", "s1")
	// 老行不受损：valid_from 回落零值、supersedes 空；失效行仍保留 invalid_at。
	alive, err := st.Get(ctx, "alive")
	if err != nil || alive.Body != "v4 body" || !alive.ValidFrom.IsZero() || alive.Supersedes != "" {
		t.Fatalf("alive row damaged by v5 migration: %+v err=%v", alive, err)
	}
	gone, err := st.Get(ctx, "gone")
	if err != nil || !gone.Invalid() || gone.InvalidReason != "forget" {
		t.Fatalf("invalid row damaged by v5 migration: %+v err=%v", gone, err)
	}
	// 新列可写可读：valid_from 取给定时间，supersedes 落库。
	at := time.Date(2026, 12, 29, 10, 30, 0, 0, time.Local)
	if err := st.ApplyOps(ctx, []Op{{
		Kind: "upsert", Name: "fresh", Type: "project", Descr: "d", Body: "new body",
		ValidFrom: at, Supersedes: "alive",
	}}, "s1"); err != nil {
		t.Fatal(err)
	}
	fresh, err := st.Get(ctx, "fresh")
	if err != nil || fresh.ValidFrom.Unix() != at.Unix() || fresh.Supersedes != "alive" {
		t.Fatalf("temporal columns not persisted: %+v err=%v", fresh, err)
	}
	// 老日志 valid_from 留 0（展示回落 At），不因迁移清空。
	oldLogs, err := st.History(ctx, "alive")
	if err != nil || len(oldLogs) != 2 {
		t.Fatalf("alive history after migration: %+v err=%v", oldLogs, err)
	}
	oldUpsert := oldLogs[1]
	if oldUpsert.Op != "upsert" || !oldUpsert.ValidFrom.IsZero() || oldUpsert.At.Unix() != 7 {
		t.Fatalf("pre-v5 log row damaged: %+v", oldUpsert)
	}
	// 新日志记有效时刻：新条 upsert 与旧条 invalidate 都用源消息时间 at。
	newLogs, err := st.History(ctx, "fresh")
	if err != nil || len(newLogs) != 1 || newLogs[0].ValidFrom.Unix() != at.Unix() {
		t.Fatalf("new log valid_from: %+v err=%v", newLogs, err)
	}
	if oldLogs[0].Op != "invalidate" || oldLogs[0].ValidFrom.Unix() != at.Unix() {
		t.Fatalf("supersede invalidate log valid_from: %+v", oldLogs[0])
	}
	// 再次 Open：幂等，不报 duplicate column。
	st.Close()
	st2, err := Open(path, prof)
	if err != nil {
		t.Fatalf("second Open after v5 failed: %v", err)
	}
	if err := st2.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("version after second Open=%d err=%v", v, err)
	}
	st2.Close()
}

func tableCols(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}
