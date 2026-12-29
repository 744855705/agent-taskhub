package gitwt_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/gitwt"
)

func newTrackedRepo(t *testing.T) string {
	t.Helper()
	repo := newRepo(t)
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "chore: track test fixtures")
	return repo
}

func newFinishRepo(t *testing.T) string {
	t.Helper()
	repo := newRepo(t)
	writeFile(t, filepath.Join(repo, ".gitignore"), ".worktrees/\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "chore: track test fixtures")
	return repo
}

func advanceIntegration(t *testing.T, repo, integration, file, content string) {
	t.Helper()
	ctx := context.Background()
	mgr := gitwt.NewManager()
	_, err := mgr.EnsureIntegrationBranch(ctx, repo, integration, "HEAD")
	requireNoError(t, err)
	baseName := filepath.Base(file)
	wt := filepath.Join(repo, ".worktrees", "advance-"+baseName)
	branch := integration + "/advance-" + baseName
	requireNoError(t, mgr.CreateWorktree(ctx, repo, integration, branch, wt))
	dest := filepath.Join(wt, file)
	requireNoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
	writeFile(t, dest, content)
	result, err := mgr.CommitAndMerge(ctx, repo, integration, branch, wt, "feat: "+file)
	requireNoError(t, err)
	if result.Conflict {
		t.Fatalf("unexpected conflict advancing integration: %+v", result)
	}
}

func findFilePatch(t *testing.T, report *gitwt.PatchDiffReport, path string) gitwt.FilePatch {
	t.Helper()
	for _, file := range report.Files {
		if file.Path == path {
			return file
		}
	}
	t.Fatalf("patch for %q not found in %+v", path, report.Files)
	return gitwt.FilePatch{}
}

func TestCollectPatchDiffBetweenRefs(t *testing.T) {
	repo := newTrackedRepo(t)
	ctx := context.Background()
	base := shortHead(t, repo)
	runGit(t, repo, "checkout", "-b", "topic")
	writeFile(t, filepath.Join(repo, "README.md"), "changed\n")
	writeFile(t, filepath.Join(repo, "added.txt"), "hello\nworld\n")
	requireNoError(t, os.Remove(filepath.Join(repo, "shared.txt")))
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "topic change")
	runGit(t, repo, "checkout", "main")

	report, err := gitwt.CollectPatchDiff(ctx, repo, base, "topic", 0)
	requireNoError(t, err)
	if !report.Available || report.BaseRef != base || report.TargetRef != "topic" {
		t.Fatalf("report header = %+v", report)
	}
	if report.TotalFiles != 3 || report.TotalAdded != 3 || report.TotalDeleted != 2 {
		t.Fatalf("totals = %d/%d/%d, want 3 files, +3 -2", report.TotalFiles, report.TotalAdded, report.TotalDeleted)
	}
	modified := findFilePatch(t, report, "README.md")
	if modified.Status != "M" || modified.Additions != 1 || modified.Deletions != 1 {
		t.Fatalf("README patch = %+v", modified)
	}
	if !strings.Contains(modified.Patch, "-base") || !strings.Contains(modified.Patch, "+changed") {
		t.Fatalf("README patch content = %q", modified.Patch)
	}
	added := findFilePatch(t, report, "added.txt")
	if added.Status != "A" || added.Additions != 2 || added.Deletions != 0 {
		t.Fatalf("added.txt patch = %+v", added)
	}
	deleted := findFilePatch(t, report, "shared.txt")
	if deleted.Status != "D" || deleted.Deletions != 1 {
		t.Fatalf("shared.txt patch = %+v", deleted)
	}
}

func TestCollectPatchDiffWorkingTreeIncludesUntracked(t *testing.T) {
	repo := newTrackedRepo(t)
	ctx := context.Background()
	base := shortHead(t, repo)
	writeFile(t, filepath.Join(repo, "README.md"), "worktree change\n")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "one\ntwo\nthree\n")

	report, err := gitwt.CollectPatchDiff(ctx, repo, base, "", 0)
	requireNoError(t, err)
	if !report.Available || report.TargetRef != "" {
		t.Fatalf("report header = %+v", report)
	}
	if report.TotalFiles != 2 {
		t.Fatalf("TotalFiles = %d, want 2", report.TotalFiles)
	}
	if report.TotalAdded != 4 || report.TotalDeleted != 1 {
		t.Fatalf("totals = +%d -%d, want +4 -1", report.TotalAdded, report.TotalDeleted)
	}
	untracked := findFilePatch(t, report, "untracked.txt")
	if untracked.Status != "A" || untracked.Additions != 3 {
		t.Fatalf("untracked.txt patch = %+v", untracked)
	}
	if !strings.Contains(untracked.Patch, "+three") {
		t.Fatalf("untracked patch content = %q", untracked.Patch)
	}
	modified := findFilePatch(t, report, "README.md")
	if modified.Status != "M" || modified.Additions != 1 || modified.Deletions != 1 {
		t.Fatalf("README patch = %+v", modified)
	}
}

