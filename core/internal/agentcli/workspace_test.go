package agentcli_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

func TestInspectWorkspaceMissingDirAndEmptyFolder(t *testing.T) {
	isolateGitEnv(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := agentcli.InspectWorkspace(missing); !errors.Is(err, agentcli.ErrWorkspaceNotFound) {
		t.Fatalf("InspectWorkspace missing dir = %v, want ErrWorkspaceNotFound", err)
	}
	notDir := filepath.Join(t.TempDir(), "plain-file")
	writeTestFile(t, notDir, "x", 0o644)
	if _, err := agentcli.InspectWorkspace(notDir); !errors.Is(err, agentcli.ErrWorkspaceNotDirectory) {
		t.Fatalf("InspectWorkspace plain file = %v, want ErrWorkspaceNotDirectory", err)
	}
	if _, err := agentcli.InspectWorkspace("   "); !errors.Is(err, agentcli.ErrWorkspaceNotFound) {
		t.Fatalf("InspectWorkspace empty path = %v, want ErrWorkspaceNotFound", err)
	}

	emptyDir := filepath.Join(t.TempDir(), "empty-project")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatalf("mkdir empty project: %v", err)
	}
	info, err := agentcli.InspectWorkspace(emptyDir)
	if err != nil {
		t.Fatalf("InspectWorkspace empty folder: %v", err)
	}
	if info.FolderName != "empty-project" || !info.Exists {
		t.Fatalf("unexpected folder info %+v", info)
	}
	if info.IsGitRepo || info.IsDirty || info.HeadCommit != "" || info.CurrentBranch != "" || info.RepoFingerprint != "" {
		t.Fatalf("empty folder should report no git state: %+v", info)
	}
	if info.GitVersion == "" {
		t.Fatal("GitVersion must be reported")
	}
	if !info.GitIdentity.Valid() || info.GitIdentity.Name != "TaskHub Test" || info.GitIdentity.Email != "test@example.com" {
		t.Fatalf("unexpected git identity %+v", info.GitIdentity)
	}
}

func TestInspectWorkspaceGitRepoAndWorktreesIgnored(t *testing.T) {
	isolateGitEnv(t)
	repo := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestFile(t, filepath.Join(repo, ".gitignore"), "*.log\n", 0o644)
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.name", "Repo User")
	runGit(t, repo, "config", "user.email", "repo@example.org")
	writeTestFile(t, filepath.Join(repo, "main.go"), "package main\n", 0o644)
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")
	head := runGit(t, repo, "rev-parse", "HEAD")
	originURL := "https://User:secret@Example.COM:443/Foo/Bar.git/"
	runGit(t, repo, "remote", "add", "origin", originURL)

	info, err := agentcli.InspectWorkspace(repo)
	if err != nil {
		t.Fatalf("InspectWorkspace repo: %v", err)
	}
	if !info.IsGitRepo || info.HeadCommit != head || info.CurrentBranch != "main" {
		t.Fatalf("unexpected repo state %+v", info)
	}
	if info.IsDirty {
		t.Fatal("fresh repo should be clean")
	}
	if info.GitIdentity.Name != "Repo User" || info.GitIdentity.Email != "repo@example.org" || !info.GitIdentity.Valid() {
		t.Fatalf("unexpected identity %+v", info.GitIdentity)
	}
	if info.GitVersion == "" {
		t.Fatal("GitVersion must be reported")
	}
	wantFingerprint := agentcli.ComputeRepoFingerprint(originURL, head)
	if wantFingerprint == "" || info.RepoFingerprint != wantFingerprint {
		t.Fatalf("fingerprint = %q, want %q", info.RepoFingerprint, wantFingerprint)
	}

	// .worktrees/ content must never mark the workspace dirty, even before the
	// local exclude entry exists, and .gitignore must stay untouched.
	gitignoreBefore := readTestFile(t, filepath.Join(repo, ".gitignore"))
	writeTestFile(t, filepath.Join(repo, ".worktrees", "G261229-002-T03", "feature.txt"), "feature\n", 0o644)
	info, err = agentcli.InspectWorkspace(repo)
	if err != nil {
		t.Fatalf("InspectWorkspace with .worktrees: %v", err)
	}
	if info.IsDirty {
		t.Fatal(".worktrees/ must be ignored when computing is_dirty")
	}
	if got := readTestFile(t, filepath.Join(repo, ".gitignore")); got != gitignoreBefore {
		t.Fatalf(".gitignore changed by inspection: %q -> %q", gitignoreBefore, got)
	}

	// Other untracked files do mark the workspace dirty.
	scratch := filepath.Join(repo, "scratch.txt")
	writeTestFile(t, scratch, "unfinished\n", 0o644)
	info, err = agentcli.InspectWorkspace(repo)
	if err != nil {
		t.Fatalf("InspectWorkspace with untracked file: %v", err)
	}
	if !info.IsDirty {
		t.Fatal("untracked file outside .worktrees must mark workspace dirty")
	}
	if err := os.Remove(scratch); err != nil {
		t.Fatalf("remove scratch: %v", err)
	}

	// Tracked modifications mark it dirty, then clean up again.
	writeTestFile(t, filepath.Join(repo, "main.go"), "package main\n\nvar x = 1\n", 0o644)
	info, err = agentcli.InspectWorkspace(repo)
	if err != nil || !info.IsDirty {
		t.Fatalf("modified tracked file should be dirty, err=%v info=%+v", err, info)
	}
	writeTestFile(t, filepath.Join(repo, "main.go"), "package main\n", 0o644)

	// A second commit changes head but must not change the root-commit based
	// fingerprint.
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "second")
	secondHead := runGit(t, repo, "rev-parse", "HEAD")
	info, err = agentcli.InspectWorkspace(repo)
	if err != nil {
		t.Fatalf("InspectWorkspace after second commit: %v", err)
	}
	if info.HeadCommit != secondHead || info.HeadCommit == head {
		t.Fatalf("head after second commit = %q", info.HeadCommit)
	}
	if info.RepoFingerprint != wantFingerprint {
		t.Fatalf("fingerprint changed after non-root commit: %q != %q", info.RepoFingerprint, wantFingerprint)
	}
	if info.IsDirty {
		t.Fatal("repo should be clean after committing")
	}
}

