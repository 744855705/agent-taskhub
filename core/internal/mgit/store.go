// Package mgit implements TaskHub's built-in Managed Git storage, Smart HTTP
// transport, pre-receive ref ACL validation and cross-machine workspace
// preflight checks. It shells out to the host's real git binary and adds no
// third-party dependencies.
package mgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var (
	// ErrInvalidRepoID is returned when a repository identifier contains path
	// separators, traversal segments or otherwise unsafe characters.
	ErrInvalidRepoID = errors.New("mgit: invalid repository id")
	// ErrInvalidRef is returned when a ref or revision argument is malformed.
	ErrInvalidRef = errors.New("mgit: invalid ref")
	// ErrRefNotAllowed is returned when a ref is outside the managed ref
	// namespace or is protected from direct deletion.
	ErrRefNotAllowed = errors.New("mgit: ref not allowed")
	// ErrRepoNotFound is returned when a managed repository has not been
	// initialized yet.
	ErrRepoNotFound = errors.New("mgit: repository not found")
	// ErrRefNotFound is returned when a ref cannot be resolved.
	ErrRefNotFound = errors.New("mgit: ref not found")
	// ErrInvalidSHA is returned when a commit SHA argument is not hex.
	ErrInvalidSHA = errors.New("mgit: invalid commit sha")
)

const (
	// DefaultHookCommand is the Go hook command installed into managed bare
	// repositories. The hook shim only delegates to this command; all ACL
	// logic lives in Go.
	defaultHookTool = "taskhub git hook pre-receive"
	hookFileName    = "pre-receive"
)

var (
	repoIDPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	shaPattern      = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)
	refSegmentRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// Branch describes one branch ref inside a managed bare repository.
type Branch struct {
	// Name is the short branch name, e.g. "taskhub/G1/task/T1".
	Name string `json:"name"`
	// Ref is the full ref name, e.g. "refs/heads/taskhub/G1/task/T1".
	Ref string `json:"ref"`
	// Commit is the full commit SHA the branch points at.
	Commit string `json:"commit"`
}

// Store manages TaskHub-owned bare repositories under a single root directory.
// Repository IDs map to <rootDir>/<repoID>.git.
type Store struct {
	rootDir string

	initMu sync.Mutex

	hookMu      sync.RWMutex
	hookCommand []string
}

// NewStore creates (if needed) and returns a managed repository store rooted
// at rootDir.
func NewStore(rootDir string) (*Store, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, errors.New("mgit: store root directory is required")
	}
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("mgit: resolve store root: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("mgit: create store root: %w", err)
	}
	return &Store{
		rootDir:     filepath.Clean(abs),
		hookCommand: strings.Fields(defaultHookTool),
	}, nil
}

// Root returns the absolute directory that holds the managed bare repositories.
func (s *Store) Root() string {
	if s == nil {
		return ""
	}
	return s.rootDir
}

// SetHookCommand overrides the command that the generated pre-receive hook
// delegates to. It is primarily useful for tests and for embedding the server
// binary at a non-PATH location. Passing no arguments restores the default
// "taskhub git hook pre-receive".
func (s *Store) SetHookCommand(argv ...string) error {
	if len(argv) == 0 {
		argv = strings.Fields(defaultHookTool)
	}
	for _, arg := range argv {
		if strings.TrimSpace(arg) == "" {
			return errors.New("mgit: hook command arguments must not be empty")
		}
	}
	clean := append([]string(nil), argv...)
	s.hookMu.Lock()
	s.hookCommand = clean
	s.hookMu.Unlock()
	return nil
}

// HookCommand returns a copy of the configured hook command.
func (s *Store) HookCommand() []string {
	s.hookMu.RLock()
	defer s.hookMu.RUnlock()
	return append([]string(nil), s.hookCommand...)
}

