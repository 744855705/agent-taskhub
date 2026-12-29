package gitwt

import (
	"context"
	"path"
	"sort"
	"strings"
)

// ScopeCheckReport is the deterministic result of comparing the files a task
// actually changed in its worktree against the approved scope and guardrails.
type ScopeCheckReport struct {
	Checked             bool     `json:"checked"`
	BaseRef             string   `json:"base_ref"`
	ActualChangedFiles  []string `json:"actual_changed_files"`
	ApprovedFiles       []string `json:"approved_files"`
	OutOfScopeFiles     []string `json:"out_of_scope_files"`
	GuardrailViolations []string `json:"guardrail_violations"`
	Passed              bool     `json:"passed"`
}

// InspectScopeAndGuardrails collects every changed file in worktreePath relative
// to baseRef and reports which files fall outside approvedFiles or touch
// protectedPaths (the union of the caller's list and .taskhub.yml guardrails).
func InspectScopeAndGuardrails(ctx context.Context, worktreePath, baseRef string, approvedFiles, protectedPaths []string) (*ScopeCheckReport, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	wtAbs, err := absolutePath(worktreePath, "worktree path")
	if err != nil {
		return nil, err
	}
	if err := requireDirectory(wtAbs, "worktree path"); err != nil {
		return nil, err
	}
	effectiveBase := strings.TrimSpace(baseRef)
	if effectiveBase == "" {
		effectiveBase = "HEAD"
	}
	actual, err := collectChangedFiles(ctx, wtAbs, effectiveBase)
	if err != nil {
		return nil, err
	}
	cfg, err := loadRepoConfigForScope(ctx, wtAbs)
	if err != nil {
		return nil, err
	}
	combinedProtected := make([]string, 0, len(protectedPaths)+len(cfg.Guardrails.ProtectedPaths))
	combinedProtected = append(combinedProtected, protectedPaths...)
	combinedProtected = append(combinedProtected, cfg.Guardrails.ProtectedPaths...)

	approvedPatterns := normalizePathPatterns(approvedFiles)
	protectedPatterns := normalizePathPatterns(combinedProtected)

	outOfScope := []string{}
	violations := []string{}
	for _, file := range actual {
		approved := false
		for _, pattern := range approvedPatterns {
			if matchPathPattern(pattern, file) {
				approved = true
				break
			}
		}
		if !approved {
			outOfScope = append(outOfScope, file)
		}
		for _, pattern := range protectedPatterns {
			if matchPathPattern(pattern, file) {
				violations = append(violations, file)
				break
			}
		}
	}
	report := &ScopeCheckReport{
		Checked:             true,
		BaseRef:             effectiveBase,
		ActualChangedFiles:  actual,
		ApprovedFiles:       append([]string{}, approvedFiles...),
		OutOfScopeFiles:     outOfScope,
		GuardrailViolations: violations,
	}
	report.Passed = len(report.OutOfScopeFiles) == 0 && len(report.GuardrailViolations) == 0
	return report, nil
}

// collectChangedFiles returns the sorted, de-duplicated POSIX paths changed
// relative to baseRef, including untracked files, excluding TaskHub's own
// .tasks/ and .worktrees/ directories.
func collectChangedFiles(ctx context.Context, dir, baseRef string) ([]string, error) {
	diffRes := execGit(ctx, dir, "diff", "--name-only", "-z", baseRef)
	if !diffRes.ok() {
		return nil, diffRes.failure("diff --name-only "+baseRef, dir)
	}
	statusRes := execGit(ctx, dir, "status", "--porcelain", "-z", "--untracked-files=all")
	if !statusRes.ok() {
		return nil, statusRes.failure("status --porcelain", dir)
	}
	seen := make(map[string]bool)
	files := []string{}
	add := func(raw string) {
		normalized := normalizeRepoPath(raw)
		if normalized == "" || excludedScopePath(normalized) || seen[normalized] {
			return
		}
		seen[normalized] = true
		files = append(files, normalized)
	}
	for _, raw := range strings.Split(diffRes.stdout, "\x00") {
		if raw != "" {
			add(raw)
		}
	}
	tokens := strings.Split(statusRes.stdout, "\x00")
	for index := 0; index < len(tokens); index++ {
		entry := tokens[index]
		if len(entry) < 4 {
			continue
		}
		status := entry[:2]
		file := entry[3:]
		if status[0] == '?' && status[1] == '?' {
			add(file)
		}
		// Rename/copy records carry the original path as the next NUL token;
		// skip it so it is not mistaken for another status entry.
		if status[0] == 'R' || status[0] == 'C' || status[1] == 'R' || status[1] == 'C' {
			index++
		}
	}
	sort.Strings(files)
	return files, nil
}

func normalizeRepoPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.ReplaceAll(trimmed, "\\", "/")
	trimmed = strings.TrimPrefix(trimmed, "./")
	if strings.HasPrefix(trimmed, "/") {
		return ""
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "../") || cleaned == ".." {
		return ""
	}
	return cleaned
}

func excludedScopePath(rel string) bool {
	for _, dir := range []string{".tasks", ".worktrees"} {
		if rel == dir || strings.HasPrefix(rel, dir+"/") {
			return true
		}
	}
	return false
}

func normalizePathPatterns(patterns []string) []string {
	out := make([]string, 0, len(patterns))
	for _, raw := range patterns {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		trimmed = strings.ReplaceAll(trimmed, "\\", "/")
		trimmed = strings.TrimPrefix(trimmed, "./")
		trimmed = strings.TrimPrefix(trimmed, "/")
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}

// matchPathPattern matches a POSIX relative file path against one approved or
// protected entry: exact path, directory prefix (with or without trailing '/'),
// path.Match wildcards and '**' recursive wildcards.
func matchPathPattern(pattern, file string) bool {
	pat := strings.TrimSpace(pattern)
	if pat == "" {
		return false
	}
	pat = strings.ReplaceAll(pat, "\\", "/")
	pat = strings.TrimPrefix(pat, "./")
	pat = strings.TrimPrefix(pat, "/")
	if pat == "" {
		return false
	}
	file = path.Clean(strings.ReplaceAll(file, "\\", "/"))
	if strings.HasSuffix(pat, "/") {
		pat = strings.TrimSuffix(pat, "/")
		if pat == "" {
			return false
		}
		return strings.HasPrefix(file, pat+"/")
	}
	if strings.ContainsAny(pat, "*?[") {
		return matchGlobPattern(pat, file)
	}
	if pat == file {
		return true
	}
	return strings.HasPrefix(file, pat+"/")
}

func matchGlobPattern(pattern, name string) bool {
	pattern = strings.TrimSuffix(pattern, "/")
	if !strings.Contains(pattern, "**") {
		matched, err := path.Match(pattern, name)
		return err == nil && matched
	}
	return matchGlobSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchGlobSegments(patternSegments, nameSegments []string) bool {
	if len(patternSegments) == 0 {
		return len(nameSegments) == 0
	}
	if patternSegments[0] == "**" {
		for consumed := 0; consumed <= len(nameSegments); consumed++ {
			if matchGlobSegments(patternSegments[1:], nameSegments[consumed:]) {
				return true
			}
		}
		return false
	}
	if len(nameSegments) == 0 {
		return false
	}
	matched, err := path.Match(patternSegments[0], nameSegments[0])
	if err != nil || !matched {
		return false
	}
	return matchGlobSegments(patternSegments[1:], nameSegments[1:])
}
