package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// TestV12SessionStateEndpointContract 覆盖运行态上报/查询端点、校验与状态字段行为。
func TestV12SessionStateEndpointContract(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G040")
	before := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID+"/session-state", testExecutorToken, nil, http.StatusOK)
	state, _ := before["state"].(map[string]any)
	if state == nil || state["runtime_status"] != model.RuntimeUnknown {
		t.Fatalf("unreported task must return unknown state: %v", before)
	}
	code, _ := h.do(http.MethodGet, "/api/v1/tasks/G040-404/session-state", testExecutorToken, nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown task session-state must be 404, got %d", code)
	}
	h.mustDo(http.MethodPost, "/api/v1/groups/G040/start", testArchitectToken, nil, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", testExecutorToken, map[string]any{
		"executor": "tester", "session_id": "sess-v12",
	}, http.StatusOK)

	code, _ = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-state", testExecutorToken, map[string]any{
		"session_id": "sess-v12", "runtime_status": "sleeping",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid runtime_status must be 400, got %d", code)
	}
	code, _ = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-state", testExecutorToken, map[string]any{
		"session_id": "other-session", "runtime_status": "idle",
	})
	if code != http.StatusConflict {
		t.Fatalf("mismatched session_id must be 409, got %d", code)
	}
	running := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-state", testExecutorToken, map[string]any{
		"session_id": "sess-v12", "runtime_status": "running", "last_assistant_excerpt": "reading files...",
	}, http.StatusOK)
	state, _ = running["state"].(map[string]any)
	if state == nil || state["runtime_status"] != model.RuntimeRunning || state["last_assistant_excerpt"] != "reading files..." {
		t.Fatalf("running state response wrong: %v", running)
	}
	if _, ok := state["idle_since"].(string); !ok {
		t.Fatalf("idle_since field must be present: %v", running)
	}
	idle := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-state", testExecutorToken, map[string]any{
		"session_id": "sess-v12", "runtime_status": "idle", "last_assistant_excerpt": "stopped",
	}, http.StatusOK)
	idleState, _ := idle["state"].(map[string]any)
	if since, _ := idleState["idle_since"].(string); since == "" {
		t.Fatalf("idle must set idle_since: %v", idle)
	}
	backToRunning := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-state", testExecutorToken, map[string]any{
		"session_id": "sess-v12", "runtime_status": "running",
	}, http.StatusOK)
	backState, _ := backToRunning["state"].(map[string]any)
	if since, _ := backState["idle_since"].(string); since != "" {
		t.Fatalf("running must clear idle_since: %v", backToRunning)
	}
	if count, _ := backState["nudge_count"].(float64); count != 0 {
		t.Fatalf("fresh state nudge_count must be 0: %v", backToRunning)
	}
	got := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID+"/session-state", testArchitectToken, nil, http.StatusOK)
	gotState, _ := got["state"].(map[string]any)
	if gotState["runtime_status"] != model.RuntimeRunning {
		t.Fatalf("GET session-state must return persisted state: %v", got)
	}
}

// TestV12NudgeRoleIsolationAndAutoMessage 覆盖 nudge 的 409/403/200 语义与自动催动语。
func TestV12NudgeRoleIsolationAndAutoMessage(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G041")
	h.mustDo(http.MethodPost, "/api/v1/groups/G041/start", testArchitectToken, nil, http.StatusOK)
	code, _ := h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/nudge", testArchitectToken, map[string]any{"message": "x"})
	if code != http.StatusConflict {
		t.Fatalf("nudge without bound session must be 409, got %d", code)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", testExecutorToken, map[string]any{
		"executor": "tester", "session_id": "sess-nudge",
	}, http.StatusOK)
	code, _ = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/nudge", testExecutorToken, map[string]any{"message": "spoof"})
	if code != http.StatusForbidden {
		t.Fatalf("executor must get 403 on nudge, got %d", code)
	}
	manual := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/nudge", testArchitectToken, map[string]any{
		"message": "架构师手工催动",
	}, http.StatusOK)
	if manual["message"] != "架构师手工催动" || manual["session_id"] != "sess-nudge" {
		t.Fatalf("manual nudge response wrong: %v", manual)
	}
	if count, _ := manual["nudge_count"].(float64); count != 1 {
		t.Fatalf("manual nudge must increment nudge_count: %v", manual)
	}
	auto := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/nudge", testArchitectToken, nil, http.StatusOK)
	autoMsg, _ := auto["message"].(string)
	if !strings.Contains(autoMsg, "submit-plan") {
		t.Fatalf("planning task auto nudge must mention submit-plan: %v", auto)
	}
}

