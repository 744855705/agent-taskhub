package gitwt_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/gitwt"
)

const (
	integrationBranch  = "taskhub/G001"
	integrationBranch2 = "taskhub/G002"
)

func gitCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitCommand(dir, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %q failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func gitSucceeds(t *testing.T, dir string, args ...string) bool {
	t.Helper()
	_, err := gitCommand(dir, args...).CombinedOutput()
	return err == nil
}

func newRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "config", "user.name", "TestUser")
	runGit(t, repo, "config", "user.email", "test@example.com")
	writeFile(t, filepath.Join(repo, "README.md"), "base\n")
	writeFile(t, filepath.Join(repo, "shared.txt"), "line1\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")
	// The user keeps working while tasks run: this file must never be touched.
	writeFile(t, filepath.Join(repo, "user_note.txt"), "user work in progress\n")
	return repo
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %q: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return string(data)
}

func shortHead(t *testing.T, dir string) string {
	t.Helper()
	return runGit(t, dir, "rev-parse", "--short", "HEAD")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// foldedTaskBranch mirrors the package rule for task branch refs that cannot
// exist literally: git stores local branches as a directory hierarchy, so a
// branch nested below the integration branch (taskhub/G001/G001-T01) collides
// with it (taskhub/G001) and is folded into taskhub/G001--G001-T01.
func foldedTaskBranch(integration, task string) string {
	base := strings.TrimSuffix(integration, "/")
	rest, nested := strings.CutPrefix(task, base+"/")
	if !nested {
		return task
	}
	if rest == "" {
		return base + "--task"
	}
	return base + "--" + strings.ReplaceAll(rest, "/", "--")
}

func branchRefExists(t *testing.T, repo, branch string) bool {
	t.Helper()
	return gitSucceeds(t, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
}

func mergeHeadPresent(t *testing.T, dir string) bool {
	t.Helper()
	return gitSucceeds(t, dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func requireFileInBranch(t *testing.T, repo, branch, file string) {
	t.Helper()
	if !gitSucceeds(t, repo, "cat-file", "-e", branch+":"+file) {
		t.Fatalf("branch %q does not contain %q", branch, file)
	}
}

func mergeWorktreeLeftovers(t *testing.T, repo string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repo, ".worktrees"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read worktrees dir: %v", err)
	}
	var leftovers []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "_merge_") {
			leftovers = append(leftovers, entry.Name())
		}
	}
	return leftovers
}

func TestEnsureIntegrationBranchIdempotent(t *testing.T) {
	repo := newRepo(t)
	base := shortHead(t, repo)
	ctx := context.Background()
	mgr := gitwt.NewManager()

	first, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)
	if first != base {
		t.Fatalf("first hash = %q, want base commit %q", first, base)
	}

	second, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, "")
	requireNoError(t, err)
	if second != first {
		t.Fatalf("repeat hash = %q, want %q (idempotent)", second, first)
	}
	if got := runGit(t, repo, "rev-parse", "--short", integrationBranch); got != base {
		t.Fatalf("integration branch = %q, want %q", got, base)
	}

	// A second group branch anchored at the same base is created from it.
	other, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch2, base)
	requireNoError(t, err)
	if other != base {
		t.Fatalf("second group hash = %q, want %q", other, base)
	}

	// Creating the integration branch never moves the user's checkout.
	if got := runGit(t, repo, "branch", "--show-current"); got != "main" {
		t.Fatalf("current branch = %q, want main", got)
	}
	if got := shortHead(t, repo); got != base {
		t.Fatalf("HEAD moved to %q, want %q", got, base)
	}
	if got := readFile(t, filepath.Join(repo, "user_note.txt")); got != "user work in progress\n" {
		t.Fatalf("user uncommitted file changed: %q", got)
	}

	if _, err := mgr.EnsureIntegrationBranch(ctx, repo, "bad..branch", base); !errors.Is(err, gitwt.ErrInvalidRepository) {
		t.Fatalf("invalid branch name error = %v, want ErrInvalidRepository", err)
	}
	// An existing branch ignores the base argument; a new branch with an
	// unknown base must fail instead of silently using something else.
	if _, err := mgr.EnsureIntegrationBranch(ctx, repo, "taskhub/G003", "deadbeef00"); err == nil {
		t.Fatal("unknown base commit must fail for a new branch")
	}
}

