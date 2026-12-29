package agentcli_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

func setupWorkspaceRepo(t *testing.T, name string) (repo, baseCommit string) {
	t.Helper()
	repo = filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestFile(t, filepath.Join(repo, ".gitignore"), "*.log\n", 0o644)
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.name", "Repo User")
	runGit(t, repo, "config", "user.email", "repo@example.org")
	writeTestFile(t, filepath.Join(repo, "README.md"), "# demo\n", 0o644)
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")
	runGit(t, repo, "remote", "add", "origin", "https://example.com/original/repo.git")
	return repo, runGit(t, repo, "rev-parse", "HEAD")
}

func newBareHub(t *testing.T) (parent, hub string) {
	t.Helper()
	parent = t.TempDir()
	hub = filepath.Join(parent, "hub.git")
	runGit(t, parent, "init", "--bare", hub)
	return parent, hub
}

func TestLocalGitZeroIntrusionRegression(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, baseCommit := setupWorkspaceRepo(t, "workspace")
	hubParent, hub := newBareHub(t)

	baseBranch := "taskhub/G261229-002/base"
	taskID := "G261229-002-T03"
	expectedBranch := "taskhub/G261229-002/task/G261229-002-T03"
	token := "thn_secret-token-for-test"

	before := takeRepoSnapshot(t, repo)
	if _, err := agentcli.CreateTaskWorktree(ctx, repo, "../evil", baseBranch, baseCommit); !errors.Is(err, agentcli.ErrInvalidWorktree) {
		t.Fatalf("traversal task id = %v, want ErrInvalidWorktree", err)
	}
	if err := agentcli.CleanWorktree(ctx, repo, "../escape"); !errors.Is(err, agentcli.ErrInvalidWorktree) {
		t.Fatalf("traversal worktree name = %v, want ErrInvalidWorktree", err)
	}

	wtPath, err := agentcli.CreateTaskWorktree(ctx, repo, taskID, baseBranch, baseCommit)
	if err != nil {
		t.Fatalf("CreateTaskWorktree: %v", err)
	}
	wantPath := filepath.Join(repo, ".worktrees", taskID)
	if wtPath != wantPath {
		t.Fatalf("worktree path = %q, want %q", wtPath, wantPath)
	}
	if branch := runGit(t, wtPath, "branch", "--show-current"); branch != expectedBranch {
		t.Fatalf("task branch = %q, want %q", branch, expectedBranch)
	}
	if _, err := agentcli.CreateTaskWorktree(ctx, repo, taskID, baseBranch, baseCommit); !errors.Is(err, agentcli.ErrWorktreeExists) {
		t.Fatalf("duplicate CreateTaskWorktree = %v, want ErrWorktreeExists", err)
	}
	if info, err := agentcli.InspectWorkspace(repo); err != nil || info.IsDirty {
		t.Fatalf("workspace with .worktrees should stay clean, err=%v info=%+v", err, info)
	}
	if got := readTestFile(t, filepath.Join(repo, ".gitignore")); got != "*.log\n" {
		t.Fatalf(".gitignore modified: %q", got)
	}

	writeTestFile(t, filepath.Join(wtPath, "feature.txt"), "feature\n", 0o644)
	runGit(t, wtPath, "add", "-A")
	runGit(t, wtPath, "commit", "-m", "feat: demo")
	featureCommit := runGit(t, wtPath, "rev-parse", "HEAD")

	// Bad sample: pushing to a non-full remote ref must be rejected up front.
	if err := agentcli.PushExplicitRef(ctx, repo, hub, token, expectedBranch, "main"); !errors.Is(err, agentcli.ErrInvalidRef) {
		t.Fatalf("short remote ref = %v, want ErrInvalidRef", err)
	}

	remoteRef := "refs/heads/" + expectedBranch
	if err := agentcli.PushExplicitRef(ctx, repo, hub, token, expectedBranch, remoteRef); err != nil {
		t.Fatalf("PushExplicitRef: %v", err)
	}
	if pushed := runGit(t, hubParent, "--git-dir", hub, "rev-parse", remoteRef); pushed != featureCommit {
		t.Fatalf("managed hub ref = %q, want %q", pushed, featureCommit)
	}
	if got := runGit(t, repo, "remote", "get-url", "origin"); got != "https://example.com/original/repo.git" {
		t.Fatalf("origin changed after push: %q", got)
	}
	afterPush := takeRepoSnapshot(t, repo)
	assertRepoUnchanged(t, "PushExplicitRef", before, afterPush)
	if treeContains(t, filepath.Join(repo, ".git"), token) {
		t.Fatal("Node Token must never be persisted inside .git")
	}

	if err := agentcli.CleanWorktree(ctx, repo, taskID); err != nil {
		t.Fatalf("CleanWorktree: %v", err)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("worktree should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".worktrees")); !os.IsNotExist(err) {
		t.Fatalf(".worktrees should be removed when empty, stat err=%v", err)
	}
	if branchCommit := runGit(t, repo, "rev-parse", "--verify", "refs/heads/"+expectedBranch); branchCommit != featureCommit {
		t.Fatalf("task branch must stay archived, got %q want %q", branchCommit, featureCommit)
	}
	if pushed := runGit(t, hubParent, "--git-dir", hub, "rev-parse", remoteRef); pushed != featureCommit {
		t.Fatalf("managed hub ref changed after cleanup: %q", pushed)
	}
	afterClean := takeRepoSnapshot(t, repo)
	assertRepoUnchanged(t, "CleanWorktree", before, afterClean)
	if info, err := agentcli.InspectWorkspace(repo); err != nil || info.IsDirty {
		t.Fatalf("workspace should stay clean after cleanup, err=%v info=%+v", err, info)
	}
	if err := agentcli.CleanWorktree(ctx, repo, taskID); err != nil {
		t.Fatalf("second CleanWorktree should be idempotent: %v", err)
	}
}

func TestCreateMergeWorktreeAndDualCleanup(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	repo, baseCommit := setupWorkspaceRepo(t, "merge-workspace")
	hubParent, hub := newBareHub(t)

	baseBranch := "taskhub/G261229-002/base"
	taskID := "G261229-002-T03"
	taskBranch := "taskhub/G261229-002/task/" + taskID
	mergeTaskID := "M001"
	mergeBranch := "taskhub/merge/" + mergeTaskID
	remoteBaseRef := "refs/heads/" + baseBranch

	before := takeRepoSnapshot(t, repo)
	taskWt, err := agentcli.CreateTaskWorktree(ctx, repo, taskID, baseBranch, baseCommit)
	if err != nil {
		t.Fatalf("CreateTaskWorktree: %v", err)
	}
	writeTestFile(t, filepath.Join(taskWt, "feature.txt"), "feature\n", 0o644)
	runGit(t, taskWt, "add", "-A")
	runGit(t, taskWt, "commit", "-m", "feat: demo")
	taskCommit := runGit(t, taskWt, "rev-parse", "HEAD")

	mergeWt, err := agentcli.CreateMergeWorktree(ctx, repo, mergeTaskID, baseBranch, baseCommit)
	if err != nil {
		t.Fatalf("CreateMergeWorktree: %v", err)
	}
	if want := filepath.Join(repo, ".worktrees", "_merge_"+mergeTaskID); mergeWt != want {
		t.Fatalf("merge worktree path = %q, want %q", mergeWt, want)
	}
	if branch := runGit(t, mergeWt, "branch", "--show-current"); branch != mergeBranch {
		t.Fatalf("merge branch = %q, want %q", branch, mergeBranch)
	}
	runGit(t, mergeWt, "merge", "--no-ff", taskBranch, "-m", "merge task branch")
	mergedHead := runGit(t, mergeWt, "rev-parse", "HEAD")
	if got := readTestFile(t, filepath.Join(mergeWt, "feature.txt")); got != "feature\n" {
		t.Fatalf("merged feature content = %q", got)
	}
	if err := agentcli.PushExplicitRef(ctx, repo, hub, "thn_merge-token", "refs/heads/"+mergeBranch, remoteBaseRef); err != nil {
		t.Fatalf("push merged base: %v", err)
	}
	if pushed := runGit(t, hubParent, "--git-dir", hub, "rev-parse", remoteBaseRef); pushed != mergedHead {
		t.Fatalf("managed base ref = %q, want %q", pushed, mergedHead)
	}
	assertRepoUnchanged(t, "merge worktree + push", before, takeRepoSnapshot(t, repo))

	if err := agentcli.CleanWorktreesAfterMerge(ctx, repo, taskID, mergeTaskID); err != nil {
		t.Fatalf("CleanWorktreesAfterMerge: %v", err)
	}
	for _, path := range []string{mergeWt, taskWt, filepath.Join(repo, ".worktrees")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed, stat err=%v", path, err)
		}
	}
	if got := runGit(t, repo, "rev-parse", "--verify", "refs/heads/"+taskBranch); got != taskCommit {
		t.Fatalf("task branch should be archived at %q, got %q", taskCommit, got)
	}
	if gone := runGitAllowFail(t, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+mergeBranch); strings.TrimSpace(gone) != "" {
		t.Fatalf("temporary merge branch should be deleted, rev-parse output %q", gone)
	}
	if pushed := runGit(t, hubParent, "--git-dir", hub, "rev-parse", remoteBaseRef); pushed != mergedHead {
		t.Fatalf("merged base ref changed after cleanup: %q", pushed)
	}
	assertRepoUnchanged(t, "CleanWorktreesAfterMerge", before, takeRepoSnapshot(t, repo))
	if err := agentcli.CleanWorktreesAfterMerge(ctx, repo, taskID, mergeTaskID); err != nil {
		t.Fatalf("second CleanWorktreesAfterMerge should be idempotent: %v", err)
	}
}
