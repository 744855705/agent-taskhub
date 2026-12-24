package db_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// legacyV10DDL 是 v1.0 的建表语句快照：groups 无 dispatch_mode，tasks 无 v1.1 三列，
// 也没有 task_issues 表。用它建出的库等价于线上已有的旧 taskhub.db。
var legacyV10DDL = []string{
	`CREATE TABLE groups (
		group_id TEXT PRIMARY KEY,
		repo_path TEXT NOT NULL DEFAULT '',
		base_commit TEXT NOT NULL DEFAULT '',
		integration_branch TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE tasks (
		task_id TEXT PRIMARY KEY,
		group_id TEXT NOT NULL,
		title TEXT NOT NULL DEFAULT '',
		task_dir TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT '',
		worktree_path TEXT NOT NULL DEFAULT '',
		branch_name TEXT NOT NULL DEFAULT '',
		executor TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '',
		plan_rev INTEGER NOT NULL DEFAULT 0,
		approval_id TEXT NOT NULL DEFAULT '',
		approved_scope_json TEXT NOT NULL DEFAULT '',
		patch_path TEXT NOT NULL DEFAULT '',
		delivery_report_path TEXT NOT NULL DEFAULT '',
		reject_count INTEGER NOT NULL DEFAULT 0,
		rework_count INTEGER NOT NULL DEFAULT 0,
		max_rejects INTEGER NOT NULL DEFAULT 0,
		max_reworks INTEGER NOT NULL DEFAULT 0,
		last_seq INTEGER NOT NULL DEFAULT 0,
		escalation_reason TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT ''
	)`,
	`INSERT INTO groups (group_id, repo_path, base_commit, title, status, created_at, updated_at)
	 VALUES ('G001', '/tmp/legacy', 'abc1234', 'Legacy', 'running',
	         '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
	`INSERT INTO tasks (task_id, group_id, title, task_dir, status, last_seq, created_at, updated_at)
	 VALUES ('G001-T01', 'G001', 'Old Task', '.tasks/G001/T01', 'ready', 7,
	         '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
}

// seedLegacyDB 在临时目录建一个 v1.0 旧库并返回其路径。
func seedLegacyDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	for _, stmt := range legacyV10DDL {
		if _, err := raw.Exec(stmt); err != nil {
			_ = raw.Close()
			t.Fatalf("seed legacy ddl: %v (statement: %s)", err, stmt)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw sqlite: %v", err)
	}
	return dbPath
}

// TestLegacyV10MigrationIsIdempotent 旧库打开必须自动补列、补表，且重复打开多次不报错。
func TestLegacyV10MigrationIsIdempotent(t *testing.T) {
	dbPath := seedLegacyDB(t)
	for round := 1; round <= 3; round++ {
		store, err := db.Open(dbPath)
		if err != nil {
			t.Fatalf("db.Open round %d on legacy v1.0 db: %v", round, err)
		}
		// 每个新列都必须存在且带默认值
		var dispatchMode string
		if err := store.DB().QueryRow(
			`SELECT dispatch_mode FROM groups WHERE group_id = 'G001'`).Scan(&dispatchMode); err != nil {
			_ = store.Close()
			t.Fatalf("round %d: read dispatch_mode: %v", round, err)
		}
		if dispatchMode != model.DispatchGated {
			_ = store.Close()
			t.Fatalf("round %d: legacy group dispatch_mode = %q, want %q", round, dispatchMode, model.DispatchGated)
		}
		var (
			effectiveBase string
			mergeCommit   string
			reportRev     int
			lastSeq       int64
		)
		if err := store.DB().QueryRow(
			`SELECT effective_base_commit, merge_commit, report_rev, last_seq FROM tasks WHERE task_id = 'G001-T01'`).
			Scan(&effectiveBase, &mergeCommit, &reportRev, &lastSeq); err != nil {
			_ = store.Close()
			t.Fatalf("round %d: read v1.1 task columns: %v", round, err)
		}
		if effectiveBase != "" || mergeCommit != "" || reportRev != 0 || lastSeq != 7 {
			_ = store.Close()
			t.Fatalf("round %d: legacy row mutated: base=%q merge=%q rev=%d seq=%d",
				round, effectiveBase, mergeCommit, reportRev, lastSeq)
		}
		if _, err := store.ListIssues(context.Background(), "G001-T01", ""); err != nil {
			_ = store.Close()
			t.Fatalf("round %d: task_issues table missing after migration: %v", round, err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("round %d: close: %v", round, err)
		}
	}
}

// seedTask 直接写入一条组与任务行，满足 task_issues 的外键约束。
func seedTask(t *testing.T, store *db.Store, groupID, taskID string) {
	t.Helper()
	if _, err := store.DB().Exec(
		`INSERT INTO groups (group_id, repo_path, base_commit, title, status, created_at, updated_at)
		 VALUES (?, '/repo', 'abc1234', 'seed', 'running', '', '')`, groupID); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if _, err := store.DB().Exec(
		`INSERT INTO tasks (task_id, group_id, title, task_dir, status, created_at, updated_at)
		 VALUES (?, ?, 'seed', '.tasks/seed', 'in_progress', '', '')`, taskID, groupID); err != nil {
		t.Fatalf("seed task: %v", err)
	}
}

// TestIssueLedgerCRUDAndOrdering 问题账本读写、状态过滤与 issue_id 升序。
func TestIssueLedgerCRUDAndOrdering(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	seedTask(t, store, "G001", "G001-T01")

	// 空任务返回非 nil 空切片，而不是 nil
	empty, err := store.ListIssues(ctx, "G001-T01", "")
	if err != nil {
		t.Fatalf("ListIssues empty: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}

	// 逆序插入，验证按 issue_id ASC 而非插入序返回
	for _, id := range []string{"ISS-03", "ISS-01", "ISS-02"} {
		status := model.IssueOpen
		if id == "ISS-03" {
			status = model.IssueResolved
		}
		if err := store.UpsertIssue(ctx, model.TaskIssue{
			IssueID: id, TaskID: "G001-T01", GroupID: "G001",
			Source: model.IssueSourceArchitect, Severity: model.SeveritySuggestion,
			Location: "core/a.go:1", Summary: "s" + id, Status: status,
		}); err != nil {
			t.Fatalf("UpsertIssue %s: %v", id, err)
		}
	}
	all, err := store.ListIssues(ctx, "G001-T01", "")
	if err != nil {
		t.Fatalf("ListIssues all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 issues, got %d", len(all))
	}
	for i, want := range []string{"ISS-01", "ISS-02", "ISS-03"} {
		if all[i].IssueID != want {
			t.Fatalf("issue order at %d = %q, want %q", i, all[i].IssueID, want)
		}
		if all[i].CreatedAt == "" || all[i].UpdatedAt == "" {
			t.Fatalf("issue %s must have auto-filled timestamps: %+v", want, all[i])
		}
	}

	// 状态过滤只命中 open
	openIssues, err := store.ListIssues(ctx, "G001-T01", model.IssueOpen)
	if err != nil {
		t.Fatalf("ListIssues open: %v", err)
	}
	if len(openIssues) != 2 {
		t.Fatalf("expected 2 open issues, got %d", len(openIssues))
	}

	// Upsert 同一主键应覆盖可变字段而不新增行
	if err := store.UpsertIssue(ctx, model.TaskIssue{
		IssueID: "ISS-01", TaskID: "G001-T01", GroupID: "G001",
		Source: model.IssueSourceExecutor, Severity: model.SeverityBlocker,
		Location: "core/a.go:42", Summary: "updated", Status: model.IssueResolved, Resolution: "fixed",
	}); err != nil {
		t.Fatalf("UpsertIssue update: %v", err)
	}
	got, err := store.GetIssue(ctx, "G001-T01", "ISS-01")
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if got.Summary != "updated" || got.Status != model.IssueResolved || got.Resolution != "fixed" {
		t.Fatalf("upsert did not overwrite: %+v", got)
	}
	after, err := store.ListIssues(ctx, "G001-T01", "")
	if err != nil || len(after) != 3 {
		t.Fatalf("upsert must not insert new row: len=%d err=%v", len(after), err)
	}
}

// TestGetIssueNotFound 不存在的问题必须返回 ErrNotFound 而不是空结构体。
func TestGetIssueNotFound(t *testing.T) {
	store := openStore(t)
	if _, err := store.GetIssue(context.Background(), "G001-T01", "ISS-99"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

// TestUpsertIssueRejectsEmptyKeys 主键缺失属于调用方错误，必须显式拒绝。
func TestUpsertIssueRejectsEmptyKeys(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	if err := store.UpsertIssue(ctx, model.TaskIssue{TaskID: "G001-T01"}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("empty issue id must be rejected, got %v", err)
	}
	if err := store.UpsertIssue(ctx, model.TaskIssue{IssueID: "ISS-01"}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("empty task id must be rejected, got %v", err)
	}
}
