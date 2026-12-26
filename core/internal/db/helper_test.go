package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// TestHelperRouteAndRunPersistence 覆盖 helper_routes / helper_runs 的读写、原子认领与过滤。
func TestHelperRouteAndRunPersistence(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "taskhub.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	route, err := store.UpsertHelperRoute(ctx, model.HelperRoute{
		ArchitectID:     "Arch-A",
		ExecutorID:      "dsh",
		ModelID:         "flash",
		Provider:        "google",
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatalf("upsert route: %v", err)
	}
	if route.ArchitectID != "Arch-A" || route.UpdatedAt == "" {
		t.Fatalf("unexpected route: %+v", route)
	}
	if _, err := store.UpsertHelperRoute(ctx, model.HelperRoute{ArchitectID: ""}); err == nil {
		t.Fatal("empty architect_id must be rejected")
	}
	got, err := store.GetHelperRoute(ctx, "Arch-A")
	if err != nil || got.ExecutorID != "dsh" || got.ReasoningEffort != "low" {
		t.Fatalf("get route: %+v err=%v", got, err)
	}
	if _, err := store.GetHelperRoute(ctx, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing route should be ErrNotFound, got %v", err)
	}
	if _, err := store.UpsertHelperRoute(ctx, model.HelperRoute{
		ArchitectID: "Arch-A", ExecutorID: "other", ModelID: "m2", ReasoningEffort: "high",
	}); err != nil {
		t.Fatalf("update route: %v", err)
	}
	routes, err := store.ListHelperRoutes(ctx)
	if err != nil || len(routes) != 1 || routes[0].ExecutorID != "other" {
		t.Fatalf("list routes: %+v err=%v", routes, err)
	}

	record := model.HelperRunRecord{
		RunID:           "hr_test_1",
		ArchitectID:     "arch-a",
		ExecutorID:      "dsh",
		ModelID:         "flash",
		Provider:        "google",
		ReasoningEffort: "low",
		Kind:            model.HelperKindInspect,
		ExecMode:        model.HelperExecModeReadonly,
		RepoPath:        "/tmp/repo",
		GroupID:         "G1",
		TaskID:          "G1-T01",
		PromptExcerpt:   "check",
		Status:          model.HelperStatusPendingClaim,
		StartedAt:       "2026-12-26T10:00:00Z",
	}
	created, err := store.CreateHelperRun(ctx, record)
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if created.Status != model.HelperStatusPendingClaim || created.StartedAt == "" {
		t.Fatalf("unexpected created: %+v", created)
	}
	if _, err := store.CreateHelperRun(ctx, model.HelperRunRecord{RunID: "hr_test_1"}); err == nil {
		t.Fatal("duplicate run_id must be rejected")
	}

	// 坏样本：非目标执行器不得抢走运行记录。
	if _, err := store.ClaimHelperRun(ctx, "hr_test_1", "inst-x", "other"); !errors.Is(err, model.ErrAlreadyClaimed) {
		t.Fatalf("wrong executor claim must be ErrAlreadyClaimed, got %v", err)
	}
	if _, err := store.ClaimHelperRun(ctx, "hr_missing", "inst-1", "dsh"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing run claim must be ErrNotFound, got %v", err)
	}
	claimed, err := store.ClaimHelperRun(ctx, "hr_test_1", "inst-1", "dsh")
	if err != nil {
		t.Fatalf("claim run: %v", err)
	}
	if claimed.Status != model.HelperStatusRunning || claimed.ClaimedBy != "inst-1" {
		t.Fatalf("unexpected claimed: %+v", claimed)
	}
	// 坏样本：重复认领必须 0 行影响并返回 ErrAlreadyClaimed。
	if _, err := store.ClaimHelperRun(ctx, "hr_test_1", "inst-2", "dsh"); !errors.Is(err, model.ErrAlreadyClaimed) {
		t.Fatalf("second claim must be ErrAlreadyClaimed, got %v", err)
	}

	updated, err := store.UpdateHelperRunResult(ctx, model.HelperRunRecord{
		RunID:            "hr_test_1",
		Status:           model.HelperStatusOk,
		AccessedFilesCnt: 2,
		CommandsCnt:      1,
		WorkspaceMutated: true,
		ArtifactRelDir:   ".tasks/_helper/runs/hr_test_1",
		ResultRelPath:    ".tasks/_helper/runs/hr_test_1/result.md",
		FinishedAt:       "2026-12-26T10:00:05Z",
		ElapsedMs:        5000,
		InputTokens:      12,
		OutputTokens:     34,
	})
	if err != nil {
		t.Fatalf("update result: %v", err)
	}
	if updated.Status != model.HelperStatusOk || !updated.WorkspaceMutated || updated.AccessedFilesCnt != 2 || updated.InputTokens != 12 {
		t.Fatalf("unexpected updated: %+v", updated)
	}
	if _, err := store.UpdateHelperRunResult(ctx, model.HelperRunRecord{RunID: "hr_missing", Status: model.HelperStatusOk}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("update missing must be ErrNotFound, got %v", err)
	}

	if _, err := store.CreateHelperRun(ctx, model.HelperRunRecord{
		RunID: "hr_test_2", ArchitectID: "arch-a", ExecutorID: "dsh", Kind: model.HelperKindTest,
		RepoPath: "/tmp/repo", GroupID: "G1", TaskID: "G1-T02", Status: model.HelperStatusPendingClaim,
		StartedAt: "2026-12-26T10:01:00Z",
	}); err != nil {
		t.Fatalf("create second run: %v", err)
	}
	runs, err := store.ListHelperRuns(ctx, model.HelperRunFilter{RepoPath: "/tmp/repo", Kind: model.HelperKindTest})
	if err != nil || len(runs) != 1 || runs[0].RunID != "hr_test_2" {
		t.Fatalf("list filter kind: %+v err=%v", runs, err)
	}
	runs, err = store.ListHelperRuns(ctx, model.HelperRunFilter{GroupID: "G1", TaskID: "G1-T01", Status: model.HelperStatusOk})
	if err != nil || len(runs) != 1 || runs[0].RunID != "hr_test_1" {
		t.Fatalf("list filter group/task/status: %+v err=%v", runs, err)
	}
	runs, err = store.ListHelperRuns(ctx, model.HelperRunFilter{Limit: 1})
	if err != nil || len(runs) != 1 || runs[0].RunID != "hr_test_2" {
		t.Fatalf("list limit should return newest first: %+v err=%v", runs, err)
	}
}

