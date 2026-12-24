package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// reportPathFor 返回主仓内该任务的交付报告绝对路径。
func (h *harness) reportPathFor(groupID, taskID string) string {
	h.t.Helper()
	return filepath.Join(h.repo, ".tasks", groupID, taskID, "delivery_report.md")
}

// TestReportIssuesPreserveAuthorProse 覆盖契约模块 3：问题同步只替换锚点块，
// 作者手写的其它段落必须逐字保留。
func TestReportIssuesPreserveAuthorProse(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G030")
	path := h.reportPathFor("G030", taskID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create task dir: %v", err)
	}
	original := "# Report G030\n\nKeep this custom note!\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}

	created := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testArchitectToken, map[string]any{
		"severity": "suggestion",
		"location": "core/x.go:12",
		"summary":  "check edge case",
	}, http.StatusCreated)
	issue, _ := created["issue"].(map[string]any)
	if issue == nil || issue["issue_id"] != "ISS-01" {
		t.Fatalf("first issue should be ISS-01: %v", created)
	}
	if issue["source"] != model.IssueSourceArchitect {
		t.Fatalf("architect call should record source=architect, got %v", issue["source"])
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	text := string(content)
	if !strings.Contains(text, "# Report G030") || !strings.Contains(text, "Keep this custom note!") {
		t.Fatalf("issue sync clobbered author prose:\n%s", text)
	}
	if !strings.Contains(text, "<!-- taskhub:issues:start -->") || !strings.Contains(text, "<!-- taskhub:issues:end -->") {
		t.Fatalf("report missing issue anchors:\n%s", text)
	}
	if !strings.Contains(text, "ISS-01") || !strings.Contains(text, "check edge case") {
		t.Fatalf("report missing the synced issue row:\n%s", text)
	}
	if strings.Count(text, "<!-- taskhub:issues:start -->") != 1 {
		t.Fatalf("anchor block must appear exactly once:\n%s", text)
	}
}

// TestReportIssuesSecondSyncReplacesBlockOnly 覆盖契约：重复同步只在原位置换块，
// 既不追加第二份登记表，也不动块外文本。
func TestReportIssuesSecondSyncReplacesBlockOnly(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G031")
	path := h.reportPathFor("G031", taskID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create task dir: %v", err)
	}
	original := "# Report G031\n\n前段说明\n\n## 其它章节\n\n作者正文\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}

	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testArchitectToken, map[string]any{
		"summary": "first",
	}, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testArchitectToken, map[string]any{
		"summary": "second",
	}, http.StatusCreated)

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	text := string(content)
	if strings.Count(text, issuesSectionTitle) != 1 {
		t.Fatalf("issue section must not be duplicated:\n%s", text)
	}
	if strings.Count(text, "<!-- taskhub:issues:start -->") != 1 {
		t.Fatalf("anchor start must appear exactly once:\n%s", text)
	}
	if !strings.Contains(text, "ISS-01") || !strings.Contains(text, "ISS-02") {
		t.Fatalf("both issue rows should be present:\n%s", text)
	}
	if !strings.Contains(text, "前段说明") || !strings.Contains(text, "作者正文") {
		t.Fatalf("author sections must survive repeated syncs:\n%s", text)
	}
	if !strings.HasPrefix(text, "# Report G031") {
		t.Fatalf("report header must stay at the top:\n%s", text)
	}
}

// TestReportIssuesBuildSkeletonWhenMissing 覆盖契约：报告不存在时生成带元信息头的骨架。
func TestReportIssuesBuildSkeletonWhenMissing(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G032")
	path := h.reportPathFor("G032", taskID)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("report should not exist yet: %v", err)
	}

	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testExecutorToken, map[string]any{
		"severity": "blocker",
		"summary":  "broken build",
	}, http.StatusCreated)

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("skeleton report should exist: %v", err)
	}
	text := string(content)
	for _, want := range []string{"Group ID", "Task ID", taskID, "G032", issuesSectionTitle, issuesAnchorStart, "ISS-01"} {
		if !strings.Contains(text, want) {
			t.Fatalf("skeleton missing %q:\n%s", want, text)
		}
	}
	if !strings.Contains(text, "blocker") {
		t.Fatalf("skeleton should carry the recorded severity:\n%s", text)
	}
}

