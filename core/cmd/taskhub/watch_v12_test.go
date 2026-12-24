package main

import (
	"testing"
)

// TestTerminalStatusesIncludeQuestionAnswered 校验 watch 必须把 question_answered 作为裁决态。
func TestTerminalStatusesIncludeQuestionAnswered(t *testing.T) {
	if _, ok := terminalStatuses[statusQuestionAnswered]; !ok {
		t.Fatalf("terminalStatuses must contain %q: %v", statusQuestionAnswered, terminalStatuses)
	}
}

// TestGroupWatchStatusesIncludeV12Events 校验架构师 watch-group 实时收到提问与停摆事件。
func TestGroupWatchStatusesIncludeV12Events(t *testing.T) {
	for _, eventName := range []string{"executor_question", "session_stalled"} {
		if _, ok := groupWatchStatuses[eventName]; !ok {
			t.Fatalf("groupWatchStatuses must contain %q: %v", eventName, groupWatchStatuses)
		}
	}
}

// TestDecisionPayloadQuestionAnsweredShortCircuit 校验 question_answered 输出保留裁决态与问答载荷。
func TestDecisionPayloadQuestionAnsweredShortCircuit(t *testing.T) {
	record := eventRecord{
		TaskID:      "G003-T01",
		GroupID:     "G003",
		EventType:   "question_answered",
		Status:      statusQuestionAnswered,
		TaskStatus:  "pending_approval",
		QuestionID:  "Q-01",
		AnswerText:  "统一升到 0.5.0",
		AnswersJSON: `[{"id":"q1","selected":["同步更新"],"custom":"统一升到 0.5.0"}]`,
	}
	if !record.matches(terminalStatuses) {
		t.Fatal("question_answered must match task watch terminal statuses")
	}
	payload := decisionPayload(record, watchOptions{target: "G003-T01"})
	if payload["status"] != statusQuestionAnswered {
		t.Fatalf("status must stay question_answered, got %v", payload["status"])
	}
	if payload["question_id"] != "Q-01" || payload["answer_text"] != "统一升到 0.5.0" {
		t.Fatalf("decision payload missing question answer fields: %v", payload)
	}
	if payload["answers_json"] != record.AnswersJSON {
		t.Fatalf("decision payload answers_json mismatch: %v", payload)
	}
}

// TestV12CommandArgumentValidation 校验 ask/answer/nudge/session-state 的坏样本在联网前失败。
func TestV12CommandArgumentValidation(t *testing.T) {
	if code := cmdAsk([]string{"G003-T01"}); code != exitError {
		t.Fatalf("ask without --question must fail, got %d", code)
	}
	if code := cmdAnswer([]string{"G003-T01", "Q-01"}); code != exitError {
		t.Fatalf("answer without --answer/--answers-json must fail, got %d", code)
	}
	if code := cmdAnswer([]string{"G003-T01", "Q-01", "--answer", "ok", "--answers-json", "[]"}); code != exitError {
		t.Fatalf("answer with both --answer and --answers-json must fail, got %d", code)
	}
	if code := cmdNudge(nil); code != exitError {
		t.Fatalf("nudge without task id must fail, got %d", code)
	}
	if code := cmdSessionState(nil); code != exitError {
		t.Fatalf("session-state without task id must fail, got %d", code)
	}
}
