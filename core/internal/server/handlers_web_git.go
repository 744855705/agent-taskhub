package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/procutil"
)

// gitCommitBrief 是只读 Git 脉络卡片展示的单条提交摘要。
type gitCommitBrief struct {
	SHA        string `json:"sha"`
	Subject    string `json:"subject"`
	AuthorDate string `json:"author_date"`
}

// gitGroupSummary 汇总任务组集成枝相对于基线提交的真实代码变更。
type gitGroupSummary struct {
	Available    bool             `json:"available"`
	BaseCommit   string           `json:"base_commit"`
	TargetRef    string           `json:"target_ref"`
	CommitCount  int              `json:"commit_count"`
	FilesChanged int              `json:"files_changed"`
	Commits      []gitCommitBrief `json:"commits"`
	DiffStat     string           `json:"diff_stat"`
}

// gitTaskDiff 汇总单个子任务的真实代码改动（已合入看 merge_commit，进行中看 worktree diff）。
type gitTaskDiff struct {
	Available     bool   `json:"available"`
	RefLabel      string `json:"ref_label"`
	CommitSubject string `json:"commit_subject"`
	FilesChanged  int    `json:"files_changed"`
	DiffStat      string `json:"diff_stat"`
	DirtyStatus   string `json:"dirty_status"`
}

// runGitReadOnly 以短超时执行只读 git 查询；任意失败静默返回空串，绝不阻塞详情页渲染。
func runGitReadOnly(ctx context.Context, dir string, args ...string) (string, bool) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", false
	}
	if _, err := os.Stat(dir); err != nil {
		return "", false
	}
	tctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(tctx, "git", args...)
	procutil.HideWindow(cmd)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return strings.TrimRight(string(out), "\r\n"), true
}

// collectGroupGitSummary 只读采集 base_commit..integration_branch 的提交列表与 diff stat。
func collectGroupGitSummary(ctx context.Context, repoPath, baseCommit, integrationBranch string) gitGroupSummary {
	summary := gitGroupSummary{
		BaseCommit: strings.TrimSpace(baseCommit),
		TargetRef:  strings.TrimSpace(integrationBranch),
		Commits:    []gitCommitBrief{},
	}
	if summary.BaseCommit == "" || summary.TargetRef == "" || strings.TrimSpace(repoPath) == "" {
		return summary
	}
	if _, ok := runGitReadOnly(ctx, repoPath, "rev-parse", "--verify", summary.TargetRef+"^{commit}"); !ok {
		return summary
	}
	if _, ok := runGitReadOnly(ctx, repoPath, "rev-parse", "--verify", summary.BaseCommit+"^{commit}"); !ok {
		return summary
	}
	summary.Available = true
	revRange := summary.BaseCommit + ".." + summary.TargetRef

	if countText, ok := runGitReadOnly(ctx, repoPath, "rev-list", "--count", revRange); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(countText)); err == nil {
			summary.CommitCount = n
		}
	}
	if logOut, ok := runGitReadOnly(ctx, repoPath, "log", "--max-count=30", "--date=short", "--format=%h%x09%ad%x09%s", revRange); ok && logOut != "" {
		for _, line := range strings.Split(logOut, "\n") {
			parts := strings.SplitN(line, "\t", 3)
			if len(parts) < 3 {
				continue
			}
			summary.Commits = append(summary.Commits, gitCommitBrief{
				SHA:        strings.TrimSpace(parts[0]),
				AuthorDate: strings.TrimSpace(parts[1]),
				Subject:    strings.TrimSpace(parts[2]),
			})
		}
	}
	if statOut, ok := runGitReadOnly(ctx, repoPath, "diff", "--stat", "--stat-width=100", revRange); ok {
		summary.DiffStat = statOut
		summary.FilesChanged = countDiffStatFiles(statOut)
	}
	return summary
}

// collectTaskGitDiff 只读采集单任务的实际代码改动。
func collectTaskGitDiff(ctx context.Context, repoPath, worktreePath, effectiveBase, mergeCommit string) gitTaskDiff {
	diff := gitTaskDiff{}
	mergeCommit = strings.TrimSpace(mergeCommit)
	if mergeCommit != "" && strings.TrimSpace(repoPath) != "" {
		if subj, ok := runGitReadOnly(ctx, repoPath, "show", "-s", "--format=%s", mergeCommit); ok {
			diff.CommitSubject = subj
		}
		if statOut, ok := runGitReadOnly(ctx, repoPath, "show", "--stat", "--stat-width=100", "--format=", mergeCommit); ok {
			diff.Available = true
			diff.RefLabel = "合入提交 " + mergeCommit
			diff.DiffStat = strings.TrimSpace(statOut)
			diff.FilesChanged = countDiffStatFiles(statOut)
			return diff
		}
	}
	worktreePath = strings.TrimSpace(worktreePath)
	if worktreePath != "" {
		if _, err := os.Stat(filepath.Clean(worktreePath)); err == nil {
			base := strings.TrimSpace(effectiveBase)
			if base != "" {
				if statOut, ok := runGitReadOnly(ctx, worktreePath, "diff", "--stat", "--stat-width=100", base); ok {
					diff.Available = true
					diff.RefLabel = "工作树实时改动（相对 " + base + "）"
					diff.DiffStat = strings.TrimSpace(statOut)
					diff.FilesChanged = countDiffStatFiles(statOut)
				}
			}
			if statusOut, ok := runGitReadOnly(ctx, worktreePath, "status", "--short"); ok && strings.TrimSpace(statusOut) != "" {
				diff.Available = true
				if diff.RefLabel == "" {
					diff.RefLabel = "工作树未提交改动"
				}
				diff.DirtyStatus = strings.TrimSpace(statusOut)
			}
		}
	}
	return diff
}

// countDiffStatFiles 从 git diff --stat 末行解析改动文件数（如 "3 files changed, ..."）。
func countDiffStatFiles(statOut string) int {
	lines := strings.Split(strings.TrimSpace(statOut), "\n")
	if len(lines) == 0 {
		return 0
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	fields := strings.Fields(last)
	if len(fields) >= 2 && strings.HasPrefix(fields[1], "file") {
		if n, err := strconv.Atoi(fields[0]); err == nil {
			return n
		}
	}
	return 0
}
