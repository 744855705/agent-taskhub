package dag

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

func openV13Engine(t *testing.T) *Engine {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "taskhub.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return NewEngine(store)
}

func TestNextGroupIDForDateFormatAndCompatibility(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.Local)
	day2 := time.Date(2026, 12, 26, 9, 0, 0, 0, time.Local)

	if got := nextGroupIDForDate([]string{"G001", "G002", "G261224-009"}, day1); got != "G261225-001" {
		t.Fatalf("first dated group = %q, want G261225-001", got)
	}
	if got := nextGroupIDForDate([]string{"G001", "G261225-001", "G261225-007"}, day1); got != "G261225-008" {
		t.Fatalf("incremented dated group = %q, want G261225-008", got)
	}
	if got := nextGroupIDForDate([]string{"G261225-001", "G261225-999"}, day1); got != "G261225-1000" {
		t.Fatalf("overflow 4-digit group = %q, want G261225-1000", got)
	}
	if got := nextGroupIDForDate([]string{"G261225-001", "G261225-008"}, day2); got != "G261226-001" {
		t.Fatalf("next day group = %q, want G261226-001", got)
	}
}

func TestGroupNotesManifestStartBaseAndDeleteStaged(t *testing.T) {
	ctx := context.Background()
	eng := openV13Engine(t)

	group, _, err := eng.CreateGroup(ctx, CreateGroupInput{
		RepoPath:     "/repo",
		BaseCommit:   "aaa1111",
		Title:        "Immutable Title",
		Notes:        "initial note",
		ManifestPath: ".tasks/G261225-001-demo/MANIFEST.md",
		Tasks: []CreateTaskInput{
			{TaskID: "T01", Title: "First", TaskDir: ".tasks/demo/T01"},
		},
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if len(group.GroupID) < 11 || group.GroupID[0] != 'G' || group.GroupID[7] != '-' {
		t.Fatalf("expected G<YYMMDD>-<NNN> auto id, got %q", group.GroupID)
	}
	if group.Notes != "initial note" || group.ManifestPath != ".tasks/G261225-001-demo/MANIFEST.md" {
		t.Fatalf("notes/manifest not persisted: %+v", group)
	}

	updated, err := eng.UpdateGroupNotes(ctx, group.GroupID, "updated human note")
	if err != nil {
		t.Fatalf("UpdateGroupNotes: %v", err)
	}
	if updated.Notes != "updated human note" || updated.Title != "Immutable Title" {
		t.Fatalf("unexpected group after notes update: %+v", updated)
	}

	if _, err := eng.StartGroupWithBase(ctx, group.GroupID, "bbb2222"); err != nil {
		t.Fatalf("StartGroupWithBase: %v", err)
	}
	running, err := eng.GetGroup(ctx, group.GroupID)
	if err != nil {
		t.Fatalf("GetGroup: %v", err)
	}
	if running.BaseCommit != "bbb2222" || running.Status != model.GroupRunning {
		t.Fatalf("expected running group with base bbb2222, got %+v", running)
	}

	if err := eng.DeleteStagedGroup(ctx, group.GroupID); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("DeleteStagedGroup on running group err = %v, want ErrInvalidTransition", err)
	}

	staged, _, err := eng.CreateGroup(ctx, CreateGroupInput{
		GroupID:    "G261225-099",
		RepoPath:   "/repo",
		BaseCommit: "aaa1111",
		Title:      "Draft To Delete",
		Tasks:      []CreateTaskInput{{TaskID: "G261225-099-T01", Title: "A", TaskDir: ".tasks/d/T01"}},
	})
	if err != nil {
		t.Fatalf("CreateGroup staged: %v", err)
	}
	if err := eng.DeleteStagedGroup(ctx, staged.GroupID); err != nil {
		t.Fatalf("DeleteStagedGroup: %v", err)
	}
	if _, err := eng.GetGroup(ctx, staged.GroupID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("deleted staged group should be ErrNotFound, got %v", err)
	}
}
