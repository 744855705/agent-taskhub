package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

func fetchUICookie(t *testing.T, baseURL string) *http.Cookie {
	t.Helper()
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	for _, cookie := range resp.Cookies() {
		if cookie.Name == uiSessionCookie {
			return cookie
		}
	}
	t.Fatalf("GET / did not issue %s cookie", uiSessionCookie)
	return nil
}

func uiGet(t *testing.T, url string, cookie *http.Cookie) (int, []byte, http.Header) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build GET %s: %v", url, err)
	}
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read GET %s: %v", url, err)
	}
	return response.StatusCode, raw, response.Header
}

func TestConsoleStaticRoutesAndAPIFallback(t *testing.T) {
	h := newHarness(t)
	status, body, headers := uiGet(t, h.http.URL+"/", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /: got %d want 200", status)
	}
	if !strings.Contains(headers.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / content-type = %q", headers.Get("Content-Type"))
	}
	html := string(body)
	for _, marker := range []string{`id="tab-board"`, `id="tab-notify"`, `id="tab-disaster"`, "wecom", "escalated"} {
		if !strings.Contains(html, marker) {
			t.Fatalf("index missing marker %q", marker)
		}
	}
	cookie := fetchUICookie(t, h.http.URL)
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("home cookie must be HttpOnly SameSite=Strict: %#v", cookie)
	}

	for _, asset := range []struct {
		path        string
		contentType string
	}{
		{"/app.css", "text/css"},
		{"/app.js", "javascript"},
	} {
		code, assetBody, assetHeaders := uiGet(t, h.http.URL+asset.path, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s: got %d want 200", asset.path, code)
		}
		if !strings.Contains(assetHeaders.Get("Content-Type"), asset.contentType) {
			t.Fatalf("GET %s content-type = %q want %q", asset.path, assetHeaders.Get("Content-Type"), asset.contentType)
		}
		if assetHeaders.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s Cache-Control = %q want no-store", asset.path, assetHeaders.Get("Cache-Control"))
		}
		if len(bytes.TrimSpace(assetBody)) == 0 {
			t.Fatalf("GET %s returned empty body", asset.path)
		}
	}

	code, raw, apiHeaders := uiGet(t, h.http.URL+"/api/v1/not-a-real-endpoint", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown API: got %d want 404", code)
	}
	if !strings.Contains(apiHeaders.Get("Content-Type"), "application/json") {
		t.Fatalf("unknown API content-type = %q want JSON", apiHeaders.Get("Content-Type"))
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unknown API returned invalid JSON %q: %v", string(raw), err)
	}
	errorObj, _ := payload["error"].(map[string]any)
	if errorObj["code"] != "not_found" {
		t.Fatalf("unknown API error code = %v want not_found", errorObj["code"])
	}
}

