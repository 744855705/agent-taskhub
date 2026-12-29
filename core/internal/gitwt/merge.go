package gitwt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CommitAndMerge commits whatever the task worktree changed and merges the task
// branch into the integration branch inside a temporary hidden worktree.
//
// A merge conflict is not a fatal error: the merge is aborted, the integration
// branch is left untouched and the conflict is reported so the task can be sent
// back for rework with its worktree and branch intact.
func (m *Manager) CommitAndMerge(ctx context.Context, repoPath, integrationBranch, taskBranch, worktreePath, commitMsg string) (*MergeResult, error) {
	return m.CommitAndMergeWithIdentity(ctx, repoPath, integrationBranch, taskBranch, worktreePath, commitMsg, GitIdentity{})
}

// CommitAndMergeWithIdentity commits any remaining changes in the task worktree
// (preserving commits already made by the executor) and merges into the
// integration branch using the resolved real git identity. If no valid git
// identity is available, it fails with ErrMissingGitIdentity.
func (m *Manager) CommitAndMergeWithIdentity(ctx context.Context, repoPath, integrationBranch, taskBranch, worktreePath, commitMsg string, override GitIdentity) (*MergeResult, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	repo, err := resolveRepoRoot(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	lock := m.lockFor(repo)
	lock.Lock()
	defer lock.Unlock()
	return m.commitAndMerge(ctx, repo, integrationBranch, taskBranch, worktreePath, commitMsg, override)
}

func (m *Manager) commitAndMerge(ctx context.Context, repo, integrationBranch, taskBranch, worktreePath, commitMsg string, override GitIdentity) (*MergeResult, error) {
	if err := validateBranchName(ctx, repo, integrationBranch, "integration branch name"); err != nil {
		return nil, err
	}
	if err := validateBranchName(ctx, repo, taskBranch, "task branch name"); err != nil {
		return nil, err
	}
	actualTaskBranch := taskBranchName(integrationBranch, taskBranch)
	if err := validateBranchName(ctx, repo, actualTaskBranch, "task branch name"); err != nil {
		return nil, err
	}
	wtPath, err := absolutePath(worktreePath, "worktree path")
	if err != nil {
		return nil, err
	}
	if !isWorktreeOf(ctx, repo, wtPath) {
		return nil, fmt.Errorf("%w: %q is not a git worktree", ErrWorktreeExists, wtPath)
	}
	if err := requireCheckedOutBranch(ctx, wtPath, actualTaskBranch); err != nil {
		return nil, err
	}
	exists, err := branchExists(ctx, repo, integrationBranch)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: integration branch %q does not exist in %q", ErrInvalidRepository, integrationBranch, repo)
	}
	_, idArgs, idErr := ResolveGitIdentity(ctx, wtPath, override)
	if idErr != nil {
		return nil, idErr
	}
	message := strings.TrimSpace(commitMsg)
	if message == "" {
		message = defaultCommitMessage
	}
	if err := commitWorktreeChanges(ctx, wtPath, message, idArgs); err != nil {
		return nil, err
	}
	mergeDir, err := newMergeWorktreePath(repo, integrationBranch)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(mergeDir), 0o755); err != nil {
		return nil, fmt.Errorf("gitwt: create merge worktree parent directory for %q: %w", mergeDir, err)
	}
	if addRes := execGit(ctx, repo, "worktree", "add", mergeDir, integrationBranch); !addRes.ok() {
		execGit(ctx, repo, "worktree", "prune")
		removeEmptyDir(mergeDir)
		return nil, addRes.failure("worktree add "+mergeDir, repo)
	}
	cleanup := func() error {
		return removeMergeWorktree(ctx, repo, mergeDir)
	}
	mergeRes := execGitConfig(ctx, mergeDir, idArgs, "merge", "--no-ff", "-m", message, actualTaskBranch)
	if !mergeRes.ok() {
		if mergeInProgress(ctx, mergeDir) {
			conflictFiles := readConflictFiles(ctx, mergeDir)
			abortRes := execGit(ctx, mergeDir, "merge", "--abort")
			cleanupErr := cleanup()
			if !abortRes.ok() {
				return nil, errors.Join(abortRes.failure("merge --abort", mergeDir), cleanupErr)
			}
			if cleanupErr != nil {
				return nil, cleanupErr
			}
			return &MergeResult{Conflict: true, ConflictFiles: conflictFiles}, nil
		}
		return nil, errors.Join(mergeRes.failure("merge "+taskBranch, mergeDir), cleanup())
	}
	shaRes := execGit(ctx, mergeDir, "rev-parse", "--short", "HEAD")
	if !shaRes.ok() {
		return nil, errors.Join(shaRes.failure("rev-parse --short HEAD", mergeDir), cleanup())
	}
	sha := shaRes.out()
	if err := cleanup(); err != nil {
		return &MergeResult{CommitSHA: sha}, err
	}
	if err := m.removeWorktree(ctx, repo, wtPath); err != nil {
		return &MergeResult{CommitSHA: sha}, err
	}
	if err := deleteMergedBranch(ctx, repo, actualTaskBranch, integrationBranch); err != nil {
		return &MergeResult{CommitSHA: sha}, err
	}
	return &MergeResult{CommitSHA: sha}, nil
}

