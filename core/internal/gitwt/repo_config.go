package gitwt

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const defaultPostCreateTimeoutSec = 120

// RepoConfig is the optional repository-level configuration loaded from
// <repo>/.taskhub.yml, .taskhub.yaml or .taskhub.json.
type RepoConfig struct {
	IsolationMode string           `json:"isolation_mode"` // "" | "worktree" | "none"
	Worktree      WorktreeConfig   `json:"worktree"`
	Guardrails    GuardrailsConfig `json:"guardrails"`
}

// WorktreeConfig controls how a fresh task worktree is prepared after it is
// created from the integration branch.
type WorktreeConfig struct {
	CopyFiles            []string `json:"copy_files"`
	SymlinkPaths         []string `json:"symlink_paths"`
	PostCreateCmd        string   `json:"post_create_cmd"`
	PostCreateTimeoutSec int      `json:"post_create_timeout_sec"` // default 120
	InitSubmodules       bool     `json:"init_submodules"`
}

// GuardrailsConfig lists paths that no task is allowed to modify.
type GuardrailsConfig struct {
	ProtectedPaths []string `json:"protected_paths"`
}

// repoConfigCandidates is the fixed discovery order for repository config.
var repoConfigCandidates = []string{".taskhub.yml", ".taskhub.yaml", ".taskhub.json"}

// LoadRepoConfig discovers and parses the repository config. A repository
// without any config file returns an empty default config and a nil error.
func LoadRepoConfig(repoPath string) (*RepoConfig, error) {
	file, ok := findRepoConfigFile(repoPath)
	if !ok {
		return defaultRepoConfig(), nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("gitwt: read repository config %q: %w", file, err)
	}
	cfg := defaultRepoConfig()
	if strings.EqualFold(filepath.Ext(file), ".json") {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("gitwt: parse repository config %q: %w", file, err)
		}
	} else {
		parsed, err := parseTaskhubYAML(string(data))
		if err != nil {
			return nil, fmt.Errorf("gitwt: parse repository config %q: %w", file, err)
		}
		cfg = parsed
	}
	normalizeRepoConfig(cfg)
	return cfg, nil
}

// IsGitRepository reports whether dir exists and lives inside a git working
// tree. Non-git directories, missing paths and bare repositories report false.
func IsGitRepository(ctx context.Context, dir string) bool {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return false
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return false
	}
	abs = filepath.Clean(abs)
	info, statErr := os.Stat(abs)
	if statErr != nil || !info.IsDir() {
		return false
	}
	res := execGit(ctx, abs, "rev-parse", "--is-inside-work-tree")
	if !res.ok() {
		return false
	}
	return res.out() == "true"
}

func defaultRepoConfig() *RepoConfig {
	return &RepoConfig{Worktree: WorktreeConfig{PostCreateTimeoutSec: defaultPostCreateTimeoutSec}}
}

func normalizeRepoConfig(cfg *RepoConfig) {
	if cfg == nil {
		return
	}
	cfg.IsolationMode = strings.TrimSpace(cfg.IsolationMode)
	if cfg.Worktree.PostCreateTimeoutSec <= 0 {
		cfg.Worktree.PostCreateTimeoutSec = defaultPostCreateTimeoutSec
	}
	cfg.Worktree.CopyFiles = cleanConfigList(cfg.Worktree.CopyFiles)
	cfg.Worktree.SymlinkPaths = cleanConfigList(cfg.Worktree.SymlinkPaths)
	cfg.Guardrails.ProtectedPaths = cleanConfigList(cfg.Guardrails.ProtectedPaths)
}