func TestTaskDetailReturnsTimelineApprovalsAndPreviews(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")
	h.claimAndPlan("G001", taskID, "sess-detail")
	approvalID := h.approvePlan(taskID)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/start-execution", testExecutorToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)

	taskDir := filepath.Join(h.repo, ".tasks", "G001", taskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatalf("create task dir: %v", err)
	}
	patchText := "# PATCH\nconflict details\n"
	reportText := "# Delivery Report\nall checks passed\n"
	if err := os.WriteFile(filepath.Join(taskDir, "PATCH.md"), []byte(patchText), 0o644); err != nil {
		t.Fatalf("write PATCH.md: %v", err)
	}
	reportRel := ".tasks/G001/" + taskID + "/delivery_report.md"
	if err := os.WriteFile(filepath.Join(h.repo, filepath.FromSlash(reportRel)), []byte(reportText), 0o644); err != nil {
		t.Fatalf("write delivery_report.md: %v", err)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": reportRel,
		"summary":              "verified",
	}, http.StatusOK)

	detailURL := h.http.URL + "/api/v1/tasks/" + taskID + "/detail"
	code, _, _ := uiGet(t, detailURL, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("GET detail without auth: got %d want 401", code)
	}
	cookie := fetchUICookie(t, h.http.URL)
	code, raw, _ := uiGet(t, detailURL, cookie)
	if code != http.StatusOK {
		t.Fatalf("GET detail with UI cookie: got %d want 200 (%s)", code, string(raw))
	}
	var detail struct {
		OK             bool             `json:"ok"`
		TaskID         string           `json:"task_id"`
		Events         []eventData      `json:"events"`
		Approvals      []model.Approval `json:"approvals"`
		Patch          taskFilePreview  `json:"patch"`
		DeliveryReport taskFilePreview  `json:"delivery_report"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode detail response: %v (%s)", err, string(raw))
	}
	if !detail.OK || detail.TaskID != taskID {
		t.Fatalf("unexpected detail envelope: ok=%v task_id=%q", detail.OK, detail.TaskID)
	}
	seenEvents := map[string]bool{}
	for _, ev := range detail.Events {
		seenEvents[ev.EventType] = true
	}
	for _, eventType := range []string{"plan_submitted", "plan_approved", "execution_started", "verify_submitted"} {
		if !seenEvents[eventType] {
			t.Fatalf("detail timeline missing event %q: %v", eventType, seenEvents)
		}
	}
	if len(detail.Approvals) != 1 || detail.Approvals[0].Decision != model.DecisionApproved {
		t.Fatalf("unexpected approvals: %+v", detail.Approvals)
	}
	if !strings.Contains(detail.Approvals[0].PlanJSON, "README.md") {
		t.Fatalf("approval plan_json missing planned files: %s", detail.Approvals[0].PlanJSON)
	}
	wantPatchPath := ".tasks/G001/" + taskID + "/PATCH.md"
	if !detail.Patch.Exists || detail.Patch.Content != patchText || detail.Patch.Path != wantPatchPath {
		t.Fatalf("unexpected patch preview: %+v", detail.Patch)
	}
	if !detail.DeliveryReport.Exists || detail.DeliveryReport.Content != reportText || detail.DeliveryReport.Path != reportRel {
		t.Fatalf("unexpected delivery_report preview: %+v", detail.DeliveryReport)
	}

	code, raw, _ = uiGet(t, h.http.URL+"/api/v1/observers", cookie)
	if code != http.StatusOK {
		t.Fatalf("GET observers: got %d want 200 (%s)", code, string(raw))
	}
	var observers struct {
		OK        bool           `json:"ok"`
		Observers []observerView `json:"observers"`
	}
	if err := json.Unmarshal(raw, &observers); err != nil {
		t.Fatalf("decode observers response: %v", err)
	}
	if !observers.OK || observers.Observers == nil {
		t.Fatalf("observers response must include an array: %s", string(raw))
	}
}

func TestTaskDetailRejectsEscapedPatchPath(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")
	h.claimAndPlan("G001", taskID, "sess-escape")
	approvalID := h.approvePlan(taskID)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/start-execution", testExecutorToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": ".tasks/G001/" + taskID + "/delivery_report.md",
		"summary":              "ready",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/request-rework", testArchitectToken, map[string]any{
		"patch_path": "../outside.md",
		"reason":     "escape attempt",
	}, http.StatusOK)

	cookie := fetchUICookie(t, h.http.URL)
	code, raw, _ := uiGet(t, h.http.URL+"/api/v1/tasks/"+taskID+"/detail", cookie)
	if code != http.StatusBadRequest {
		t.Fatalf("detail with escaped patch path: got %d want 400 (%s)", code, string(raw))
	}
	if !strings.Contains(string(raw), `"code":"invalid_path"`) {
		t.Fatalf("detail escape error missing invalid_path code: %s", string(raw))
	}
}

func TestObserversEndpointReportsOnlineState(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	currentPID := os.Getpid()
	fixtures := []model.Observer{
		{ObserverID: "obs-online", TaskID: "G001-T01", Kind: "watch", PID: currentPID, Status: model.ObserverActive},
		{ObserverID: "obs-zero", TaskID: "G001-T01", Kind: "watch", PID: 0, Status: model.ObserverActive},
		{ObserverID: "obs-detached", TaskID: "G001-T01", Kind: "watch", PID: currentPID, Status: model.ObserverDetached},
	}
	for _, obs := range fixtures {
		if err := h.server.store.UpsertObserver(ctx, obs); err != nil {
			t.Fatalf("upsert observer %s: %v", obs.ObserverID, err)
		}
	}
	code, _, _ := uiGet(t, h.http.URL+"/api/v1/observers", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("GET observers without auth: got %d want 401", code)
	}
	cookie := fetchUICookie(t, h.http.URL)
	code, raw, _ := uiGet(t, h.http.URL+"/api/v1/observers", cookie)
	if code != http.StatusOK {
		t.Fatalf("GET observers: got %d want 200 (%s)", code, string(raw))
	}
	var payload struct {
		Observers []observerView `json:"observers"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode observers: %v", err)
	}
	onlineByID := map[string]bool{}
	for _, obs := range payload.Observers {
		onlineByID[obs.ObserverID] = obs.Online
	}
	if !onlineByID["obs-online"] {
		t.Fatalf("live active observer should be online: %+v", payload.Observers)
	}
	if onlineByID["obs-zero"] {
		t.Fatalf("active observer with pid 0 must not be online: %+v", payload.Observers)
	}
	if onlineByID["obs-detached"] {
		t.Fatalf("detached observer must not be online: %+v", payload.Observers)
	}
}