// TestV12QuestionLoopAndReportPreservation 覆盖问答闭环、executor 403、报告三方共存与锚点唯一。
func TestV12QuestionLoopAndReportPreservation(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G042")
	h.mustDo(http.MethodPost, "/api/v1/groups/G042/start", testArchitectToken, nil, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", testExecutorToken, map[string]any{
		"executor": "tester", "session_id": "sess-qa",
	}, http.StatusOK)
	path := h.reportPathFor("G042", taskID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create task dir: %v", err)
	}
	authorProse := "# Report G042\n\nAuthor notes preserved.\n"
	if err := os.WriteFile(path, []byte(authorProse), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/issues", testArchitectToken, map[string]any{
		"severity": "suggestion", "location": "core/a.go:1", "summary": "check edge",
	}, http.StatusCreated)

	code, _ := h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions", testExecutorToken, map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("empty question must be 400, got %d", code)
	}
	created := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions", testExecutorToken, map[string]any{
		"question": "版本号是否同步改到 0.5.0？",
		"options":  []string{"同步更新", "保持不变"},
	}, http.StatusCreated)
	question, _ := created["question"].(map[string]any)
	if question == nil || question["question_id"] != "Q-01" || question["status"] != model.QuestionPending {
		t.Fatalf("shorthand question response wrong: %v", created)
	}
	questionsJSON, _ := question["questions_json"].(string)
	if !strings.Contains(questionsJSON, `"id":"q1"`) || !strings.Contains(questionsJSON, `"label":"同步更新"`) {
		t.Fatalf("shorthand questions_json must normalize q1/options: %s", questionsJSON)
	}
	if seq, _ := created["seq"].(float64); seq <= 0 {
		t.Fatalf("question response must carry event seq: %v", created)
	}
	assertReportBlocks := func(label string) string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: read report: %v", label, err)
		}
		text := string(raw)
		if !strings.Contains(text, "Author notes preserved.") {
			t.Fatalf("%s: author prose clobbered:\n%s", label, text)
		}
		if strings.Count(text, "<!-- taskhub:issues:start -->") != 1 || strings.Count(text, "<!-- taskhub:issues:end -->") != 1 {
			t.Fatalf("%s: issues anchors must stay exactly once:\n%s", label, text)
		}
		if strings.Count(text, "<!-- taskhub:qa:start -->") != 1 || strings.Count(text, "<!-- taskhub:qa:end -->") != 1 {
			t.Fatalf("%s: qa anchors must stay exactly once:\n%s", label, text)
		}
		if !strings.Contains(text, "ISS-01") || !strings.Contains(text, "check edge") {
			t.Fatalf("%s: issues block content lost:\n%s", label, text)
		}
		return text
	}
	textAfterAsk := assertReportBlocks("after ask")
	if !strings.Contains(textAfterAsk, "Q-01") {
		t.Fatalf("after ask: report missing Q-01:\n%s", textAfterAsk)
	}

	list := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID+"/questions", testExecutorToken, nil, http.StatusOK)
	items, _ := list["questions"].([]any)
	if len(items) != 1 {
		t.Fatalf("questions list must contain Q-01: %v", list)
	}
	got := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID+"/questions/Q-01", testExecutorToken, nil, http.StatusOK)
	gotQuestion, _ := got["question"].(map[string]any)
	if gotQuestion == nil || gotQuestion["status"] != model.QuestionPending {
		t.Fatalf("pending question lookup wrong: %v", got)
	}
	code, _ = h.do(http.MethodGet, "/api/v1/tasks/"+taskID+"/questions?status=bogus", testExecutorToken, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid question status filter must be 400, got %d", code)
	}
	code, _ = h.do(http.MethodGet, "/api/v1/tasks/"+taskID+"/questions/Q-99", testExecutorToken, nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown question must be 404, got %d", code)
	}

	code, _ = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions/Q-01/answer", testExecutorToken, map[string]any{
		"answer": "hack",
	})
	if code != http.StatusForbidden {
		t.Fatalf("executor must get 403 answering question, got %d", code)
	}
	answered := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions/Q-01/answer", testArchitectToken, map[string]any{
		"answer": "统一升到 0.5.0", "selected": []string{"同步更新"},
	}, http.StatusOK)
	aq, _ := answered["question"].(map[string]any)
	if aq == nil || aq["status"] != model.QuestionAnswered || aq["answer_text"] != "统一升到 0.5.0" {
		t.Fatalf("answer response wrong: %v", answered)
	}
	if answeredAt, _ := aq["answered_at"].(string); answeredAt == "" {
		t.Fatalf("answered_at must be set: %v", answered)
	}
	answersJSON, _ := aq["answers_json"].(string)
	if !strings.Contains(answersJSON, `"id":"q1"`) || !strings.Contains(answersJSON, `"selected":["同步更新"]`) || !strings.Contains(answersJSON, `"custom":"统一升到 0.5.0"`) {
		t.Fatalf("shorthand answers_json must normalize question id and selected/custom: %s", answersJSON)
	}
	textAfterAnswer := assertReportBlocks("after answer")
	if !strings.Contains(textAfterAnswer, "Q-01") || !strings.Contains(textAfterAnswer, "统一升到 0.5.0") {
		t.Fatalf("after answer: report missing Q-01 or answer text:\n%s", textAfterAnswer)
	}

	created2 := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions", testExecutorToken, map[string]any{
		"source": "bridge_modal",
		"questions": []map[string]any{{
			"id": "q2", "question": "确认发布？",
			"options":     []map[string]any{{"label": "是"}, {"label": "否"}},
			"multiSelect": true,
		}},
	}, http.StatusCreated)
	q2, _ := created2["question"].(map[string]any)
	if q2 == nil || q2["question_id"] != "Q-02" || q2["source"] != model.QuestionSourceBridgeModal {
		t.Fatalf("structured bridge question wrong: %v", created2)
	}
	q2JSON, _ := q2["questions_json"].(string)
	if !strings.Contains(q2JSON, `"multi_select":true`) {
		t.Fatalf("multiSelect alias must normalize to multi_select: %s", q2JSON)
	}
	code, _ = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions/Q-01/answer", testArchitectToken, map[string]any{
		"answer": "again",
	})
	if code != http.StatusConflict {
		t.Fatalf("answering non-pending question must be 409, got %d", code)
	}
	code, _ = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions/Q-02/answer", testArchitectToken, map[string]any{
		"answers": map[string]any{"id": "q2"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("non-array structured answers must be 400, got %d", code)
	}
	code, _ = h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions/Q-02/answer", testArchitectToken, map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("empty answer payload must be 400, got %d", code)
	}
	answered2 := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/questions/Q-02/answer", testArchitectToken, map[string]any{
		"answers": []map[string]any{{"id": "q2", "selected": []string{"是"}, "custom": "done"}},
	}, http.StatusOK)
	aq2, _ := answered2["question"].(map[string]any)
	if aq2 == nil || aq2["status"] != model.QuestionAnswered || aq2["answer_text"] != "done" {
		t.Fatalf("structured answer response wrong: %v", answered2)
	}
	textFinal := assertReportBlocks("final")
	if !strings.Contains(textFinal, "Q-01") || !strings.Contains(textFinal, "Q-02") || !strings.Contains(textFinal, "done") {
		t.Fatalf("final report missing Q&A rows:\n%s", textFinal)
	}
}