// cleanConfigList trims entries, drops blanks and preserves first-seen order.
func cleanConfigList(items []string) []string {
	if len(items) == 0 {
		return items
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

// findRepoConfigFile returns the first existing config file in discovery order.
func findRepoConfigFile(repoPath string) (string, bool) {
	base := strings.TrimSpace(repoPath)
	if base == "" {
		return "", false
	}
	for _, name := range repoConfigCandidates {
		candidate := filepath.Join(base, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

// loadRepoConfigPreferRepo loads the config from the main repository first and
// falls back to a config that only exists in the task worktree.
func loadRepoConfigPreferRepo(repoAbs, wtAbs string) (*RepoConfig, error) {
	if _, ok := findRepoConfigFile(repoAbs); ok {
		return LoadRepoConfig(repoAbs)
	}
	if wtAbs != "" && wtAbs != repoAbs {
		if _, ok := findRepoConfigFile(wtAbs); ok {
			return LoadRepoConfig(wtAbs)
		}
	}
	return defaultRepoConfig(), nil
}

// loadRepoConfigForScope loads the config from the worktree, falling back to the
// main worktree root of the same repository because .taskhub.yml is frequently
// a local, untracked file that never lands in a dedicated worktree.
func loadRepoConfigForScope(ctx context.Context, wtAbs string) (*RepoConfig, error) {
	if _, ok := findRepoConfigFile(wtAbs); ok {
		return LoadRepoConfig(wtAbs)
	}
	res := execGit(ctx, wtAbs, "rev-parse", "--git-common-dir")
	if res.ok() {
		common := res.out()
		if common != "" {
			if !filepath.IsAbs(common) {
				common = filepath.Join(wtAbs, common)
			}
			mainRoot := filepath.Dir(filepath.Clean(common))
			if mainRoot != wtAbs {
				if _, ok := findRepoConfigFile(mainRoot); ok {
					return LoadRepoConfig(mainRoot)
				}
			}
		}
	}
	return defaultRepoConfig(), nil
}

// parseTaskhubYAML parses the small YAML subset accepted for .taskhub.yml:
// comments, top-level scalars, one level of nested mappings and string lists in
// block (- item) or inline ([a, b]) form.
func parseTaskhubYAML(content string) (*RepoConfig, error) {
	cfg := defaultRepoConfig()
	section := ""
	listKey := ""
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.TrimPrefix(content, "\ufeff")
	for index, raw := range strings.Split(content, "\n") {
		lineNo := index + 1
		line := stripYAMLComment(raw)
		if strings.TrimSpace(line) == "" {
			continue
		}
		indent := yamlIndent(line)
		text := strings.TrimSpace(line)
		if indent == 0 {
			listKey = ""
			if strings.HasPrefix(text, "-") {
				return nil, fmt.Errorf("line %d: top-level list item is not supported", lineNo)
			}
			key, value, _, err := splitYAMLKeyValue(text)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			lowerKey := strings.ToLower(key)
			switch lowerKey {
			case "isolation_mode":
				v, err := parseYAMLString(value)
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", lineNo, err)
				}
				cfg.IsolationMode = v
				section = ""
			case "worktree", "guardrails":
				if strings.TrimSpace(value) != "" {
					return nil, fmt.Errorf("line %d: %q must be a mapping", lineNo, key)
				}
				section = lowerKey
			default:
				// Unknown top-level keys are ignored, but a nested block under an
				// unknown key must not leak into the next known section.
				section = ""
			}
			continue
		}
		if section != "worktree" && section != "guardrails" {
			continue
		}
		if strings.HasPrefix(text, "-") {
			if listKey == "" {
				return nil, fmt.Errorf("line %d: list item without a list key", lineNo)
			}
			item, err := parseYAMLString(strings.TrimSpace(strings.TrimPrefix(text, "-")))
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			appendConfigListItem(cfg, section, listKey, item)
			continue
		}
		key, value, _, err := splitYAMLKeyValue(text)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		lowerKey := strings.ToLower(key)
		if strings.TrimSpace(value) == "" {
			if isConfigListKey(section, lowerKey) {
				listKey = lowerKey
			} else {
				listKey = ""
			}
			continue
		}
		listKey = ""
		switch section {
		case "worktree":
			switch lowerKey {
			case "copy_files", "symlink_paths":
				items, err := parseYAMLStringList(value)
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", lineNo, err)
				}
				setConfigList(cfg, section, lowerKey, items)
			case "post_create_cmd":
				v, err := parseYAMLString(value)
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", lineNo, err)
				}
				cfg.Worktree.PostCreateCmd = v
			case "post_create_timeout_sec":
				v, err := parseYAMLInt(value)
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", lineNo, err)
				}
				cfg.Worktree.PostCreateTimeoutSec = v
			case "init_submodules":
				v, err := parseYAMLBool(value)
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", lineNo, err)
				}
				cfg.Worktree.InitSubmodules = v
			}
		case "guardrails":
			if lowerKey == "protected_paths" {
				items, err := parseYAMLStringList(value)
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", lineNo, err)
				}
				setConfigList(cfg, section, lowerKey, items)
			}
		}
	}
	return cfg, nil
}