func TestCollectPatchDiffTruncation(t *testing.T) {
	repo := newTrackedRepo(t)
	ctx := context.Background()
	base := shortHead(t, repo)
	writeFile(t, filepath.Join(repo, "big.txt"), strings.Repeat("x\n", 40000))
	writeFile(t, filepath.Join(repo, "small.txt"), "s\n")

	report, err := gitwt.CollectPatchDiff(ctx, repo, base, "", 20)
	requireNoError(t, err)
	if !report.Truncated {
		t.Fatal("report.Truncated = false, want true")
	}
	total := 0
	for _, file := range report.Files {
		total += len(file.Patch)
	}
	if total > 20 {
		t.Fatalf("total patch bytes = %d, want <= 20", total)
	}
	if !findFilePatch(t, report, "big.txt").Truncated {
		t.Fatal("big.txt patch should be marked truncated")
	}

	report2, err := gitwt.CollectPatchDiff(ctx, repo, base, "", 1024*1024)
	requireNoError(t, err)
	big := findFilePatch(t, report2, "big.txt")
	if len(big.Patch) > 64*1024 {
		t.Fatalf("big.txt patch length = %d, want <= 64KB", len(big.Patch))
	}
	if !big.Truncated || !report2.Truncated {
		t.Fatalf("per-file truncation flags: file=%v report=%v", big.Truncated, report2.Truncated)
	}
}

func TestCollectPatchDiffNonGitUnavailable(t *testing.T) {
	dir := t.TempDir()
	report, err := gitwt.CollectPatchDiff(context.Background(), dir, "HEAD", "", 0)
	requireNoError(t, err)
	if report.Available {
		t.Fatal("Available = true for a non-git directory")
	}
	if len(report.Files) != 0 {
		t.Fatalf("Files = %v, want empty", report.Files)
	}
}

func TestCollectPatchDiffRename(t *testing.T) {
	repo := newTrackedRepo(t)
	ctx := context.Background()
	base := shortHead(t, repo)
	runGit(t, repo, "checkout", "-b", "rename-topic")
	runGit(t, repo, "mv", "README.md", "RENAMED.md")
	runGit(t, repo, "commit", "-m", "rename readme")
	runGit(t, repo, "checkout", "main")

	report, err := gitwt.CollectPatchDiff(ctx, repo, base, "rename-topic", 0)
	requireNoError(t, err)
	if report.TotalFiles != 1 {
		t.Fatalf("TotalFiles = %d, want 1 (rename)", report.TotalFiles)
	}
	renamed := findFilePatch(t, report, "RENAMED.md")
	if renamed.Status != "R" {
		t.Fatalf("status = %q, want R", renamed.Status)
	}
	if renamed.Additions != 0 || renamed.Deletions != 0 {
		t.Fatalf("rename counts = +%d -%d, want 0/0", renamed.Additions, renamed.Deletions)
	}
	if !strings.Contains(renamed.Patch, "rename from README.md") || !strings.Contains(renamed.Patch, "rename to RENAMED.md") {
		t.Fatalf("rename patch = %q", renamed.Patch)
	}
}

func TestFinishIntegrationBranchMerge(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "feature.txt", "feature\n")

	result, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{})
	requireNoError(t, err)
	if result.TargetBranch != "main" || result.IntegrationBranch != integrationBranch || result.Strategy != "merge" {
		t.Fatalf("result = %+v", result)
	}
	if result.CommitSHA == "" || result.Conflict || result.BranchDeleted {
		t.Fatalf("result = %+v", result)
	}
	if got := shortHead(t, repo); got != result.CommitSHA {
		t.Fatalf("main HEAD = %q, want %q", got, result.CommitSHA)
	}
	if got := readFile(t, filepath.Join(repo, "feature.txt")); got != "feature\n" {
		t.Fatalf("merged feature.txt = %q", got)
	}
	if !branchRefExists(t, repo, integrationBranch) {
		t.Fatal("integration branch must be kept without DeleteBranch")
	}
	if got := readFile(t, filepath.Join(repo, "user_note.txt")); got != "user work in progress\n" {
		t.Fatalf("user file changed: %q", got)
	}
	if leftovers := mergeWorktreeLeftovers(t, repo); len(leftovers) != 0 {
		t.Fatalf("temporary merge worktrees left behind: %v", leftovers)
	}
}

