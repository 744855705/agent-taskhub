package agentcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// WorktreesDirName is the repo-internal directory holding task and merge
	// worktrees. It is kept out of user .gitignore via .git/info/exclude.
	WorktreesDirName = ".worktrees"
	// MergeWorktreePrefix prefixes temporary merge worktree directories.
	MergeWorktreePrefix = "_merge_"
)

// TaskWorktreePath returns <repo>/.worktrees/<taskID>.
func TaskWorktreePath(repoDir, taskID string) (string, error) {
	abs, err := requireExistingDir(repoDir)
	if err != nil {
		return "", err
	}
	taskID = strings.TrimSpace(taskID)
	if err := validateID("task id", taskID); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	return filepath.Join(abs, WorktreesDirName, taskID), nil
}

// MergeWorktreePath returns <repo>/.worktrees/_merge_<mergeTaskID>.
func MergeWorktreePath(repoDir, mergeTaskID string) (string, error) {
	abs, err := requireExistingDir(repoDir)
	if err != nil {
		return "", err
	}
	mergeTaskID = strings.TrimSpace(mergeTaskID)
	if err := validateID("merge task id", mergeTaskID); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	return filepath.Join(abs, WorktreesDirName, MergeWorktreePrefix+mergeTaskID), nil
}

// TaskBranchName derives the durable task branch name for a task. It uses the
// group encoded in baseBranch (taskhub/<group>/base) or in the task id itself.
func TaskBranchName(baseBranch, taskID string) (string, error) {
	taskID = strings.TrimSpace(taskID)
	if err := validateID("task id", taskID); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	group := ""
	base := strings.TrimSpace(baseBranch)
	if strings.HasPrefix(base, "refs/heads/") {
		base = strings.TrimPrefix(base, "refs/heads/")
	}
	if strings.HasPrefix(base, "taskhub/") && strings.HasSuffix(base, "/base") {
		group = strings.TrimSuffix(strings.TrimPrefix(base, "taskhub/"), "/base")
	}
	if group == "" {
		if idx := strings.LastIndex(taskID, "-T"); idx > 0 && allDigits(taskID[idx+2:]) {
			group = taskID[:idx]
		}
	}
	var branch string
	if group != "" {
		branch = "taskhub/" + group + "/task/" + taskID
	} else {
		branch = "taskhub/tasks/" + taskID
	}
	if err := validateBranchName(branch); err != nil {
		return "", err
	}
	return branch, nil
}

// MergeBranchName returns the temporary branch created for a merge worktree.
func MergeBranchName(mergeTaskID string) (string, error) {
	mergeTaskID = strings.TrimSpace(mergeTaskID)
	if err := validateID("merge task id", mergeTaskID); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	branch := "taskhub/merge/" + mergeTaskID
	if err := validateBranchName(branch); err != nil {
		return "", err
	}
	return branch, nil
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func resolveBaseCommit(ctx context.Context, repoAbs, baseBranch, baseCommit string) (string, error) {
	spec := strings.TrimSpace(baseCommit)
	if spec == "" {
		spec = strings.TrimSpace(baseBranch)
	}
	if spec == "" {
		spec = "HEAD"
	}
	if strings.HasPrefix(spec, "-") || strings.ContainsAny(spec, " \t\r\n") {
		return "", fmt.Errorf("%w: %q", ErrInvalidRef, spec)
	}
	result := runGit(ctx, repoAbs, "rev-parse", "--verify", "--quiet", spec+"^{commit}")
	if !result.ok() || result.out() == "" {
		return "", fmt.Errorf("%w: %q (%s)", ErrBaseCommitNotFound, spec, result.detail())
	}
	return result.out(), nil
}

// CreateTaskWorktree creates .worktrees/<taskID> on a new task branch based on
// baseCommit (or baseBranch/HEAD when baseCommit is empty).
func CreateTaskWorktree(ctx context.Context, repoDir, taskID, baseBranch, baseCommit string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	repoAbs, err := requireExistingDir(repoDir)
	if err != nil {
		return "", err
	}
	if !isGitWorkTree(ctx, repoAbs) {
		return "", fmt.Errorf("%w: %q", ErrNotGitRepository, repoAbs)
	}
	branch, err := TaskBranchName(baseBranch, taskID)
	if err != nil {
		return "", err
	}
	commit, err := resolveBaseCommit(ctx, repoAbs, baseBranch, baseCommit)
	if err != nil {
		return "", err
	}
	path, err := TaskWorktreePath(repoAbs, taskID)
	if err != nil {
		return "", err
	}
	if err := createWorktree(ctx, repoAbs, branch, path, commit); err != nil {
		return "", err
	}
	return path, nil
}

// CreateMergeWorktree creates .worktrees/_merge_<mergeTaskID> on a temporary
// merge branch so merges never touch the user's checked-out branches.
func CreateMergeWorktree(ctx context.Context, repoDir, mergeTaskID, baseBranch, baseCommit string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	repoAbs, err := requireExistingDir(repoDir)
	if err != nil {
		return "", err
	}
	if !isGitWorkTree(ctx, repoAbs) {
		return "", fmt.Errorf("%w: %q", ErrNotGitRepository, repoAbs)
	}
	branch, err := MergeBranchName(mergeTaskID)
	if err != nil {
		return "", err
	}
	commit, err := resolveBaseCommit(ctx, repoAbs, baseBranch, baseCommit)
	if err != nil {
		return "", err
	}
	path, err := MergeWorktreePath(repoAbs, mergeTaskID)
	if err != nil {
		return "", err
	}
	if err := createWorktree(ctx, repoAbs, branch, path, commit); err != nil {
		return "", err
	}
	return path, nil
}

func createWorktree(ctx context.Context, repoAbs, branch, path, commit string) error {
	if _, statErr := os.Lstat(path); statErr == nil {
		return fmt.Errorf("%w: %q already exists", ErrWorktreeExists, path)
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("agentcli: stat %q: %v", path, statErr)
	}
	if err := EnsureLocalWorktreesExclude(repoAbs); err != nil {
		return err
	}
	parent := filepath.Join(repoAbs, WorktreesDirName)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("agentcli: create worktrees dir %q: %v", parent, err)
	}
	result := runGit(ctx, repoAbs, "worktree", "add", "-b", branch, path, commit)
	if !result.ok() {
		return result.failure("create worktree", repoAbs)
	}
	return nil
}