// TestIssueUpdateSyncsReport 覆盖契约模块 3.1：PATCH 更新状态与处理说明并同步回报告。
func TestIssueUpdateSyncsReport(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G033")
	path := h.reportPathFor("G033", taskID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create task dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("# Report G033\n\nKeep this custom note!\n"), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}

	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testExecutorToken, map[string]any{
		"severity": "suggestion",
		"summary":  "check edge case",
	}, http.StatusCreated)
	updated := h.mustDo(http.MethodPatch, "/api/v1/tasks/"+taskID+"/issues/ISS-01", testArchitectToken, map[string]any{
		"status":     "resolved",
		"resolution": "fixed in b.txt",
	}, http.StatusOK)
	if report, _ := updated["report_path"].(string); report == "" {
		t.Fatalf("update should report the synced report path: %v", updated)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	text := string(content)
	for _, want := range []string{"Keep this custom note!", "resolved", "fixed in b.txt"} {
		if !strings.Contains(text, want) {
			t.Fatalf("resolved issue not synced (%q missing):\n%s", want, text)
		}
	}
}

// TestIssueEndpointsRejectBadInput 覆盖问题端点的输入校验与越权语义。
func TestIssueEndpointsRejectBadInput(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G034")

	// 空摘要 400（dag 层拒绝表现为 5xx 是不允许的，必须在入口收敛）。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testArchitectToken, map[string]any{
		"summary": "   ",
	}, http.StatusConflict)
	// 非法状态过滤 400。
	h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID+"/issues?status=broken", testExecutorToken, nil, http.StatusBadRequest)
	// 不存在的任务 404。
	h.mustDo(http.MethodGet, "/api/v1/tasks/G034-NOPE/report", testExecutorToken, nil, http.StatusNotFound)
	// 非法状态更新应被拒绝且不产生行。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testArchitectToken, map[string]any{
		"summary": "valid",
	}, http.StatusCreated)
	h.mustDo(http.MethodPatch, "/api/v1/tasks/"+taskID+"/issues/ISS-01", testArchitectToken, map[string]any{
		"status": "done",
	}, http.StatusConflict)
}

// TestTaskReportReturnsIssuesAndBase 覆盖契约模块 3.1：report 端点返回基线、
// 合并提交、报告版本、报告预览与问题账本。
func TestTaskReportReturnsIssuesAndBase(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G035")
	path := h.reportPathFor("G035", taskID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create task dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("# Report G035\n"), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testArchitectToken, map[string]any{
		"summary": "one issue",
	}, http.StatusCreated)

	report := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID+"/report", testExecutorToken, nil, http.StatusOK)
	if report["effective_base_commit"] != h.base {
		t.Fatalf("report should fall back to the group base commit, got %v", report["effective_base_commit"])
	}
	issues, _ := report["issues"].([]any)
	if len(issues) != 1 {
		t.Fatalf("report should list exactly one issue: %v", report["issues"])
	}
	preview, _ := report["report"].(map[string]any)
	if preview == nil || preview["exists"] != true {
		t.Fatalf("report preview should exist: %v", report["report"])
	}
	if !strings.Contains(preview["content"].(string), "# Report G035") {
		t.Fatalf("preview content mismatch: %v", preview)
	}
}

// TestIssueReportPathStaysInsideRepo 覆盖防穿越红线：坏样本任务目录必须被拒绝，
// 且绝不把报告写到仓库之外。
func TestIssueReportPathStaysInsideRepo(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G036")

	if _, err := h.server.engine.GetGroup(t.Context(), "G036"); err != nil {
		t.Fatalf("get group: %v", err)
	}
	group, err := h.server.engine.GetGroup(t.Context(), "G036")
	if err != nil {
		t.Fatalf("get group: %v", err)
	}
	task, err := h.server.engine.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.TaskDir = "../escaped"
	if _, err := h.server.syncReportIssues(group, task, nil); err == nil {
		t.Fatal("path traversal task_dir must be rejected")
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(h.repo), "escaped")); !os.IsNotExist(statErr) {
		t.Fatalf("traversal must not create files outside the repository: %v", statErr)
	}
}
