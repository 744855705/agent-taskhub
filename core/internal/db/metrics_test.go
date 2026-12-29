package db_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/db"
)

// legacyColumns 返回某张表当前的列名集合，用于断言老库补列结果。
func legacyColumns(t *testing.T, handle *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := handle.Query("PRAGMA table_info(" + table + ");")
	if err != nil {
		t.Fatalf("PRAGMA table_info(%s): %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info(%s): %v", table, err)
	}
	return out
}

// TestOpenMigratesLegacyDatabaseWithUsabilityColumns 老库必须平滑补齐 v2.3 新列且重复打开幂等。
func TestOpenMigratesLegacyDatabaseWithUsabilityColumns(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE groups (
			group_id TEXT PRIMARY KEY, repo_path TEXT NOT NULL DEFAULT '', base_commit TEXT NOT NULL DEFAULT '',
			integration_branch TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE tasks (
			task_id TEXT PRIMARY KEY, group_id TEXT NOT NULL, title TEXT NOT NULL DEFAULT '',
			task_dir TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', worktree_path TEXT NOT NULL DEFAULT '',
			branch_name TEXT NOT NULL DEFAULT '', executor TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '',
			plan_rev INTEGER NOT NULL DEFAULT 0, approval_id TEXT NOT NULL DEFAULT '',
			approved_scope_json TEXT NOT NULL DEFAULT '', patch_path TEXT NOT NULL DEFAULT '',
			delivery_report_path TEXT NOT NULL DEFAULT '', reject_count INTEGER NOT NULL DEFAULT 0,
			rework_count INTEGER NOT NULL DEFAULT 0, max_rejects INTEGER NOT NULL DEFAULT 0,
			max_reworks INTEGER NOT NULL DEFAULT 0, last_seq INTEGER NOT NULL DEFAULT 0,
			escalation_reason TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO groups (group_id, title, status) VALUES ('GOLD', 'legacy group', 'done')`,
		`INSERT INTO tasks (task_id, group_id, title, status) VALUES ('GOLD-T01', 'GOLD', 'legacy task', 'done')`,
	} {
		if _, err := legacy.Exec(stmt); err != nil {
			t.Fatalf("seed legacy schema: %v", err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	store, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open legacy: %v", err)
	}
	groupCols := legacyColumns(t, store.DB(), "groups")
	for _, col := range []string{"isolation_mode", "max_tokens", "max_duration_sec"} {
		if !groupCols[col] {
			t.Fatalf("groups missing migrated column %q", col)
		}
	}
	taskCols := legacyColumns(t, store.DB(), "tasks")
	for _, col := range []string{
		"input_tokens", "output_tokens", "cached_input_tokens",
		"last_failure_fingerprint", "same_failure_streak", "scope_check_json",
	} {
		if !taskCols[col] {
			t.Fatalf("tasks missing migrated column %q", col)
		}
	}

	var (
		isolation               string
		maxTokens, maxDuration  int64
		title                   string
		input, output, cached   int64
		fingerprint, scopeCheck string
		streak                  int
		taskTitle               string
	)
	if err := store.DB().QueryRowContext(ctx,
		`SELECT title, isolation_mode, max_tokens, max_duration_sec FROM groups WHERE group_id = 'GOLD'`).
		Scan(&title, &isolation, &maxTokens, &maxDuration); err != nil {
		t.Fatalf("read migrated group: %v", err)
	}
	if title != "legacy group" || isolation != "" || maxTokens != 0 || maxDuration != 0 {
		t.Fatalf("unexpected migrated group values: title=%q isolation=%q maxTokens=%d maxDuration=%d", title, isolation, maxTokens, maxDuration)
	}
	if err := store.DB().QueryRowContext(ctx,
		`SELECT title, input_tokens, output_tokens, cached_input_tokens, last_failure_fingerprint, same_failure_streak, scope_check_json
		   FROM tasks WHERE task_id = 'GOLD-T01'`).
		Scan(&taskTitle, &input, &output, &cached, &fingerprint, &streak, &scopeCheck); err != nil {
		t.Fatalf("read migrated task: %v", err)
	}
	if taskTitle != "legacy task" || input != 0 || output != 0 || cached != 0 || fingerprint != "" || streak != 0 || scopeCheck != "" {
		t.Fatalf("unexpected migrated task values: title=%q input=%d output=%d cached=%d fingerprint=%q streak=%d scope=%q",
			taskTitle, input, output, cached, fingerprint, streak, scopeCheck)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close migrated store: %v", err)
	}

	// 二次打开：补列全部命中跳过，幂等且不破坏历史数据。
	store2, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open legacy second time: %v", err)
	}
	defer func() { _ = store2.Close() }()
	var legacyTaskCount int
	if err := store2.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE task_id = 'GOLD-T01'`).Scan(&legacyTaskCount); err != nil {
		t.Fatalf("read legacy task after reopen: %v", err)
	}
	if legacyTaskCount != 1 {
		t.Fatalf("legacy task count after reopen = %d, want 1", legacyTaskCount)
	}
}