func worktreeRegistered(ctx context.Context, repoAbs, path string) bool {
	list := runGit(ctx, repoAbs, "worktree", "list", "--porcelain")
	if !list.ok() {
		return false
	}
	for _, line := range strings.Split(list.stdout, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			registered := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			if registered != "" && samePath(registered, path) {
				return true
			}
		}
	}
	return false
}

func cleanWorktreeByName(ctx context.Context, repoAbs, name string) error {
	path := filepath.Join(repoAbs, WorktreesDirName, name)
	_, statErr := os.Lstat(path)
	pathExists := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return fmt.Errorf("agentcli: stat %q: %v", path, statErr)
	}
	registered := worktreeRegistered(ctx, repoAbs, path)
	if registered {
		if pathExists {
			remove := runGit(ctx, repoAbs, "worktree", "remove", "--force", path)
			if !remove.ok() {
				return remove.failure("remove worktree", repoAbs)
			}
		}
	} else if pathExists {
		return fmt.Errorf("agentcli: %q is not a registered git worktree", path)
	}
	prune := runGit(ctx, repoAbs, "worktree", "prune")
	if !prune.ok() {
		return prune.failure("prune worktrees", repoAbs)
	}
	removeEmptyDir(filepath.Join(repoAbs, WorktreesDirName))
	return nil
}

func removeEmptyDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err == nil && len(entries) == 0 {
		_ = os.Remove(dir)
	}
}

// CleanWorktree destroys the named worktree (task id or _merge_<id>) while
// keeping its branch ref as an archive. It is idempotent when the worktree is
// already gone.
func CleanWorktree(ctx context.Context, repoDir, worktreeName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	repoAbs, err := requireExistingDir(repoDir)
	if err != nil {
		return err
	}
	if !isGitWorkTree(ctx, repoAbs) {
		return fmt.Errorf("%w: %q", ErrNotGitRepository, repoAbs)
	}
	worktreeName = strings.TrimSpace(worktreeName)
	if err := validateID("worktree name", worktreeName); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	return cleanWorktreeByName(ctx, repoAbs, worktreeName)
}

// CleanMergeWorktree destroys .worktrees/_merge_<mergeTaskID> and deletes its
// temporary merge branch. The task branch is untouched.
func CleanMergeWorktree(ctx context.Context, repoDir, mergeTaskID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	repoAbs, err := requireExistingDir(repoDir)
	if err != nil {
		return err
	}
	if !isGitWorkTree(ctx, repoAbs) {
		return fmt.Errorf("%w: %q", ErrNotGitRepository, repoAbs)
	}
	branch, err := MergeBranchName(mergeTaskID)
	if err != nil {
		return err
	}
	name := MergeWorktreePrefix + strings.TrimSpace(mergeTaskID)
	if err := cleanWorktreeByName(ctx, repoAbs, name); err != nil {
		return err
	}
	exists := runGit(ctx, repoAbs, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if exists.ok() {
		remove := runGit(ctx, repoAbs, "branch", "-D", branch)
		if !remove.ok() {
			return remove.failure("delete merge branch", repoAbs)
		}
	}
	return nil
}

// CleanWorktreesAfterMerge destroys both the merge worktree and the task
// worktree in one call. The task branch stays archived; the merge branch is
// deleted.
func CleanWorktreesAfterMerge(ctx context.Context, repoDir, taskID, mergeTaskID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateID("task id", strings.TrimSpace(taskID)); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	if err := validateID("merge task id", strings.TrimSpace(mergeTaskID)); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidWorktree, err)
	}
	mergeErr := CleanMergeWorktree(ctx, repoDir, mergeTaskID)
	taskErr := CleanWorktree(ctx, repoDir, taskID)
	return errors.Join(mergeErr, taskErr)
}
