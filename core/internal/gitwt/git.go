package gitwt

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/procutil"
)

var (
	// ErrInvalidRepository reports a repository path that is not a usable git
	// working tree, or a branch name that git refuses.
	ErrInvalidRepository = errors.New("gitwt: invalid repository")
	// ErrWorktreeExists reports a worktree path occupied by something that is
	// neither a worktree nor an empty slot.
	ErrWorktreeExists = errors.New("gitwt: worktree path unavailable")
	// ErrMissingGitIdentity reports that neither repository/global git config nor
	// an explicit override provides both user.name and user.email.
	ErrMissingGitIdentity = errors.New("gitwt: git commit identity (user.name/user.email) is not configured")
)

// GitIdentity describes a resolved git commit author/committer identity.
type GitIdentity struct {
	Name   string `json:"name"`
	Email  string `json:"email"`
	Source string `json:"source,omitempty"` // "override" | "env" | "git_config"
}

// Valid reports whether both name and email are non-empty.
func (g GitIdentity) Valid() bool {
	return strings.TrimSpace(g.Name) != "" && strings.TrimSpace(g.Email) != ""
}

// gitResult captures one git invocation.
type gitResult struct {
	args   []string
	stdout string
	stderr string
	err    error
}

// ok reports whether git exited with code 0.
func (r gitResult) ok() bool { return r.err == nil }

// out returns the trimmed standard output of the command.
func (r gitResult) out() string { return strings.TrimSpace(r.stdout) }

// failure describes a failed git invocation, keeping git's own diagnostics so
// callers can tell a missing branch from a locked file.
func (r gitResult) failure(action, dir string) error {
	// git writes progress notes before the fatal line, so the last non-empty
	// output line carries the actual reason.
	detail := lastNonEmptyLine(r.stderr)
	if detail == "" {
		detail = lastNonEmptyLine(r.stdout)
	}
	if detail == "" && r.err != nil {
		detail = r.err.Error()
	}
	return fmt.Errorf("gitwt: %s failed in %q (git %s): %s", action, dir, strings.Join(r.args, " "), detail)
}

// execGit runs git in dir with a nil stdin and captures both output streams.
func execGit(ctx context.Context, dir string, args ...string) gitResult {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	procutil.HideWindow(cmd)
	cmd.Dir = dir
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return gitResult{args: args, stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// lastNonEmptyLine returns the last non-blank line of s, trimmed.
func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// checkContext returns ctx.Err() when the caller's context is already done, so
// that a cancelled task never starts mutating a repository.
func checkContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// absolutePath returns the cleaned absolute form of p.
func absolutePath(p, what string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s is empty", ErrInvalidRepository, what)
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %s %q: %v", ErrInvalidRepository, what, p, err)
	}
	return filepath.Clean(abs), nil
}

// resolveRepoRoot validates repoPath and returns its canonical absolute root.
func resolveRepoRoot(ctx context.Context, repoPath string) (string, error) {
	abs, err := absolutePath(repoPath, "repository path")
	if err != nil {
		return "", err
	}
	info, statErr := os.Stat(abs)
	if statErr != nil {
		return "", fmt.Errorf("%w: %q is not accessible: %v", ErrInvalidRepository, abs, statErr)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %q is not a directory", ErrInvalidRepository, abs)
	}
	res := execGit(ctx, abs, "rev-parse", "--show-toplevel")
	if !res.ok() {
		return "", fmt.Errorf("%w: %q is not a git working tree: %v", ErrInvalidRepository, abs, res.failure("rev-parse --show-toplevel", abs))
	}
	top := res.out()
	if top == "" {
		return "", fmt.Errorf("%w: %q reported an empty repository root", ErrInvalidRepository, abs)
	}
	canonical, canonErr := filepath.Abs(top)
	if canonErr != nil {
		return "", fmt.Errorf("%w: resolve repository root %q: %v", ErrInvalidRepository, top, canonErr)
	}
	canonical = filepath.Clean(canonical)
	// Resolve symlinks so one repository always maps to the same mutex key, even
	// when callers reach it through different paths (macOS /var, linked dirs).
	if resolved, resolveErr := filepath.EvalSymlinks(canonical); resolveErr == nil {
		canonical = resolved
	}
	return canonical, nil
}

// validateBranchName rejects branch names git itself would refuse, so callers
// get a typed error instead of an opaque git failure.
func validateBranchName(ctx context.Context, repo, branch, what string) error {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return fmt.Errorf("%w: %s is empty", ErrInvalidRepository, what)
	}
	res := execGit(ctx, repo, "check-ref-format", "--branch", trimmed)
	if !res.ok() {
		return fmt.Errorf("%w: %s %q is not a valid branch name", ErrInvalidRepository, what, trimmed)
	}
	return nil
}