// TestExecutorsHelperCapabilityMigration 覆盖旧库 executors 表补 helper 列并读写该能力位。
func TestExecutorsHelperCapabilityMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "taskhub.db")
	raw, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	legacy := `CREATE TABLE executors (
		executor_id    TEXT PRIMARY KEY,
		display_name   TEXT NOT NULL DEFAULT '',
		kind           TEXT NOT NULL DEFAULT '',
		auto_session   INTEGER NOT NULL DEFAULT 0,
		steer          INTEGER NOT NULL DEFAULT 0,
		interrupt      INTEGER NOT NULL DEFAULT 0,
		question_modal INTEGER NOT NULL DEFAULT 0,
		models_json    TEXT NOT NULL DEFAULT '[]',
		status         TEXT NOT NULL DEFAULT 'offline',
		last_seen_at   TEXT NOT NULL DEFAULT '',
		created_at     TEXT NOT NULL DEFAULT '',
		updated_at     TEXT NOT NULL DEFAULT ''
	)`
	if _, err := raw.Exec(legacy); err != nil {
		_ = raw.Close()
		t.Fatalf("create legacy executors: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO executors (executor_id, display_name, kind, status, created_at, updated_at)
		VALUES ('legacy', 'Legacy', 'dsh', 'online', 't0', 't0')`); err != nil {
		_ = raw.Close()
		t.Fatalf("insert legacy executor: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	store, err := Open(path)
	if err != nil {
		t.Fatalf("reopen migrated store: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	rec, err := store.GetExecutor(ctx, "legacy")
	if err != nil {
		t.Fatalf("get migrated executor: %v", err)
	}
	if rec.Capabilities.Helper {
		t.Fatal("legacy executor must default helper=false")
	}
	rec.Capabilities.Helper = true
	if _, err := store.UpsertExecutor(ctx, *rec); err != nil {
		t.Fatalf("upsert helper capability: %v", err)
	}
	reloaded, err := store.GetExecutor(ctx, "legacy")
	if err != nil || !reloaded.Capabilities.Helper {
		t.Fatalf("helper capability not persisted: %+v err=%v", reloaded, err)
	}
	// 重开必须幂等且保留 helper 值。
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = store.Close() }()
	reloaded, err = store.GetExecutor(ctx, "legacy")
	if err != nil || !reloaded.Capabilities.Helper {
		t.Fatalf("helper capability lost after reopen: %+v err=%v", reloaded, err)
	}
}
