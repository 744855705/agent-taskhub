// Package gitwt isolates TaskHub tasks with real git worktrees and merges them
// back into a task-group integration branch without ever touching the user's
// checkout.
//
// Every mutating operation is serialized by one mutex per repository (keyed by
// the normalized repository path), so concurrent merges inside the same
// repository are safe while operations on different repositories stay fully
// parallel. Branch, merge and worktree manipulation for the integration branch
// always happens inside a throw-away worktree under <repo>/.worktrees/; the
// main working tree is never checked out, reset or cleaned.
package gitwt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

const (
	// worktreesDirName is the per-repository directory that holds every task
	// worktree plus the throw-away worktrees used for merging.
	worktreesDirName = ".worktrees"
	// worktreesIgnoreEntry is the .gitignore line that keeps task worktrees out
	// of git status output.
	worktreesIgnoreEntry = worktreesDirName + "/"
	// mergeWorktreePrefix marks the temporary worktrees used for merging.
	mergeWorktreePrefix = "_merge_"

	// fallbackIdentityName and fallbackIdentityEmail are passed with -c to a
	// single git command when the repository has no user identity configured.
	// The global git configuration is never modified.
	fallbackIdentityName  = "TaskHub"
	fallbackIdentityEmail = "taskhub@local"

	defaultCommitMessage = "chore(taskhub): commit task work"
)

// MergeResult reports the outcome of merging one task branch into an
// integration branch.
type MergeResult struct {
	// CommitSHA is the short hash of the integration branch tip after a
	// successful merge.
	CommitSHA string
	// Conflict reports that the merge conflicted and was aborted.
	Conflict bool
	// ConflictFiles lists the unmerged paths (sorted, de-duplicated) that
	// caused the conflict.
	ConflictFiles []string
}

// ReconcileReport reports the repairs performed by a startup reconciliation
// pass over one repository.
type ReconcileReport struct {
	// AbortedMergeWorktrees lists worktrees whose interrupted merge was
	// aborted.
	AbortedMergeWorktrees []string
	// MissingWorktrees lists expected worktree paths that are not present on
	// disk.
	MissingWorktrees []string
}

// Manager serializes git mutations per repository and exposes the worktree
// lifecycle used by the TaskHub scheduler. It is safe for concurrent use by
// multiple goroutines.
type Manager struct {
	registryMu sync.Mutex
	locks      map[string]*sync.Mutex
}

// NewManager creates a Manager with an empty per-repository lock registry.
func NewManager() *Manager {
	return &Manager{locks: make(map[string]*sync.Mutex)}
}

// lockFor returns the mutex guarding mutations of repoPath, creating it on
// first use. The registry itself is protected by registryMu. Windows paths are
// case-insensitive, so they are folded to one key to keep one repository mapped
// to exactly one mutex.
func (m *Manager) lockFor(repoPath string) *sync.Mutex {
	key := repoPath
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	m.registryMu.Lock()
	defer m.registryMu.Unlock()
	if m.locks == nil {
		m.locks = make(map[string]*sync.Mutex)
	}
	lock, ok := m.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		m.locks[key] = lock
	}
	return lock
}

// EnsureIntegrationBranch idempotently creates the task-group integration
// branch at baseCommit (HEAD when empty) and returns its short hash. The
// repository is never switched to that branch.
func (m *Manager) EnsureIntegrationBranch(ctx context.Context, repoPath, branchName, baseCommit string) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	repo, err := resolveRepoRoot(ctx, repoPath)
	if err != nil {
		return "", err
	}
	lock := m.lockFor(repo)
	lock.Lock()
	defer lock.Unlock()
	return m.ensureIntegrationBranch(ctx, repo, branchName, baseCommit)
}

func (m *Manager) ensureIntegrationBranch(ctx context.Context, repo, branchName, baseCommit string) (string, error) {
	if err := validateBranchName(ctx, repo, branchName, "integration branch name"); err != nil {
		return "", err
	}
	exists, err := branchExists(ctx, repo, branchName)
	if err != nil {
		return "", err
	}
	if !exists {
		base := strings.TrimSpace(baseCommit)
		if base == "" {
			base = "HEAD"
		}
		if res := execGit(ctx, repo, "rev-parse", "--verify", "--quiet", base+"^{commit}"); !res.ok() {
			return "", fmt.Errorf("%w: base commit %q cannot be resolved in %q", ErrInvalidRepository, base, repo)
		}
		if res := execGit(ctx, repo, "branch", branchName, base); !res.ok() {
			return "", res.failure("create branch "+branchName, repo)
		}
	}
	res := execGit(ctx, repo, "rev-parse", "--short", branchName)
	if !res.ok() {
		return "", res.failure("rev-parse --short "+branchName, repo)
	}
	return res.out(), nil
}

