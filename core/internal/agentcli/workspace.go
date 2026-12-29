package agentcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/procutil"
)

// ErrNotGitRepository reports a folder that is not the root of a git work tree.
var ErrNotGitRepository = fmt.Errorf("agentcli: folder is not a git repository")

// GitIdentity is the effective git commit identity read from git config.
type GitIdentity struct {
	Name   string `json:"name,omitempty"`
	Email  string `json:"email,omitempty"`
	Source string `json:"source,omitempty"`
}

// Valid reports whether both user.name and user.email are configured.
func (g GitIdentity) Valid() bool {
	return strings.TrimSpace(g.Name) != "" && strings.TrimSpace(g.Email) != ""
}

// WorkspaceInfo is the snapshot collected by InspectWorkspace.
type WorkspaceInfo struct {
	Path            string      `json:"path"`
	FolderName      string      `json:"folder_name"`
	Exists          bool        `json:"exists"`
	IsGitRepo       bool        `json:"is_git_repo"`
	RepoFingerprint string      `json:"repo_fingerprint,omitempty"`
	CurrentBranch   string      `json:"current_branch,omitempty"`
	HeadCommit      string      `json:"head_commit,omitempty"`
	IsDirty         bool        `json:"is_dirty"`
	GitIdentity     GitIdentity `json:"git_identity"`
	GitVersion      string      `json:"git_version,omitempty"`
}

type gitResult struct {
	args   []string
	stdout string
	stderr string
	err    error
}

func (r gitResult) ok() bool { return r.err == nil }

func (r gitResult) out() string { return strings.TrimSpace(r.stdout) }

func lastNonEmptyLine(text string) string {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (r gitResult) detail() string {
	if line := lastNonEmptyLine(r.stderr); line != "" {
		return line
	}
	if line := lastNonEmptyLine(r.stdout); line != "" {
		return line
	}
	if r.err != nil {
		return r.err.Error()
	}
	return ""
}

func (r gitResult) failure(action, dir string) error {
	return fmt.Errorf("agentcli: %s failed in %q (git %s): %s", action, dir, strings.Join(r.args, " "), r.detail())
}

// runGit executes git non-interactively in dir with a nil stdin.
func runGit(ctx context.Context, dir string, args ...string) gitResult {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	procutil.HideWindow(cmd)
	cmd.Dir = dir
	// A CLI action must never hang waiting for an interactive credential prompt.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return gitResult{args: args, stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// requireExistingDir validates the workspace folder hard prerequisite.
func requireExistingDir(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", fmt.Errorf("%w: directory path is empty", ErrWorkspaceNotFound)
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %q: %v", ErrWorkspaceNotFound, dir, err)
	}
	abs = filepath.Clean(abs)
	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %q", ErrWorkspaceNotFound, abs)
		}
		return "", fmt.Errorf("%w: stat %q: %v", ErrWorkspaceNotFound, abs, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %q", ErrWorkspaceNotDirectory, abs)
	}
	return abs, nil
}

func canonicalPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func gitTopLevel(ctx context.Context, dir string) (string, bool) {
	result := runGit(ctx, dir, "rev-parse", "--show-toplevel")
	if !result.ok() {
		return "", false
	}
	top := result.out()
	if top == "" {
		return "", false
	}
	return top, true
}

func isGitWorkTree(ctx context.Context, dir string) bool {
	result := runGit(ctx, dir, "rev-parse", "--is-inside-work-tree")
	return result.ok() && result.out() == "true"
}

func isGitRepoRoot(ctx context.Context, dir string) bool {
	top, ok := gitTopLevel(ctx, dir)
	if !ok {
		return false
	}
	return samePath(top, dir)
}

func samePath(a, b string) bool {
	return canonicalPath(a) == canonicalPath(b)
}

func isGitRepositoryRoot(ctx context.Context, dir string) bool {
	return isGitRepoRoot(ctx, dir)
}

