package db

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "taskhub.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func countRows(t *testing.T, store *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := store.DB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

func TestBackupToCreatesAtomicReadableBackup(t *testing.T) {
	store := openTestStore(t)
	if _, err := store.DB().Exec(
		`INSERT INTO groups (group_id, status, created_at, updated_at) VALUES ('G1','running',?,?)`,
		model.Now(), model.Now()); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "backups", "taskhub-backup.db")
	if err := store.BackupTo(context.Background(), dest); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("backup file must not be empty")
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("backup mode = %o, want 0600", mode)
	}
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(dest), ".taskhub-backup-*"))
	if err != nil {
		t.Fatalf("glob leftovers: %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("backup must not leave temp files: %v", leftovers)
	}
	backup, err := Open(dest)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer func() { _ = backup.Close() }()
	if got := countRows(t, backup, `SELECT COUNT(*) FROM groups WHERE group_id = 'G1'`); got != 1 {
		t.Fatalf("backup missing seeded group, count=%d", got)
	}
	// 源库保持可读。
	if got := countRows(t, store, `SELECT COUNT(*) FROM groups WHERE group_id = 'G1'`); got != 1 {
		t.Fatalf("live database damaged after backup, count=%d", got)
	}
}

func TestBackupToOverwritesExistingDestination(t *testing.T) {
	store := openTestStore(t)
	dest := filepath.Join(t.TempDir(), "existing.db")
	if err := os.WriteFile(dest, []byte("stale-junk"), 0o644); err != nil {
		t.Fatalf("seed stale dest: %v", err)
	}
	if err := store.BackupTo(context.Background(), dest); err != nil {
		t.Fatalf("BackupTo over existing: %v", err)
	}
	backup, err := Open(dest)
	if err != nil {
		t.Fatalf("backup should be a valid sqlite file: %v", err)
	}
	defer func() { _ = backup.Close() }()
	if _, err := backup.DB().Exec(`SELECT 1`); err != nil {
		t.Fatalf("backup not usable: %v", err)
	}
}

func TestBackupToRejectsInvalidDestination(t *testing.T) {
	store := openTestStore(t)
	if err := store.BackupTo(context.Background(), "  "); err == nil {
		t.Fatal("empty destination must be rejected")
	}
	if err := store.BackupTo(context.Background(), store.Path()); err == nil {
		t.Fatal("backup destination must not equal live database path")
	}
}

