package gitwt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// defaultPatchMaxBytes is the default total patch budget for CollectPatchDiff.
	defaultPatchMaxBytes = 512 * 1024
	// maxFilePatchBytes is the per-file patch budget for CollectPatchDiff.
	maxFilePatchBytes = 64 * 1024
	// defaultFinishStrategy is used when FinishOptions.Strategy is empty.
	defaultFinishStrategy = "merge"
)

// FilePatch describes the patch of one file in a PatchDiffReport.
type FilePatch struct {
	Path      string `json:"path"`
	Status    string `json:"status"` // A | M | D | R | ?
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch"`
	Truncated bool   `json:"truncated,omitempty"`
}

// PatchDiffReport is a structured line-level diff between a base and a target
// revision, or between a base and the working tree when targetRef is empty.
type PatchDiffReport struct {
	Available    bool        `json:"available"`
	BaseRef      string      `json:"base_ref"`
	TargetRef    string      `json:"target_ref"`
	TotalFiles   int         `json:"total_files"`
	TotalAdded   int         `json:"total_added"`
	TotalDeleted int         `json:"total_deleted"`
	Truncated    bool        `json:"truncated"`
	Files        []FilePatch `json:"files"`
}

// FinishOptions configures FinishIntegrationBranch.
type FinishOptions struct {
	TargetBranch string // 为空则取当前主仓检出分支（拒绝 detached HEAD）
	Strategy     string // "merge"（默认 --no-ff） | "squash" | "ff-only"
	CommitMsg    string
	DeleteBranch bool        // 合入成功后删除 integrationBranch
	GitIdentity  GitIdentity // 可选：临时提交身份（未配置 git user.name/email 时提供）
}

// FinishResult reports the outcome of finishing an integration branch.
type FinishResult struct {
	TargetBranch      string   `json:"target_branch"`
	IntegrationBranch string   `json:"integration_branch"`
	Strategy          string   `json:"strategy"`
	CommitSHA         string   `json:"commit_sha"`
	BranchDeleted     bool     `json:"branch_deleted"`
	Conflict          bool     `json:"conflict"`
	ConflictFiles     []string `json:"conflict_files"`
}

// diffEntry is the internal bookkeeping for one file in a diff.
type diffEntry struct {
	path        string
	oldPath     string
	status      string
	additions   int
	deletions   int
	countsKnown bool
	untracked   bool
}

// CollectPatchDiff collects a structured line-level diff of dir.
//
// targetRef non-empty diffs <baseRef>..<targetRef>; an empty targetRef diffs
// the working tree (including uncommitted and untracked changes) against
// baseRef. Patches are capped at 64KB per file and maxBytes (default 512KB) in
// total, marking truncated patches and the report itself.
func CollectPatchDiff(ctx context.Context, dir, baseRef, targetRef string, maxBytes int) (*PatchDiffReport, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	dirAbs, err := absolutePath(dir, "diff directory")
	if err != nil {
		return nil, err
	}
	if err := requireDirectory(dirAbs, "diff directory"); err != nil {
		return nil, err
	}
	report := &PatchDiffReport{
		BaseRef:   strings.TrimSpace(baseRef),
		TargetRef: strings.TrimSpace(targetRef),
		Files:     []FilePatch{},
	}
	if report.BaseRef == "" {
		report.BaseRef = "HEAD"
	}
	if !IsGitRepository(ctx, dirAbs) {
		return report, nil
	}
	limit := maxBytes
	if limit <= 0 {
		limit = defaultPatchMaxBytes
	}
	entries, err := collectDiffEntries(ctx, dirAbs, report.BaseRef, report.TargetRef)
	if err != nil {
		return nil, err
	}
	if report.TargetRef == "" {
		untracked, untrackedErr := listUntrackedFiles(ctx, dirAbs)
		if untrackedErr != nil {
			return nil, untrackedErr
		}
		for _, rel := range untracked {
			entries = append(entries, &diffEntry{path: rel, status: "A", untracked: true})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].path < entries[j].path })
	report.Available = true
	report.TotalFiles = len(entries)

	usedBytes := 0
	for _, entry := range entries {
		patch, additions, deletions, patchErr := collectEntryPatch(ctx, dirAbs, report.BaseRef, report.TargetRef, entry)
		if patchErr != nil {
			return nil, patchErr
		}
		if !entry.countsKnown {
			entry.additions = additions
			entry.deletions = deletions
		}
		filePatch := FilePatch{
			Path:      entry.path,
			Status:    entry.status,
			Additions: entry.additions,
			Deletions: entry.deletions,
		}
		if len(patch) > maxFilePatchBytes {
			patch = truncateValidUTF8(patch, maxFilePatchBytes)
			filePatch.Truncated = true
			report.Truncated = true
		}
		remaining := limit - usedBytes
		if remaining < 0 {
			remaining = 0
		}
		if len(patch) > remaining {
			patch = truncateValidUTF8(patch, remaining)
			filePatch.Truncated = true
			report.Truncated = true
		}
		usedBytes += len(patch)
		filePatch.Patch = patch
		report.Files = append(report.Files, filePatch)
		report.TotalAdded += filePatch.Additions
		report.TotalDeleted += filePatch.Deletions
	}
	return report, nil
}