func TestCreateWorktreeIsIdempotentAndPreservesGitignore(t *testing.T) {
	repo := newRepo(t)
	base := shortHead(t, repo)
	writeFile(t, filepath.Join(repo, ".gitignore"), "node_modules/\n*.log")
	ctx := context.Background()
	mgr := gitwt.NewManager()

	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)

	worktree := filepath.Join(repo, ".worktrees", "G001-T01")
	taskBranch := integrationBranch + "/G001-T01"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, worktree))

	if !exists(worktree) {
		t.Fatal("worktree directory was not created")
	}
	if got := runGit(t, worktree, "branch", "--show-current"); got != foldedTaskBranch(integrationBranch, taskBranch) {
		t.Fatalf("worktree branch = %q, want %q", got, foldedTaskBranch(integrationBranch, taskBranch))
	}
	if got := shortHead(t, worktree); got != base {
		t.Fatalf("worktree HEAD = %q, want integration head %q", got, base)
	}

	ignored := readFile(t, filepath.Join(repo, ".gitignore"))
	for _, kept := range []string{"node_modules/", "*.log"} {
		if !strings.Contains(ignored, kept) {
			t.Fatalf(".gitignore lost %q:\n%s", kept, ignored)
		}
	}
	if got := strings.Count(ignored, ".worktrees/"); got != 1 {
		t.Fatalf(".gitignore has %d worktree entries, want 1:\n%s", got, ignored)
	}

	// Repeating the call must not fail nor duplicate the ignore entry.
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, worktree))
	if got := strings.Count(readFile(t, filepath.Join(repo, ".gitignore")), ".worktrees/"); got != 1 {
		t.Fatalf(".gitignore has %d worktree entries after repeat, want 1", got)
	}

	// An existing task branch is reused instead of recreated. The literal name
	// nests below the integration branch, so the package fold rule names it.
	reusedBranch := integrationBranch + "/G001-T02"
	runGit(t, repo, "branch", foldedTaskBranch(integrationBranch, reusedBranch), integrationBranch)
	reusedPath := filepath.Join(repo, ".worktrees", "G001-T02")
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, reusedBranch, reusedPath))
	if got := shortHead(t, reusedPath); got != base {
		t.Fatalf("reused worktree HEAD = %q, want %q", got, base)
	}
	if got := runGit(t, reusedPath, "branch", "--show-current"); got != foldedTaskBranch(integrationBranch, reusedBranch) {
		t.Fatalf("reused worktree branch = %q, want %q", got, foldedTaskBranch(integrationBranch, reusedBranch))
	}

	// An integration branch that does not exist is rejected.
	missing := filepath.Join(repo, ".worktrees", "G001-T99")
	if err := mgr.CreateWorktree(ctx, repo, "taskhub/missing", "taskhub/missing/G001-T99", missing); err == nil {
		t.Fatal("worktree on a missing integration branch must fail")
	}

	if got := runGit(t, repo, "branch", "--show-current"); got != "main" {
		t.Fatalf("current branch = %q, want main", got)
	}
	if got := readFile(t, filepath.Join(repo, "user_note.txt")); got != "user work in progress\n" {
		t.Fatalf("user uncommitted file changed: %q", got)
	}
}

func TestCreateWorktreeCreatesMissingGitignore(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, shortHead(t, repo))
	requireNoError(t, err)
	if exists(filepath.Join(repo, ".gitignore")) {
		t.Fatal("test precondition: .gitignore should not exist")
	}
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, integrationBranch+"/G001-T01", filepath.Join(repo, ".worktrees", "G001-T01")))
	if got := readFile(t, filepath.Join(repo, ".gitignore")); got != ".worktrees/\n" {
		t.Fatalf(".gitignore = %q, want only the worktree entry", got)
	}
}