func TestFinishIntegrationBranchRejectsDirtyWorktree(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "feature.txt", "feature\n")
	mainHead := shortHead(t, repo)

	writeFile(t, filepath.Join(repo, "README.md"), "dirty\n")
	if _, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{}); err == nil {
		t.Fatal("dirty working tree must be rejected")
	}
	if got := shortHead(t, repo); got != mainHead {
		t.Fatalf("main HEAD moved on dirty rejection: %q, want %q", got, mainHead)
	}
	if got := readFile(t, filepath.Join(repo, "README.md")); got != "dirty\n" {
		t.Fatalf("dirty file was touched: %q", got)
	}

	// Only .tasks/ and .worktrees/ leftovers may be present when finishing.
	writeFile(t, filepath.Join(repo, "README.md"), "base\n")
	requireNoError(t, os.MkdirAll(filepath.Join(repo, ".tasks"), 0o755))
	writeFile(t, filepath.Join(repo, ".tasks", "note.md"), "x\n")
	result, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{})
	requireNoError(t, err)
	if result.Conflict {
		t.Fatalf("unexpected conflict: %+v", result)
	}
	if !exists(filepath.Join(repo, "feature.txt")) {
		t.Fatal("feature file missing after finish")
	}
}

func TestFinishIntegrationBranchSquashAndDelete(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "feature.txt", "feature\n")
	before := shortHead(t, repo)

	result, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{
		Strategy:     "squash",
		CommitMsg:    "squash feature",
		DeleteBranch: true,
	})
	requireNoError(t, err)
	if result.Strategy != "squash" || result.Conflict || !result.BranchDeleted {
		t.Fatalf("result = %+v", result)
	}
	if got := shortHead(t, repo); got != result.CommitSHA || got == before {
		t.Fatalf("main HEAD = %q, result=%q, before=%q", got, result.CommitSHA, before)
	}
	if got := runGit(t, repo, "log", "-1", "--pretty=%s"); got != "squash feature" {
		t.Fatalf("squash commit subject = %q", got)
	}
	if branchRefExists(t, repo, integrationBranch) {
		t.Fatal("integration branch must be deleted when DeleteBranch=true")
	}
	if got := readFile(t, filepath.Join(repo, "feature.txt")); got != "feature\n" {
		t.Fatalf("squashed feature.txt = %q", got)
	}
}

func TestFinishIntegrationBranchFFOnly(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "feature.txt", "feature\n")
	integrationTip := runGit(t, repo, "rev-parse", "--short", integrationBranch)

	result, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{Strategy: "ff-only"})
	requireNoError(t, err)
	if result.Strategy != "ff-only" || result.Conflict {
		t.Fatalf("result = %+v", result)
	}
	if result.CommitSHA != integrationTip {
		t.Fatalf("CommitSHA = %q, want integration tip %q", result.CommitSHA, integrationTip)
	}
	if got := shortHead(t, repo); got != integrationTip {
		t.Fatalf("main HEAD = %q, want %q", got, integrationTip)
	}
}

func TestFinishIntegrationBranchFFOnlyRejectsDivergedHistory(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "feature.txt", "feature\n")
	writeFile(t, filepath.Join(repo, "main-only.txt"), "m\n")
	runGit(t, repo, "add", "main-only.txt")
	runGit(t, repo, "commit", "-m", "main diverges")
	mainHead := shortHead(t, repo)

	if _, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{Strategy: "ff-only"}); err == nil {
		t.Fatal("ff-only must fail when history diverged")
	}
	if got := shortHead(t, repo); got != mainHead {
		t.Fatalf("main HEAD = %q, want unchanged %q", got, mainHead)
	}
}

