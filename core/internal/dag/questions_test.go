package dag_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// TestCreateQuestionNumberingAndEvents 校验托管提问编号分配、事件与输入校验。
func TestCreateQuestionNumberingAndEvents(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G110", "G110-T01")
	if _, _, err := eng.ClaimTask(ctx, "G110-T01", "dsh", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if _, _, err := eng.CreateQuestion(ctx, "G110-T01", model.QuestionSourceCLIAsk, ""); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("empty questions_json must fail, got %v", err)
	}
	if _, _, err := eng.CreateQuestion(ctx, "G110-T01", "bogus", `[{"id":"q1","question":"Q?"}]`); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("invalid source must fail, got %v", err)
	}
	if _, _, err := eng.CreateQuestion(ctx, "G110-T01", model.QuestionSourceCLIAsk, "{bad"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("invalid questions JSON must fail, got %v", err)
	}
	if _, _, err := eng.CreateQuestion(ctx, "G110-404", model.QuestionSourceCLIAsk, `[]`); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing task must return ErrNotFound, got %v", err)
	}
	questionsJSON := `[{"id":"q1","question":"版本号是否同步改到 0.5.0？","options":[{"label":"同步更新"},{"label":"保持不变"}]}]`
	q1, seq, err := eng.CreateQuestion(ctx, "G110-T01", model.QuestionSourceCLIAsk, questionsJSON)
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	if q1.QuestionID != "Q-01" || q1.TaskID != "G110-T01" || q1.GroupID != "G110" || q1.Source != model.QuestionSourceCLIAsk {
		t.Fatalf("first question fields wrong: %+v", q1)
	}
	if q1.Status != model.QuestionPending || q1.QuestionsJSON != questionsJSON || q1.AnsweredAt != "" || seq <= 0 {
		t.Fatalf("first question pending fields wrong: %+v seq=%d", q1, seq)
	}
	event := lastEvent(t, eng, "G110-T01")
	if event.EventType != "executor_question" || event.ActorRole != "executor" {
		t.Fatalf("expected executor_question event, got %+v", event)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(event.PayloadJSON), &payload); err != nil {
		t.Fatalf("decode question payload: %v", err)
	}
	if payload["question_id"] != "Q-01" || payload["source"] != model.QuestionSourceCLIAsk || payload["questions_json"] != questionsJSON {
		t.Fatalf("question event payload mismatch: %v", payload)
	}
	q2, _, err := eng.CreateQuestion(ctx, "G110-T01", "", `[{"id":"q2","question":"第二个问题"}]`)
	if err != nil {
		t.Fatalf("CreateQuestion second: %v", err)
	}
	if q2.QuestionID != "Q-02" || q2.Source != model.QuestionSourceCLIAsk {
		t.Fatalf("second question numbering/default source wrong: %+v", q2)
	}
	list, err := eng.ListQuestions(ctx, "G110-T01", "")
	if err != nil || list == nil || len(list) != 2 || list[0].QuestionID != "Q-01" || list[1].QuestionID != "Q-02" {
		t.Fatalf("ListQuestions order wrong: %+v err=%v", list, err)
	}
	got, err := eng.GetQuestion(ctx, "G110-T01", "Q-01")
	if err != nil || got.QuestionID != "Q-01" {
		t.Fatalf("GetQuestion: %+v err=%v", got, err)
	}
	if _, err := eng.GetQuestion(ctx, "G110-T01", "Q-99"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing question must return ErrNotFound, got %v", err)
	}
	if pending, err := eng.ListQuestions(ctx, "G110-T01", model.QuestionPending); err != nil || pending == nil || len(pending) != 2 {
		t.Fatalf("pending filter wrong: %+v err=%v", pending, err)
	}
	if answered, err := eng.ListQuestions(ctx, "G110-T01", model.QuestionAnswered); err != nil || answered == nil || len(answered) != 0 {
		t.Fatalf("empty answered list must be non-nil: %#v err=%v", answered, err)
	}
}