// requireCheckedOutBranch rejects a worktree that is not on the branch the
// caller asked to merge, so a stale path can never publish unrelated commits.
func requireCheckedOutBranch(ctx context.Context, dir, branch string) error {
	res := execGit(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if !res.ok() {
		return fmt.Errorf("%w: worktree %q is not on a branch (want %q)", ErrWorktreeExists, dir, branch)
	}
	if current := res.out(); current != branch {
		return fmt.Errorf("%w: worktree %q is on branch %q, want %q", ErrWorktreeExists, dir, current, branch)
	}
	return nil
}

// commitWorktreeChanges commits everything the task changed, including new and
// deleted files. A worktree without changes is left untouched.
func commitWorktreeChanges(ctx context.Context, dir, message string, idArgs []string) error {
	status := execGit(ctx, dir, "status", "--porcelain")
	if !status.ok() {
		return status.failure("status --porcelain", dir)
	}
	if status.out() == "" {
		return nil
	}
	if addRes := execGit(ctx, dir, "add", "-A"); !addRes.ok() {
		return addRes.failure("add -A", dir)
	}
	if staged := execGit(ctx, dir, "diff", "--cached", "--quiet"); staged.ok() {
		// The status entries were not stageable content (for example a mode
		// change on a filesystem that cannot represent it); nothing to commit.
		return nil
	}
	commitRes := execGitConfig(ctx, dir, idArgs, "commit", "-m", message)
	if !commitRes.ok() {
		return commitRes.failure("commit", dir)
	}
	return nil
}

// newMergeWorktreePath returns a fresh hidden path used to merge into the
// integration branch without checking that branch out in the main repository.
func newMergeWorktreePath(repo, integrationBranch string) (string, error) {
	suffix, err := randomSuffix()
	if err != nil {
		return "", err
	}
	name := mergeWorktreePrefix + worktreeID(integrationBranch) + "_" + suffix
	path := filepath.Join(repo, worktreesDirName, name)
	if !strings.HasPrefix(path, repo) {
		return "", fmt.Errorf("%w: merge worktree %q escapes repository %q", ErrInvalidRepository, path, repo)
	}
	return path, nil
}

// removeMergeWorktree removes a throw-away merge worktree and prunes stale
// registrations. The directory is created by this package, so a failed git
// removal is completed by deleting the directory itself.
func removeMergeWorktree(ctx context.Context, repo, dir string) error {
	res := execGit(ctx, repo, "worktree", "remove", "--force", dir)
	if !res.ok() {
		if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
			execGit(ctx, repo, "worktree", "prune")
			return nil
		}
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return fmt.Errorf("gitwt: remove merge worktree %q: %v (%v)", dir, rmErr, res.failure("worktree remove", repo))
		}
	}
	prune := execGit(ctx, repo, "worktree", "prune")
	if !prune.ok() {
		return prune.failure("worktree prune", repo)
	}
	return nil
}

// deleteMergedBranch deletes a task branch whose commits are already part of the
// integration branch. git branch -d only accepts branches merged into HEAD,
// which is the main branch here, so ancestry is verified before -D is used.
func deleteMergedBranch(ctx context.Context, repo, taskBranch, integrationBranch string) error {
	res := execGit(ctx, repo, "branch", "-d", taskBranch)
	if res.ok() {
		return nil
	}
	ancestor := execGit(ctx, repo, "merge-base", "--is-ancestor", taskBranch, integrationBranch)
	if !ancestor.ok() {
		return errors.Join(res.failure("branch -d "+taskBranch, repo), ancestor.failure("merge-base --is-ancestor", repo))
	}
	forced := execGit(ctx, repo, "branch", "-D", taskBranch)
	if !forced.ok() {
		return forced.failure("branch -D "+taskBranch, repo)
	}
	return nil
}