func TestEnsureLocalWorktreesExcludeOnlyTouchesGitExclude(t *testing.T) {
	isolateGitEnv(t)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestFile(t, filepath.Join(repo, ".gitignore"), "node_modules/\n", 0o644)
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.name", "Repo User")
	runGit(t, repo, "config", "user.email", "repo@example.org")
	writeTestFile(t, filepath.Join(repo, "README.md"), "# demo\n", 0o644)
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")
	runGit(t, repo, "remote", "add", "origin", "https://example.com/original.git")

	excludePath := filepath.Join(repo, ".git", "info", "exclude")
	existing := readTestFile(t, excludePath)
	writeTestFile(t, excludePath, existing+"custom-ignore/\n", 0o644)

	before := takeRepoSnapshot(t, repo)
	gitignoreBefore := readTestFile(t, filepath.Join(repo, ".gitignore"))

	if err := agentcli.EnsureLocalWorktreesExclude(repo); err != nil {
		t.Fatalf("EnsureLocalWorktreesExclude: %v", err)
	}
	if err := agentcli.EnsureLocalWorktreesExclude(repo); err != nil {
		t.Fatalf("EnsureLocalWorktreesExclude second call: %v", err)
	}
	excludeAfter := readTestFile(t, excludePath)
	if strings.Count(excludeAfter, ".worktrees/") != 1 {
		t.Fatalf("expected exactly one .worktrees/ entry, got:\n%s", excludeAfter)
	}
	if !strings.Contains(excludeAfter, "custom-ignore/\n") {
		t.Fatalf("existing exclude entries were lost:\n%s", excludeAfter)
	}
	if got := readTestFile(t, filepath.Join(repo, ".gitignore")); got != gitignoreBefore {
		t.Fatalf(".gitignore changed: %q -> %q", gitignoreBefore, got)
	}

	writeTestFile(t, filepath.Join(repo, ".worktrees", "G261229-002-T03", "file.txt"), "x\n", 0o644)
	if status := runGit(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("git status should be clean with .worktrees ignored, got:\n%s", status)
	}

	after := takeRepoSnapshot(t, repo)
	// .gitignore and git config/remotes/hooks must be unchanged; the snapshot
	// above was taken before the exclude write so only compare the protected
	// fields by re-reading the current values.
	after.Gitignore = readTestFile(t, filepath.Join(repo, ".gitignore"))
	assertRepoUnchanged(t, "EnsureLocalWorktreesExclude", before, after)

	// Bad samples: non-repository and missing paths are rejected.
	plainDir := t.TempDir()
	if err := agentcli.EnsureLocalWorktreesExclude(plainDir); !errors.Is(err, agentcli.ErrNotGitRepository) {
		t.Fatalf("EnsureLocalWorktreesExclude plain dir = %v, want ErrNotGitRepository", err)
	}
	if err := agentcli.EnsureLocalWorktreesExclude(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, agentcli.ErrWorkspaceNotFound) {
		t.Fatalf("EnsureLocalWorktreesExclude missing dir = %v, want ErrWorkspaceNotFound", err)
	}
}

func TestNormalizeRemoteURLAndFingerprint(t *testing.T) {
	cases := map[string]string{
		"":                                 "",
		"https://Example.COM/Foo/Bar.git/": "https://example.com/Foo/Bar",
		"https://User:secret@Example.COM:443/Foo/Bar.git": "https://User@example.com/Foo/Bar",
		"http://Example.com:80/a/b/":                      "http://example.com/a/b",
		"https://example.com:8443/a/b.git":                "https://example.com:8443/a/b",
		"git@GitHub.com:Foo/Bar.git":                      "ssh://git@github.com/Foo/Bar",
		"ssh://git@Example.com:22/Foo/Bar.git":            "ssh://git@example.com/Foo/Bar",
		"/tmp/foo/bar.git/":                               "/tmp/foo/bar",
	}
	for raw, want := range cases {
		if got := agentcli.NormalizeRemoteURL(raw); got != want {
			t.Errorf("NormalizeRemoteURL(%q) = %q, want %q", raw, got, want)
		}
	}
	withSecret := agentcli.ComputeRepoFingerprint("https://user:secret@example.com/foo.git", "abc123")
	withoutSecret := agentcli.ComputeRepoFingerprint("https://user@EXAMPLE.com/foo", "abc123")
	if withSecret == "" || withSecret != withoutSecret {
		t.Fatalf("fingerprint should ignore credentials/formatting: %q vs %q", withSecret, withoutSecret)
	}
	if got := agentcli.ComputeRepoFingerprint("", ""); got != "" {
		t.Fatalf("empty fingerprint = %q, want empty", got)
	}
	if got := agentcli.ComputeRepoFingerprint("https://example.com/a", ""); len(got) != 64 {
		t.Fatalf("fingerprint length = %d, want 64", len(got))
	}
}
