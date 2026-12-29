package mgit

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Preflight failure codes returned in PreflightResult.Code.
const (
	CodeWorkspaceFolderMissing      = "workspace_folder_missing"
	CodeFolderNameMismatch          = "folder_name_mismatch"
	CodeVersionIncompatible         = "version_incompatible"
	CodeRepoFingerprintMismatch     = "repo_fingerprint_mismatch"
	CodeIdentityMismatch            = "identity_mismatch"
	CodeBaseNotAncestor             = "base_commit_not_ancestor"
	CodeBaseNotAncestorOfGroupBase  = "base_commit_not_ancestor_of_group_base"
	CodeScopeViolation              = "scope_violation"
	CodeBaseBranchMismatch          = "base_branch_mismatch"
	CodeBaseCommitUnreachable       = "base_commit_unreachable"
	CodeBaseBranchMissingBaseCommit = "base_branch_missing_base_commit"
)

// PreflightResult is the outcome of a K1/K2/K3 preflight evaluation.
type PreflightResult struct {
	OK        bool   `json:"ok"`
	Code      string `json:"code,omitempty"`
	Message   string `json:"message,omitempty"`
	NeedsInit bool   `json:"needs_init,omitempty"`
}

func failPreflight(code, format string, args ...any) PreflightResult {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return PreflightResult{OK: false, Code: code, Message: msg}
}

// K1Request carries the workspace/version facts reported by a node and the
// expectations registered by the architect.
type K1Request struct {
	// Workspace facts reported by the node.
	FolderExists    bool   `json:"folder_exists"`
	FolderName      string `json:"folder_name"`
	IsGitRepo       bool   `json:"is_git_repo"`
	RepoFingerprint string `json:"repo_fingerprint"`

	// Expectations recorded by the architect. Empty expectations are skipped.
	ExpectedFolder      string `json:"expected_folder,omitempty"`
	ExpectedFingerprint string `json:"expected_fingerprint,omitempty"`

	// Version and capability gates. Empty minimums are skipped.
	AgentCLIVersion      string   `json:"agent_cli_version,omitempty"`
	MinAgentCLIVersion   string   `json:"min_agent_cli_version,omitempty"`
	GitVersion           string   `json:"git_version,omitempty"`
	MinGitVersion        string   `json:"min_git_version,omitempty"`
	Capabilities         []string `json:"capabilities,omitempty"`
	RequiredCapabilities []string `json:"required_capabilities,omitempty"`
}

// EvaluateK1 enforces the K1 gate: the workspace folder must exist, its
// basename must match the architect's folder, version/capability gates must
// pass and an existing repository's fingerprint must match. A fresh existing
// folder (IsGitRepo=false) that passes the other checks is accepted with
// NeedsInit=true.
func EvaluateK1(req K1Request) PreflightResult {
	if !req.FolderExists {
		return failPreflight(CodeWorkspaceFolderMissing, "workspace folder does not exist on the node")
	}
	if req.ExpectedFolder != "" {
		actual := folderBase(req.FolderName)
		expected := folderBase(req.ExpectedFolder)
		if actual == "" || actual != expected {
			return failPreflight(CodeFolderNameMismatch, "workspace folder %q does not match architect folder %q", req.FolderName, req.ExpectedFolder)
		}
	}
	if !VersionAtLeast(req.AgentCLIVersion, req.MinAgentCLIVersion) {
		return failPreflight(CodeVersionIncompatible, "agent cli version %q is below required %q", req.AgentCLIVersion, req.MinAgentCLIVersion)
	}
	if !VersionAtLeast(req.GitVersion, req.MinGitVersion) {
		return failPreflight(CodeVersionIncompatible, "git version %q is below required %q", req.GitVersion, req.MinGitVersion)
	}
	if missing := missingCapabilities(req.Capabilities, req.RequiredCapabilities); len(missing) > 0 {
		return failPreflight(CodeVersionIncompatible, "missing required capabilities: %s", strings.Join(missing, ", "))
	}
	if req.ExpectedFingerprint != "" && req.RepoFingerprint != req.ExpectedFingerprint {
		return failPreflight(CodeRepoFingerprintMismatch, "repo fingerprint %q does not match expected %q", req.RepoFingerprint, req.ExpectedFingerprint)
	}
	return PreflightResult{OK: true, NeedsInit: !req.IsGitRepo}
}

