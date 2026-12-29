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

func TestInitWorkspaceWithRealRemote(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	remoteParent, realRemote := newBareHub(t)
	dir := filepath.Join(t.TempDir(), "new-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	if err := agentcli.InitWorkspace(ctx, dir, realRemote, false, "", ""); err != nil {
		t.Fatalf("InitWorkspace real remote: %v", err)
	}
	info, err := agentcli.InspectWorkspace(dir)
	if err != nil {
		t.Fatalf("InspectWorkspace after init: %v", err)
	}
	if !info.IsGitRepo || info.HeadCommit == "" || info.IsDirty {
		t.Fatalf("unexpected repo state after init: %+v", info)
	}
	if info.CurrentBranch == "" {
		t.Fatal("initial branch must be set")
	}
	if got := runGit(t, dir, "remote", "get-url", "origin"); got != realRemote {
		t.Fatalf("origin = %q, want %q", got, realRemote)
	}
	if _, err := os.Stat(filepath.Join(dir, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("init must not create .gitignore, stat err=%v", err)
	}
	exclude := readTestFile(t, filepath.Join(dir, ".git", "info", "exclude"))
	if !strings.Contains(exclude, ".worktrees/") {
		t.Fatalf("exclude missing .worktrees/: %q", exclude)
	}
	if status := runGit(t, dir, "status", "--porcelain"); status != "" {
		t.Fatalf("fresh init should be clean, got %q", status)
	}
	if pushed := runGitAllowFail(t, remoteParent, "--git-dir", realRemote, "rev-parse", "--verify", "--quiet", "refs/heads/"+info.CurrentBranch); strings.TrimSpace(pushed) != "" {
		t.Fatalf("init with a real remote must not push to it, found %q", pushed)
	}

	if err := agentcli.InitWorkspace(ctx, dir, realRemote, false, "", ""); !errors.Is(err, agentcli.ErrAlreadyGitRepository) {
		t.Fatalf("second init = %v, want ErrAlreadyGitRepository", err)
	}
	if err := agentcli.InitWorkspace(ctx, filepath.Join(t.TempDir(), "missing"), realRemote, false, "", ""); !errors.Is(err, agentcli.ErrWorkspaceNotFound) {
		t.Fatalf("init missing dir = %v, want ErrWorkspaceNotFound", err)
	}
	if err := agentcli.InitWorkspace(ctx, dir, "-uhttp://evil.example", false, "", ""); !errors.Is(err, agentcli.ErrInvalidRemoteURL) {
		t.Fatalf("init flag-like remote = %v, want ErrInvalidRemoteURL", err)
	}
	if err := agentcli.InitWorkspace(ctx, dir, "", false, "", ""); !errors.Is(err, agentcli.ErrInvalidRemoteURL) {
		t.Fatalf("init without remote/fallback = %v, want ErrInvalidRemoteURL", err)
	}
}

func TestInitWorkspaceManagedGitFallback(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	managedParent, managedRemote := newBareHub(t)
	dir := filepath.Join(t.TempDir(), "managed-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	token := "thn_managed-bootstrap-token"
	if err := agentcli.InitWorkspace(ctx, dir, "", true, managedRemote, token); err != nil {
		t.Fatalf("InitWorkspace managed fallback: %v", err)
	}
	info, err := agentcli.InspectWorkspace(dir)
	if err != nil {
		t.Fatalf("InspectWorkspace after managed init: %v", err)
	}
	if !info.IsGitRepo || info.HeadCommit == "" || info.IsDirty {
		t.Fatalf("unexpected repo state after managed init: %+v", info)
	}
	if got := runGit(t, dir, "remote", "get-url", "origin"); got != managedRemote {
		t.Fatalf("origin = %q, want managed %q", got, managedRemote)
	}
	pushed := runGit(t, managedParent, "--git-dir", managedRemote, "rev-parse", "refs/heads/"+info.CurrentBranch)
	if pushed != info.HeadCommit {
		t.Fatalf("managed baseline ref = %q, want %q", pushed, info.HeadCommit)
	}
	if treeContains(t, filepath.Join(dir, ".git"), token) {
		t.Fatal("managed token must not be persisted inside .git")
	}
	if _, err := os.Stat(filepath.Join(dir, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("managed init must not create .gitignore, stat err=%v", err)
	}
	exclude := readTestFile(t, filepath.Join(dir, ".git", "info", "exclude"))
	if !strings.Contains(exclude, ".worktrees/") {
		t.Fatalf("exclude missing .worktrees/: %q", exclude)
	}

	dir2 := filepath.Join(t.TempDir(), "second-project")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatalf("mkdir second project: %v", err)
	}
	if err := agentcli.InitWorkspace(ctx, dir2, "", true, managedRemote, ""); !errors.Is(err, agentcli.ErrMissingToken) {
		t.Fatalf("managed init without token = %v, want ErrMissingToken", err)
	}
	if err := agentcli.InitWorkspace(ctx, dir2, "https://example.com/real.git", true, managedRemote, token); !errors.Is(err, agentcli.ErrInvalidRemoteURL) {
		t.Fatalf("managed init with real remote = %v, want ErrInvalidRemoteURL", err)
	}
	if err := agentcli.InitWorkspace(ctx, dir2, "", true, "", token); !errors.Is(err, agentcli.ErrInvalidRemoteURL) {
		t.Fatalf("managed init without managed URL = %v, want ErrInvalidRemoteURL", err)
	}
	if err := agentcli.InitWorkspace(ctx, dir2, "ftp://example.com/repo.git", false, "", ""); !errors.Is(err, agentcli.ErrInvalidRemoteURL) {
		t.Fatalf("init with ftp remote = %v, want ErrInvalidRemoteURL", err)
	}
	if _, err := os.Stat(filepath.Join(dir2, ".git")); !os.IsNotExist(err) {
		t.Fatalf("failed init must not create a repository, stat err=%v", err)
	}
}

func TestSyncWorkspaceBaseline(t *testing.T) {
	isolateGitEnv(t)
	ctx := context.Background()
	managedParent, managedRemote := newBareHub(t)
	src := filepath.Join(t.TempDir(), "source")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatalf("mkdir source: %v", err)
	}
	runGit(t, src, "init")
	runGit(t, src, "config", "user.name", "Source User")
	runGit(t, src, "config", "user.email", "source@example.com")
	writeTestFile(t, filepath.Join(src, "README.md"), "# source\n", 0o644)
	runGit(t, src, "add", "-A")
	runGit(t, src, "commit", "-m", "initial")
	srcHead := runGit(t, src, "rev-parse", "HEAD")
	baseRef := "refs/heads/taskhub/G261229-002/base"
	runGit(t, src, "push", managedRemote, "HEAD:"+baseRef)
	_ = managedParent

	archDir := filepath.Join(t.TempDir(), "empty-project")
	if err := os.MkdirAll(archDir, 0o755); err != nil {
		t.Fatalf("mkdir architect project: %v", err)
	}
	token := "thn_sync-token"
	if err := agentcli.SyncWorkspaceBaseline(ctx, archDir, managedRemote, token, baseRef); err != nil {
		t.Fatalf("SyncWorkspaceBaseline: %v", err)
	}
	info, err := agentcli.InspectWorkspace(archDir)
	if err != nil {
		t.Fatalf("InspectWorkspace after sync: %v", err)
	}
	if !info.IsGitRepo || info.HeadCommit != srcHead {
		t.Fatalf("sync head = %q, want %q (info=%+v)", info.HeadCommit, srcHead, info)
	}
	if info.CurrentBranch != "taskhub/G261229-002/base" {
		t.Fatalf("sync branch = %q", info.CurrentBranch)
	}
	if info.IsDirty {
		t.Fatal("synced baseline should be clean")
	}
	if remotes := runGit(t, archDir, "remote", "-v"); remotes != "" {
		t.Fatalf("sync must not add remotes: %q", remotes)
	}
	if treeContains(t, filepath.Join(archDir, ".git"), token) {
		t.Fatal("sync token must not be persisted inside .git")
	}
	if _, err := os.Stat(filepath.Join(archDir, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("sync must not create .gitignore, stat err=%v", err)
	}
	exclude := readTestFile(t, filepath.Join(archDir, ".git", "info", "exclude"))
	if !strings.Contains(exclude, ".worktrees/") {
		t.Fatalf("exclude missing .worktrees/: %q", exclude)
	}
	if err := agentcli.SyncWorkspaceBaseline(ctx, archDir, managedRemote, token, baseRef); err != nil {
		t.Fatalf("second sync should be idempotent: %v", err)
	}

	// Bad samples: empty token, missing dir, invalid base ref, divergent repo.
	if err := agentcli.SyncWorkspaceBaseline(ctx, archDir, managedRemote, "", baseRef); !errors.Is(err, agentcli.ErrMissingToken) {
		t.Fatalf("sync without token = %v, want ErrMissingToken", err)
	}
	if err := agentcli.SyncWorkspaceBaseline(ctx, filepath.Join(t.TempDir(), "missing"), managedRemote, token, baseRef); !errors.Is(err, agentcli.ErrWorkspaceNotFound) {
		t.Fatalf("sync missing dir = %v, want ErrWorkspaceNotFound", err)
	}
	if err := agentcli.SyncWorkspaceBaseline(ctx, archDir, managedRemote, token, "refs/tags/v1"); !errors.Is(err, agentcli.ErrInvalidRef) {
		t.Fatalf("sync tag ref = %v, want ErrInvalidRef", err)
	}
	other := filepath.Join(t.TempDir(), "existing")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatalf("mkdir existing: %v", err)
	}
	runGit(t, other, "init")
	writeTestFile(t, filepath.Join(other, "local.txt"), "local\n", 0o644)
	runGit(t, other, "add", "-A")
	runGit(t, other, "commit", "-m", "local work")
	otherHead := runGit(t, other, "rev-parse", "HEAD")
	if err := agentcli.SyncWorkspaceBaseline(ctx, other, managedRemote, token, baseRef); err == nil {
		t.Fatal("sync into an existing repo on another branch must be refused")
	}
	if got := runGit(t, other, "rev-parse", "HEAD"); got != otherHead {
		t.Fatalf("refused sync modified existing repo: %q -> %q", otherHead, got)
	}
}
