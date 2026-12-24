package model_test

import (
	"encoding/json"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// TestTaskRuntimeStateJSONContract 校验 v1.2 运行态结构体的 snake_case JSON 契约。
func TestTaskRuntimeStateJSONContract(t *testing.T) {
	state := model.TaskRuntimeState{
		TaskID: "G003-T01", SessionID: "sess-1", RuntimeStatus: model.RuntimeIdle,
		PendingInput: "", LastAssistantExcerpt: "done", LastError: "", IdleSince: "2026-01-01T00:00:00Z",
		NudgeCount: 2, StalledEmitted: true, LastNudgedAt: "2026-01-01T00:01:00Z",
		LastHeartbeatAt: "2026-01-01T00:00:30Z", UpdatedAt: "2026-01-01T00:01:00Z",
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	for _, key := range []string{
		"task_id", "session_id", "runtime_status", "pending_input", "last_assistant_excerpt",
		"last_error", "idle_since", "nudge_count", "stalled_emitted", "last_nudged_at",
		"last_heartbeat_at", "updated_at",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("runtime state JSON missing key %q: %s", key, raw)
		}
	}
	if got, ok := decoded["stalled_emitted"].(bool); !ok || !got {
		t.Fatalf("stalled_emitted must be bool true: %s", raw)
	}
	if got, _ := decoded["nudge_count"].(float64); got != 2 {
		t.Fatalf("nudge_count must round-trip as 2: %s", raw)
	}
}

// TestTaskQuestionAndAnswerJSONContract 校验托管问答结构体字段与 omitempty 规则。
func TestTaskQuestionAndAnswerJSONContract(t *testing.T) {
	raw, err := json.Marshal(model.TaskQuestion{
		QuestionID: "Q-01", TaskID: "G003-T01", GroupID: "G003", Source: model.QuestionSourceCLIAsk,
		QuestionsJSON: `[{"id":"q1","question":"Q?"}]`, Status: model.QuestionPending,
		AnswersJSON: "", AnswerText: "", CreatedAt: "t0", AnsweredAt: "",
	})
	if err != nil {
		t.Fatalf("marshal question: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal question: %v", err)
	}
	for _, key := range []string{
		"question_id", "task_id", "group_id", "source", "questions_json", "status",
		"answers_json", "answer_text", "created_at", "answered_at",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("task question JSON missing key %q: %s", key, raw)
		}
	}
	optRaw, err := json.Marshal(model.QuestionOption{Label: "A"})
	if err != nil {
		t.Fatalf("marshal option: %v", err)
	}
	if string(optRaw) != `{"label":"A"}` {
		t.Fatalf("empty description must be omitted, got %s", optRaw)
	}
	itemRaw, err := json.Marshal(model.QuestionItem{ID: "q1", Question: "Q?"})
	if err != nil {
		t.Fatalf("marshal item: %v", err)
	}
	if string(itemRaw) != `{"id":"q1","question":"Q?"}` {
		t.Fatalf("empty optional fields must be omitted, got %s", itemRaw)
	}

	answerItemRaw, err := json.Marshal(model.QuestionAnswerItem{ID: "q1", Selected: []string{"A"}})
	if err != nil {
		t.Fatalf("marshal answer item: %v", err)
	}
	if string(answerItemRaw) != `{"id":"q1","selected":["A"]}` {
		t.Fatalf("custom must be omitted when empty, got %s", answerItemRaw)
	}
}

// TestV12Validators 校验状态/来源/提问状态校验器的正坏样本。
func TestV12Validators(t *testing.T) {
	for _, status := range []string{
		model.RuntimeUnknown, model.RuntimeRunning, model.RuntimeIdle,
		model.RuntimeWaitingQuestion, model.RuntimeError, model.RuntimeDisconnected,
	} {
		if !model.IsValidRuntimeStatus(status) {
			t.Fatalf("runtime status %q must be valid", status)
		}
	}
	for _, bad := range []string{"", "sleeping", "RUNNING"} {
		if model.IsValidRuntimeStatus(bad) {
			t.Fatalf("runtime status %q must be invalid", bad)
		}
	}
	if !model.IsValidQuestionStatus(model.QuestionPending) || !model.IsValidQuestionStatus(model.QuestionAnswered) ||
		!model.IsValidQuestionStatus(model.QuestionCancelled) || !model.IsValidQuestionStatus(model.QuestionEscalated) {
		t.Fatal("all four question statuses must be valid")
	}
	if model.IsValidQuestionStatus("closed") {
		t.Fatal("unknown question status must be invalid")
	}
	if !model.IsValidQuestionSource(model.QuestionSourceBridgeModal) || !model.IsValidQuestionSource(model.QuestionSourceCLIAsk) {
		t.Fatal("both question sources must be valid")
	}
	if model.IsValidQuestionSource("human") {
		t.Fatal("unknown question source must be invalid")
	}
}