// taskBranchName maps the caller's task branch name onto the ref actually
// created for the task worktree.
//
// git keeps local branches in a directory hierarchy, so a branch and a nested
// branch cannot coexist: once refs/heads/taskhub/G001 exists, git refuses to
// create refs/heads/taskhub/G001/G001-T01 because the integration branch would
// have to be both a file and a directory. Task branches that nest below their
// integration branch are therefore folded into a sibling name by replacing the
// nested separators with "--"; every other name is used verbatim. The mapping is
// pure and stable, so CreateWorktree and CommitAndMerge always agree on it.
func taskBranchName(integrationBranch, taskBranch string) string {
	base := strings.TrimSuffix(integrationBranch, "/")
	if taskBranch == base {
		// Never check the integration branch out as a task worktree: task
		// commits would advance the branch they are supposed to merge into.
		return base + "--task"
	}
	rest, nested := strings.CutPrefix(taskBranch, base+"/")
	if !nested {
		return taskBranch
	}
	rest = strings.ReplaceAll(rest, "/", "--")
	if rest == "" {
		return base + "--task"
	}
	return base + "--" + rest
}

// branchExists reports whether refs/heads/branch exists in the repository.
func branchExists(ctx context.Context, repo, branch string) (bool, error) {
	res := execGit(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if res.ok() {
		return true, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	return false, nil
}

// isWorktreeOf reports whether dir is itself the top level of a worktree that
// belongs to the repository at repo. Subdirectories of a checkout and worktrees
// of other repositories report false, so reconcile never inspects or repairs
// anything this package does not own.
func isWorktreeOf(ctx context.Context, repo, dir string) bool {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return false
	}
	toplevel := execGit(ctx, dir, "rev-parse", "--show-toplevel")
	if !toplevel.ok() {
		return false
	}
	top, absErr := filepath.Abs(toplevel.out())
	if absErr != nil {
		return false
	}
	top = cleanResolved(top)
	dirResolved := cleanResolved(dir)
	if !samePath(top, dirResolved) {
		return false
	}
	wantCommon, wantOK := commonGitDir(ctx, repo)
	gotCommon, gotOK := commonGitDir(ctx, dir)
	if !wantOK || !gotOK {
		return false
	}
	return samePath(wantCommon, gotCommon)
}

// commonGitDir resolves the git directory shared by every worktree of the
// repository that contains dir.
func commonGitDir(ctx context.Context, dir string) (string, bool) {
	res := execGit(ctx, dir, "rev-parse", "--git-common-dir")
	if !res.ok() {
		return "", false
	}
	common := res.out()
	if common == "" {
		return "", false
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	return cleanResolved(common), true
}

// cleanResolved returns an absolute cleaned path with symlinks resolved when
// they can be resolved.
func cleanResolved(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	abs = filepath.Clean(abs)
	if resolved, resolveErr := filepath.EvalSymlinks(abs); resolveErr == nil {
		return resolved
	}
	return abs
}

// samePath compares two paths, folding case on Windows.
func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// mergeInProgress reports whether dir has an interrupted merge recorded in
// MERGE_HEAD.
func mergeInProgress(ctx context.Context, dir string) bool {
	return execGit(ctx, dir, "rev-parse", "-q", "--verify", "MERGE_HEAD").ok()
}

// ensureGitignoreEntry makes sure the repository's .gitignore ignores the task
// worktree directory, leaving every existing line untouched.
func ensureGitignoreEntry(repo string) error {
	path := filepath.Join(repo, ".gitignore")
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("gitwt: read %q: %w", path, err)
	}
	if err == nil && gitignoreCoversWorktrees(string(data)) {
		return nil
	}
	var builder strings.Builder
	builder.Write(data)
	if text := builder.String(); text != "" && !strings.HasSuffix(text, "\n") {
		builder.WriteString("\n")
	}
	builder.WriteString(worktreesIgnoreEntry)
	builder.WriteString("\n")
	if writeErr := os.WriteFile(path, []byte(builder.String()), 0o644); writeErr != nil {
		return fmt.Errorf("gitwt: update %q: %w", path, writeErr)
	}
	return nil
}

// gitignoreCoversWorktrees reports whether an existing .gitignore already
// ignores the task worktree directory, in any of its common spellings.
func gitignoreCoversWorktrees(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		if isWorktreesIgnorePattern(line) {
			return true
		}
	}
	return false
}

// isWorktreesIgnorePattern reports whether one .gitignore line ignores the
// worktree directory.
func isWorktreesIgnorePattern(line string) bool {
	pattern := strings.TrimSpace(line)
	if pattern == "" || strings.HasPrefix(pattern, "#") {
		return false
	}
	pattern = strings.TrimPrefix(pattern, "/")
	pattern = strings.TrimSuffix(pattern, "/")
	return pattern == worktreesDirName
}

// removeEmptyDir removes dir when it exists and holds no entries. git worktree
// add creates the target directory itself, so a failed add can leave an empty
// slot behind.
func removeEmptyDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		return
	}
	_ = os.Remove(dir)
}

