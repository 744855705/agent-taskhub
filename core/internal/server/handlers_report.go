package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// handleTaskReport 返回任务的交付报告（纯 SQLite API 数据）与问题账本，绝不读写节点文件系统。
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
	issues, err := s.engine.ListIssues(ctx, taskID, "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	content := strings.TrimSpace(task.DeliveryReportPath)
	report := taskFilePreview{
		Path:    "api://tasks/" + taskID + "/report",
		Exists:  content != "",
		Content: content,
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

// handleAddIssue 登记一条问题到中心 SQLite（纯 API 存储，不写业务仓库文件）。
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
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":       true,
		"task_id":  taskID,
		"issue":    issue,
		"seq":      seq,
		"warnings": []string{},
	})
}

// handleUpdateIssue 更新问题状态（resolved / wontfix / open），纯 SQLite 存储。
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
	issue, seq, err := s.engine.UpdateIssue(ctx, taskID, issueID, req.Status, req.Resolution)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"task_id":  taskID,
		"issue":    issue,
		"seq":      seq,
		"warnings": []string{},
	})
}

// syncTaskReport 保留为纯无操作钩子（新版已移除主仓 delivery_report.md 磁盘写入）。
func (s *Server) syncTaskReport(_ context.Context, _ string) (string, error) {
	return "", nil
}

// warningsOf 把单条错误包装为告警切片，nil 返回空切片。
func warningsOf(err error) []string {
	if err == nil {
		return []string{}
	}
	return []string{err.Error()}
}
