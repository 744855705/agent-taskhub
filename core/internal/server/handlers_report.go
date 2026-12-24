package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// 问题登记表在 delivery_report.md 中的固定锚点注释块。
//
// 用注释锚点而不是整文件重写：作者手写的其它段落必须逐字保留，
// 架构师与执行端才能在同一份文件里既写报告又看账本，不会互相覆盖。
const (
	issuesAnchorStart  = "<!-- taskhub:issues:start -->"
	issuesAnchorEnd    = "<!-- taskhub:issues:end -->"
	issuesTableHeader  = "| ID | 来源 | 级别 | 位置 | 问题描述 | 状态 | 处理说明 |"
	issuesTableDivider = "|---|---|---|---|---|---|---|"
	issuesSectionTitle = "## 未处理问题与待调整登记表"
)

// handleTaskReport 返回任务的交付报告预览与问题账本（架构师与执行端共用同一份真值）。
func (s *Server) handleTaskReport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	report, err := previewTaskFile(group.RepoPath, taskPreviewCandidate(task.DeliveryReportPath, task.TaskDir, deliveryReportFileName))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	issues, err := s.engine.ListIssues(ctx, taskID, "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"task_id":               taskID,
		"effective_base_commit": effectiveBaseCommit(group, task),
		"merge_commit":          task.MergeCommit,
		"report_rev":            task.ReportRev,
		"report":                report,
		"issues":                issues,
	})
}

// handleListIssues 列出任务的问题账本，支持 ?status=open|resolved|wontfix。
func (s *Server) handleListIssues(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	if _, err := s.engine.GetTask(ctx, taskID); err != nil {
		s.writeErr(w, err)
		return
	}
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	if statusFilter != "" && !model.IsValidIssueStatus(statusFilter) {
		writeError(w, http.StatusBadRequest, "bad_request", "status must be open, resolved or wontfix")
		return
	}
	issues, err := s.engine.ListIssues(ctx, taskID, statusFilter)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"task_id": taskID,
		"issues":  issues,
	})
}

// handleAddIssue 登记一条问题并同步进主仓 delivery_report.md 的锚点块。
//
// source 由调用角色决定而不是由请求体决定：执行端不能自称 architect，
// 否则问题来源这一列就失去「谁提的」的审计意义。
func (s *Server) handleAddIssue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Severity string `json:"severity"`
		Location string `json:"location"`
		Summary  string `json:"summary"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	issue, seq, err := s.engine.AddIssue(ctx, taskID, roleOf(r), req.Severity, req.Location, req.Summary)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	reportPath, syncErr := s.syncTaskReport(ctx, taskID)
	if syncErr != nil {
		s.logger.Printf("sync delivery report for %s: %v", taskID, syncErr)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":          true,
		"task_id":     taskID,
		"issue":       issue,
		"seq":         seq,
		"report_path": reportPath,
		"warnings":    warningsOf(syncErr),
	})
}

// handleUpdateIssue 更新问题状态/处理说明并同步回锚点块。
func (s *Server) handleUpdateIssue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Status     string `json:"status"`
		Resolution string `json:"resolution"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	issueID := strings.TrimSpace(r.PathValue("issue_id"))
	issue, seq, err := s.engine.UpdateIssue(ctx, taskID, issueID, strings.TrimSpace(req.Status), req.Resolution)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	reportPath, syncErr := s.syncTaskReport(ctx, taskID)
	if syncErr != nil {
		s.logger.Printf("sync delivery report for %s: %v", taskID, syncErr)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"task_id":     taskID,
		"issue":       issue,
		"seq":         seq,
		"report_path": reportPath,
		"warnings":    warningsOf(syncErr),
	})
}

// warningsOf 把同步错误降级为响应里的 warnings：账本已落库是事实，
// 报告文件写失败只影响可读性，不该把已经成功的登记反转成 5xx。
func warningsOf(err error) []string {
	if err == nil {
		return nil
	}
	return []string{"delivery_report.md: " + err.Error()}
}

// syncTaskReport 按任务当前数据库状态重写主仓 delivery_report.md 的问题锚点块，返回该文件相对仓库的路径。
func (s *Server) syncTaskReport(ctx context.Context, taskID string) (string, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		return "", err
	}
	issues, err := s.engine.ListIssues(ctx, taskID, "")
	if err != nil {
		return "", err
	}
	return s.syncReportIssues(group, task, issues)
}