func TestCommitAndMergeWithoutChanges(t *testing.T) {
	repo := newRepo(t)
	base := shortHead(t, repo)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)

	worktree := filepath.Join(repo, ".worktrees", "G001-T01")
	taskBranch := integrationBranch + "/G001-T01"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, worktree))

	result, err := mgr.CommitAndMerge(ctx, repo, integrationBranch, taskBranch, worktree, "chore: nothing to do")
	requireNoError(t, err)
	if result == nil || result.Conflict {
		t.Fatalf("result = %+v, want a clean merge", result)
	}
	if result.CommitSHA != base {
		t.Fatalf("commit sha = %q, want unchanged integration head %q", result.CommitSHA, base)
	}
	if exists(worktree) {
		t.Fatal("merged worktree must be removed")
	}
	if branchRefExists(t, repo, foldedTaskBranch(integrationBranch, taskBranch)) {
		t.Fatalf("task branch %q must be deleted after merge", foldedTaskBranch(integrationBranch, taskBranch))
	}
	if got := shortHead(t, repo); got != base {
		t.Fatalf("main HEAD = %q, want %q", got, base)
	}
	if leftovers := mergeWorktreeLeftovers(t, repo); len(leftovers) != 0 {
		t.Fatalf("temporary merge worktrees left behind: %v", leftovers)
	}
}

func TestCommitAndMergeConflictAbortsAndKeepsWorktree(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch2, shortHead(t, repo))
	requireNoError(t, err)

	worktreeA := filepath.Join(repo, ".worktrees", "G002-T01")
	worktreeB := filepath.Join(repo, ".worktrees", "G002-T02")
	branchA := integrationBranch2 + "/G002-T01"
	branchB := integrationBranch2 + "/G002-T02"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch2, branchA, worktreeA))
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch2, branchB, worktreeB))
	writeFile(t, filepath.Join(worktreeA, "shared.txt"), "change from A\n")
	writeFile(t, filepath.Join(worktreeB, "shared.txt"), "change from B\n")

	first, err := mgr.CommitAndMerge(ctx, repo, integrationBranch2, branchA, worktreeA, "feat: A")
	requireNoError(t, err)
	if first.Conflict {
		t.Fatalf("first merge conflicted: %+v", first)
	}

	conflicted, err := mgr.CommitAndMerge(ctx, repo, integrationBranch2, branchB, worktreeB, "feat: B")
	requireNoError(t, err)
	if conflicted == nil || !conflicted.Conflict {
		t.Fatalf("second merge = %+v, want Conflict=true", conflicted)
	}
	if !slices.Contains(conflicted.ConflictFiles, "shared.txt") {
		t.Fatalf("conflict files = %v, want shared.txt", conflicted.ConflictFiles)
	}
	if got := runGit(t, repo, "rev-parse", "--short", integrationBranch2); got != first.CommitSHA {
		t.Fatalf("integration branch moved during a conflicted merge: %q, want %q", got, first.CommitSHA)
	}
	if mergeHeadPresent(t, repo) {
		t.Fatal("main repository must not be left in a merge state")
	}
	if !exists(worktreeB) {
		t.Fatal("conflicted task worktree must be kept for rework")
	}
	if !branchRefExists(t, repo, foldedTaskBranch(integrationBranch2, branchB)) {
		t.Fatalf("conflicted task branch %q must be kept for rework", foldedTaskBranch(integrationBranch2, branchB))
	}
	if leftovers := mergeWorktreeLeftovers(t, repo); len(leftovers) != 0 {
		t.Fatalf("temporary merge worktrees left behind: %v", leftovers)
	}

	// After the rework resolves the conflict the same worktree merges cleanly.
	writeFile(t, filepath.Join(worktreeB, "shared.txt"), "change from A\n")
	resolved, err := mgr.CommitAndMerge(ctx, repo, integrationBranch2, branchB, worktreeB, "fix: resolve conflict")
	requireNoError(t, err)
	if resolved.Conflict {
		t.Fatalf("rework merge conflicted again: %+v", resolved)
	}
	if exists(worktreeB) {
		t.Fatal("reworked worktree must be removed after a successful merge")
	}
}