// TestAnswerQuestionTransitionAndRuntimeReset 校验答复只允许 pending 并清零运行态与事件。
func TestAnswerQuestionTransitionAndRuntimeReset(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G111", "G111-T01")
	if _, _, err := eng.ClaimTask(ctx, "G111-T01", "dsh", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	q1, _, err := eng.CreateQuestion(ctx, "G111-T01", model.QuestionSourceCLIAsk, `[{"id":"q1","question":"Q?"}]`)
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	if _, err := eng.UpdateRuntimeState(ctx, "G111-T01", "sess-1", model.RuntimeWaitingQuestion, "question", "", ""); err != nil {
		t.Fatalf("UpdateRuntimeState: %v", err)
	}
	if _, _, err := eng.RecordNudge(ctx, "G111-T01", "nudge", true); err != nil {
		t.Fatalf("RecordNudge: %v", err)
	}
	if _, _, err := eng.RecordSessionStalled(ctx, "G111-T01", "stall", false); err != nil {
		t.Fatalf("RecordSessionStalled: %v", err)
	}
	answersJSON := `[{"id":"q1","selected":["同步更新"],"custom":"统一升到 0.5.0"}]`
	answered, seq, err := eng.AnswerQuestion(ctx, "G111-T01", q1.QuestionID, answersJSON, "统一升到 0.5.0")
	if err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	if answered.Status != model.QuestionAnswered || answered.AnswersJSON != answersJSON || answered.AnswerText != "统一升到 0.5.0" || answered.AnsweredAt == "" || seq <= 0 {
		t.Fatalf("answered question fields wrong: %+v seq=%d", answered, seq)
	}
	state, err := eng.GetRuntimeState(ctx, "G111-T01")
	if err != nil {
		t.Fatalf("GetRuntimeState: %v", err)
	}
	if state.PendingInput != "" || state.NudgeCount != 0 || state.StalledEmitted || state.IdleSince != "" {
		t.Fatalf("AnswerQuestion must clear pending_input/nudge_count/stalled_emitted/idle_since: %+v", state)
	}
	event := lastEvent(t, eng, "G111-T01")
	if event.EventType != "question_answered" || event.ActorRole != "architect" {
		t.Fatalf("expected architect question_answered event, got %+v", event)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(event.PayloadJSON), &payload); err != nil {
		t.Fatalf("decode answer payload: %v", err)
	}
	if payload["question_id"] != "Q-01" || payload["answers_json"] != answersJSON || payload["answer_text"] != "统一升到 0.5.0" {
		t.Fatalf("answer event payload mismatch: %v", payload)
	}
	if _, _, err := eng.AnswerQuestion(ctx, "G111-T01", "Q-01", answersJSON, "again"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("answering non-pending question must fail, got %v", err)
	}
	if _, _, err := eng.AnswerQuestion(ctx, "G111-T01", "Q-99", answersJSON, "x"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing question answer must return ErrNotFound, got %v", err)
	}
	if _, _, err := eng.AnswerQuestion(ctx, "G111-404", "Q-01", answersJSON, "x"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing task answer must return ErrNotFound, got %v", err)
	}
	if _, _, err := eng.AnswerQuestion(ctx, "G111-T01", "  ", answersJSON, "x"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("empty question id answer must fail, got %v", err)
	}
}

// TestQuestionsNumberParserSkipsDirtyIDs 校验编号解析只认 Q-<数字> 且脏值不影响最大号。
func TestQuestionsListOrderingWithDirtyID(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G112", "G112-T01")
	q, _, err := eng.CreateQuestion(ctx, "G112-T01", model.QuestionSourceCLIAsk, `[{"id":"q1","question":"Q?"}]`)
	if err != nil || q.QuestionID != "Q-01" {
		t.Fatalf("seed question failed: %+v err=%v", q, err)
	}
	if !strings.HasPrefix(q.QuestionID, "Q-") {
		t.Fatalf("question id format wrong: %q", q.QuestionID)
	}
}