func TestFinishIntegrationBranchConflictAborts(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "shared.txt", "integration\n")
	writeFile(t, filepath.Join(repo, "shared.txt"), "main\n")
	runGit(t, repo, "add", "shared.txt")
	runGit(t, repo, "commit", "-m", "main change")
	mainHead := shortHead(t, repo)

	result, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{})
	requireNoError(t, err)
	if !result.Conflict || result.CommitSHA != "" {
		t.Fatalf("result = %+v, want conflict", result)
	}
	if !slices.Contains(result.ConflictFiles, "shared.txt") {
		t.Fatalf("ConflictFiles = %v, want shared.txt", result.ConflictFiles)
	}
	if got := shortHead(t, repo); got != mainHead {
		t.Fatalf("main HEAD moved during conflict: %q, want %q", got, mainHead)
	}
	if mergeHeadPresent(t, repo) {
		t.Fatal("main repository left in a merge state after conflict")
	}
	if status := runGit(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("main repository dirty after conflict abort: %q", status)
	}
	if got := readFile(t, filepath.Join(repo, "shared.txt")); got != "main\n" {
		t.Fatalf("shared.txt = %q, want main content", got)
	}
}

func TestFinishIntegrationBranchSquashConflictAborts(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "shared.txt", "integration\n")
	writeFile(t, filepath.Join(repo, "shared.txt"), "main\n")
	runGit(t, repo, "add", "shared.txt")
	runGit(t, repo, "commit", "-m", "main change")
	mainHead := shortHead(t, repo)

	result, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{Strategy: "squash"})
	requireNoError(t, err)
	if !result.Conflict || result.CommitSHA != "" {
		t.Fatalf("result = %+v, want conflict", result)
	}
	if !slices.Contains(result.ConflictFiles, "shared.txt") {
		t.Fatalf("ConflictFiles = %v, want shared.txt", result.ConflictFiles)
	}
	if got := shortHead(t, repo); got != mainHead {
		t.Fatalf("main HEAD moved during squash conflict: %q, want %q", got, mainHead)
	}
	if status := runGit(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("main repository dirty after squash conflict abort: %q", status)
	}
	if got := readFile(t, filepath.Join(repo, "shared.txt")); got != "main\n" {
		t.Fatalf("shared.txt = %q, want main content", got)
	}
}

func TestFinishIntegrationBranchDetachedHeadRejected(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "feature.txt", "feature\n")
	runGit(t, repo, "checkout", "--detach", "HEAD")

	if _, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{}); err == nil {
		t.Fatal("detached HEAD must be rejected when TargetBranch is empty")
	}
	runGit(t, repo, "checkout", "main")
}

func TestFinishIntegrationBranchExplicitTarget(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	base := shortHead(t, repo)
	runGit(t, repo, "branch", "release", base)
	advanceIntegration(t, repo, integrationBranch, "feature.txt", "feature\n")

	result, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{
		TargetBranch: "release",
		Strategy:     "merge",
		DeleteBranch: true,
	})
	requireNoError(t, err)
	if result.TargetBranch != "release" || result.Conflict || !result.BranchDeleted {
		t.Fatalf("result = %+v", result)
	}
	if got := runGit(t, repo, "rev-parse", "--short", "release"); got != result.CommitSHA {
		t.Fatalf("release tip = %q, want %q", got, result.CommitSHA)
	}
	requireFileInBranch(t, repo, "release", "feature.txt")
	if got := shortHead(t, repo); got != base {
		t.Fatalf("main HEAD moved when target was release: %q, want %q", got, base)
	}
	if got := runGit(t, repo, "branch", "--show-current"); got != "main" {
		t.Fatalf("current branch = %q, want main", got)
	}
	if branchRefExists(t, repo, integrationBranch) {
		t.Fatal("integration branch must be deleted")
	}
	if leftovers := mergeWorktreeLeftovers(t, repo); len(leftovers) != 0 {
		t.Fatalf("temporary merge worktrees left behind: %v", leftovers)
	}
}

func TestFinishIntegrationBranchRejectsUnknownStrategy(t *testing.T) {
	repo := newFinishRepo(t)
	ctx := context.Background()
	mgr := gitwt.NewManager()
	advanceIntegration(t, repo, integrationBranch, "feature.txt", "feature\n")
	if _, err := mgr.FinishIntegrationBranch(ctx, repo, integrationBranch, gitwt.FinishOptions{Strategy: "octopus"}); err == nil {
		t.Fatal("unknown strategy must be rejected")
	}
}