// collectDiffEntries runs git diff --name-status and --numstat for the given
// revisions and returns one entry per changed path.
func collectDiffEntries(ctx context.Context, dir, baseRef, targetRef string) ([]*diffEntry, error) {
	rev := baseRef
	if targetRef != "" {
		rev = baseRef + ".." + targetRef
	}
	nameRes := execGit(ctx, dir, "--literal-pathspecs", "diff", "--name-status", "-z", rev)
	if !nameRes.ok() {
		return nil, nameRes.failure("diff --name-status "+rev, dir)
	}
	entries, err := parseNameStatusZ(nameRes.stdout)
	if err != nil {
		return nil, err
	}
	numRes := execGit(ctx, dir, "--literal-pathspecs", "diff", "--numstat", "-z", rev)
	if !numRes.ok() {
		return nil, numRes.failure("diff --numstat "+rev, dir)
	}
	counts := parseNumstatZ(numRes.stdout)
	for _, entry := range entries {
		if countsForPath, ok := counts[entry.path]; ok {
			entry.additions = countsForPath[0]
			entry.deletions = countsForPath[1]
			entry.countsKnown = true
		}
	}
	return entries, nil
}

func parseNameStatusZ(out string) ([]*diffEntry, error) {
	tokens := strings.Split(out, "\x00")
	entries := []*diffEntry{}
	for index := 0; index < len(tokens); {
		statusToken := tokens[index]
		if statusToken == "" {
			index++
			continue
		}
		index++
		code := statusToken[:1]
		entry := &diffEntry{}
		switch code {
		case "R", "C":
			if index+1 >= len(tokens) {
				return nil, fmt.Errorf("gitwt: truncated git diff --name-status output")
			}
			entry.oldPath = tokens[index]
			entry.path = tokens[index+1]
			index += 2
			if code == "R" {
				entry.status = "R"
			} else {
				entry.status = "A"
			}
		default:
			if index >= len(tokens) {
				return nil, fmt.Errorf("gitwt: truncated git diff --name-status output")
			}
			entry.path = tokens[index]
			index++
			entry.status = diffStatusLetter(code)
		}
		entry.path = normalizeRepoPath(entry.path)
		if entry.oldPath != "" {
			entry.oldPath = normalizeRepoPath(entry.oldPath)
		}
		if entry.path == "" {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func diffStatusLetter(code string) string {
	switch code {
	case "A":
		return "A"
	case "D":
		return "D"
	case "M", "T":
		return "M"
	case "R":
		return "R"
	default:
		return "?"
	}
}

func parseNumstatZ(out string) map[string][2]int {
	counts := make(map[string][2]int)
	tokens := strings.Split(out, "\x00")
	for index := 0; index < len(tokens); index++ {
		token := tokens[index]
		if token == "" {
			continue
		}
		parts := strings.SplitN(token, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		rel := parts[2]
		if rel == "" {
			if index+2 >= len(tokens) {
				continue
			}
			rel = tokens[index+2]
			index += 2
		}
		added, addErr := strconv.Atoi(parts[0])
		deleted, delErr := strconv.Atoi(parts[1])
		if addErr != nil || delErr != nil {
			// Binary files report "-" for both counts; leave them as zero.
			continue
		}
		rel = normalizeRepoPath(rel)
		if rel == "" {
			continue
		}
		counts[rel] = [2]int{added, deleted}
	}
	return counts
}

func collectEntryPatch(ctx context.Context, dir, baseRef, targetRef string, entry *diffEntry) (string, int, int, error) {
	if entry.untracked {
		return collectUntrackedPatch(dir, entry.path)
	}
	rev := baseRef
	if targetRef != "" {
		rev = baseRef + ".." + targetRef
	}
	args := []string{"--literal-pathspecs", "diff", "--no-color", "--no-ext-diff", rev, "--"}
	if entry.status == "R" && entry.oldPath != "" {
		args = append(args, entry.oldPath, entry.path)
	} else {
		args = append(args, entry.path)
	}
	res := execGit(ctx, dir, args...)
	if !res.ok() {
		return "", 0, 0, res.failure("diff "+entry.path, dir)
	}
	patch := res.stdout
	if entry.countsKnown {
		return patch, entry.additions, entry.deletions, nil
	}
	added, deleted := countPatchLines(patch)
	return patch, added, deleted, nil
}

func collectUntrackedPatch(dir, rel string) (string, int, int, error) {
	full := filepath.Join(dir, filepath.FromSlash(rel))
	data, err := os.ReadFile(full)
	if err != nil {
		if os.IsNotExist(err) {
			return "", 0, 0, nil
		}
		return "", 0, 0, fmt.Errorf("gitwt: read untracked file %q: %w", full, err)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		patch := fmt.Sprintf("diff --git a/%s b/%s\nnew file mode 100644\nBinary files /dev/null and b/%s differ\n", rel, rel, rel)
		return patch, 0, 0, nil
	}
	return synthesizeNewFilePatch(rel, data)
}

func synthesizeNewFilePatch(rel string, data []byte) (string, int, int, error) {
	var builder strings.Builder
	fmt.Fprintf(&builder, "diff --git a/%s b/%s\n", rel, rel)
	builder.WriteString("new file mode 100644\n")
	if len(data) == 0 {
		return builder.String(), 0, 0, nil
	}
	text := string(data)
	lines := strings.Split(text, "\n")
	trailingNewline := strings.HasSuffix(text, "\n")
	if trailingNewline {
		lines = lines[:len(lines)-1]
	}
	fmt.Fprintf(&builder, "--- /dev/null\n+++ b/%s\n", rel)
	fmt.Fprintf(&builder, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, line := range lines {
		builder.WriteString("+")
		builder.WriteString(line)
		builder.WriteString("\n")
	}
	if !trailingNewline {
		builder.WriteString("\\ No newline at end of file\n")
	}
	return builder.String(), len(lines), 0, nil
}

func countPatchLines(patch string) (int, int) {
	added, deleted := 0, 0
	inHunk := false
	for _, line := range strings.Split(patch, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "@@") {
			inHunk = true
			continue
		}
		if !inHunk {
			continue
		}
		switch {
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			deleted++
		}
	}
	return added, deleted
}

func listUntrackedFiles(ctx context.Context, dir string) ([]string, error) {
	res := execGit(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if !res.ok() {
		return nil, res.failure("ls-files --others", dir)
	}
	files := []string{}
	seen := make(map[string]bool)
	for _, raw := range strings.Split(res.stdout, "\x00") {
		normalized := normalizeRepoPath(raw)
		if normalized == "" || seen[normalized] {
			continue
		}
		seen[normalized] = true
		files = append(files, normalized)
	}
	sort.Strings(files)
	return files, nil
}

// truncateValidUTF8 cuts text to at most max bytes without splitting a UTF-8
// rune.
func truncateValidUTF8(text string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(text) <= max {
		return text
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// FinishIntegrationBranch merges integrationBranch into the main checkout's
// target branch (or opts.TargetBranch) after proving the repository working
// tree is clean (TaskHub's .tasks/ and .worktrees/ are ignored). Conflicts are
// aborted and reported instead of left in the working tree.
func (m *Manager) FinishIntegrationBranch(ctx context.Context, repoPath, integrationBranch string, opts FinishOptions) (*FinishResult, error) {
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
	return m.finishIntegrationBranch(ctx, repo, integrationBranch, opts)
}

func (m *Manager) finishIntegrationBranch(ctx context.Context, repo, integrationBranch string, opts FinishOptions) (*FinishResult, error) {
	integration := strings.TrimSpace(integrationBranch)
	if err := validateBranchName(ctx, repo, integration, "integration branch name"); err != nil {
		return nil, err
	}
	strategy, err := normalizeFinishStrategy(opts.Strategy)
	if err != nil {
		return nil, err
	}
	result := &FinishResult{
		IntegrationBranch: integration,
		Strategy:          strategy,
		ConflictFiles:     []string{},
	}
	exists, err := branchExists(ctx, repo, integration)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: integration branch %q does not exist in %q", ErrInvalidRepository, integration, repo)
	}

	currentBranch := ""
	if res := execGit(ctx, repo, "symbolic-ref", "--quiet", "--short", "HEAD"); res.ok() {
		currentBranch = res.out()
	}
	target := strings.TrimSpace(opts.TargetBranch)
	if target == "" {
		if currentBranch == "" {
			return nil, fmt.Errorf("%w: cannot resolve finish target: repository %q is in detached HEAD state", ErrInvalidRepository, repo)
		}
		target = currentBranch
	} else {
		if err := validateBranchName(ctx, repo, target, "target branch name"); err != nil {
			return nil, err
		}
		targetExists, targetErr := branchExists(ctx, repo, target)
		if targetErr != nil {
			return nil, targetErr
		}
		if !targetExists {
			return nil, fmt.Errorf("%w: target branch %q does not exist in %q", ErrInvalidRepository, target, repo)
		}
	}
	result.TargetBranch = target
	if target == integration {
		return nil, fmt.Errorf("%w: target branch and integration branch are both %q", ErrInvalidRepository, target)
	}

	dirty, err := repoUncommittedPaths(ctx, repo)
	if err != nil {
		return nil, err
	}
	if len(dirty) > 0 {
		return nil, fmt.Errorf("%w: repository %q has uncommitted changes: %s", ErrInvalidRepository, repo, strings.Join(dirty, ", "))
	}

	var idArgs []string
	if strategy == "merge" || strategy == "squash" {
		_, resolvedArgs, idErr := ResolveGitIdentity(ctx, repo, opts.GitIdentity)
		if idErr != nil {
			return nil, idErr
		}
		idArgs = resolvedArgs
	}

	workDir := repo
	cleanup := func() error { return nil }
	if target != currentBranch {
		// The target branch is not checked out in the main worktree, so merge it
		// in a throw-away worktree to leave the main checkout untouched.
		mergeDir, pathErr := newMergeWorktreePath(repo, target)
		if pathErr != nil {
			return nil, pathErr
		}
		if mkErr := os.MkdirAll(filepath.Dir(mergeDir), 0o755); mkErr != nil {
			return nil, fmt.Errorf("gitwt: create merge worktree parent directory for %q: %w", mergeDir, mkErr)
		}
		if addRes := execGit(ctx, repo, "worktree", "add", mergeDir, target); !addRes.ok() {
			execGit(ctx, repo, "worktree", "prune")
			removeEmptyDir(mergeDir)
			return nil, addRes.failure("worktree add "+mergeDir, repo)
		}
		workDir = mergeDir
		cleanup = func() error { return removeMergeWorktree(ctx, repo, mergeDir) }
	}

	var opErr error
	conflict := false
	conflictFiles := []string{}
	switch strategy {
	case "merge":
		message := strings.TrimSpace(opts.CommitMsg)
		if message == "" {
			message = fmt.Sprintf("Merge branch '%s' into %s", integration, target)
		}
		mergeRes := execGitConfig(ctx, workDir, idArgs, "merge", "--no-ff", "-m", message, integration)
		if !mergeRes.ok() {
			if mergeInProgress(ctx, workDir) {
				conflict = true
				conflictFiles = readConflictFiles(ctx, workDir)
				if abortRes := execGit(ctx, workDir, "merge", "--abort"); !abortRes.ok() {
					opErr = abortRes.failure("merge --abort", workDir)
				}
			} else {
				opErr = mergeRes.failure("merge "+integration, workDir)
			}
		}
	case "squash":
		mergeRes := execGit(ctx, workDir, "merge", "--squash", integration)
		if !mergeRes.ok() {
			conflicts := readConflictFiles(ctx, workDir)
			if len(conflicts) > 0 {
				conflict = true
				conflictFiles = conflicts
				if abortRes := execGit(ctx, workDir, "reset", "--merge", "HEAD"); !abortRes.ok() {
					opErr = abortRes.failure("reset --merge HEAD", workDir)
				}
			} else {
				opErr = mergeRes.failure("merge --squash "+integration, workDir)
			}
		} else if staged := execGit(ctx, workDir, "diff", "--cached", "--quiet"); !staged.ok() {
			message := strings.TrimSpace(opts.CommitMsg)
			if message == "" {
				message = fmt.Sprintf("Squash merge %s into %s", integration, target)
			}
			commitRes := execGitConfig(ctx, workDir, idArgs, "commit", "-m", message)
			if !commitRes.ok() {
				opErr = commitRes.failure("commit", workDir)
			}
		}
	case "ff-only":
		mergeRes := execGit(ctx, workDir, "merge", "--ff-only", integration)
		if !mergeRes.ok() {
			opErr = mergeRes.failure("merge --ff-only "+integration, workDir)
		}
	}

	commitSHA := ""
	if opErr == nil && !conflict {
		shaRes := execGit(ctx, workDir, "rev-parse", "--short", target)
		if !shaRes.ok() {
			shaRes = execGit(ctx, workDir, "rev-parse", "--short", "HEAD")
		}
		if !shaRes.ok() {
			opErr = shaRes.failure("rev-parse --short "+target, workDir)
		} else {
			commitSHA = shaRes.out()
		}
	}
	cleanupErr := cleanup()
	if opErr != nil {
		return nil, errors.Join(opErr, cleanupErr)
	}
	if cleanupErr != nil {
		return nil, cleanupErr
	}
	if conflict {
		result.Conflict = true
		result.ConflictFiles = conflictFiles
		return result, nil
	}
	result.CommitSHA = commitSHA
	if opts.DeleteBranch {
		if err := deleteFinishedBranch(ctx, repo, integration, target, strategy); err != nil {
			return result, err
		}
		result.BranchDeleted = true
	}
	return result, nil
}

func normalizeFinishStrategy(raw string) (string, error) {
	strategy := strings.ToLower(strings.TrimSpace(raw))
	switch strategy {
	case "":
		return defaultFinishStrategy, nil
	case "merge", "squash", "ff-only":
		return strategy, nil
	default:
		return "", fmt.Errorf("%w: unsupported finish strategy %q (want merge, squash or ff-only)", ErrInvalidRepository, raw)
	}
}

// repoUncommittedPaths lists paths that make the main checkout dirty, ignoring
// TaskHub's own .tasks/ and .worktrees/ directories.
func repoUncommittedPaths(ctx context.Context, repo string) ([]string, error) {
	res := execGit(ctx, repo, "status", "--porcelain", "-z", "--untracked-files=all")
	if !res.ok() {
		return nil, res.failure("status --porcelain", repo)
	}
	tokens := strings.Split(res.stdout, "\x00")
	dirty := []string{}
	add := func(raw string) {
		normalized := normalizeRepoPath(raw)
		if normalized == "" || excludedScopePath(normalized) {
			return
		}
		dirty = append(dirty, normalized)
	}
	for index := 0; index < len(tokens); index++ {
		entry := tokens[index]
		if len(entry) < 4 {
			continue
		}
		status := entry[:2]
		add(entry[3:])
		if status[0] == 'R' || status[0] == 'C' || status[1] == 'R' || status[1] == 'C' {
			if index+1 < len(tokens) {
				index++
				add(tokens[index])
			}
		}
	}
	if len(dirty) == 0 {
		return dirty, nil
	}
	sort.Strings(dirty)
	out := dirty[:1]
	for _, path := range dirty[1:] {
		if path != out[len(out)-1] {
			out = append(out, path)
		}
	}
	return out, nil
}

func deleteFinishedBranch(ctx context.Context, repo, integration, target, strategy string) error {
	if strategy != "squash" {
		ancestor := execGit(ctx, repo, "merge-base", "--is-ancestor", integration, target)
		if !ancestor.ok() {
			return fmt.Errorf("gitwt: branch %q is not merged into %q, refusing to delete it: %v", integration, target, ancestor.failure("merge-base --is-ancestor", repo))
		}
	}
	res := execGit(ctx, repo, "branch", "-D", integration)
	if !res.ok() {
		return res.failure("branch -D "+integration, repo)
	}
	return nil
}