// stripYAMLComment removes a '#' comment that is not inside quotes. A '#' only
// starts a comment at the beginning of the line or after whitespace.
func stripYAMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	var previous rune
	for index, r := range line {
		switch {
		case escaped:
			escaped = false
		case inDouble:
			if r == '\\' {
				escaped = true
			} else if r == '"' {
				inDouble = false
			}
		case inSingle:
			if r == '\'' {
				inSingle = false
			}
		default:
			switch r {
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case '#':
				if index == 0 || previous == ' ' || previous == '\t' {
					return line[:index]
				}
			}
		}
		previous = r
	}
	return line
}

// yamlIndent counts leading spaces/tabs; only zero versus non-zero matters for
// the supported subset.
func yamlIndent(line string) int {
	count := 0
	for _, r := range line {
		if r != ' ' && r != '\t' {
			break
		}
		count++
	}
	return count
}

// splitYAMLKeyValue splits "key: value" at the first colon outside quotes.
func splitYAMLKeyValue(text string) (key, value string, hasValue bool, err error) {
	inSingle := false
	inDouble := false
	escaped := false
	for index, r := range text {
		switch {
		case escaped:
			escaped = false
		case inDouble:
			if r == '\\' {
				escaped = true
			} else if r == '"' {
				inDouble = false
			}
		case inSingle:
			if r == '\'' {
				inSingle = false
			}
		default:
			switch r {
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case ':':
				key = strings.TrimSpace(text[:index])
				if key == "" {
					return "", "", false, fmt.Errorf("empty key")
				}
				value = strings.TrimSpace(text[index+1:])
				return key, value, true, nil
			}
		}
	}
	if inSingle || inDouble {
		return "", "", false, fmt.Errorf("unterminated quoted key")
	}
	return "", "", false, fmt.Errorf("expected \"key: value\" but got %q", text)
}

func parseYAMLString(value string) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", nil
	}
	switch text[0] {
	case '"':
		if len(text) < 2 || !strings.HasSuffix(text, "\"") {
			return "", fmt.Errorf("unterminated double-quoted string %q", value)
		}
		unquoted, err := strconv.Unquote(text)
		if err != nil {
			return "", fmt.Errorf("invalid double-quoted string %q: %w", value, err)
		}
		return unquoted, nil
	case '\'':
		if len(text) < 2 || !strings.HasSuffix(text, "'") {
			return "", fmt.Errorf("unterminated single-quoted string %q", value)
		}
		return strings.ReplaceAll(text[1:len(text)-1], "''", "'"), nil
	default:
		return text, nil
	}
}

func parseYAMLStringList(value string) ([]string, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return nil, nil
	}
	if !strings.HasPrefix(text, "[") {
		item, err := parseYAMLString(text)
		if err != nil {
			return nil, err
		}
		return []string{item}, nil
	}
	if !strings.HasSuffix(text, "]") {
		return nil, fmt.Errorf("unterminated inline list %q", value)
	}
	inner := strings.TrimSpace(text[1 : len(text)-1])
	if inner == "" {
		return []string{}, nil
	}
	items, err := splitYAMLInlineList(inner)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		parsed, err := parseYAMLString(item)
		if err != nil {
			return nil, err
		}
		out = append(out, parsed)
	}
	return out, nil
}