// gitCommonDir resolves the shared .git directory of a repository.
func gitCommonDir(ctx context.Context, dir string) (string, error) {
	result := runGit(ctx, dir, "rev-parse", "--git-common-dir")
	if !result.ok() {
		return "", fmt.Errorf("%w: %q (%s)", ErrNotGitRepository, dir, result.detail())
	}
	common := result.out()
	if common == "" {
		return "", fmt.Errorf("%w: %q", ErrNotGitRepository, dir)
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	abs, err := filepath.Abs(common)
	if err != nil {
		return "", fmt.Errorf("agentcli: resolve git dir %q: %v", common, err)
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: git dir %q is not a directory", ErrNotGitRepository, abs)
	}
	return filepath.Clean(abs), nil
}

// InspectWorkspace validates that dir exists and collects the workspace
// snapshot. is_dirty explicitly ignores the .worktrees/ directory.
func InspectWorkspace(dir string) (WorkspaceInfo, error) {
	abs, err := requireExistingDir(dir)
	if err != nil {
		return WorkspaceInfo{}, err
	}
	ctx := context.Background()
	info := WorkspaceInfo{Path: abs, FolderName: filepath.Base(abs), Exists: true}

	versionResult := runGit(ctx, abs, "--version")
	if !versionResult.ok() {
		return WorkspaceInfo{}, fmt.Errorf("%w: %s", ErrGitUnavailable, versionResult.detail())
	}
	info.GitVersion = parseGitVersion(versionResult.out())
	info.GitIdentity = readGitIdentity(ctx, abs)

	if isGitRepoRoot(ctx, abs) {
		info.IsGitRepo = true
		info.CurrentBranch = readCurrentBranch(ctx, abs)
		info.HeadCommit = readHeadCommit(ctx, abs)
		info.RepoFingerprint = computeRepoFingerprint(ctx, abs)
		dirty, err := workspaceIsDirty(ctx, abs)
		if err != nil {
			return WorkspaceInfo{}, err
		}
		info.IsDirty = dirty
	}
	return info, nil
}

func parseGitVersion(output string) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return ""
	}
	const prefix = "git version "
	if strings.HasPrefix(trimmed, prefix) {
		return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
	}
	return trimmed
}

func readGitIdentity(ctx context.Context, dir string) GitIdentity {
	var identity GitIdentity
	name := runGit(ctx, dir, "config", "--get", "user.name")
	if name.ok() {
		identity.Name = name.out()
	}
	email := runGit(ctx, dir, "config", "--get", "user.email")
	if email.ok() {
		identity.Email = email.out()
	}
	if identity.Valid() {
		identity.Source = "git_config"
	}
	return identity
}

