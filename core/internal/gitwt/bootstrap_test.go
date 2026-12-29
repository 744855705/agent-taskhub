package gitwt_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/gitwt"
)

func TestBootstrapWorktreeCopiesAndLinks(t *testing.T) {
	repo := t.TempDir()
	wt := t.TempDir()
	writeFile(t, filepath.Join(repo, ".env.local"), "SECRET=1\n")
	requireNoError(t, os.MkdirAll(filepath.Join(repo, "config"), 0o755))
	writeFile(t, filepath.Join(repo, "config", "local.json"), "{\"a\":1}\n")
	requireNoError(t, os.MkdirAll(filepath.Join(repo, "node_modules", "pkg"), 0o755))
	writeFile(t, filepath.Join(repo, "node_modules", "pkg", "index.js"), "module.exports = 1\n")
	writeFile(t, filepath.Join(repo, ".taskhub.yml"), `worktree:
  copy_files:
    - .env.local
    - config
    - missing.txt
  symlink_paths:
    - node_modules
    - .venv
`)

	mgr := gitwt.NewManager()
	report, err := mgr.BootstrapWorktree(context.Background(), repo, wt)
	requireNoError(t, err)
	if got := readFile(t, filepath.Join(wt, ".env.local")); got != "SECRET=1\n" {
		t.Fatalf("copied .env.local = %q", got)
	}
	if got := readFile(t, filepath.Join(wt, "config", "local.json")); got != "{\"a\":1}\n" {
		t.Fatalf("copied config/local.json = %q", got)
	}
	if !slices.Contains(report.CopiedFiles, ".env.local") || !slices.Contains(report.CopiedFiles, "config") {
		t.Fatalf("CopiedFiles = %v", report.CopiedFiles)
	}
	linkPath := filepath.Join(wt, "node_modules")
	info, statErr := os.Lstat(linkPath)
	if statErr != nil {
		t.Fatalf("lstat symlink: %v", statErr)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("node_modules must be a symlink in the worktree")
	}
	target, err := os.Readlink(linkPath)
	requireNoError(t, err)
	if want := filepath.Join(repo, "node_modules"); target != want {
		t.Fatalf("symlink target = %q, want %q", target, want)
	}
	if !slices.Contains(report.SymlinkedPaths, "node_modules") {
		t.Fatalf("SymlinkedPaths = %v", report.SymlinkedPaths)
	}
	if len(report.Warnings) != 2 {
		t.Fatalf("Warnings = %v, want missing copy and symlink sources", report.Warnings)
	}

	// Re-running is idempotent and must not overwrite a worktree-local edit.
	writeFile(t, filepath.Join(wt, ".env.local"), "MODIFIED\n")
	second, err := mgr.BootstrapWorktree(context.Background(), repo, wt)
	requireNoError(t, err)
	if got := readFile(t, filepath.Join(wt, ".env.local")); got != "MODIFIED\n" {
		t.Fatalf("idempotent bootstrap overwrote file: %q", got)
	}
	if len(second.CopiedFiles) != 0 || len(second.SymlinkedPaths) != 0 {
		t.Fatalf("idempotent bootstrap copied again: %+v", second)
	}
}

func TestBootstrapRejectsPathTraversalAndAbsolutePaths(t *testing.T) {
	cases := []struct {
		name   string
		config string
	}{
		{name: "parent copy", config: "worktree:\n  copy_files:\n    - ../secret.txt\n"},
		{name: "nested traversal", config: "worktree:\n  copy_files:\n    - config/../../secret.txt\n"},
		{name: "absolute copy", config: "worktree:\n  copy_files:\n    - /etc/passwd\n"},
		{name: "windows absolute symlink", config: "worktree:\n  symlink_paths:\n    - \"C:\\\\Users\\\\x\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			wt := t.TempDir()
			writeFile(t, filepath.Join(repo, ".taskhub.yml"), tc.config)
			if _, err := gitwt.NewManager().BootstrapWorktree(context.Background(), repo, wt); err == nil {
				t.Fatalf("config %q must be rejected", tc.config)
			}
			if _, err := os.Lstat(filepath.Join(wt, "secret.txt")); err == nil {
				t.Fatal("rejected bootstrap must not copy anything")
			}
			if descendants, err := os.ReadDir(wt); err == nil && len(descendants) != 0 {
				t.Fatalf("rejected bootstrap wrote into worktree: %v", descendants)
			}
		})
	}
}