// splitYAMLInlineList splits comma-separated items outside quotes.
func splitYAMLInlineList(inner string) ([]string, error) {
	var items []string
	inSingle := false
	inDouble := false
	escaped := false
	start := 0
	for index, r := range inner {
		switch {
		case escaped:
			escaped = false
		case inDouble:
			if r == '\\' {
				escaped = true
			} else if r == '"' {
				inDouble = false
			}
		case inSingle:
			if r == '\'' {
				inSingle = false
			}
		default:
			switch r {
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case ',':
				items = append(items, strings.TrimSpace(inner[start:index]))
				start = index + len(string(r))
			}
		}
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unterminated quoted string in inline list %q", inner)
	}
	items = append(items, strings.TrimSpace(inner[start:]))
	return items, nil
}

func parseYAMLBool(value string) (bool, error) {
	text, err := parseYAMLString(value)
	if err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "true", "yes", "on", "1":
		return true, nil
	case "false", "no", "off", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", value)
	}
}

func parseYAMLInt(value string) (int, error) {
	text, err := parseYAMLString(value)
	if err != nil {
		return 0, err
	}
	parsed, convErr := strconv.Atoi(strings.TrimSpace(text))
	if convErr != nil {
		return 0, fmt.Errorf("invalid integer %q", value)
	}
	return parsed, nil
}

func isConfigListKey(section, key string) bool {
	switch section {
	case "worktree":
		return key == "copy_files" || key == "symlink_paths"
	case "guardrails":
		return key == "protected_paths"
	default:
		return false
	}
}

func setConfigList(cfg *RepoConfig, section, key string, items []string) {
	switch section {
	case "worktree":
		switch key {
		case "copy_files":
			cfg.Worktree.CopyFiles = items
		case "symlink_paths":
			cfg.Worktree.SymlinkPaths = items
		}
	case "guardrails":
		if key == "protected_paths" {
			cfg.Guardrails.ProtectedPaths = items
		}
	}
}

func appendConfigListItem(cfg *RepoConfig, section, key, item string) {
	switch section {
	case "worktree":
		switch key {
		case "copy_files":
			cfg.Worktree.CopyFiles = append(cfg.Worktree.CopyFiles, item)
		case "symlink_paths":
			cfg.Worktree.SymlinkPaths = append(cfg.Worktree.SymlinkPaths, item)
		}
	case "guardrails":
		if key == "protected_paths" {
			cfg.Guardrails.ProtectedPaths = append(cfg.Guardrails.ProtectedPaths, item)
		}
	}
}

// safeRelativePath validates a configured path against path traversal and
// joins it to base. It returns the POSIX-cleaned relative path.
func safeRelativePath(base, rel, what string) (string, error) {
	raw := strings.TrimSpace(rel)
	if raw == "" {
		return "", fmt.Errorf("gitwt: %s path is empty", what)
	}
	normalized := strings.ReplaceAll(raw, "\\", "/")
	if strings.ContainsRune(normalized, 0) {
		return "", fmt.Errorf("gitwt: %s path %q contains a NUL byte", what, rel)
	}
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("gitwt: %s path %q must be relative", what, rel)
	}
	if len(normalized) >= 2 && normalized[1] == ':' {
		return "", fmt.Errorf("gitwt: %s path %q must be relative", what, rel)
	}
	for _, segment := range strings.Split(normalized, "/") {
		if segment == ".." {
			return "", fmt.Errorf("gitwt: %s path %q escapes its base directory", what, rel)
		}
	}
	cleaned := path.Clean(normalized)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("gitwt: %s path %q is not a usable relative path", what, rel)
	}
	full := filepath.Join(base, filepath.FromSlash(cleaned))
	relBack, err := filepath.Rel(base, full)
	if err != nil || relBack == ".." || strings.HasPrefix(relBack, ".."+string(filepath.Separator)) || filepath.IsAbs(relBack) {
		return "", fmt.Errorf("gitwt: %s path %q escapes its base directory", what, rel)
	}
	return cleaned, nil
}
