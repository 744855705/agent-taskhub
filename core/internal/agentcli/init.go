package agentcli

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"unicode"
)

// validateRemoteURL accepts http(s)/ssh/git/file URLs, scp-like addresses and
// absolute local paths, rejecting anything that could be parsed as a git flag.
func validateRemoteURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: remote URL is empty", ErrInvalidRemoteURL)
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%w: remote URL %q must not start with '-'", ErrInvalidRemoteURL, trimmed)
	}
	if strings.ContainsAny(trimmed, "\r\n\t") {
		return "", fmt.Errorf("%w: remote URL must not contain control characters", ErrInvalidRemoteURL)
	}
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return "", fmt.Errorf("%w: parse %q: %v", ErrInvalidRemoteURL, trimmed, err)
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https", "ssh", "git":
			if parsed.Host == "" {
				return "", fmt.Errorf("%w: missing host in %q", ErrInvalidRemoteURL, trimmed)
			}
		case "file":
			if parsed.Path == "" && parsed.Host == "" {
				return "", fmt.Errorf("%w: missing path in %q", ErrInvalidRemoteURL, trimmed)
			}
		default:
			return "", fmt.Errorf("%w: unsupported scheme %q", ErrInvalidRemoteURL, parsed.Scheme)
		}
		return trimmed, nil
	}
	if filepath.IsAbs(trimmed) {
		return trimmed, nil
	}
	if _, host, path, ok := splitSCPLike(trimmed); ok && host != "" && path != "" {
		return trimmed, nil
	}
	return "", fmt.Errorf("%w: %q", ErrInvalidRemoteURL, trimmed)
}

// validateBranchName rejects branch names git itself would refuse and any
// value that could be interpreted as a flag.
func validateBranchName(name string) error {
	if name == "" || strings.TrimSpace(name) != name {
		return fmt.Errorf("%w: branch name %q is empty or has surrounding spaces", ErrInvalidRef, name)
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") {
		return fmt.Errorf("%w: branch name %q has an invalid form", ErrInvalidRef, name)
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") || name == "@" {
		return fmt.Errorf("%w: branch name %q has an invalid form", ErrInvalidRef, name)
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: branch name %q contains whitespace or control characters", ErrInvalidRef, name)
		}
		if strings.ContainsRune("~^:?*[\\", r) {
			return fmt.Errorf("%w: branch name %q contains reserved character %q", ErrInvalidRef, name, r)
		}
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.HasPrefix(segment, ".") || strings.HasSuffix(segment, ".lock") {
			return fmt.Errorf("%w: branch name %q has an invalid path segment", ErrInvalidRef, name)
		}
	}
	return nil
}

