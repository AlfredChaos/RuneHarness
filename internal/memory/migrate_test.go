package memory

import (
	"database/sql"
	"path/filepath"
	"testing"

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
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 3 {
		t.Fatalf("schema version=%d err=%v, want 3", v, err)
	}
	cols, err := tableCols(st.db, "memories")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"invalid_at", "invalidated_reason"} {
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