// CreateWorktree creates worktreePath on taskBranch, based on
// integrationBranch, and keeps .worktrees/ ignored by the repository.
func (m *Manager) CreateWorktree(ctx context.Context, repoPath, integrationBranch, taskBranch, worktreePath string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	repo, err := resolveRepoRoot(ctx, repoPath)
	if err != nil {
		return err
	}
	lock := m.lockFor(repo)
	lock.Lock()
	defer lock.Unlock()
	return m.createWorktree(ctx, repo, integrationBranch, taskBranch, worktreePath)
}

func (m *Manager) createWorktree(ctx context.Context, repo, integrationBranch, taskBranch, worktreePath string) error {
	if err := validateBranchName(ctx, repo, integrationBranch, "integration branch name"); err != nil {
		return err
	}
	if err := validateBranchName(ctx, repo, taskBranch, "task branch name"); err != nil {
		return err
	}
	actualTaskBranch := taskBranchName(integrationBranch, taskBranch)
	if err := validateBranchName(ctx, repo, actualTaskBranch, "task branch name"); err != nil {
		return err
	}
	wtPath, err := absolutePath(worktreePath, "worktree path")
	if err != nil {
		return err
	}
	// An existing worktree is already the desired state, so idempotency is
	// decided before any validation that could depend on later state.
	if info, statErr := os.Stat(wtPath); statErr == nil {
		if !info.IsDir() {
			return fmt.Errorf("%w: worktree path %q exists and is not a directory", ErrInvalidRepository, wtPath)
		}
		if isWorktreeOf(ctx, repo, wtPath) {
			return nil
		}
		return fmt.Errorf("%w: worktree path %q exists but is not a git worktree", ErrWorktreeExists, wtPath)
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("gitwt: inspect worktree path %q: %w", wtPath, statErr)
	}
	// Validate the base branch before touching .gitignore or the filesystem so a
	// rejected call leaves the repository exactly as it was.
	integrationExists, err := branchExists(ctx, repo, integrationBranch)
	if err != nil {
		return err
	}
	if !integrationExists {
		return fmt.Errorf("%w: integration branch %q does not exist in %q", ErrInvalidRepository, integrationBranch, repo)
	}
	if err := ensureGitignoreEntry(repo); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return fmt.Errorf("gitwt: create worktree parent directory for %q: %w", wtPath, err)
	}
	args := []string{"worktree", "add"}
	taskBranchExists, err := branchExists(ctx, repo, actualTaskBranch)
	if err != nil {
		return err
	}
	if taskBranchExists {
		args = append(args, wtPath, actualTaskBranch)
	} else {
		args = append(args, "-b", actualTaskBranch, wtPath, integrationBranch)
	}
	if res := execGit(ctx, repo, args...); !res.ok() {
		execGit(ctx, repo, "worktree", "prune")
		removeEmptyDir(wtPath)
		return res.failure("worktree add "+wtPath, repo)
	}
	// A freshly created worktree is bootstrapped from the repository's
	// .taskhub.yml (no config is a pure no-op). An existing worktree returned
	// earlier stays untouched, so the hooks only run once per worktree.
	if _, bootErr := m.bootstrapWorktree(ctx, repo, wtPath); bootErr != nil {
		cleanupErr := m.removeWorktree(ctx, repo, wtPath)
		if !taskBranchExists {
			if delRes := execGit(ctx, repo, "branch", "-D", actualTaskBranch); !delRes.ok() {
				cleanupErr = errors.Join(cleanupErr, delRes.failure("branch -D "+actualTaskBranch, repo))
			}
		}
		return errors.Join(bootErr, cleanupErr)
	}
	return nil
}

// RemoveWorktree force-removes worktreePath and prunes stale worktree
// registrations. Removing an already absent worktree is a no-op.
func (m *Manager) RemoveWorktree(ctx context.Context, repoPath, worktreePath string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	repo, err := resolveRepoRoot(ctx, repoPath)
	if err != nil {
		return err
	}
	lock := m.lockFor(repo)
	lock.Lock()
	defer lock.Unlock()
	return m.removeWorktree(ctx, repo, worktreePath)
}

func (m *Manager) removeWorktree(ctx context.Context, repo, worktreePath string) error {
	wtPath, err := absolutePath(worktreePath, "worktree path")
	if err != nil {
		return err
	}
	info, statErr := os.Stat(wtPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			prune := execGit(ctx, repo, "worktree", "prune")
			if !prune.ok() {
				return prune.failure("worktree prune", repo)
			}
			return nil
		}
		return fmt.Errorf("gitwt: inspect worktree path %q: %w", wtPath, statErr)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: worktree path %q is not a directory", ErrWorktreeExists, wtPath)
	}
	if res := execGit(ctx, repo, "worktree", "remove", "--force", wtPath); !res.ok() {
		if _, statErr := os.Stat(wtPath); os.IsNotExist(statErr) {
			execGit(ctx, repo, "worktree", "prune")
			return nil
		}
		return res.failure("worktree remove "+wtPath, repo)
	}
	prune := execGit(ctx, repo, "worktree", "prune")
	if !prune.ok() {
		return prune.failure("worktree prune", repo)
	}
	return nil
}