// InitWorkspace initializes a new project inside an existing folder: git init,
// origin wiring (real remote or TaskHub Managed Git fallback), the initial
// commit and, when a managed URL is supplied, the baseline push. It never
// creates the folder and never touches .gitignore.
func InitWorkspace(ctx context.Context, dir, remoteURL string, useManagedGit bool, managedURL, token string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	abs, err := requireExistingDir(dir)
	if err != nil {
		return err
	}
	remoteURL = strings.TrimSpace(remoteURL)
	managedURL = strings.TrimSpace(managedURL)
	token = strings.TrimSpace(token)
	if useManagedGit && remoteURL != "" {
		return fmt.Errorf("%w: a real remote and the Managed Git fallback are mutually exclusive", ErrInvalidRemoteURL)
	}
	if useManagedGit && managedURL == "" {
		return fmt.Errorf("%w: managed git URL is required for the Managed Git fallback", ErrInvalidRemoteURL)
	}
	if !useManagedGit && remoteURL == "" {
		return fmt.Errorf("%w: either a real remote URL or the Managed Git fallback is required", ErrInvalidRemoteURL)
	}
	originURL := remoteURL
	if useManagedGit {
		originURL = managedURL
	}
	originURL, err = validateRemoteURL(originURL)
	if err != nil {
		return err
	}
	if managedURL != "" {
		managedURL, err = validateRemoteURL(managedURL)
		if err != nil {
			return err
		}
		if token == "" {
			return ErrMissingToken
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Never nest a new repository inside an existing work tree or re-init one.
	if isGitWorkTree(ctx, abs) {
		return fmt.Errorf("%w: %q", ErrAlreadyGitRepository, abs)
	}
	initResult := runGit(ctx, abs, "init")
	if !initResult.ok() {
		return initResult.failure("init", abs)
	}
	branch := readCurrentBranch(ctx, abs)
	if branch == "" || branch == "HEAD" {
		branch = "main"
		if set := runGit(ctx, abs, "symbolic-ref", "HEAD", "refs/heads/main"); !set.ok() {
			return set.failure("set initial branch", abs)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	remoteAdd := runGit(ctx, abs, "remote", "add", "origin", originURL)
	if !remoteAdd.ok() {
		return remoteAdd.failure("add origin remote", abs)
	}
	if err := EnsureLocalWorktreesExclude(abs); err != nil {
		return err
	}
	stage := runGit(ctx, abs, "add", "-A")
	if !stage.ok() {
		return stage.failure("stage workspace files", abs)
	}
	commit := runGit(ctx, abs, "commit", "--allow-empty", "-m", "chore: initialize TaskHub workspace")
	if !commit.ok() {
		return commit.failure("create initial commit", abs)
	}
	if managedURL != "" {
		if err := PushExplicitRef(ctx, abs, managedURL, token, "HEAD", "refs/heads/"+branch); err != nil {
			return fmt.Errorf("agentcli: sync initial baseline to managed git: %w", err)
		}
	}
	return nil
}

// parseBaseRef converts a base ref argument into a branch name and a fetchable
// full ref. Only branch refs are accepted.
func parseBaseRef(baseRef string) (branch, fetchRef string, err error) {
	trimmed := strings.TrimSpace(baseRef)
	if trimmed == "" {
		return "", "", fmt.Errorf("%w: base ref is empty", ErrInvalidRef)
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", "", fmt.Errorf("%w: base ref %q must not start with '-'", ErrInvalidRef, trimmed)
	}
	switch {
	case strings.HasPrefix(trimmed, "refs/heads/"):
		branch = strings.TrimPrefix(trimmed, "refs/heads/")
		fetchRef = trimmed
	case strings.HasPrefix(trimmed, "refs/"):
		return "", "", fmt.Errorf("%w: base ref %q is not a branch ref", ErrInvalidRef, trimmed)
	default:
		branch = trimmed
		fetchRef = "refs/heads/" + branch
	}
	if err := validateBranchName(branch); err != nil {
		return "", "", err
	}
	return branch, fetchRef, nil
}

// SyncWorkspaceBaseline brings a fresh (empty) folder to the managed baseline
// commit. Fetching uses an explicit URL and Node Token so no remote, origin or
// credential is ever written into the repository config.
func SyncWorkspaceBaseline(ctx context.Context, dir, managedURL, token, baseRef string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	abs, err := requireExistingDir(dir)
	if err != nil {
		return err
	}
	managedURL = strings.TrimSpace(managedURL)
	managedURL, err = validateRemoteURL(managedURL)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return ErrMissingToken
	}
	branch, fetchRef, err := parseBaseRef(baseRef)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isGitWorkTree(ctx, abs) {
		initResult := runGit(ctx, abs, "init")
		if !initResult.ok() {
			return initResult.failure("init", abs)
		}
	}
	if err := EnsureLocalWorktreesExclude(abs); err != nil {
		return err
	}
	args := []string{"-c", authConfigValue(token), "fetch", "--no-tags", managedURL, fetchRef}
	fetchResult := runGit(ctx, abs, args...)
	if !fetchResult.ok() {
		return redactedGitFailure(fetchResult, "fetch baseline", abs, token)
	}
	fetched := runGit(ctx, abs, "rev-parse", "--verify", "--quiet", "FETCH_HEAD")
	if !fetched.ok() || fetched.out() == "" {
		return fmt.Errorf("agentcli: fetched baseline %q has no commit", fetchRef)
	}
	fetchedCommit := fetched.out()
	if head := readHeadCommit(ctx, abs); head != "" {
		if head == fetchedCommit {
			return nil
		}
		currentBranch := readCurrentBranch(ctx, abs)
		if currentBranch != "" && currentBranch == branch {
			mergeResult := runGit(ctx, abs, "merge", "--ff-only", "FETCH_HEAD")
			if !mergeResult.ok() {
				return mergeResult.failure("fast-forward baseline", abs)
			}
			return nil
		}
		return fmt.Errorf("agentcli: workspace %q already has commits on %q; refusing to overwrite baseline %q", abs, currentBranch, branch)
	}
	checkout := runGit(ctx, abs, "checkout", "--no-track", "-B", branch, "FETCH_HEAD")
	if !checkout.ok() {
		return checkout.failure("checkout baseline", abs)
	}
	return nil
}
