package db_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// seedRuntimeTask 用最小 SQL 建组与任务，满足外键约束供运行态/问答表测试。
func seedRuntimeTask(t *testing.T, store *db.Store, groupID, taskID, status string) {
	t.Helper()
	if _, err := store.DB().Exec(
		`INSERT INTO groups (group_id, repo_path, base_commit, integration_branch, title, status, dispatch_mode)
		 VALUES (?, '/repo', 'base', ?, 't', 'running', 'gated')`, groupID, "taskhub/"+groupID); err != nil {
		t.Fatalf("insert group: %v", err)
	}
	if _, err := store.DB().Exec(
		`INSERT INTO tasks (task_id, group_id, title, task_dir, status, session_id)
		 VALUES (?, ?, 't', ?, ?, 'sess-1')`, taskID, groupID, ".tasks/"+taskID, status); err != nil {
		t.Fatalf("insert task: %v", err)
	}
}

// TestRuntimeStateSchemaAndPersistence 校验两表幂等建表、运行态 CRUD 与重开持久化。
func TestRuntimeStateSchemaAndPersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "taskhub.db")
	store, err := db.Open(path)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	seedRuntimeTask(t, store, "G100", "G100-T01", string(model.StatusPlanning))
	for _, table := range []string{"task_runtime_state", "task_questions"} {
		var count int
		if err := store.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
			t.Fatalf("query sqlite_master: %v", err)
		}
		if count != 1 {
			t.Fatalf("expected table %s to exist, count=%d", table, count)
		}
	}
	var indexCount int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_task_questions_task'`).Scan(&indexCount); err != nil {
		t.Fatalf("query index: %v", err)
	}
	if indexCount != 1 {
		t.Fatal("expected idx_task_questions_task to exist")
	}

	if _, err := store.GetRuntimeState(ctx, "G100-T01"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing runtime state must return ErrNotFound, got %v", err)
	}
	if err := store.UpsertRuntimeState(ctx, model.TaskRuntimeState{
		TaskID: "G100-T01", RuntimeStatus: "bogus",
	}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("invalid runtime status upsert must fail, got %v", err)
	}
	state := model.TaskRuntimeState{
		TaskID: "G100-T01", SessionID: "sess-1", RuntimeStatus: model.RuntimeIdle,
		PendingInput: "", LastAssistantExcerpt: "stopped", LastError: "err",
		IdleSince: "2026-01-01T00:00:00Z", NudgeCount: 2, StalledEmitted: true,
		LastNudgedAt: "2026-01-01T00:01:00Z", LastHeartbeatAt: "2026-01-01T00:00:30Z",
		UpdatedAt: "2026-01-01T00:01:00Z",
	}
	if err := store.UpsertRuntimeState(ctx, state); err != nil {
		t.Fatalf("UpsertRuntimeState: %v", err)
	}
	got, err := store.GetRuntimeState(ctx, "G100-T01")
	if err != nil {
		t.Fatalf("GetRuntimeState: %v", err)
	}
	if got.SessionID != "sess-1" || got.RuntimeStatus != model.RuntimeIdle || got.NudgeCount != 2 || !got.StalledEmitted || got.LastError != "err" {
		t.Fatalf("runtime state round-trip mismatch: %+v", got)
	}
	state.NudgeCount = 0
	state.StalledEmitted = false
	if err := store.UpsertRuntimeState(ctx, state); err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	got, _ = store.GetRuntimeState(ctx, "G100-T01")
	if got.NudgeCount != 0 || got.StalledEmitted {
		t.Fatalf("upsert must overwrite mutable columns: %+v", got)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	store, err = db.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	got, err = store.GetRuntimeState(ctx, "G100-T01")
	if err != nil || got.SessionID != "sess-1" {
		t.Fatalf("runtime state must survive reopen: %+v err=%v", got, err)
	}
}

