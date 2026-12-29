package gitwt_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/gitwt"
)

func newScopeWorktree(t *testing.T) (repo, worktree, base string) {
	t.Helper()
	repo = newRepo(t)
	base = shortHead(t, repo)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)
	worktree = filepath.Join(repo, ".worktrees", "G001-T01")
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, integrationBranch+"/G001-T01", worktree))
	return repo, worktree, base
}

func TestInspectScopeAndGuardrailsDetectsOutOfScopeAndGuardrails(t *testing.T) {
	repo, worktree, base := newScopeWorktree(t)
	ctx := context.Background()
	_ = repo
	writeFile(t, filepath.Join(worktree, "shared.txt"), "changed\n")
	writeFile(t, filepath.Join(worktree, "README.md"), "changed readme\n")
	writeFile(t, filepath.Join(worktree, "new.txt"), "new\n")
	requireNoError(t, os.MkdirAll(filepath.Join(worktree, ".tasks"), 0o755))
	writeFile(t, filepath.Join(worktree, ".tasks", "ignore.md"), "x\n")
	requireNoError(t, os.MkdirAll(filepath.Join(worktree, ".worktrees"), 0o755))
	writeFile(t, filepath.Join(worktree, ".worktrees", "ignore.md"), "x\n")

	report, err := gitwt.InspectScopeAndGuardrails(ctx, worktree, base, []string{"shared.txt", "new.txt"}, []string{"README.md"})
	requireNoError(t, err)
	if !report.Checked || report.BaseRef != base {
		t.Fatalf("report header = %+v", report)
	}
	if !slices.Equal(report.ActualChangedFiles, []string{"README.md", "new.txt", "shared.txt"}) {
		t.Fatalf("ActualChangedFiles = %v", report.ActualChangedFiles)
	}
	if !slices.Equal(report.OutOfScopeFiles, []string{"README.md"}) {
		t.Fatalf("OutOfScopeFiles = %v", report.OutOfScopeFiles)
	}
	if !slices.Equal(report.GuardrailViolations, []string{"README.md"}) {
		t.Fatalf("GuardrailViolations = %v", report.GuardrailViolations)
	}
	if report.Passed {
		t.Fatal("Passed = true, want false")
	}
	if !slices.Equal(report.ApprovedFiles, []string{"shared.txt", "new.txt"}) {
		t.Fatalf("ApprovedFiles = %v", report.ApprovedFiles)
	}
}

func TestInspectScopeUsesRepoConfigGuardrails(t *testing.T) {
	repo, worktree, base := newScopeWorktree(t)
	writeFile(t, filepath.Join(repo, ".taskhub.yml"), "guardrails:\n  protected_paths:\n    - shared.txt\n")
	writeFile(t, filepath.Join(worktree, "shared.txt"), "changed\n")

	report, err := gitwt.InspectScopeAndGuardrails(context.Background(), worktree, base, []string{"shared.txt"}, nil)
	requireNoError(t, err)
	if !slices.Equal(report.GuardrailViolations, []string{"shared.txt"}) {
		t.Fatalf("GuardrailViolations = %v, want shared.txt from .taskhub.yml", report.GuardrailViolations)
	}
	if len(report.OutOfScopeFiles) != 0 {
		t.Fatalf("OutOfScopeFiles = %v, want none", report.OutOfScopeFiles)
	}
	if report.Passed {
		t.Fatal("Passed = true, want false")
	}
}

func TestInspectScopeWildcardsAndDirectoryPrefix(t *testing.T) {
	_, worktree, base := newScopeWorktree(t)
	for _, rel := range []string{"core/internal/gitwt/a.go", "core/internal/gitwt/sub/b.go", "docs/guide.md"} {
		full := filepath.Join(worktree, filepath.FromSlash(rel))
		requireNoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		writeFile(t, full, "x\n")
	}
	ctx := context.Background()

	cases := []struct {
		name     string
		approved []string
		wantOut  []string
	}{
		{name: "single star", approved: []string{"core/internal/gitwt/*.go"}, wantOut: []string{"core/internal/gitwt/sub/b.go", "docs/guide.md"}},
		{name: "double star", approved: []string{"core/internal/gitwt/**"}, wantOut: []string{"docs/guide.md"}},
		{name: "directory prefix", approved: []string{"core/internal/gitwt"}, wantOut: []string{"docs/guide.md"}},
		{name: "directory prefix slash", approved: []string{"core/internal/gitwt/"}, wantOut: []string{"docs/guide.md"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report, err := gitwt.InspectScopeAndGuardrails(ctx, worktree, base, tc.approved, nil)
			requireNoError(t, err)
			if !slices.Equal(report.OutOfScopeFiles, tc.wantOut) {
				t.Fatalf("OutOfScopeFiles = %v, want %v", report.OutOfScopeFiles, tc.wantOut)
			}
			if report.Passed {
				t.Fatal("Passed = true, want false")
			}
		})
	}
}

func TestInspectScopeEmptyApprovedMarksAllChanged(t *testing.T) {
	_, worktree, base := newScopeWorktree(t)
	ctx := context.Background()
	clean, err := gitwt.InspectScopeAndGuardrails(ctx, worktree, base, nil, nil)
	requireNoError(t, err)
	if len(clean.ActualChangedFiles) != 0 || len(clean.OutOfScopeFiles) != 0 || !clean.Passed {
		t.Fatalf("clean worktree report = %+v", clean)
	}
	writeFile(t, filepath.Join(worktree, "shared.txt"), "changed\n")
	report, err := gitwt.InspectScopeAndGuardrails(ctx, worktree, base, nil, nil)
	requireNoError(t, err)
	if !slices.Equal(report.OutOfScopeFiles, []string{"shared.txt"}) {
		t.Fatalf("OutOfScopeFiles = %v, want shared.txt", report.OutOfScopeFiles)
	}
	if report.Passed {
		t.Fatal("Passed = true, want false when approved scope is empty")
	}
}
