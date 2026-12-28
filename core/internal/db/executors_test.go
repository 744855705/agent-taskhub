package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// TestV20LegacyMigrationAndExecutorsIdempotent 覆盖 v1.0 旧库补列与 executors 表幂等迁移。
func TestV20LegacyMigrationAndExecutorsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "taskhub.db")
	raw, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	legacyStatements := []string{
		"CREATE TABLE groups (group_id TEXT PRIMARY KEY, repo_path TEXT NOT NULL DEFAULT '', base_commit TEXT NOT NULL DEFAULT '', integration_branch TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '')",
		"CREATE TABLE tasks (task_id TEXT PRIMARY KEY, group_id TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', task_dir TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', worktree_path TEXT NOT NULL DEFAULT '', branch_name TEXT NOT NULL DEFAULT '', executor TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', plan_rev INTEGER NOT NULL DEFAULT 0, approval_id TEXT NOT NULL DEFAULT '', approved_scope_json TEXT NOT NULL DEFAULT '', patch_path TEXT NOT NULL DEFAULT '', delivery_report_path TEXT NOT NULL DEFAULT '', reject_count INTEGER NOT NULL DEFAULT 0, rework_count INTEGER NOT NULL DEFAULT 0, max_rejects INTEGER NOT NULL DEFAULT 0, max_reworks INTEGER NOT NULL DEFAULT 0, last_seq INTEGER NOT NULL DEFAULT 0, escalation_reason TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '')",
		"INSERT INTO groups (group_id, repo_path, base_commit, integration_branch, title, status, created_at, updated_at) VALUES ('GOLD', '/tmp/repo', 'abc123', 'taskhub/GOLD', 'Legacy', 'staged', 't0', 't0')",
		"INSERT INTO tasks (task_id, group_id, title, task_dir, status, created_at, updated_at) VALUES ('GOLD-T01', 'GOLD', 'Legacy Task', '.tasks/GOLD/GOLD-T01', 'ready', 't0', 't0')",
	}
	for _, stmt := range legacyStatements {
		if _, err := raw.Exec(stmt); err != nil {
			_ = raw.Close()
			t.Fatalf("prepare legacy db: %v", err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw sqlite: %v", err)
	}

	store, err := Open(path)
	if err != nil {
		t.Fatalf("open store on legacy db: %v", err)
	}
	ctx := context.Background()
	var owner, defaultExecutor string
	if err := store.DB().QueryRowContext(ctx,
		"SELECT owner_architect, default_executor FROM groups WHERE group_id = 'GOLD'").Scan(&owner, &defaultExecutor); err != nil {
		t.Fatalf("read migrated group columns: %v", err)
	}
	if owner != "" || defaultExecutor != "" {
		t.Fatalf("legacy group must get empty v2 columns, got owner=%q default=%q", owner, defaultExecutor)
	}
	var title, target string
	if err := store.DB().QueryRowContext(ctx,
		"SELECT title, target_executor FROM tasks WHERE task_id = 'GOLD-T01'").Scan(&title, &target); err != nil {
		t.Fatalf("read migrated task columns: %v", err)
	}
	if title != "Legacy Task" || target != "" {
		t.Fatalf("legacy task lost data: title=%q target=%q", title, target)
	}
	if list, err := store.ListExecutors(ctx, false); err != nil || len(list) != 0 {
		t.Fatalf("executors table after migration: list=%v err=%v", list, err)
	}
	// 关闭重开必须仍然幂等，既有行不得被改写。
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatalf("reopen migrated db: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.DB().QueryRowContext(ctx,
		"SELECT title, target_executor FROM tasks WHERE task_id = 'GOLD-T01'").Scan(&title, &target); err != nil {
		t.Fatalf("re-read after second migration: %v", err)
	}
	if title != "Legacy Task" || target != "" {
		t.Fatalf("second migration changed legacy data: title=%q target=%q", title, target)
	}
}

// TestV20ExecutorPersistenceHeartbeatAndActiveTasks 覆盖执行器持久化、心跳、离线与活跃任务计数。
func TestV20ExecutorPersistenceHeartbeatAndActiveTasks(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "taskhub.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	record, err := store.UpsertExecutor(ctx, model.ExecutorRecord{
		ExecutorID:  "dsh-web",
		DisplayName: "DSH Web",
		Kind:        "dsh",
		Capabilities: model.ExecutorCapabilities{
			AutoSession: true, Steer: true, Interrupt: true, QuestionModal: true,
		},
		Status: model.ExecutorStatusOnline,
	})
	if err != nil {
		t.Fatalf("upsert executor: %v", err)
	}
	if record.ExecutorID != "dsh-web" || record.Status != model.ExecutorStatusOnline ||
		!record.Capabilities.AutoSession || !record.Capabilities.QuestionModal {
		t.Fatalf("unexpected executor record: %+v", record)
	}
	if record.CreatedAt == "" || record.LastSeenAt == "" {
		t.Fatalf("executor timestamps must be populated: %+v", record)
	}

	if _, err := store.UpsertExecutor(ctx, model.ExecutorRecord{ExecutorID: "  ", Kind: "x"}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("empty executor id must fail with ErrInvalidTransition, got %v", err)
	}
	if _, err := store.GetExecutor(ctx, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing executor get must return ErrNotFound, got %v", err)
	}
	if _, err := store.HeartbeatExecutor(ctx, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing executor heartbeat must return ErrNotFound, got %v", err)
	}

	if _, err := store.UpsertExecutor(ctx, model.ExecutorRecord{
		ExecutorID: "codex", DisplayName: "Codex", Kind: "codex", Status: model.ExecutorStatusOffline,
	}); err != nil {
		t.Fatalf("upsert codex: %v", err)
	}
	if _, err := store.DB().ExecContext(ctx,
		"INSERT INTO groups (group_id, repo_path, base_commit, integration_branch, title, status, dispatch_mode, owner_architect, default_executor) VALUES ('GT', '/tmp/r', 'abc', 'taskhub/GT', 'Active', 'running', 'gated', '', 'dsh-web')"); err != nil {
		t.Fatalf("insert test group: %v", err)
	}
	taskRows := []struct {
		id, status, target, executor string
	}{
		{"GT-01", "ready", "dsh-web", ""},
		{"GT-02", "in_progress", "codex", "dsh-web"},
		{"GT-03", "done", "dsh-web", ""},
		{"GT-04", "staged", "dsh-web", ""},
		{"GT-05", "blocked", "dsh-web", ""},
		{"GT-06", "cancelled", "dsh-web", "dsh-web"},
		{"GT-07", "pending_verify", "", "dsh-web"},
		{"GT-08", "escalated", "dsh-web", ""},
	}
	for _, row := range taskRows {
		if _, err := store.DB().ExecContext(ctx,
			"INSERT INTO tasks (task_id, group_id, status, target_executor, executor) VALUES (?, 'GT', ?, ?, ?)",
			row.id, row.status, row.target, row.executor); err != nil {
			t.Fatalf("insert test task %s: %v", row.id, err)
		}
	}

	records, err := store.ListExecutors(ctx, false)
	if err != nil {
		t.Fatalf("list executors: %v", err)
	}
	counts := map[string]int{}
	statuses := map[string]string{}
	for _, rec := range records {
		counts[rec.ExecutorID] = rec.ActiveTasks
		statuses[rec.ExecutorID] = rec.Status
	}
	if counts["dsh-web"] != 4 {
		t.Fatalf("dsh-web active_tasks = %d want 4 (ready + in_progress + pending_verify + escalated)", counts["dsh-web"])
	}
	if counts["codex"] != 1 {
		t.Fatalf("codex active_tasks = %d want 1", counts["codex"])
	}
	if statuses["codex"] != model.ExecutorStatusOffline {
		t.Fatalf("codex initial status = %q want offline", statuses["codex"])
	}

	online, err := store.ListExecutors(ctx, true)
	if err != nil {
		t.Fatalf("list online executors: %v", err)
	}
	if len(online) != 1 || online[0].ExecutorID != "dsh-web" {
		t.Fatalf("online executors = %+v want only dsh-web", online)
	}
	if _, err := store.HeartbeatExecutor(ctx, "codex"); err != nil {
		t.Fatalf("heartbeat codex: %v", err)
	}
	if err := store.MarkExecutorOffline(ctx, "dsh-web"); err != nil {
		t.Fatalf("mark dsh-web offline: %v", err)
	}
	if err := store.MarkExecutorOffline(ctx, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing executor offline must return ErrNotFound, got %v", err)
	}
	online, err = store.ListExecutors(ctx, true)
	if err != nil {
		t.Fatalf("list online after heartbeat/offline: %v", err)
	}
	if len(online) != 1 || online[0].ExecutorID != "codex" || online[0].Status != model.ExecutorStatusOnline {
		t.Fatalf("online executors after transition = %+v want only online codex", online)
	}
}

