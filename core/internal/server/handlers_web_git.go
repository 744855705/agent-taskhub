package server

import (
	"context"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/mgit"
)

// gitCommitBrief 是只读 Git 脉络卡片展示的单条提交摘要。
type gitCommitBrief struct {
	SHA        string `json:"sha"`
	Subject    string `json:"subject"`
	AuthorDate string `json:"author_date"`
}

// gitGroupSummary 汇总任务组在 TaskHub Managed Git 中的代码变更（绝不访问节点文件系统）。
type gitGroupSummary struct {
	Available    bool             `json:"available"`
	BaseCommit   string           `json:"base_commit"`
	TargetRef    string           `json:"target_ref"`
	CommitCount  int              `json:"commit_count"`
	FilesChanged int              `json:"files_changed"`
	Commits      []gitCommitBrief `json:"commits"`
	DiffStat     string           `json:"diff_stat"`
}

// gitTaskDiff 汇总单个子任务在 TaskHub Managed Git 中的代码改动。
type gitTaskDiff struct {
	Available     bool   `json:"available"`
	RefLabel      string `json:"ref_label"`
	CommitSubject string `json:"commit_subject"`
	FilesChanged  int    `json:"files_changed"`
	DiffStat      string `json:"diff_stat"`
	DirtyStatus   string `json:"dirty_status"`
}

// collectGroupGitSummary 仅从 TaskHub 自有 Managed Git 裸存储查询任务组变更，不访问任何节点目录。
func (s *Server) collectGroupGitSummary(ctx context.Context, groupID, baseCommit, targetRef string) gitGroupSummary {
	summary := gitGroupSummary{
		BaseCommit: strings.TrimSpace(baseCommit),
		TargetRef:  strings.TrimSpace(targetRef),
		Commits:    []gitCommitBrief{},
	}
	if s == nil || s.mgitStore == nil || summary.BaseCommit == "" {
		return summary
	}
	baseRef := mgit.GroupBaseRef(groupID)
	if summary.TargetRef == "" {
		summary.TargetRef = baseRef
	}
	statOut, err := s.mgitStore.DiffStat(ctx, groupID, summary.BaseCommit, baseRef)
	if err != nil {
		return summary
	}
	summary.Available = true
	summary.DiffStat = strings.TrimSpace(statOut)
	summary.FilesChanged = countDiffStatFiles(summary.DiffStat)
	return summary
}

// collectTaskGitDiff 仅从 TaskHub 自有 Managed Git 裸存储查询单任务代码改动，不访问任何节点工作树。
func (s *Server) collectTaskGitDiff(ctx context.Context, groupID, taskID, effectiveBase, mergeCommit string) gitTaskDiff {
	diff := gitTaskDiff{}
	if s == nil || s.mgitStore == nil {
		return diff
	}
	headRef := strings.TrimSpace(mergeCommit)
	refLabel := "合入提交 " + headRef
	if headRef == "" {
		headRef = mgit.TaskBranchRef(groupID, taskID)
		refLabel = "任务分支 " + headRef
	}
	base := strings.TrimSpace(effectiveBase)
	if base == "" {
		base = mgit.GroupBaseRef(groupID)
	}
	statOut, err := s.mgitStore.DiffStat(ctx, groupID, base, headRef)
	if err != nil {
		return diff
	}
	diff.Available = true
	diff.RefLabel = refLabel
	diff.DiffStat = strings.TrimSpace(statOut)
	diff.FilesChanged = countDiffStatFiles(diff.DiffStat)
	return diff
}

func countDiffStatFiles(statOut string) int {
	lines := strings.Split(strings.TrimSpace(statOut), "\n")
	count := 0
	for _, line := range lines {
		if strings.Contains(line, "|") {
			count++
		}
	}
	return count
}