// ValidateRepoID checks that repoID is safe to use as a directory name under
// the store root. It rejects empty ids, path separators, parent-directory
// segments and unusual characters.
func ValidateRepoID(repoID string) error {
	if repoID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidRepoID)
	}
	if strings.Contains(repoID, "..") || strings.ContainsAny(repoID, `/\`) {
		return fmt.Errorf("%w: %q", ErrInvalidRepoID, repoID)
	}
	if !repoIDPattern.MatchString(repoID) {
		return fmt.Errorf("%w: %q", ErrInvalidRepoID, repoID)
	}
	return nil
}

// RepoDir returns the bare repository directory for repoID.
func (s *Store) RepoDir(repoID string) (string, error) {
	if s == nil || s.rootDir == "" {
		return "", errors.New("mgit: store is not initialized")
	}
	if err := ValidateRepoID(repoID); err != nil {
		return "", err
	}
	return filepath.Join(s.rootDir, repoID+".git"), nil
}

// EnsureRepo idempotently initializes the managed bare repository for repoID,
// configures Smart HTTP receive-pack and installs the Go pre-receive hook.
func (s *Store) EnsureRepo(ctx context.Context, repoID string) (string, error) {
	if err := ctxErr(ctx); err != nil {
		return "", err
	}
	repoDir, err := s.RepoDir(repoID)
	if err != nil {
		return "", err
	}

	s.initMu.Lock()
	defer s.initMu.Unlock()

	if info, statErr := os.Stat(repoDir); statErr == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("mgit: repository path %q exists and is not a directory", repoDir)
		}
	} else if !os.IsNotExist(statErr) {
		return "", fmt.Errorf("mgit: inspect repository %q: %w", repoDir, statErr)
	}

	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		return "", fmt.Errorf("mgit: create repository parent: %w", err)
	}
	initCmd := exec.CommandContext(ctx, "git", "-c", "init.defaultBranch=main", "init", "--bare", "--quiet", repoDir)
	initCmd.Env = gitEnv(nil)
	if out, err := initCmd.CombinedOutput(); err != nil {
		if ctxErr(ctx) != nil {
			return "", ctxErr(ctx)
		}
		return "", fmt.Errorf("mgit: init bare repository %q: %w: %s", repoID, err, strings.TrimSpace(string(out)))
	}

	if err := s.configureRepo(ctx, repoDir); err != nil {
		return "", err
	}
	return repoDir, nil
}

// configureRepo sets the per-repository options Smart HTTP and the ACL hook
// rely on. It is idempotent.
func (s *Store) configureRepo(ctx context.Context, repoDir string) error {
	for _, kv := range [][2]string{
		{"http.receivepack", "true"},
		{"receive.denyNonFastForwards", "false"},
		{"receive.denyDeletes", "false"},
	} {
		cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "config", "--local", kv[0], kv[1])
		cmd.Env = gitEnv(nil)
		if out, err := cmd.CombinedOutput(); err != nil {
			if ctxErr(ctx) != nil {
				return ctxErr(ctx)
			}
			return fmt.Errorf("mgit: configure %s=%s: %w: %s", kv[0], kv[1], err, strings.TrimSpace(string(out)))
		}
	}
	return s.installPreReceiveHook(repoDir)
}

// installPreReceiveHook writes the pre-receive shim that delegates to the Go
// hook command. The shim contains no ACL logic; it only execs the configured
// command with the hook's stdin/exit code intact.
func (s *Store) installPreReceiveHook(repoDir string) error {
	hooksDir := filepath.Join(repoDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return fmt.Errorf("mgit: create hooks directory: %w", err)
	}
	argv := s.HookCommand()
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# Generated by TaskHub Managed Git. Delegates pre-receive validation to the Go hook command.\n")
	b.WriteString("exec")
	for _, arg := range argv {
		b.WriteString(" ")
		b.WriteString(shellQuote(arg))
	}
	b.WriteString(` "$@"` + "\n")
	content := []byte(b.String())

	hookPath := filepath.Join(hooksDir, hookFileName)
	existing, err := os.ReadFile(hookPath)
	if err == nil && string(existing) == string(content) {
		// Make sure the exec bit survives copies/restores.
		if info, statErr := os.Stat(hookPath); statErr == nil && info.Mode()&0o111 != 0 {
			return nil
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("mgit: read pre-receive hook: %w", err)
	}

	tmpPath := hookPath + ".taskhub.tmp"
	if err := os.WriteFile(tmpPath, content, 0o755); err != nil {
		return fmt.Errorf("mgit: write pre-receive hook: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("mgit: chmod pre-receive hook: %w", err)
	}
	if err := os.Rename(tmpPath, hookPath); err != nil {
		// On Windows rename cannot replace an existing file; remove and retry.
		if removeErr := os.Remove(hookPath); removeErr == nil || os.IsNotExist(removeErr) {
			if retryErr := os.Rename(tmpPath, hookPath); retryErr == nil {
				return nil
			}
		}
		_ = os.Remove(tmpPath)
		return fmt.Errorf("mgit: install pre-receive hook: %w", err)
	}
	return nil
}

func shellQuote(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// IsAncestor reports whether ancestorSHA is an ancestor of descendantSHA in
// repoID, using `git merge-base --is-ancestor`.
func (s *Store) IsAncestor(ctx context.Context, repoID, ancestorSHA, descendantSHA string) (bool, error) {
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return false, err
	}
	if err := validateSHA(ancestorSHA); err != nil {
		return false, err
	}
	if err := validateSHA(descendantSHA); err != nil {
		return false, err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "merge-base", "--is-ancestor", ancestorSHA, descendantSHA)
	cmd.Env = gitEnv(nil)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	if ctxErr(ctx) != nil {
		return false, ctxErr(ctx)
	}
	return false, fmt.Errorf("mgit: check ancestry in %q: %w: %s", repoID, err, strings.TrimSpace(stderr.String()))
}

// DiffStat returns the `git diff --stat` output between the merge base of
// baseRef and headRef and headRef. It is used by the Task tab diff viewer.
func (s *Store) DiffStat(ctx context.Context, repoID, baseRef, headRef string) (string, error) {
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return "", err
	}
	if err := validateRevisionArg("baseRef", baseRef); err != nil {
		return "", err
	}
	if err := validateRevisionArg("headRef", headRef); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "diff", "--no-color", "--stat", baseRef+"..."+headRef)
	cmd.Env = gitEnv(nil)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr(ctx) != nil {
			return "", ctxErr(ctx)
		}
		return "", fmt.Errorf("mgit: diff stat in %q: %w: %s", repoID, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimRight(stdout.String(), "\n"), nil
}

// DeleteBranchRef deletes an archived task branch ref (for example
// refs/heads/taskhub/<group>/task/<task>) from the managed repository. Group
// base refs and refs outside refs/heads/taskhub/ are refused.
func (s *Store) DeleteBranchRef(ctx context.Context, repoID, refName string) error {
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(refName) == "" {
		return fmt.Errorf("%w: empty ref", ErrInvalidRef)
	}
	if _, ok := ParseBaseRef(refName); ok {
		return fmt.Errorf("%w: refusing to delete base ref %q", ErrRefNotAllowed, refName)
	}
	if _, _, ok := ParseTaskRef(refName); !ok {
		return fmt.Errorf("%w: refusing to delete non-task ref %q", ErrRefNotAllowed, refName)
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "update-ref", "-d", refName)
	cmd.Env = gitEnv(nil)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr(ctx) != nil {
			return ctxErr(ctx)
		}
		return fmt.Errorf("mgit: delete ref %q in %q: %w: %s", refName, repoID, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// ResolveRef resolves ref (a branch/tag name, full ref or revision) to a full
// commit SHA.
func (s *Store) ResolveRef(ctx context.Context, repoID, ref string) (string, error) {
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return "", err
	}
	if err := validateRevisionArg("ref", ref); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	cmd.Env = gitEnv(nil)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr(ctx) != nil {
			return "", ctxErr(ctx)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", fmt.Errorf("%w: %q in %q", ErrRefNotFound, ref, repoID)
		}
		return "", fmt.Errorf("mgit: resolve ref %q in %q: %w: %s", ref, repoID, err, strings.TrimSpace(stderr.String()))
	}
	sha := strings.TrimSpace(stdout.String())
	if sha == "" {
		return "", fmt.Errorf("%w: %q in %q", ErrRefNotFound, ref, repoID)
	}
	return sha, nil
}

// BranchTip is an alias for ResolveRef kept for readability at call sites.
func (s *Store) BranchTip(ctx context.Context, repoID, ref string) (string, error) {
	return s.ResolveRef(ctx, repoID, ref)
}

// CommitExists reports whether the given commit SHA exists in repoID.
func (s *Store) CommitExists(ctx context.Context, repoID, sha string) (bool, error) {
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return false, err
	}
	if err := validateSHA(sha); err != nil {
		return false, err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "cat-file", "-e", sha+"^{commit}")
	cmd.Env = gitEnv(nil)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	if ctxErr(ctx) != nil {
		return false, ctxErr(ctx)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && (exitErr.ExitCode() == 1 || exitErr.ExitCode() == 128) {
		return false, nil
	}
	return false, fmt.Errorf("mgit: check commit %q in %q: %w: %s", sha, repoID, err, strings.TrimSpace(stderr.String()))
}

// ListBranches lists the branch refs currently stored in repoID.
func (s *Store) ListBranches(ctx context.Context, repoID string) ([]Branch, error) {
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "for-each-ref", "--format=%(refname)%00%(objectname)", "refs/heads/")
	cmd.Env = gitEnv(nil)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr(ctx) != nil {
			return nil, ctxErr(ctx)
		}
		return nil, fmt.Errorf("mgit: list branches in %q: %w: %s", repoID, err, strings.TrimSpace(stderr.String()))
	}
	var branches []Branch
	for _, line := range strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 2)
		if len(parts) != 2 {
			continue
		}
		ref, sha := parts[0], strings.TrimSpace(parts[1])
		branches = append(branches, Branch{
			Name:   strings.TrimPrefix(ref, "refs/heads/"),
			Ref:    ref,
			Commit: sha,
		})
	}
	return branches, nil
}

// MergeBase returns the best common ancestor of a and b, or "" when they share
// no history.
func (s *Store) MergeBase(ctx context.Context, repoID, a, b string) (string, error) {
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return "", err
	}
	if err := validateRevisionArg("a", a); err != nil {
		return "", err
	}
	if err := validateRevisionArg("b", b); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "merge-base", a, b)
	cmd.Env = gitEnv(nil)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		return strings.TrimSpace(stdout.String()), nil
	}
	if ctxErr(ctx) != nil {
		return "", ctxErr(ctx)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return "", nil
	}
	return "", fmt.Errorf("mgit: merge-base in %q: %w: %s", repoID, err, strings.TrimSpace(stderr.String()))
}

// RootCommit returns the root commit reachable from ref. When a history has
// multiple roots the lexicographically smallest SHA is returned so callers get
// a deterministic repo_fingerprint input.
func (s *Store) RootCommit(ctx context.Context, repoID, ref string) (string, error) {
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return "", err
	}
	if err := validateRevisionArg("ref", ref); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-list", "--max-parents=0", ref)
	cmd.Env = gitEnv(nil)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr(ctx) != nil {
			return "", ctxErr(ctx)
		}
		return "", fmt.Errorf("mgit: list root commits in %q: %w: %s", repoID, err, strings.TrimSpace(stderr.String()))
	}
	var roots []string
	for _, line := range strings.Split(stdout.String(), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			roots = append(roots, line)
		}
	}
	if len(roots) == 0 {
		return "", fmt.Errorf("%w: no root commit for %q in %q", ErrRefNotFound, ref, repoID)
	}
	sort.Strings(roots)
	return roots[0], nil
}

// hasRepo reports whether repoID has already been initialized.
func (s *Store) hasRepo(repoID string) (string, bool, error) {
	repoDir, err := s.RepoDir(repoID)
	if err != nil {
		return "", false, err
	}
	info, err := os.Stat(filepath.Join(repoDir, "HEAD"))
	if err == nil && !info.IsDir() {
		return repoDir, true, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return "", false, fmt.Errorf("mgit: inspect repository %q: %w", repoID, err)
	}
	return repoDir, false, nil
}

// requireRepo validates repoID and confirms the bare repository exists.
func (s *Store) requireRepo(repoID string) (string, error) {
	repoDir, exists, err := s.hasRepo(repoID)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("%w: %q", ErrRepoNotFound, repoID)
	}
	return repoDir, nil
}

func validateSHA(sha string) error {
	if !shaPattern.MatchString(sha) {
		return fmt.Errorf("%w: %q", ErrInvalidSHA, sha)
	}
	return nil
}

func validateRevisionArg(name, value string) error {
	if value == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidRef, name)
	}
	if strings.HasPrefix(value, "-") || strings.ContainsAny(value, " \t\r\n\x00\\") {
		return fmt.Errorf("%w: %s=%q", ErrInvalidRef, name, value)
	}
	if strings.Contains(value, "..") || strings.Contains(value, "//") {
		return fmt.Errorf("%w: %s=%q", ErrInvalidRef, name, value)
	}
	return nil
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// gitEnv returns a sanitized environment for git subprocesses with overrides.
func gitEnv(overrides map[string]string) []string {
	base := map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_ASKPASS":         "",
		"LC_ALL":              "C",
	}
	for k, v := range overrides {
		base[k] = v
	}
	return envWith(os.Environ(), base)
}

// envWith merges overrides onto base, deduplicating keys (last write wins).
func envWith(base []string, overrides map[string]string) []string {
	merged := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		if i := strings.IndexByte(kv, '='); i > 0 {
			merged[kv[:i]] = kv[i+1:]
		}
	}
	for k, v := range overrides {
		merged[k] = v
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(merged))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}