// readConflictFiles returns the sorted, de-duplicated unmerged paths of the
// repository at dir.
func readConflictFiles(ctx context.Context, dir string) []string {
	res := execGit(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	if !res.ok() {
		return nil
	}
	var files []string
	for _, line := range strings.Split(res.stdout, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			files = append(files, trimmed)
		}
	}
	return dedupeSorted(files)
}

// configValue returns the non-empty value configured in dir for the git key.
// When dir is empty, it reads the user's global git config.
func configValue(ctx context.Context, dir, key string) (string, bool) {
	var res gitResult
	if strings.TrimSpace(dir) == "" {
		res = execGit(ctx, ".", "config", "--global", "--get", key)
	} else {
		res = execGit(ctx, dir, "config", "--get", key)
	}
	if !res.ok() {
		return "", false
	}
	value := res.out()
	return value, value != ""
}

// DetectGitIdentity probes git commit identity from environment variables
// (TASKHUB_GIT_USER_NAME / TASKHUB_GIT_USER_EMAIL) and git config (local/global).
// It never synthesizes a fake fallback identity.
func DetectGitIdentity(ctx context.Context, dir string) GitIdentity {
	envName := strings.TrimSpace(os.Getenv("TASKHUB_GIT_USER_NAME"))
	envEmail := strings.TrimSpace(os.Getenv("TASKHUB_GIT_USER_EMAIL"))
	cfgName, _ := configValue(ctx, dir, "user.name")
	cfgEmail, _ := configValue(ctx, dir, "user.email")

	id := GitIdentity{Name: cfgName, Email: cfgEmail, Source: "git_config"}
	usedEnv := false
	if envName != "" {
		id.Name = envName
		usedEnv = true
	}
	if envEmail != "" {
		id.Email = envEmail
		usedEnv = true
	}
	if usedEnv {
		id.Source = "env"
	}
	if !id.Valid() {
		id.Source = ""
	}
	return id
}

// ResolveGitIdentity resolves the git commit identity for an operation using:
//  1. explicit override (e.g. CLI --git-user-name/--git-user-email),
//  2. environment variables TASKHUB_GIT_USER_NAME / TASKHUB_GIT_USER_EMAIL,
//  3. repository or global git config (user.name / user.email).
//
// If either name or email is still missing, it returns ErrMissingGitIdentity
// rather than falling back to a synthetic identity.
func ResolveGitIdentity(ctx context.Context, dir string, override GitIdentity) (GitIdentity, []string, error) {
	detected := DetectGitIdentity(ctx, dir)
	name := strings.TrimSpace(override.Name)
	email := strings.TrimSpace(override.Email)
	source := ""
	needFlags := false

	if name != "" {
		source = "override"
		needFlags = true
	} else {
		name = detected.Name
		if detected.Source == "env" && strings.TrimSpace(os.Getenv("TASKHUB_GIT_USER_NAME")) != "" {
			needFlags = true
		}
	}
	if email != "" {
		source = "override"
		needFlags = true
	} else {
		email = detected.Email
		if detected.Source == "env" && strings.TrimSpace(os.Getenv("TASKHUB_GIT_USER_EMAIL")) != "" {
			needFlags = true
		}
	}
	if source == "" {
		source = detected.Source
	}

	var missing []string
	if name == "" {
		missing = append(missing, "user.name")
	}
	if email == "" {
		missing = append(missing, "user.email")
	}
	if len(missing) > 0 {
		return GitIdentity{Name: name, Email: email}, nil, fmt.Errorf(
			"%w: missing %s; run `git config --global user.name \"<Your Name>\" && git config --global user.email \"<you@example.com>\"` or pass temporary --git-user-name / --git-user-email",
			ErrMissingGitIdentity, strings.Join(missing, " and "),
		)
	}
	resolved := GitIdentity{Name: name, Email: email, Source: source}
	if !needFlags {
		return resolved, nil, nil
	}
	return resolved, []string{"-c", "user.name=" + name, "-c", "user.email=" + email}, nil
}

// execGitConfig runs git in dir with the trailing exec args after the given -c
// overrides.
func execGitConfig(ctx context.Context, dir string, overrides []string, args ...string) gitResult {
	full := make([]string, 0, len(overrides)+len(args))
	full = append(full, overrides...)
	full = append(full, args...)
	return execGit(ctx, dir, full...)
}

// worktreeID derives a filesystem-safe identifier from a task branch or
// worktree path.
func worktreeID(value string) string {
	var builder strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteByte('_')
		}
	}
	id := strings.Trim(builder.String(), "_"+".")
	if id == "" {
		return "task"
	}
	if len(id) > 64 {
		id = id[:64]
	}
	return id
}

// randomSuffix returns a short random hex string that keeps temporary merge
// worktree names unique inside one repository.
func randomSuffix() (string, error) {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("gitwt: generate merge worktree id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