// TestV20ExecutorProfilePersistenceAndIsolation 覆盖 profile 落库、更新与其他 executor 隔离。
func TestV20ExecutorProfilePersistenceAndIsolation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "taskhub.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	web, err := store.UpsertExecutor(ctx, model.ExecutorRecord{
		ExecutorID:  "dsh-web",
		DisplayName: "DSH Web",
		Kind:        "dsh",
		Profile:     "web",
		Models:      []model.ExecutorModelInfo{{ID: "model-web", Provider: "p-web"}},
		Status:      model.ExecutorStatusOnline,
	})
	if err != nil {
		t.Fatalf("upsert dsh-web: %v", err)
	}
	if web.Profile != "web" {
		t.Fatalf("dsh-web profile = %q want web", web.Profile)
	}
	if _, err := store.UpsertExecutor(ctx, model.ExecutorRecord{
		ExecutorID:  "dsh-desktop",
		DisplayName: "DSH Desktop",
		Kind:        "dsh",
		Profile:     "desktop",
		Models:      []model.ExecutorModelInfo{{ID: "model-desk", Provider: "p-desk"}},
		Status:      model.ExecutorStatusOnline,
	}); err != nil {
		t.Fatalf("upsert dsh-desktop: %v", err)
	}

	records, err := store.ListExecutors(ctx, false)
	if err != nil {
		t.Fatalf("list executors: %v", err)
	}
	byID := map[string]model.ExecutorRecord{}
	for _, rec := range records {
		byID[rec.ExecutorID] = rec
	}
	if byID["dsh-web"].Profile != "web" || byID["dsh-desktop"].Profile != "desktop" {
		t.Fatalf("listed profiles = web:%q desktop:%q", byID["dsh-web"].Profile, byID["dsh-desktop"].Profile)
	}

	if _, err := store.UpsertExecutor(ctx, model.ExecutorRecord{
		ExecutorID:  "dsh-web",
		DisplayName: "DSH Web",
		Kind:        "dsh",
		Profile:     "web-v2",
		Models:      []model.ExecutorModelInfo{{ID: "model-web-v2", Provider: "p-web"}},
		Status:      model.ExecutorStatusOnline,
	}); err != nil {
		t.Fatalf("re-upsert dsh-web: %v", err)
	}
	webRecord, err := store.GetExecutor(ctx, "dsh-web")
	if err != nil {
		t.Fatalf("get dsh-web: %v", err)
	}
	if webRecord.Profile != "web-v2" || len(webRecord.Models) != 1 || webRecord.Models[0].ID != "model-web-v2" {
		t.Fatalf("dsh-web after update = %+v", webRecord)
	}
	desktopRecord, err := store.GetExecutor(ctx, "dsh-desktop")
	if err != nil {
		t.Fatalf("get dsh-desktop: %v", err)
	}
	if desktopRecord.Profile != "desktop" || len(desktopRecord.Models) != 1 || desktopRecord.Models[0].ID != "model-desk" {
		t.Fatalf("dsh-desktop must remain intact, got %+v", desktopRecord)
	}
}