func TestPruneOldDataRespectsTerminalAndActiveRows(t *testing.T) {
	store := openTestStore(t)
	oldTime := model.FormatTime(time.Now().UTC().Add(-72 * time.Hour))
	recentTime := model.FormatTime(time.Now().UTC().Add(-1 * time.Hour))

	groups := map[string]string{
		"G-done":      "done",
		"G-active":    "running",
		"G-staged":    "staged",
		"G-abandoned": "abandoned",
	}
	for id, status := range groups {
		if _, err := store.DB().Exec(
			`INSERT INTO groups (group_id, status, created_at, updated_at) VALUES (?,?,?,?)`,
			id, status, oldTime, oldTime); err != nil {
			t.Fatalf("seed group %s: %v", id, err)
		}
	}

	type eventSeed struct {
		groupID   string
		eventType string
		createdAt string
	}
	events := []eventSeed{
		{"G-done", "ev-done-old", oldTime},
		{"G-abandoned", "ev-abandoned-old", oldTime},
		{"G-active", "ev-active-old", oldTime},
		{"G-staged", "ev-staged-old", oldTime},
		{"G-done", "ev-done-recent", recentTime},
		{"G-missing", "ev-missing-group-old", oldTime},
		{"", "ev-empty-group-old", oldTime},
	}
	for _, ev := range events {
		if _, err := store.DB().Exec(
			`INSERT INTO events (group_id, task_id, event_type, payload_json, actor_role, created_at)
			 VALUES (?, '', ?, '{}', 'test', ?)`,
			ev.groupID, ev.eventType, ev.createdAt); err != nil {
			t.Fatalf("seed event %s: %v", ev.eventType, err)
		}
	}

	type runSeed struct {
		id         string
		status     string
		startedAt  string
		finishedAt string
	}
	runs := []runSeed{
		{"hr_ok_old", "ok", oldTime, oldTime},
		{"hr_err_old", "error", oldTime, ""},
		{"hr_running_old", "running", oldTime, ""},
		{"hr_ok_recent", "ok", recentTime, recentTime},
		{"hr_needs_clarification_old", "needs_clarification", oldTime, oldTime},
	}
	for _, run := range runs {
		if _, err := store.DB().Exec(
			`INSERT INTO helper_runs (run_id, status, started_at, finished_at) VALUES (?,?,?,?)`,
			run.id, run.status, run.startedAt, run.finishedAt); err != nil {
			t.Fatalf("seed helper run %s: %v", run.id, err)
		}
	}

	opts := PruneOptions{OlderThan: 24 * time.Hour, DryRun: true}
	dry, err := store.PruneOldData(context.Background(), opts)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !dry.DryRun || dry.Cutoff == "" {
		t.Fatalf("dry run report incomplete: %+v", dry)
	}
	if dry.DeletedEvents != 4 {
		t.Fatalf("dry run events want 4, got %d", dry.DeletedEvents)
	}
	if dry.DeletedHelperRuns != 3 {
		t.Fatalf("dry run helper runs want 3, got %d", dry.DeletedHelperRuns)
	}
	if dry.Checkpointed {
		t.Fatal("dry run must not checkpoint")
	}
	if got := countRows(t, store, `SELECT COUNT(*) FROM events`); got != len(events) {
		t.Fatalf("dry run must not delete events, count=%d", got)
	}
	if got := countRows(t, store, `SELECT COUNT(*) FROM helper_runs`); got != len(runs) {
		t.Fatalf("dry run must not delete helper runs, count=%d", got)
	}

	report, err := store.PruneOldData(context.Background(), PruneOptions{OlderThan: 24 * time.Hour})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if report.DryRun || report.DeletedEvents != 4 || report.DeletedHelperRuns != 3 {
		t.Fatalf("unexpected prune report: %+v", report)
	}
	if !report.Checkpointed {
		t.Fatal("deleting rows must trigger WAL checkpoint")
	}
	// 活跃组（running/staged）、近期数据与活跃 helper run 必须保留。
	for _, kept := range []string{"ev-active-old", "ev-staged-old", "ev-done-recent"} {
		if n := countRows(t, store, `SELECT COUNT(*) FROM events WHERE event_type = ?`, kept); n != 1 {
			t.Fatalf("event %s must be kept, count=%d", kept, n)
		}
	}
	for _, deleted := range []string{"ev-done-old", "ev-abandoned-old", "ev-missing-group-old", "ev-empty-group-old"} {
		if n := countRows(t, store, `SELECT COUNT(*) FROM events WHERE event_type = ?`, deleted); n != 0 {
			t.Fatalf("event %s should be deleted, count=%d", deleted, n)
		}
	}
	for _, kept := range []string{"hr_running_old", "hr_ok_recent"} {
		if n := countRows(t, store, `SELECT COUNT(*) FROM helper_runs WHERE run_id = ?`, kept); n != 1 {
			t.Fatalf("helper run %s must be kept, count=%d", kept, n)
		}
	}
	for _, deleted := range []string{"hr_ok_old", "hr_err_old", "hr_needs_clarification_old"} {
		if n := countRows(t, store, `SELECT COUNT(*) FROM helper_runs WHERE run_id = ?`, deleted); n != 0 {
			t.Fatalf("helper run %s should be deleted, count=%d", deleted, n)
		}
	}
}

func TestPruneOldDataNoRowsDoesNotFail(t *testing.T) {
	store := openTestStore(t)
	report, err := store.PruneOldData(context.Background(), PruneOptions{OlderThan: time.Hour})
	if err != nil {
		t.Fatalf("prune empty store: %v", err)
	}
	if report.DeletedEvents != 0 || report.DeletedHelperRuns != 0 || report.Checkpointed {
		t.Fatalf("empty prune report unexpected: %+v", report)
	}
	if _, err := store.PruneOldData(context.Background(), PruneOptions{OlderThan: 0}); err == nil {
		t.Fatal("non-positive OlderThan must be rejected")
	}
}