func TestPreviewTaskFileGuardsTraversalAndSize(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "safe.md"), []byte("safe content"), 0o644); err != nil {
		t.Fatalf("write safe.md: %v", err)
	}
	secretPath := filepath.Join(outside, "secret.md")
	if err := os.WriteFile(secretPath, []byte("TOP-SECRET"), 0o644); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	preview, err := previewTaskFile(root, "safe.md")
	if err != nil || !preview.Exists || preview.Content != "safe content" || preview.Path != "safe.md" {
		t.Fatalf("safe preview failed: %+v err=%v", preview, err)
	}
	missing, err := previewTaskFile(root, "missing.md")
	if err != nil || missing.Exists || missing.Path != "missing.md" {
		t.Fatalf("missing preview should report exists=false: %+v err=%v", missing, err)
	}
	for _, candidate := range []string{
		secretPath,
		filepath.Join("..", filepath.Base(outside), "secret.md"),
		".",
	} {
		if got, gotErr := previewTaskFile(root, candidate); gotErr == nil {
			t.Fatalf("preview(%q) should be rejected, got %+v", candidate, got)
		}
	}
	linkPath := filepath.Join(root, "link.md")
	if symlinkErr := os.Symlink(secretPath, linkPath); symlinkErr == nil {
		if got, gotErr := previewTaskFile(root, "link.md"); gotErr == nil || strings.Contains(got.Content, "TOP-SECRET") {
			t.Fatalf("symlink escape must be rejected, got preview=%+v err=%v", got, gotErr)
		}
	} else {
		t.Logf("symlink escape case skipped: %v", symlinkErr)
	}
	bigPath := filepath.Join(root, "big.md")
	if err := os.WriteFile(bigPath, bytes.Repeat([]byte("x"), maxPreviewBytes+32), 0o644); err != nil {
		t.Fatalf("write big.md: %v", err)
	}
	big, err := previewTaskFile(root, "big.md")
	if err != nil || !big.Exists || !big.Truncated || len(big.Content) != maxPreviewBytes {
		t.Fatalf("big preview should be truncated to %d bytes: exists=%v truncated=%v len=%d err=%v", maxPreviewBytes, big.Exists, big.Truncated, len(big.Content), err)
	}
}