func readCurrentBranch(ctx context.Context, dir string) string {
	result := runGit(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if result.ok() && result.out() != "" {
		return result.out()
	}
	result = runGit(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if result.ok() {
		return result.out()
	}
	return ""
}

func readHeadCommit(ctx context.Context, dir string) string {
	result := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD")
	if !result.ok() {
		return ""
	}
	return result.out()
}

func computeRepoFingerprint(ctx context.Context, dir string) string {
	remoteURL := ""
	remotes := runGit(ctx, dir, "remote")
	if remotes.ok() {
		var names []string
		for _, line := range strings.Split(remotes.stdout, "\n") {
			if name := strings.TrimSpace(line); name != "" {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		selected := ""
		for _, name := range names {
			if name == "origin" {
				selected = "origin"
				break
			}
		}
		if selected == "" && len(names) > 0 {
			selected = names[0]
		}
		if selected != "" {
			result := runGit(ctx, dir, "remote", "get-url", selected)
			if result.ok() {
				remoteURL = result.out()
			}
		}
	}
	rootCommits := ""
	roots := runGit(ctx, dir, "rev-list", "--max-parents=0", "HEAD")
	if roots.ok() {
		var shas []string
		for _, line := range strings.Split(roots.stdout, "\n") {
			if sha := strings.TrimSpace(line); sha != "" {
				shas = append(shas, sha)
			}
		}
		sort.Strings(shas)
		rootCommits = strings.Join(shas, ",")
	}
	return ComputeRepoFingerprint(remoteURL, rootCommits)
}

// ComputeRepoFingerprint hashes the canonicalized remote URL together with the
// repository root commit(s). Credentials embedded in the remote URL never
// influence the fingerprint.
func ComputeRepoFingerprint(rawRemoteURL, rootCommit string) string {
	normalized := NormalizeRemoteURL(rawRemoteURL)
	root := strings.TrimSpace(rootCommit)
	if normalized == "" && root == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized + "\n" + root))
	return hex.EncodeToString(sum[:])
}

// NormalizeRemoteURL canonicalizes a git remote URL: scheme and host are
// lowercased, default ports and trailing ".git" are removed, embedded
// passwords/tokens are dropped and scp-like addresses become ssh:// URLs.
func NormalizeRemoteURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\\`) || isWindowsDrivePath(trimmed) {
		cleaned := strings.TrimRight(trimmed, `/\`)
		cleaned = trimDotGit(cleaned)
		return strings.TrimRight(cleaned, `/\`)
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		if user, host, path, ok := splitSCPLike(candidate); ok {
			host = strings.ToLower(host)
			prefix := "ssh://"
			if user != "" {
				prefix += user + "@"
			}
			candidate = prefix + host + "/" + strings.TrimLeft(path, "/")
		}
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return trimDotGit(strings.TrimRight(trimmed, "/"))
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if port != "" && !isDefaultPort(scheme, port) {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	path := strings.TrimRight(parsed.Path, "/")
	path = trimDotGit(path)
	path = strings.TrimRight(path, "/")
	rebuilt := url.URL{Scheme: scheme, Host: host, Path: path}
	if parsed.User != nil {
		if username := parsed.User.Username(); username != "" {
			rebuilt.User = url.User(username)
		}
	}
	return rebuilt.String()
}

func isWindowsDrivePath(value string) bool {
	if len(value) < 3 || value[1] != ':' {
		return false
	}
	c := value[0]
	if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
		return false
	}
	return value[2] == '/' || value[2] == '\\'
}

func splitSCPLike(value string) (user, host, path string, ok bool) {
	idx := strings.Index(value, ":")
	if idx <= 0 || idx == len(value)-1 {
		return "", "", "", false
	}
	prefix := value[:idx]
	if strings.ContainsAny(prefix, `/\`) {
		return "", "", "", false
	}
	hostPart := prefix
	if at := strings.LastIndex(prefix, "@"); at >= 0 {
		user = prefix[:at]
		hostPart = prefix[at+1:]
	}
	if hostPart == "" {
		return "", "", "", false
	}
	return user, hostPart, value[idx+1:], true
}

func isDefaultPort(scheme, port string) bool {
	switch scheme {
	case "http":
		return port == "80"
	case "https":
		return port == "443"
	case "ssh":
		return port == "22"
	case "git":
		return port == "9418"
	}
	return false
}

func trimDotGit(path string) string {
	if len(path) >= 4 && strings.EqualFold(path[len(path)-4:], ".git") {
		return path[:len(path)-4]
	}
	return path
}

func workspaceIsDirty(ctx context.Context, dir string) (bool, error) {
	result := runGit(ctx, dir, "status", "--porcelain=v1", "--untracked-files=normal")
	if !result.ok() {
		return false, result.failure("status", dir)
	}
	for _, line := range strings.Split(result.stdout, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if statusLineOnlyWorktrees(line) {
			continue
		}
		return true, nil
	}
	return false, nil
}

// statusLineOnlyWorktrees reports whether a porcelain status line touches only
// the ignored .worktrees/ directory.
func statusLineOnlyWorktrees(line string) bool {
	if len(line) < 4 {
		return false
	}
	pathPart := strings.TrimSpace(line[3:])
	if pathPart == "" {
		return false
	}
	for _, part := range strings.Split(pathPart, " -> ") {
		cleaned := strings.Trim(strings.TrimSpace(part), `"`)
		cleaned = strings.ReplaceAll(cleaned, `\`, "/")
		if cleaned == ".worktrees" || strings.HasPrefix(cleaned, ".worktrees/") {
			continue
		}
		return false
	}
	return true
}

// EnsureLocalWorktreesExclude adds ".worktrees/" to the repository's private
// .git/info/exclude file (idempotently). It never touches the project's
// .gitignore, .git/config, remotes or hooks.
func EnsureLocalWorktreesExclude(repoDir string) error {
	abs, err := requireExistingDir(repoDir)
	if err != nil {
		return err
	}
	ctx := context.Background()
	commonDir, err := gitCommonDir(ctx, abs)
	if err != nil {
		return err
	}
	excludePath := filepath.Join(commonDir, "info", "exclude")
	existing, err := os.ReadFile(excludePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("agentcli: read %q: %v", excludePath, err)
	}
	for _, line := range strings.Split(string(existing), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == ".worktrees/" || trimmed == ".worktrees" {
			return nil
		}
	}
	content := string(existing)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	content += ".worktrees/\n"
	infoDir := filepath.Join(commonDir, "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return fmt.Errorf("agentcli: create git info dir %q: %v", infoDir, err)
	}
	perm := os.FileMode(0o644)
	if stat, statErr := os.Stat(excludePath); statErr == nil {
		perm = stat.Mode().Perm()
	}
	if err := writeFileAtomic(excludePath, []byte(content), perm); err != nil {
		return err
	}
	return nil
}