// syncReportIssues 原子地把问题账本写进主仓 delivery_report.md 的锚点块。
//
// 三种情形分别处理：文件不存在→生成带元信息头的骨架；已有锚点→只替换块内内容；
// 尚无锚点→在文件末尾追加章节与锚点块。任何情形下作者手写的其它段落都逐字保留。
func (s *Server) syncReportIssues(group *model.Group, task *model.Task, issues []model.TaskIssue) (string, error) {
	if group == nil || task == nil {
		return "", errors.New("sync report: nil group or task")
	}
	if strings.TrimSpace(group.RepoPath) == "" {
		return "", errors.New("sync report: group has no repository path")
	}
	if strings.TrimSpace(task.TaskDir) == "" {
		return "", errors.New("sync report: task has no task directory")
	}
	root, err := filepath.Abs(group.RepoPath)
	if err != nil {
		return "", fmt.Errorf("resolve repository path: %w", err)
	}
	root = filepath.Clean(root)
	target := filepath.Clean(filepath.Join(root, task.TaskDir, deliveryReportFileName))
	if !pathWithin(root, target) {
		return "", errors.New("sync report: report path escapes repository")
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", fmt.Errorf("resolve report path: %w", err)
	}
	relSlash := filepath.ToSlash(rel)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return relSlash, fmt.Errorf("create report directory: %w", err)
	}
	block := issuesMarkdownBlock(issues)
	content, err := os.ReadFile(target)
	switch {
	case err == nil:
		updated, mergeErr := mergeIssuesBlock(string(content), block)
		if mergeErr != nil {
			return relSlash, mergeErr
		}
		content = []byte(updated)
	case errors.Is(err, os.ErrNotExist):
		content = []byte(reportSkeleton(group, task, block))
	default:
		return relSlash, fmt.Errorf("read report: %w", err)
	}
	if err := writeFileAtomic(target, content); err != nil {
		return relSlash, err
	}
	return relSlash, nil
}

// mergeIssuesBlock 把新的锚点块并入既有文件内容。
//
// 锚点必须成对出现且顺序正确：只有结束锚点或顺序颠倒的历史脏文件按「无锚点」处理，
// 统一在文件末尾追加，绝不猜测性地删掉中间段落。
func mergeIssuesBlock(existing, block string) (string, error) {
	start := strings.Index(existing, issuesAnchorStart)
	end := strings.Index(existing, issuesAnchorEnd)
	if start >= 0 && end > start {
		var b strings.Builder
		b.WriteString(existing[:start])
		b.WriteString(block)
		b.WriteString(existing[end+len(issuesAnchorEnd):])
		return b.String(), nil
	}
	trimmed := strings.TrimRight(existing, "\n")
	var b strings.Builder
	b.WriteString(trimmed)
	if trimmed != "" {
		b.WriteString("\n\n")
	}
	b.WriteString(issuesSectionTitle + "\n\n")
	b.WriteString(block)
	b.WriteString("\n")
	return b.String(), nil
}

// reportSkeleton 生成尚不存在交付报告时的精简骨架：元信息头 + 登记表章节。
func reportSkeleton(group *model.Group, task *model.Task, block string) string {
	var b strings.Builder
	b.WriteString("# 交付报告：" + task.TaskID + "\n\n")
	b.WriteString("- **Group ID**: `" + group.GroupID + "`\n")
	b.WriteString("- **Task ID**: `" + task.TaskID + "`\n")
	b.WriteString("- **Effective Base Commit**: `" + effectiveBaseCommit(group, task) + "`\n\n")
	b.WriteString("## 交付摘要\n\n（待执行端补充）\n\n")
	b.WriteString("## 验收证据\n\n（待执行端补充）\n\n")
	b.WriteString(issuesSectionTitle + "\n\n")
	b.WriteString(block)
	b.WriteString("\n")
	return b.String()
}

// issuesMarkdownBlock 渲染起止锚点之间的整张问题登记表。
func issuesMarkdownBlock(issues []model.TaskIssue) string {
	var b strings.Builder
	b.WriteString(issuesAnchorStart + "\n")
	b.WriteString(issuesTableHeader + "\n")
	b.WriteString(issuesTableDivider + "\n")
	for _, issue := range issues {
		b.WriteString("| " + strings.Join([]string{
			escapeMarkdownCell(issue.IssueID),
			escapeMarkdownCell(issue.Source),
			escapeMarkdownCell(issue.Severity),
			escapeMarkdownCell(firstNonEmpty(issue.Location, "-")),
			escapeMarkdownCell(firstNonEmpty(issue.Summary, "-")),
			escapeMarkdownCell(firstNonEmpty(issue.Status, model.IssueOpen)),
			escapeMarkdownCell(firstNonEmpty(issue.Resolution, "-")),
		}, " | ") + " |\n")
	}
	b.WriteString(issuesAnchorEnd)
	return b.String()
}

// escapeMarkdownCell 让单元格内的竖线与换行不会撑破表格结构。
func escapeMarkdownCell(value string) string {
	replaced := strings.ReplaceAll(value, "|", "\\|")
	replaced = strings.ReplaceAll(replaced, "\r\n", " ")
	replaced = strings.ReplaceAll(replaced, "\n", " ")
	return strings.TrimSpace(replaced)
}

// writeFileAtomic 先写同目录临时文件再 rename，避免半截文件被架构师读到。
func writeFileAtomic(path string, content []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return fmt.Errorf("write %q: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replace %q: %w", path, err)
	}
	return nil
}