// K2Request carries the task-start checks: the K1 facts plus the target base
// branch/commit reachability.
type K2Request struct {
	K1Request
	BaseBranch          string `json:"base_branch,omitempty"`
	ExpectedBaseBranch  string `json:"expected_base_branch,omitempty"`
	BaseCommit          string `json:"base_commit,omitempty"`
	BaseCommitReachable bool   `json:"base_commit_reachable,omitempty"`
	// BaseBranchContainsBaseCommit, when non-nil, enforces that the local base
	// branch already contains the task base commit.
	BaseBranchContainsBaseCommit *bool `json:"base_branch_contains_base_commit,omitempty"`
}

// EvaluateK2 enforces the K2 gate before a task is claimed: K1 must pass, the
// base branch must match, the task base commit must be locally reachable and
// contained by the base branch.
func EvaluateK2(req K2Request) PreflightResult {
	res := EvaluateK1(req.K1Request)
	if !res.OK {
		return res
	}
	if req.ExpectedBaseBranch != "" && req.BaseBranch != req.ExpectedBaseBranch {
		return failPreflight(CodeBaseBranchMismatch, "workspace base branch %q does not match task base branch %q", req.BaseBranch, req.ExpectedBaseBranch)
	}
	if req.BaseCommit != "" && !req.BaseCommitReachable {
		return failPreflight(CodeBaseCommitUnreachable, "task base commit %q is not reachable in the local workspace; fetch the baseline first", req.BaseCommit)
	}
	if req.BaseBranchContainsBaseCommit != nil && !*req.BaseBranchContainsBaseCommit {
		return failPreflight(CodeBaseBranchMissingBaseCommit, "base branch %q does not contain task base commit %q", req.BaseBranch, req.BaseCommit)
	}
	return res
}

// K3Request carries the push/merge-time checks. Ancestry booleans are computed
// by the caller with git merge-base --is-ancestor (for example via
// Store.IsAncestor).
type K3Request struct {
	// Identity presented by the push (Node Token / workspace binding).
	NodeID      string `json:"node_id"`
	WorkspaceID string `json:"workspace_id"`
	TaskID      string `json:"task_id"`
	GroupID     string `json:"group_id"`

	// Expected identity recorded by TaskHub when the task was dispatched.
	ExpectedNodeID      string `json:"expected_node_id,omitempty"`
	ExpectedWorkspaceID string `json:"expected_workspace_id,omitempty"`
	ExpectedTaskID      string `json:"expected_task_id,omitempty"`
	ExpectedGroupID     string `json:"expected_group_id,omitempty"`

	// Commit ancestry facts.
	TaskBaseCommit                string `json:"task_base_commit,omitempty"`
	HeadCommit                    string `json:"head_commit,omitempty"`
	CurrentGroupBaseTip           string `json:"current_group_base_tip,omitempty"`
	TaskBaseIsAncestorOfHead      bool   `json:"task_base_is_ancestor_of_head"`
	TaskBaseIsAncestorOfGroupBase bool   `json:"task_base_is_ancestor_of_group_base"`

	// Optional change-scope guardrails. When AllowedPaths is non-empty every
	// changed file must match an entry; files matching ForbiddenPaths are
	// always rejected. Entries are path prefixes (directories) or path.Match
	// globs.
	ChangedFiles   []string `json:"changed_files,omitempty"`
	AllowedPaths   []string `json:"allowed_paths,omitempty"`
	ForbiddenPaths []string `json:"forbidden_paths,omitempty"`
}