func TestReconcileRepoAbortsResidualMerge(t *testing.T) {
	repo := newRepo(t)
	base := shortHead(t, repo)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)

	worktreeA := filepath.Join(repo, ".worktrees", "G001-T01")
	worktreeB := filepath.Join(repo, ".worktrees", "G001-T02")
	branchA := integrationBranch + "/G001-T01"
	branchB := integrationBranch + "/G001-T02"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, branchA, worktreeA))
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, branchB, worktreeB))

	writeFile(t, filepath.Join(worktreeA, "shared.txt"), "from T01\n")
	runGit(t, worktreeA, "add", "-A")
	runGit(t, worktreeA, "commit", "-m", "feat: T01")
	writeFile(t, filepath.Join(worktreeB, "shared.txt"), "from T02\n")
	runGit(t, worktreeB, "add", "-A")
	runGit(t, worktreeB, "commit", "-m", "feat: T02")

	// Simulate a crash in the middle of a merge: a real conflicting merge is
	// started inside the task worktree and left unfinished.
	if _, err := gitCommand(worktreeB, "merge", foldedTaskBranch(integrationBranch, branchA)).CombinedOutput(); err == nil {
		t.Fatal("test setup: merging two conflicting branches should fail")
	}
	if !mergeHeadPresent(t, worktreeB) {
		t.Fatal("test setup: MERGE_HEAD should exist after a conflicted merge")
	}

	strayDir := filepath.Join(repo, ".worktrees", "not-a-worktree")
	requireNoError(t, os.MkdirAll(strayDir, 0o755))
	missing := filepath.Join(repo, ".worktrees", "G001-T99")

	report, err := mgr.ReconcileRepo(ctx, repo, []string{worktreeA, worktreeB, missing})
	requireNoError(t, err)
	if !slices.Contains(report.AbortedMergeWorktrees, worktreeB) {
		t.Fatalf("aborted merge worktrees = %v, want %q", report.AbortedMergeWorktrees, worktreeB)
	}
	if !slices.Contains(report.MissingWorktrees, missing) {
		t.Fatalf("missing worktrees = %v, want %q", report.MissingWorktrees, missing)
	}
	if mergeHeadPresent(t, worktreeB) {
		t.Fatal("reconcile must abort the residual merge")
	}
	if status := runGit(t, worktreeB, "status", "--porcelain"); status != "" {
		t.Fatalf("worktree still dirty after reconcile: %q", status)
	}
	if !exists(worktreeA) || !exists(worktreeB) {
		t.Fatal("reconcile must not remove healthy worktrees")
	}
	if !exists(strayDir) {
		t.Fatal("reconcile must not delete directories it does not own")
	}
	if got := readFile(t, filepath.Join(repo, "user_note.txt")); got != "user work in progress\n" {
		t.Fatalf("user uncommitted file changed: %q", got)
	}
}