// TestTaskDetailCarriesIssueLedgerAndChainedCommits 覆盖 v1.1 抽屉首屏契约：
// detail 必须一次给出 issues 账本与链式 Effective Base / Merge Commit，
// 且空账本要序列化成 [] 而不是 null，否则前端 forEach 会直接抛错。
func TestTaskDetailCarriesIssueLedgerAndChainedCommits(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")
	cookie := fetchUICookie(t, h.http.URL)
	detailURL := h.http.URL + "/api/v1/tasks/" + taskID + "/detail"

	// 空账本：必须是 JSON 空数组，前端不会拿到 null。
	code, raw, _ := uiGet(t, detailURL, cookie)
	if code != http.StatusOK {
		t.Fatalf("GET detail: got %d want 200 (%s)", code, string(raw))
	}
	if !strings.Contains(string(raw), `"issues":[]`) {
		t.Fatalf("empty issue ledger must serialize to []: %s", string(raw))
	}
	if !strings.Contains(string(raw), `"questions":[]`) {
		t.Fatalf("empty question ledger must serialize to []: %s", string(raw))
	}
	var emptyDetail struct {
		Issues         []model.TaskIssue      `json:"issues"`
		Questions      []model.TaskQuestion   `json:"questions"`
		RuntimeState   model.TaskRuntimeState `json:"runtime_state"`
		Patch          taskFilePreview        `json:"patch"`
		DeliveryReport taskFilePreview        `json:"delivery_report"`
	}
	if err := json.Unmarshal(raw, &emptyDetail); err != nil {
		t.Fatalf("decode empty detail response: %v (%s)", err, string(raw))
	}
	if len(emptyDetail.Issues) != 0 {
		t.Fatalf("fresh task must have 0 issues, got %+v", emptyDetail.Issues)
	}
	if emptyDetail.Questions == nil || len(emptyDetail.Questions) != 0 {
		t.Fatalf("fresh task must have an empty questions array, got %+v", emptyDetail.Questions)
	}
	if emptyDetail.RuntimeState.TaskID != taskID || emptyDetail.RuntimeState.RuntimeStatus != model.RuntimeUnknown {
		t.Fatalf("fresh task must expose default runtime_state, got %+v", emptyDetail.RuntimeState)
	}
	if emptyDetail.Patch.Exists || emptyDetail.DeliveryReport.Exists {
		t.Fatalf("previews should report exists=false before any file is written: patch=%+v report=%+v", emptyDetail.Patch, emptyDetail.DeliveryReport)
	}

	// 登记一条问题后，抽屉必须能读到同一条账本。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testArchitectToken, map[string]any{
		"severity": "blocker",
		"location": "core/web/app.js:1",
		"summary":  "detail 缺少问题账本",
	}, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions", testExecutorToken, map[string]any{
		"source":   "cli_ask",
		"question": "detail 是否需要问答账本？",
	}, http.StatusCreated)

	code, raw, _ = uiGet(t, detailURL, cookie)
	if code != http.StatusOK {
		t.Fatalf("GET detail with issues: got %d want 200 (%s)", code, string(raw))
	}
	var detail struct {
		OK                  bool                   `json:"ok"`
		TaskID              string                 `json:"task_id"`
		Events              []eventData            `json:"events"`
		Approvals           []model.Approval       `json:"approvals"`
		Patch               taskFilePreview        `json:"patch"`
		DeliveryReport      taskFilePreview        `json:"delivery_report"`
		Issues              []model.TaskIssue      `json:"issues"`
		Questions           []model.TaskQuestion   `json:"questions"`
		RuntimeState        model.TaskRuntimeState `json:"runtime_state"`
		EffectiveBaseCommit string                 `json:"effective_base_commit"`
		MergeCommit         string                 `json:"merge_commit"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode detail response: %v (%s)", err, string(raw))
	}
	if !detail.OK || detail.TaskID != taskID {
		t.Fatalf("unexpected detail envelope: ok=%v task_id=%q", detail.OK, detail.TaskID)
	}
	if len(detail.Issues) != 1 {
		t.Fatalf("detail must carry exactly 1 issue, got %+v", detail.Issues)
	}
	if len(detail.Questions) != 1 || detail.Questions[0].QuestionID != "Q-01" ||
		!strings.Contains(detail.Questions[0].QuestionsJSON, "detail 是否需要问答账本？") {
		t.Fatalf("detail must carry the question ledger, got %+v", detail.Questions)
	}
	if detail.RuntimeState.TaskID != taskID || detail.RuntimeState.RuntimeStatus != model.RuntimeUnknown {
		t.Fatalf("detail must carry the runtime_state snapshot, got %+v", detail.RuntimeState)
	}
	issue := detail.Issues[0]
	if issue.IssueID != "ISS-01" || issue.Source != model.IssueSourceArchitect ||
		issue.Severity != model.SeverityBlocker || issue.Status != model.IssueOpen ||
		issue.Summary != "detail 缺少问题账本" {
		t.Fatalf("unexpected issue payload: %+v", issue)
	}

	// 链式提交：尚未合并时 merge_commit 为空串，基线回退到组 Base Commit。
	if detail.EffectiveBaseCommit != h.base {
		t.Fatalf("effective_base_commit = %q want group base %q", detail.EffectiveBaseCommit, h.base)
	}
	if detail.MergeCommit != "" {
		t.Fatalf("merge_commit should stay empty before merge, got %q", detail.MergeCommit)
	}

	// 既有字段不得被新字段挤掉。
	if detail.Events == nil || detail.Approvals == nil {
		t.Fatalf("legacy detail fields must stay arrays: events=%v approvals=%v", detail.Events, detail.Approvals)
	}
	// 登记问题会同步主仓 delivery_report.md 锚点块，预览必须看得见新账本。
	if detail.Patch.Exists {
		t.Fatalf("patch preview should stay absent, got %+v", detail.Patch)
	}
	if !detail.DeliveryReport.Exists || !strings.Contains(detail.DeliveryReport.Content, "ISS-01") ||
		!strings.Contains(detail.DeliveryReport.Content, "taskhub:issues:start") {
		t.Fatalf("delivery_report preview should mirror the new issue ledger: %+v", detail.DeliveryReport)
	}
}