// EvaluateK3 enforces the K3 gate. The group base may legitimately advance
// while a task runs: only a broken ancestry chain (task base commit no longer
// reachable from the pushed head, or from the task base in the group base),
// an identity mismatch or an out-of-scope change is rejected.
func EvaluateK3(req K3Request) PreflightResult {
	checks := []struct {
		actual   string
		expected string
		label    string
	}{
		{req.NodeID, req.ExpectedNodeID, "node_id"},
		{req.WorkspaceID, req.ExpectedWorkspaceID, "workspace_id"},
		{req.TaskID, req.ExpectedTaskID, "task_id"},
		{req.GroupID, req.ExpectedGroupID, "group_id"},
	}
	for _, check := range checks {
		if check.expected == "" {
			continue
		}
		if check.actual != check.expected {
			return failPreflight(CodeIdentityMismatch, "%s %q does not match expected %q", check.label, check.actual, check.expected)
		}
	}

	if !req.TaskBaseIsAncestorOfHead {
		return failPreflight(CodeBaseNotAncestor, "task base commit %q is not an ancestor of pushed head %q", req.TaskBaseCommit, req.HeadCommit)
	}
	if !req.TaskBaseIsAncestorOfGroupBase {
		return failPreflight(CodeBaseNotAncestorOfGroupBase, "task base commit %q is not an ancestor of current group base tip %q", req.TaskBaseCommit, req.CurrentGroupBaseTip)
	}
	if msg := scopeViolation(req.ChangedFiles, req.AllowedPaths, req.ForbiddenPaths); msg != "" {
		return failPreflight(CodeScopeViolation, "%s", msg)
	}
	// CurrentGroupBaseTip differing from TaskBaseCommit is normal and allowed.
	return PreflightResult{OK: true}
}

func missingCapabilities(available, required []string) []string {
	set := make(map[string]struct{}, len(available))
	for _, capability := range available {
		capability = strings.ToLower(strings.TrimSpace(capability))
		if capability != "" {
			set[capability] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(required))
	var missing []string
	for _, capability := range required {
		capability = strings.ToLower(strings.TrimSpace(capability))
		if capability == "" {
			continue
		}
		if _, dup := seen[capability]; dup {
			continue
		}
		seen[capability] = struct{}{}
		if _, ok := set[capability]; !ok {
			missing = append(missing, capability)
		}
	}
	return missing
}

func folderBase(name string) string {
	s := strings.TrimSpace(name)
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.TrimRight(s, "/")
	if s == "" {
		return ""
	}
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[i+1:]
	}
	return s
}

func scopeViolation(changed, allowed, forbidden []string) string {
	for _, file := range changed {
		normalized := normalizeRepoPath(file)
		if normalized == "" {
			continue
		}
		for _, pattern := range forbidden {
			if matchPathPattern(normalized, pattern) {
				return fmt.Sprintf("changed file %q is forbidden by %q", file, pattern)
			}
		}
		if len(allowed) == 0 {
			continue
		}
		matched := false
		for _, pattern := range allowed {
			if matchPathPattern(normalized, pattern) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Sprintf("changed file %q is outside the allowed scope", file)
		}
	}
	return ""
}

func normalizeRepoPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimLeft(p, "/")
	return p
}

func matchPathPattern(file, pattern string) bool {
	pattern = normalizeRepoPath(pattern)
	if pattern == "" || file == "" {
		return false
	}
	if strings.HasSuffix(pattern, "/") {
		return strings.HasPrefix(file, pattern)
	}
	if matched, err := path.Match(pattern, file); err == nil && matched {
		return true
	}
	return file == pattern || strings.HasPrefix(file, pattern+"/")
}

// NormalizeRemoteURL canonicalizes a Git remote URL so the same repository
// reached through git@host:org/repo.git, ssh://, https://, HTTP, with embedded
// credentials, a trailing slash or a .git suffix produces one stable string.
// The host is lowercased; repository paths keep their case. Local paths are
// cleaned in place.
func NormalizeRemoteURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") ||
		s == "." || s == ".." || strings.HasPrefix(s, "~") || windowsDrivePattern.MatchString(s) {
		return normalizeLocalPath(s)
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		u, err := url.Parse(s)
		if err == nil {
			scheme := strings.ToLower(u.Scheme)
			if scheme == "file" {
				p := u.Path
				if p == "" {
					p = s[idx+3:]
				}
				return normalizeLocalPath(p)
			}
			if u.Host != "" {
				return canonicalNetwork(scheme, u.Hostname(), u.Port(), u.Path)
			}
		}
		return cleanRepoPath(s[idx+3:])
	}
	if match := scpLikePattern.FindStringSubmatch(s); match != nil {
		host := strings.ToLower(strings.TrimSpace(match[1]))
		if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			host = host[1 : len(host)-1]
			if strings.Contains(host, ":") {
				host = "[" + host + "]"
			}
		}
		repoPath := strings.TrimLeft(cleanRepoPath(match[2]), "/")
		if repoPath == "" {
			return host
		}
		return host + "/" + repoPath
	}
	return normalizeLocalPath(s)
}