func TestInvalidRepositoryPathRejected(t *testing.T) {
	ctx := context.Background()
	mgr := gitwt.NewManager()

	notGit := t.TempDir()
	regularFile := filepath.Join(t.TempDir(), "file.txt")
	writeFile(t, regularFile, "x\n")
	missingDir := filepath.Join(t.TempDir(), "missing")

	cases := []struct {
		name string
		repo string
	}{
		{name: "empty", repo: ""},
		{name: "blank", repo: "   "},
		{name: "missing", repo: missingDir},
		{name: "regular file", repo: regularFile},
		{name: "not a git repository", repo: notGit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := mgr.EnsureIntegrationBranch(ctx, tc.repo, integrationBranch, "HEAD"); !errors.Is(err, gitwt.ErrInvalidRepository) {
				t.Fatalf("EnsureIntegrationBranch error = %v, want ErrInvalidRepository", err)
			}
			if err := mgr.CreateWorktree(ctx, tc.repo, integrationBranch, integrationBranch+"/G001-T01", filepath.Join(notGit, "wt")); !errors.Is(err, gitwt.ErrInvalidRepository) {
				t.Fatalf("CreateWorktree error = %v, want ErrInvalidRepository", err)
			}
			if _, err := mgr.CommitAndMerge(ctx, tc.repo, integrationBranch, integrationBranch+"/G001-T01", filepath.Join(notGit, "wt"), "msg"); !errors.Is(err, gitwt.ErrInvalidRepository) {
				t.Fatalf("CommitAndMerge error = %v, want ErrInvalidRepository", err)
			}
			if err := mgr.RemoveWorktree(ctx, tc.repo, filepath.Join(notGit, "wt")); !errors.Is(err, gitwt.ErrInvalidRepository) {
				t.Fatalf("RemoveWorktree error = %v, want ErrInvalidRepository", err)
			}
			if _, err := mgr.ReconcileRepo(ctx, tc.repo, nil); !errors.Is(err, gitwt.ErrInvalidRepository) {
				t.Fatalf("ReconcileRepo error = %v, want ErrInvalidRepository", err)
			}
		})
	}
}

func TestRemoveWorktreeIsIdempotent(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, shortHead(t, repo))
	requireNoError(t, err)
	worktree := filepath.Join(repo, ".worktrees", "G001-T01")
	taskBranch := integrationBranch + "/G001-T01"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, worktree))

	requireNoError(t, mgr.RemoveWorktree(ctx, repo, worktree))
	if exists(worktree) {
		t.Fatal("worktree directory must be gone after RemoveWorktree")
	}
	requireNoError(t, mgr.RemoveWorktree(ctx, repo, worktree))
	if !branchRefExists(t, repo, foldedTaskBranch(integrationBranch, taskBranch)) {
		t.Fatalf("RemoveWorktree must keep branch %q", foldedTaskBranch(integrationBranch, taskBranch))
	}
	if got := runGit(t, repo, "branch", "--show-current"); got != "main" {
		t.Fatalf("current branch = %q, want main", got)
	}
}

func TestCommitAndMergeRejectsWorktreeOnOtherBranch(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	base := shortHead(t, repo)
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)
	worktree := filepath.Join(repo, ".worktrees", "G001-T01")
	taskBranch := integrationBranch + "/G001-T01"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, worktree))
	runGit(t, worktree, "checkout", "-b", "unexpected-branch")

	if _, err := mgr.CommitAndMerge(ctx, repo, integrationBranch, taskBranch, worktree, "msg"); !errors.Is(err, gitwt.ErrWorktreeExists) {
		t.Fatalf("CommitAndMerge error = %v, want ErrWorktreeExists", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "README.md")); err != nil {
		t.Fatalf("rejected merge must not touch the worktree: %v", err)
	}
	requireNoError(t, mgr.RemoveWorktree(ctx, repo, worktree))
}