// ReconcileRepo repairs repository state left behind by an interrupted run and
// reports expected worktrees that are missing from disk.
func (m *Manager) ReconcileRepo(ctx context.Context, repoPath string, expectedWorktrees []string) (*ReconcileReport, error) {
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
	return m.reconcileRepo(ctx, repo, expectedWorktrees)
}

func (m *Manager) reconcileRepo(ctx context.Context, repo string, expectedWorktrees []string) (*ReconcileReport, error) {
	report := &ReconcileReport{}
	var problems []error
	wtRoot := filepath.Join(repo, worktreesDirName)
	entries, readErr := os.ReadDir(wtRoot)
	if readErr != nil && !os.IsNotExist(readErr) {
		return nil, fmt.Errorf("gitwt: scan worktree root %q: %w", wtRoot, readErr)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(wtRoot, entry.Name())
		// Only worktrees that belong to this repository are touched: a stray
		// directory would expose the main repository's merge state, and a
		// worktree of another repository must never be repaired from here.
		if !isWorktreeOf(ctx, repo, dir) {
			continue
		}
		if mergeInProgress(ctx, dir) {
			if abort := execGit(ctx, dir, "merge", "--abort"); !abort.ok() {
				problems = append(problems, abort.failure("merge --abort", dir))
				continue
			}
			report.AbortedMergeWorktrees = append(report.AbortedMergeWorktrees, dir)
		}
		if strings.HasPrefix(entry.Name(), mergeWorktreePrefix) {
			if removeErr := m.removeWorktree(ctx, repo, dir); removeErr != nil {
				problems = append(problems, removeErr)
			}
		}
	}
	for _, expected := range expectedWorktrees {
		if strings.TrimSpace(expected) == "" {
			continue
		}
		path := expected
		if !filepath.IsAbs(path) {
			path = filepath.Join(repo, path)
		}
		path = filepath.Clean(path)
		info, statErr := os.Stat(path)
		switch {
		case statErr == nil && info.IsDir():
		case statErr == nil:
			report.MissingWorktrees = append(report.MissingWorktrees, path)
		case os.IsNotExist(statErr):
			report.MissingWorktrees = append(report.MissingWorktrees, path)
		default:
			problems = append(problems, fmt.Errorf("gitwt: inspect expected worktree %q: %w", path, statErr))
		}
	}
	report.AbortedMergeWorktrees = dedupeSorted(report.AbortedMergeWorktrees)
	report.MissingWorktrees = dedupeSorted(report.MissingWorktrees)
	return report, errors.Join(problems...)
}

// ResetIntegrationBranch 将尚未启用的 staged 集成枝移动到指定新基线提交，返回短哈希。
func (m *Manager) ResetIntegrationBranch(ctx context.Context, repoPath, branchName, baseCommit string) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	repo, err := resolveRepoRoot(ctx, repoPath)
	if err != nil {
		return "", err
	}
	lock := m.lockFor(repo)
	lock.Lock()
	defer lock.Unlock()
	if err := validateBranchName(ctx, repo, branchName, "integration branch name"); err != nil {
		return "", err
	}
	base := strings.TrimSpace(baseCommit)
	if base == "" {
		base = "HEAD"
	}
	if res := execGit(ctx, repo, "rev-parse", "--verify", "--quiet", base+"^{commit}"); !res.ok() {
		return "", fmt.Errorf("%w: base commit %q cannot be resolved in %q", ErrInvalidRepository, base, repo)
	}
	if res := execGit(ctx, repo, "branch", "-f", branchName, base); !res.ok() {
		return "", res.failure("reset integration branch "+branchName, repo)
	}
	sha := execGit(ctx, repo, "rev-parse", "--short", branchName)
	if !sha.ok() {
		return "", sha.failure("rev-parse "+branchName, repo)
	}
	return sha.out(), nil
}

// DeleteUnusedBranch 仅在分支仍指向原 baseCommit（无任何开发提交且未被检出）时安全删除。
func (m *Manager) DeleteUnusedBranch(ctx context.Context, repoPath, branchName, expectedBase string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	repo, err := resolveRepoRoot(ctx, repoPath)
	if err != nil {
		return err
	}
	lock := m.lockFor(repo)
	lock.Lock()
	defer lock.Unlock()
	exists, err := branchExists(ctx, repo, branchName)
	if err != nil || !exists {
		return err
	}
	if expected := strings.TrimSpace(expectedBase); expected != "" {
		brFull := execGit(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branchName)
		baseFull := execGit(ctx, repo, "rev-parse", "--verify", "--quiet", expected+"^{commit}")
		if brFull.ok() && baseFull.ok() && brFull.out() != baseFull.out() {
			return nil
		}
	}
	if res := execGit(ctx, repo, "branch", "-d", branchName); !res.ok() {
		return res.failure("delete unused branch "+branchName, repo)
	}
	return nil
}

// dedupeSorted returns a sorted copy of paths without duplicates.
func dedupeSorted(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	sort.Strings(paths)
	out := paths[:1]
	for _, path := range paths[1:] {
		if path != out[len(out)-1] {
			out = append(out, path)
		}
	}
	return out
}
