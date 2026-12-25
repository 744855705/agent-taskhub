package server

import (
	"net/http"
	"testing"
)

func TestV13GroupNotesImmutableTitleFilterAndDeleteStaged(t *testing.T) {
	h := newHarness(t)

	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":      "G261225-001",
		"repo_path":     h.repo,
		"base_commit":   h.base,
		"title":         "Locked Original Title",
		"notes":         "human draft note",
		"manifest_path": ".tasks/G261225-001-demo/MANIFEST.md",
		"tasks": []map[string]any{
			{"task_id": "G261225-001-T01", "title": "First", "task_dir": ".tasks/G261225-001-demo/T01"},
		},
	}, http.StatusCreated)

	listed := h.mustDo(http.MethodGet, "/api/v1/groups?status=staged", testArchitectToken, nil, http.StatusOK)
	groups, _ := listed["groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("expected 1 staged group, got %d", len(groups))
	}

	info := h.mustDo(http.MethodGet, "/api/v1/groups/G261225-001", testArchitectToken, nil, http.StatusOK)
	grp, _ := info["group"].(map[string]any)
	if grp["notes"] != "human draft note" || grp["manifest_path"] != ".tasks/G261225-001-demo/MANIFEST.md" {
		t.Fatalf("unexpected group info: %v", grp)
	}

	// Executor must receive 403 on notes update & staged deletion.
	code, _ := h.do(http.MethodPatch, "/api/v1/groups/G261225-001/notes", testExecutorToken, map[string]any{"notes": "hack"})
	if code != http.StatusForbidden {
		t.Fatalf("executor patch notes = %d, want 403", code)
	}
	code, _ = h.do(http.MethodDelete, "/api/v1/groups/G261225-001", testExecutorToken, nil)
	if code != http.StatusForbidden {
		t.Fatalf("executor delete group = %d, want 403", code)
	}

	// Mutating title via notes endpoint must be rejected with 400.
	code, _ = h.do(http.MethodPatch, "/api/v1/groups/G261225-001/notes", testArchitectToken, map[string]any{
		"title": "Mutated Title",
		"notes": "note",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("mutating title via notes endpoint = %d, want 400", code)
	}

	updated := h.mustDo(http.MethodPatch, "/api/v1/groups/G261225-001/notes", testArchitectToken, map[string]any{
		"notes": "approved for evening run",
	}, http.StatusOK)
	ugrp, _ := updated["group"].(map[string]any)
	if ugrp["notes"] != "approved for evening run" || ugrp["title"] != "Locked Original Title" {
		t.Fatalf("unexpected updated group: %v", ugrp)
	}

	h.mustDo(http.MethodDelete, "/api/v1/groups/G261225-001", testArchitectToken, nil, http.StatusOK)
	code, _ = h.do(http.MethodGet, "/api/v1/groups/G261225-001", testArchitectToken, nil)
	if code != http.StatusNotFound {
		t.Fatalf("deleted group get = %d, want 404", code)
	}
}