func TestConcurrentMergesIntoSameRepository(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	base := shortHead(t, repo)
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)

	worktreeB := filepath.Join(repo, ".worktrees", "G001-T02")
	worktreeC := filepath.Join(repo, ".worktrees", "G001-T03")
	branchB := integrationBranch + "/G001-T02"
	branchC := integrationBranch + "/G001-T03"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, branchB, worktreeB))
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, branchC, worktreeC))
	writeFile(t, filepath.Join(worktreeB, "b.txt"), "from B\n")
	writeFile(t, filepath.Join(worktreeC, "c.txt"), "from C\n")

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, item := range []struct{ branch, worktree, message string }{
		{branchB, worktreeB, "feat: B"},
		{branchC, worktreeC, "feat: C"},
	} {
		wg.Add(1)
		go func(item struct{ branch, worktree, message string }) {
			defer wg.Done()
			result, err := mgr.CommitAndMerge(ctx, repo, integrationBranch, item.branch, item.worktree, item.message)
			if err != nil {
				errs <- err
				return
			}
			if result.Conflict {
				errs <- errors.New("unexpected conflict on " + item.branch)
			}
		}(item)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent merge failed: %v", err)
	}

	requireFileInBranch(t, repo, integrationBranch, "b.txt")
	requireFileInBranch(t, repo, integrationBranch, "c.txt")
	if exists(worktreeB) || exists(worktreeC) {
		t.Fatal("both merged worktrees must be removed")
	}
	if leftovers := mergeWorktreeLeftovers(t, repo); len(leftovers) != 0 {
		t.Fatalf("temporary merge worktrees left behind: %v", leftovers)
	}
	if got := shortHead(t, repo); got != base {
		t.Fatalf("main HEAD = %q, want %q", got, base)
	}
	if got := readFile(t, filepath.Join(repo, "user_note.txt")); got != "user work in progress\n" {
		t.Fatalf("user uncommitted file changed: %q", got)
	}
}

func TestConcurrentMergesInDifferentRepositories(t *testing.T) {
	ctx := context.Background()
	mgr := gitwt.NewManager()
	repos := []struct {
		repo     string
		base     string
		worktree string
		branch   string
		file     string
	}{}
	for i := 0; i < 2; i++ {
		repo := newRepo(t)
		base := shortHead(t, repo)
		_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
		requireNoError(t, err)
		worktree := filepath.Join(repo, ".worktrees", "G001-T01")
		branch := integrationBranch + "/G001-T01"
		requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, branch, worktree))
		file := "task" + string(rune('a'+i)) + ".txt"
		writeFile(t, filepath.Join(worktree, file), "content\n")
		repos = append(repos, struct {
			repo     string
			base     string
			worktree string
			branch   string
			file     string
		}{repo: repo, base: base, worktree: worktree, branch: branch, file: file})
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(repos))
	for _, item := range repos {
		wg.Add(1)
		go func(repo, worktree, branch, file string) {
			defer wg.Done()
			if _, err := mgr.CommitAndMerge(ctx, repo, integrationBranch, branch, worktree, "feat: "+file); err != nil {
				errs <- err
			}
		}(item.repo, item.worktree, item.branch, item.file)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("merge in an independent repository failed: %v", err)
	}
	for _, item := range repos {
		requireFileInBranch(t, item.repo, integrationBranch, item.file)
		if exists(item.worktree) {
			t.Fatalf("worktree %q must be removed", item.worktree)
		}
		if got := shortHead(t, item.repo); got != item.base {
			t.Fatalf("main HEAD = %q, want %q", got, item.base)
		}
	}
}

func TestCreateWorktreeKeepsLiteralTaskBranchWhenItDoesNotNest(t *testing.T) {
	repo := newRepo(t)
	base := shortHead(t, repo)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, base)
	requireNoError(t, err)

	worktree := filepath.Join(repo, ".worktrees", "G001-T01")
	taskBranch := "taskhub-tasks/G001-T01" // does not nest below the integration branch
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, worktree))
	if got := runGit(t, worktree, "branch", "--show-current"); got != taskBranch {
		t.Fatalf("worktree branch = %q, want literal %q", got, taskBranch)
	}

	writeFile(t, filepath.Join(worktree, "literal.txt"), "literal\n")
	result, err := mgr.CommitAndMerge(ctx, repo, integrationBranch, taskBranch, worktree, "feat: literal")
	requireNoError(t, err)
	if result.Conflict || result.CommitSHA == "" {
		t.Fatalf("result = %+v, want a clean merge", result)
	}
	requireFileInBranch(t, repo, integrationBranch, "literal.txt")
	if branchRefExists(t, repo, taskBranch) {
		t.Fatalf("literal task branch %q must be deleted after merge", taskBranch)
	}
}

