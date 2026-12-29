package gitwt_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/gitwt"
)

// TestResolveGitIdentityRejectsMissingIdentity 验证缺失全局/本地 git 身份时严禁静默使用假身份。
func TestResolveGitIdentityRejectsMissingIdentity(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("TASKHUB_GIT_USER_NAME", "")
	t.Setenv("TASKHUB_GIT_USER_EMAIL", "")

	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")

	_, _, err := gitwt.ResolveGitIdentity(context.Background(), repo, gitwt.GitIdentity{})
	if !errors.Is(err, gitwt.ErrMissingGitIdentity) {
		t.Fatalf("ResolveGitIdentity err = %v, want ErrMissingGitIdentity", err)
	}
	if !strings.Contains(err.Error(), "git config --global user.name") {
		t.Fatalf("error should guide user to configure git identity, got: %v", err)
	}

	// 显式临时身份应放行并返回 -c 参数。
	resolved, args, err := gitwt.ResolveGitIdentity(context.Background(), repo, gitwt.GitIdentity{
		Name:  "Alice Dev",
		Email: "alice@example.com",
	})
	if err != nil {
		t.Fatalf("ResolveGitIdentity with override failed: %v", err)
	}
	if resolved.Name != "Alice Dev" || resolved.Email != "alice@example.com" || resolved.Source != "override" {
		t.Fatalf("unexpected resolved identity: %+v", resolved)
	}
	if len(args) != 4 {
		t.Fatalf("expected 4 -c override args, got %v", args)
	}
}

// TestCommitAndMergeFailsWithoutIdentityAndPreservesExecutorCommit
// 验证无身份时拒绝合入，且执行器在 worktree 内用真实身份提交的 commit 在合入后原样保留。
func TestCommitAndMergeFailsWithoutIdentityAndPreservesExecutorCommit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("TASKHUB_GIT_USER_NAME", "")
	t.Setenv("TASKHUB_GIT_USER_EMAIL", "")

	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	writeFile(t, filepath.Join(repo, "README.md"), "base\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "-c", "user.name=InitUser", "-c", "user.email=init@example.com", "commit", "-m", "initial")

	mgr := gitwt.NewManager()
	ctx := context.Background()
	if _, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, "HEAD"); err != nil {
		t.Fatalf("EnsureIntegrationBranch: %v", err)
	}
	wt := filepath.Join(repo, ".worktrees", "T-ID")
	if err := mgr.CreateWorktree(ctx, repo, integrationBranch, integrationBranch+"/T-ID", wt); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	writeFile(t, filepath.Join(wt, "feature.txt"), "hello\n")

	// 无本地/全局/临时身份时，CommitAndMerge 必须拒绝而不是回退到 TaskHub <taskhub@local>。
	if _, err := mgr.CommitAndMerge(ctx, repo, integrationBranch, integrationBranch+"/T-ID", wt, "merge"); !errors.Is(err, gitwt.ErrMissingGitIdentity) {
		t.Fatalf("CommitAndMerge without identity err = %v, want ErrMissingGitIdentity", err)
	}

	// 执行器自己用合法身份提交代码后，传入临时合并身份合入集成枝，应保留执行器原提交作者。
	runGit(t, wt, "add", "-A")
	runGit(t, wt, "-c", "user.name=RemoteExecutor", "-c", "user.email=exec@remote.dev", "commit", "-m", "feat: executor commit")
	res, err := mgr.CommitAndMergeWithIdentity(ctx, repo, integrationBranch, integrationBranch+"/T-ID", wt, "merge T-ID", gitwt.GitIdentity{
		Name:  "Maintainer",
		Email: "maintainer@example.com",
	})
	if err != nil {
		t.Fatalf("CommitAndMergeWithIdentity failed: %v", err)
	}
	if res.CommitSHA == "" {
		t.Fatal("expected non-empty merge commit SHA")
	}
	author := runGit(t, repo, "log", "-1", "--format=%an <%ae>", integrationBranch+"^2")
	if author != "RemoteExecutor <exec@remote.dev>" {
		t.Fatalf("executor commit author = %q, want RemoteExecutor <exec@remote.dev>", author)
	}
}