// TestListActiveRuntimeStatesFiltersTerminalTasks 校验看门狗输入只含非终态任务且始终非 nil。
func TestListActiveRuntimeStatesFiltersTerminalTasks(t *testing.T) {
	ctx := context.Background()
	store := openStore(t)
	empty, err := store.ListActiveRuntimeStates(ctx)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty list must be non-nil empty slice: %#v err=%v", empty, err)
	}
	seedRuntimeTask(t, store, "G101", "G101-T01", string(model.StatusPlanning))
	seedRuntimeTask(t, store, "G102", "G102-T01", string(model.StatusDone))
	for _, id := range []string{"G101-T01", "G102-T01"} {
		if err := store.UpsertRuntimeState(ctx, model.TaskRuntimeState{TaskID: id, RuntimeStatus: model.RuntimeIdle}); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}
	active, err := store.ListActiveRuntimeStates(ctx)
	if err != nil {
		t.Fatalf("ListActiveRuntimeStates: %v", err)
	}
	if len(active) != 1 || active[0].TaskID != "G101-T01" {
		t.Fatalf("done task runtime state must be filtered out: %+v", active)
	}
}

// TestQuestionPersistenceOrderingAndFilter 校验托管提问 CRUD、编号排序与状态过滤。
func TestQuestionPersistenceOrderingAndFilter(t *testing.T) {
	ctx := context.Background()
	store := openStore(t)
	seedRuntimeTask(t, store, "G103", "G103-T01", string(model.StatusPlanning))
	empty, err := store.ListQuestions(ctx, "G103-T01", "")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty question list must be non-nil: %#v err=%v", empty, err)
	}
	questions := []model.TaskQuestion{
		{QuestionID: "Q-02", TaskID: "G103-T01", GroupID: "G103", Source: model.QuestionSourceBridgeModal,
			QuestionsJSON: `[{"id":"q2","question":"B?"}]`, Status: model.QuestionPending, CreatedAt: "t2"},
		{QuestionID: "Q-01", TaskID: "G103-T01", GroupID: "G103", Source: model.QuestionSourceCLIAsk,
			QuestionsJSON: `[{"id":"q1","question":"A?"}]`, Status: model.QuestionPending, CreatedAt: "t1"},
	}
	for _, q := range questions {
		if err := store.UpsertQuestion(ctx, q); err != nil {
			t.Fatalf("UpsertQuestion %s: %v", q.QuestionID, err)
		}
	}
	list, err := store.ListQuestions(ctx, "G103-T01", "")
	if err != nil || len(list) != 2 {
		t.Fatalf("ListQuestions: %+v err=%v", list, err)
	}
	if list[0].QuestionID != "Q-01" || list[1].QuestionID != "Q-02" {
		t.Fatalf("questions must be ordered by question_id ASC: %+v", list)
	}
	got, err := store.GetQuestion(ctx, "G103-T01", "Q-01")
	if err != nil || got.Source != model.QuestionSourceCLIAsk || got.QuestionsJSON != questions[1].QuestionsJSON {
		t.Fatalf("GetQuestion mismatch: %+v err=%v", got, err)
	}
	if _, err := store.GetQuestion(ctx, "G103-T01", "Q-99"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing question must return ErrNotFound, got %v", err)
	}
	if err := store.UpsertQuestion(ctx, model.TaskQuestion{TaskID: "", QuestionID: "Q-01"}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("question without task id must be rejected, got %v", err)
	}
	answered := questions[1]
	answered.Status = model.QuestionAnswered
	answered.AnswersJSON = `[{"id":"q1","selected":["A"],"custom":"ok"}]`
	answered.AnswerText = "ok"
	answered.AnsweredAt = "t3"
	if err := store.UpsertQuestion(ctx, answered); err != nil {
		t.Fatalf("update question: %v", err)
	}
	answeredList, err := store.ListQuestions(ctx, "G103-T01", model.QuestionAnswered)
	if err != nil || len(answeredList) != 1 || answeredList[0].QuestionID != "Q-01" {
		t.Fatalf("status filter answered mismatch: %+v err=%v", answeredList, err)
	}
	pendingList, err := store.ListQuestions(ctx, "G103-T01", model.QuestionPending)
	if err != nil || len(pendingList) != 1 || pendingList[0].QuestionID != "Q-02" {
		t.Fatalf("status filter pending mismatch: %+v err=%v", pendingList, err)
	}
	if got, _ := store.GetQuestion(ctx, "G103-T01", "Q-01"); got == nil || got.AnswerText != "ok" || got.AnsweredAt != "t3" {
		t.Fatalf("answered question not persisted: %+v", got)
	}
	if !strings.Contains(answeredList[0].AnswersJSON, "selected") {
		t.Fatalf("answers_json must persist: %q", answeredList[0].AnswersJSON)
	}
}