var (
	scpLikePattern      = regexp.MustCompile(`^(?:[^@/\s]+@)?(\[[^\]]+\]|[^:/\s]+):(.+)$`)
	windowsDrivePattern = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	versionPattern      = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)*`)
)

func canonicalNetwork(scheme, host, port, rawPath string) string {
	h := strings.ToLower(host)
	port = strings.TrimSpace(port)
	switch scheme {
	case "ssh", "git+ssh", "ssh+git":
		if port == "22" {
			port = ""
		}
	case "https":
		if port == "443" {
			port = ""
		}
	case "http":
		if port == "80" {
			port = ""
		}
	case "git":
		if port == "9418" {
			port = ""
		}
	}
	hostPort := h
	if port != "" {
		hostPort = net.JoinHostPort(h, port)
	} else if strings.Contains(h, ":") {
		hostPort = "[" + h + "]"
	}
	repoPath := strings.TrimLeft(cleanRepoPath(rawPath), "/")
	if repoPath == "" {
		return hostPort
	}
	return hostPort + "/" + repoPath
}

func normalizeLocalPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "\\", "/")
	if windowsDrivePattern.MatchString(p) {
		p = strings.ToLower(p[:1]) + p[1:]
	}
	p = cleanRepoPath(p)
	if p == "" {
		return ""
	}
	return path.Clean(p)
}

func cleanRepoPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimRight(p, "/")
	if len(p) >= 4 && strings.EqualFold(p[len(p)-4:], ".git") {
		p = p[:len(p)-4]
	}
	p = strings.TrimRight(p, "/")
	return p
}

// ComputeRepoFingerprint identifies a repository across machines by hashing
// the normalized remote URL and the root commit SHA. The result is a plain
// lowercase SHA-256 hex digest.
func ComputeRepoFingerprint(remoteURL, rootCommit string) string {
	normalized := NormalizeRemoteURL(remoteURL)
	root := strings.ToLower(strings.TrimSpace(rootCommit))
	sum := sha256.Sum256([]byte(normalized + "\n" + root))
	return hex.EncodeToString(sum[:])
}

// CompareVersions compares the first dotted numeric version found in a and b.
// Non-version text such as "git version " or a leading "v" is ignored, so
// "git version 2.39.3 (Apple Git-146)" compares as 2.39.3.
func CompareVersions(a, b string) int {
	av := parseVersionParts(a)
	bv := parseVersionParts(b)
	count := len(av)
	if len(bv) > count {
		count = len(bv)
	}
	for i := 0; i < count; i++ {
		x, y := 0, 0
		if i < len(av) {
			x = av[i]
		}
		if i < len(bv) {
			y = bv[i]
		}
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
	}
	return 0
}

// VersionAtLeast reports whether actual satisfies minimum. An empty minimum
// means no constraint. A non-empty actual without a parseable version fails a
// non-empty minimum.
func VersionAtLeast(actual, minimum string) bool {
	if strings.TrimSpace(minimum) == "" {
		return true
	}
	if len(parseVersionParts(minimum)) == 0 {
		return true
	}
	if len(parseVersionParts(actual)) == 0 {
		return false
	}
	return CompareVersions(actual, minimum) >= 0
}

func parseVersionParts(s string) []int {
	raw := versionPattern.FindString(s)
	if raw == "" {
		return nil
	}
	segments := strings.Split(raw, ".")
	parts := make([]int, 0, len(segments))
	for _, segment := range segments {
		n, err := strconv.Atoi(segment)
		if err != nil {
			n = 0
		}
		parts = append(parts, n)
	}
	return parts
}