func TestCreateWorktreeFailureLeavesNoSideEffects(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, shortHead(t, repo))
	requireNoError(t, err)

	worktree := filepath.Join(repo, ".worktrees", "G001-T99")
	err = mgr.CreateWorktree(ctx, repo, "taskhub/missing", "taskhub/missing/G001-T99", worktree)
	if !errors.Is(err, gitwt.ErrInvalidRepository) {
		t.Fatalf("error = %v, want ErrInvalidRepository", err)
	}
	if exists(filepath.Join(repo, ".gitignore")) {
		t.Fatal("a rejected CreateWorktree must not write .gitignore")
	}
	if exists(filepath.Join(repo, ".worktrees")) {
		t.Fatal("a rejected CreateWorktree must not create the worktree directory")
	}
	if _, err := mgr.EnsureIntegrationBranch(ctx, repo, "taskhub/G003", "deadbeef00"); err == nil {
		t.Fatal("unknown base commit must fail for a new branch")
	}
	if branchRefExists(t, repo, "taskhub/G003") {
		t.Fatal("a failed EnsureIntegrationBranch must not leave a branch behind")
	}
}

func TestReconcileRepoIgnoresForeignWorktree(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, shortHead(t, repo))
	requireNoError(t, err)

	// A different repository that happens to live under this repository's
	// worktree directory, with a real interrupted merge inside it.
	foreign := filepath.Join(repo, ".worktrees", "foreign")
	requireNoError(t, os.MkdirAll(foreign, 0o755))
	runGit(t, foreign, "init", "-b", "main")
	runGit(t, foreign, "config", "user.name", "OtherUser")
	runGit(t, foreign, "config", "user.email", "other@local")
	writeFile(t, filepath.Join(foreign, "shared.txt"), "base\n")
	runGit(t, foreign, "add", "-A")
	runGit(t, foreign, "commit", "-m", "base")
	runGit(t, foreign, "checkout", "-b", "side")
	writeFile(t, filepath.Join(foreign, "shared.txt"), "side\n")
	runGit(t, foreign, "add", "-A")
	runGit(t, foreign, "commit", "-m", "side")
	runGit(t, foreign, "checkout", "main")
	writeFile(t, filepath.Join(foreign, "shared.txt"), "main\n")
	runGit(t, foreign, "add", "-A")
	runGit(t, foreign, "commit", "-m", "main")
	if _, err := gitCommand(foreign, "merge", "side").CombinedOutput(); err == nil {
		t.Fatal("test setup: merging conflicting branches should fail")
	}
	if !mergeHeadPresent(t, foreign) {
		t.Fatal("test setup: foreign repository should be mid-merge")
	}

	report, err := mgr.ReconcileRepo(ctx, repo, nil)
	requireNoError(t, err)
	if len(report.AbortedMergeWorktrees) != 0 {
		t.Fatalf("reconcile aborted a foreign worktree: %v", report.AbortedMergeWorktrees)
	}
	if !mergeHeadPresent(t, foreign) {
		t.Fatal("reconcile must not abort a merge in another repository")
	}
	if !exists(foreign) {
		t.Fatal("reconcile must not remove a worktree of another repository")
	}
}

func TestCreateWorktreeExistingWorktreeIsIdempotentRegardlessOfIntegrationBranch(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integrationBranch, shortHead(t, repo))
	requireNoError(t, err)
	worktree := filepath.Join(repo, ".worktrees", "G001-T01")
	taskBranch := integrationBranch + "/G001-T01"
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, worktree))

	// The worktree is already the desired state, so a missing integration branch
	// must not turn an idempotent call into an error.
	runGit(t, repo, "branch", "-D", integrationBranch)
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integrationBranch, taskBranch, worktree))
	if !exists(filepath.Join(worktree, "README.md")) {
		t.Fatal("existing worktree must be left untouched")
	}
}