// TestV20LegacyExecutorsProfileColumnMigrationIdempotent 覆盖旧 executors 表缺 profile 列时的幂等补列与数据保留。
func TestV20LegacyExecutorsProfileColumnMigrationIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "taskhub.db")
	raw, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	legacyStatements := []string{
		`CREATE TABLE executors (
			executor_id TEXT PRIMARY KEY,
			display_name TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT '',
			auto_session INTEGER NOT NULL DEFAULT 0,
			steer INTEGER NOT NULL DEFAULT 0,
			interrupt INTEGER NOT NULL DEFAULT 0,
			question_modal INTEGER NOT NULL DEFAULT 0,
			helper INTEGER NOT NULL DEFAULT 0,
			models_json TEXT NOT NULL DEFAULT '[]',
			status TEXT NOT NULL DEFAULT 'offline',
			last_seen_at TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT ''
		)`,
		"INSERT INTO executors (executor_id, display_name, kind, status, created_at, updated_at) VALUES ('dsh-legacy', 'Legacy', 'dsh', 'offline', 't0', 't0')",
	}
	for _, stmt := range legacyStatements {
		if _, err := raw.Exec(stmt); err != nil {
			_ = raw.Close()
			t.Fatalf("prepare legacy executors table: %v", err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw sqlite: %v", err)
	}

	store, err := Open(path)
	if err != nil {
		t.Fatalf("open store on legacy executors table: %v", err)
	}
	ctx := context.Background()
	legacy, err := store.GetExecutor(ctx, "dsh-legacy")
	if err != nil {
		t.Fatalf("get migrated legacy executor: %v", err)
	}
	if legacy.Profile != "" || legacy.DisplayName != "Legacy" || legacy.Kind != "dsh" {
		t.Fatalf("legacy executor after migration = %+v", legacy)
	}
	if _, err := store.UpsertExecutor(ctx, model.ExecutorRecord{
		ExecutorID: "dsh-web", DisplayName: "DSH Web", Kind: "dsh", Profile: "web",
		Status: model.ExecutorStatusOnline,
	}); err != nil {
		t.Fatalf("upsert dsh-web after migration: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	store, err = Open(path)
	if err != nil {
		t.Fatalf("reopen migrated db: %v", err)
	}
	defer func() { _ = store.Close() }()
	legacy, err = store.GetExecutor(ctx, "dsh-legacy")
	if err != nil {
		t.Fatalf("re-read legacy executor: %v", err)
	}
	if legacy.Profile != "" || legacy.DisplayName != "Legacy" {
		t.Fatalf("second migration changed legacy executor: %+v", legacy)
	}
	web, err := store.GetExecutor(ctx, "dsh-web")
	if err != nil {
		t.Fatalf("re-read dsh-web: %v", err)
	}
	if web.Profile != "web" {
		t.Fatalf("second migration lost profile: %+v", web)
	}
}