func TestBootstrapPostCreateCommand(t *testing.T) {
	ctx := context.Background()
	mgr := gitwt.NewManager()

	repo := t.TempDir()
	wt := t.TempDir()
	writeFile(t, filepath.Join(repo, ".taskhub.yml"), "worktree:\n  post_create_cmd: \"echo boot-ok && touch created.marker\"\n  post_create_timeout_sec: 5\n")
	report, err := mgr.BootstrapWorktree(ctx, repo, wt)
	requireNoError(t, err)
	if !report.PostCreateRan {
		t.Fatal("PostCreateRan = false, want true")
	}
	if !strings.Contains(report.PostCreateOut, "boot-ok") {
		t.Fatalf("PostCreateOut = %q", report.PostCreateOut)
	}
	if !exists(filepath.Join(wt, "created.marker")) {
		t.Fatal("post_create_cmd did not run in the worktree")
	}

	failRepo := t.TempDir()
	failWT := t.TempDir()
	writeFile(t, filepath.Join(failRepo, ".taskhub.yml"), "worktree:\n  post_create_cmd: \"echo failing >&2; exit 7\"\n")
	failReport, err := mgr.BootstrapWorktree(ctx, failRepo, failWT)
	if err == nil {
		t.Fatal("failing post_create_cmd must return an error")
	}
	if failReport == nil || failReport.PostCreateRan {
		t.Fatalf("failing report = %+v, want PostCreateRan=false", failReport)
	}
	if !strings.Contains(failReport.PostCreateOut, "failing") {
		t.Fatalf("failing PostCreateOut = %q", failReport.PostCreateOut)
	}
}

func TestBootstrapPostCreateTimeoutAndOutputCap(t *testing.T) {
	ctx := context.Background()
	mgr := gitwt.NewManager()

	repo := t.TempDir()
	wt := t.TempDir()
	writeFile(t, filepath.Join(repo, ".taskhub.yml"), "worktree:\n  post_create_cmd: \"echo started; sleep 30\"\n  post_create_timeout_sec: 1\n")
	start := time.Now()
	report, err := mgr.BootstrapWorktree(ctx, repo, wt)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout error = %v, want timed out", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}
	if report == nil || !strings.Contains(report.PostCreateOut, "started") {
		t.Fatalf("timeout report = %+v", report)
	}

	capRepo := t.TempDir()
	capWT := t.TempDir()
	writeFile(t, filepath.Join(capRepo, ".taskhub.yml"), "worktree:\n  post_create_cmd: \"yes x | head -n 40000\"\n  post_create_timeout_sec: 10\n")
	capReport, err := mgr.BootstrapWorktree(ctx, capRepo, capWT)
	requireNoError(t, err)
	if len(capReport.PostCreateOut) > 16*1024 {
		t.Fatalf("PostCreateOut length = %d, want <= 16KB", len(capReport.PostCreateOut))
	}
}

func TestCreateWorktreeRunsBootstrapFromRepoConfig(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, filepath.Join(repo, ".env.local"), "A=1\n")
	writeFile(t, filepath.Join(repo, ".taskhub.yml"), "worktree:\n  copy_files:\n    - .env.local\n")
	ctx := context.Background()
	mgr := gitwt.NewManager()
	base := shortHead(t, repo)
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)
	wt := filepath.Join(repo, ".worktrees", "G001-T01")
	taskBranch := integrationBranch + "/G001-T01"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, wt))
	if got := readFile(t, filepath.Join(wt, ".env.local")); got != "A=1\n" {
		t.Fatalf("worktree .env.local = %q", got)
	}
}

func TestCreateWorktreeBootstrapFailureCleansUp(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, filepath.Join(repo, ".taskhub.yml"), "worktree:\n  post_create_cmd: \"exit 3\"\n")
	ctx := context.Background()
	mgr := gitwt.NewManager()
	base := shortHead(t, repo)
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)
	wt := filepath.Join(repo, ".worktrees", "G001-T01")
	taskBranch := integrationBranch + "/G001-T01"
	if err := mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, wt); err == nil {
		t.Fatal("CreateWorktree must fail when post_create_cmd fails")
	}
	if exists(wt) {
		t.Fatal("failed bootstrap must clean up the new worktree directory")
	}
	if branchRefExists(t, repo, foldedTaskBranch(integrationBranch, taskBranch)) {
		t.Fatal("failed bootstrap must remove the task branch created for the new worktree")
	}
}
