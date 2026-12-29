package dag_test

import (
	"context"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

func completeSingleTask(t *testing.T, eng *dag.Engine, taskID, sessionID, commit string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := eng.ClaimTask(ctx, taskID, "exec", sessionID); err != nil {
		t.Fatalf("ClaimTask %s: %v", taskID, err)
	}
	if _, _, err := eng.SubmitPlan(ctx, taskID, model.PlanSubmission{
		Files: []string{"a.go"}, Commands: []string{"go test ./..."}, Summary: "impl", Rollback: "git restore a.go",
	}); err != nil {
		t.Fatalf("SubmitPlan %s: %v", taskID, err)
	}
	ap, _, err := eng.ApprovePlan(ctx, taskID, "ok")
	if err != nil {
		t.Fatalf("ApprovePlan %s: %v", taskID, err)
	}
	if _, _, err := eng.StartExecution(ctx, taskID, ap.ApprovalID); err != nil {
		t.Fatalf("StartExecution %s: %v", taskID, err)
	}
	if _, _, err := eng.SubmitVerify(ctx, taskID, "delivery_report.md", "done"); err != nil {
		t.Fatalf("SubmitVerify %s: %v", taskID, err)
	}
	if _, _, _, _, err := eng.CompleteTask(ctx, taskID, commit); err != nil {
		t.Fatalf("CompleteTask %s: %v", taskID, err)
	}
}

func TestRecordTaskUsageModesAndValidation(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)

	if _, err := eng.RecordTaskUsage(ctx, "G001-T01", model.TaskUsage{InputTokens: -1}, "add"); err == nil {
		t.Fatal("negative usage must be rejected")
	}
	if _, err := eng.RecordTaskUsage(ctx, "G001-T01", model.TaskUsage{InputTokens: 1}, "bogus"); err == nil {
		t.Fatal("unknown usage mode must be rejected")
	}

	got, err := eng.RecordTaskUsage(ctx, "G001-T01", model.TaskUsage{InputTokens: 10, OutputTokens: 5, CachedInputTokens: 2}, "add")
	if err != nil {
		t.Fatalf("RecordTaskUsage add #1: %v", err)
	}
	if got.InputTokens != 10 || got.OutputTokens != 5 || got.CachedInputTokens != 2 {
		t.Fatalf("unexpected usage after add #1: %+v", got)
	}
	got, err = eng.RecordTaskUsage(ctx, "G001-T01", model.TaskUsage{InputTokens: 5, OutputTokens: 1}, "add")
	if err != nil {
		t.Fatalf("RecordTaskUsage add #2: %v", err)
	}
	if got.InputTokens != 15 || got.OutputTokens != 6 || got.CachedInputTokens != 2 {
		t.Fatalf("unexpected usage after add #2: %+v", got)
	}
	// set 模式逐字段取 max(old,new)，防止重复上报回退。
	got, err = eng.RecordTaskUsage(ctx, "G001-T01", model.TaskUsage{InputTokens: 20, OutputTokens: 3, CachedInputTokens: 1}, "set")
	if err != nil {
		t.Fatalf("RecordTaskUsage set: %v", err)
	}
	if got.InputTokens != 20 || got.OutputTokens != 6 || got.CachedInputTokens != 2 {
		t.Fatalf("unexpected usage after set: %+v", got)
	}
	persisted, err := eng.GetTask(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if persisted.InputTokens != 20 || persisted.OutputTokens != 6 || persisted.CachedInputTokens != 2 {
		t.Fatalf("usage not persisted: %+v", persisted)
	}
}

func TestSaveTaskScopeCheckPersistsSnapshot(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	payload := `{"passed":false,"violations":["core/internal/server/x.go"]}`
	if err := eng.SaveTaskScopeCheck(ctx, "G001-T01", payload); err != nil {
		t.Fatalf("SaveTaskScopeCheck: %v", err)
	}
	got, err := eng.GetTask(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.ScopeCheckJSON != payload {
		t.Fatalf("scope check snapshot mismatch: %q", got.ScopeCheckJSON)
	}
	if err := eng.SaveTaskScopeCheck(ctx, "G001-T01", ""); err != nil {
		t.Fatalf("SaveTaskScopeCheck clear: %v", err)
	}
	got, err = eng.GetTask(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("GetTask after clear: %v", err)
	}
	if got.ScopeCheckJSON != "" {
		t.Fatalf("scope check snapshot should clear, got %q", got.ScopeCheckJSON)
	}
}

func TestCreateGroupPersistsIsolationModeAndBudget(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "GBAD", RepoPath: "/repo", BaseCommit: "abc", Title: "bad isolation",
		IsolationMode: "docker",
		Tasks:         []dag.CreateTaskInput{{TaskID: "GBAD-T01", Title: "A"}},
	}); err == nil {
		t.Fatal("invalid isolation mode must be rejected")
	}
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "GISO", RepoPath: "/repo", BaseCommit: "abc", Title: "isolation",
		IsolationMode: model.IsolationNone, MaxTokens: 1000, MaxDurationSec: 60,
		Tasks: []dag.CreateTaskInput{{TaskID: "GISO-T01", Title: "A"}},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	got, err := eng.GetGroup(ctx, "GISO")
	if err != nil {
		t.Fatalf("GetGroup: %v", err)
	}
	if got.IsolationMode != model.IsolationNone || got.MaxTokens != 1000 || got.MaxDurationSec != 60 {
		t.Fatalf("group usability fields not persisted: %+v", got)
	}
	groups, err := eng.ListGroups(ctx, "/repo")
	if err != nil {
		t.Fatalf("ListGroups: %v", err)
	}
	if len(groups) != 1 || groups[0].IsolationMode != model.IsolationNone || groups[0].MaxTokens != 1000 {
		t.Fatalf("ListGroups lost usability fields: %+v", groups)
	}
}

func TestComputeGroupMetricsStagesUsageBudgetAndNudges(t *testing.T) {
	store, eng := newEngine(t)
	ctx := context.Background()
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G023", RepoPath: "/repo", BaseCommit: "abc", Title: "metrics",
		OwnerArchitect: "arch-a", IsolationMode: model.IsolationNone, MaxTokens: 15, MaxDurationSec: 40,
		Tasks: []dag.CreateTaskInput{{TaskID: "G023-T01", Title: "T1", TaskDir: ".tasks/G023/T01"}},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G023"); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	completeSingleTask(t, eng, "G023-T01", "sess-1", "c0ffee1")
	if _, err := eng.RecordTaskUsage(ctx, "G023-T01", model.TaskUsage{InputTokens: 10, OutputTokens: 6, CachedInputTokens: 2}, "add"); err != nil {
		t.Fatalf("RecordTaskUsage: %v", err)
	}
	if err := store.UpsertRuntimeState(ctx, model.TaskRuntimeState{
		TaskID: "G023-T01", SessionID: "sess-1", RuntimeStatus: model.RuntimeRunning, NudgeCount: 2,
	}); err != nil {
		t.Fatalf("UpsertRuntimeState: %v", err)
	}

	// 固定事件时间戳，使阶段耗时与组总历时可精确断言。
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE events SET created_at = ? WHERE group_id = ?`, "2026-01-01T00:00:00Z", "G023"); err != nil {
		t.Fatalf("reset event timestamps: %v", err)
	}
	for _, stamp := range []struct{ eventType, at string }{
		{"task_claimed", "2026-01-01T00:00:00Z"},
		{"plan_submitted", "2026-01-01T00:00:10Z"},
		{"plan_approved", "2026-01-01T00:00:15Z"},
		{"execution_started", "2026-01-01T00:00:16Z"},
		{"verify_submitted", "2026-01-01T00:00:35Z"},
		{"task_done", "2026-01-01T00:00:50Z"},
	} {
		if _, err := store.DB().ExecContext(ctx,
			`UPDATE events SET created_at = ? WHERE task_id = ? AND event_type = ?`,
			stamp.at, "G023-T01", stamp.eventType); err != nil {
			t.Fatalf("stamp %s: %v", stamp.eventType, err)
		}
	}

	metrics, err := eng.ComputeGroupMetrics(ctx, "G023")
	if err != nil {
		t.Fatalf("ComputeGroupMetrics: %v", err)
	}
	if metrics.TotalTasks != 1 || metrics.DoneTasks != 1 || metrics.FirstPassTasks != 1 || metrics.FirstPassRate != 1 {
		t.Fatalf("unexpected task counts: %+v", metrics)
	}
	if metrics.TotalNudges != 2 || metrics.TotalRejects != 0 || metrics.TotalReworks != 0 {
		t.Fatalf("unexpected quality metrics: %+v", metrics)
	}
	if metrics.Usage.InputTokens != 10 || metrics.Usage.OutputTokens != 6 || metrics.Usage.CachedInputTokens != 2 {
		t.Fatalf("unexpected usage: %+v", metrics.Usage)
	}
	if metrics.AvgTaskSec != 50 || metrics.TotalDurationSec != 50 {
		t.Fatalf("unexpected durations: avg=%d total=%d", metrics.AvgTaskSec, metrics.TotalDurationSec)
	}
	if len(metrics.Tasks) != 1 {
		t.Fatalf("expected 1 task metric, got %d", len(metrics.Tasks))
	}
	task := metrics.Tasks[0]
	if task.NudgeCount != 2 || !task.FirstPass || task.Status != model.StatusDone {
		t.Fatalf("unexpected task metrics: %+v", task)
	}
	stages := task.Stages
	if stages.PlanningSec != 10 || stages.WaitApprovalSec != 5 || stages.ExecutionSec != 20 ||
		stages.WaitVerifySec != 15 || stages.ReworkSec != 0 || stages.TotalSec != 50 {
		t.Fatalf("unexpected stage durations: %+v", stages)
	}
	if !metrics.BudgetExceeded {
		t.Fatal("budget should be exceeded (tokens 16>15 and duration 50>40)")
	}
	if !strings.Contains(metrics.BudgetReason, "token budget exceeded") || !strings.Contains(metrics.BudgetReason, "duration budget exceeded") {
		t.Fatalf("unexpected budget reason: %q", metrics.BudgetReason)
	}
}

func TestComputeOverviewMetricsScopesByArchitect(t *testing.T) {
	store, eng := newEngine(t)
	ctx := context.Background()
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G0A", RepoPath: "/repo", BaseCommit: "abc", Title: "A", OwnerArchitect: "arch-a",
		Tasks: []dag.CreateTaskInput{{TaskID: "G0A-T01", Title: "A1"}},
	}); err != nil {
		t.Fatalf("CreateGroup A: %v", err)
	}
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G0B", RepoPath: "/repo", BaseCommit: "abc", Title: "B", OwnerArchitect: "arch-b",
		Tasks: []dag.CreateTaskInput{{TaskID: "G0B-T01", Title: "B1"}},
	}); err != nil {
		t.Fatalf("CreateGroup B: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G0A"); err != nil {
		t.Fatalf("StartGroup A: %v", err)
	}
	completeSingleTask(t, eng, "G0A-T01", "sess-a", "abc1234")
	if _, err := eng.RecordTaskUsage(ctx, "G0A-T01", model.TaskUsage{InputTokens: 8, OutputTokens: 4}, "add"); err != nil {
		t.Fatalf("RecordTaskUsage: %v", err)
	}
	if err := store.UpsertRuntimeState(ctx, model.TaskRuntimeState{
		TaskID: "G0A-T01", SessionID: "sess-a", RuntimeStatus: model.RuntimeRunning, NudgeCount: 1,
	}); err != nil {
		t.Fatalf("UpsertRuntimeState: %v", err)
	}
	if _, err := store.CreateHelperRun(ctx, model.HelperRunRecord{
		RunID: "run-a", ArchitectID: "arch-a", Kind: model.HelperKindInspect,
		RepoPath: "/repo", InputTokens: 7, OutputTokens: 3,
	}); err != nil {
		t.Fatalf("CreateHelperRun: %v", err)
	}

	scoped, err := eng.ComputeOverviewMetrics(ctx, "arch-a")
	if err != nil {
		t.Fatalf("ComputeOverviewMetrics arch-a: %v", err)
	}
	if scoped.TotalGroups != 1 || scoped.DoneGroups != 1 || scoped.TotalTasks != 1 || scoped.DoneTasks != 1 {
		t.Fatalf("unexpected scoped counts: %+v", scoped)
	}
	if scoped.FirstPassRate != 1 || scoped.TotalNudges != 1 {
		t.Fatalf("unexpected scoped quality metrics: %+v", scoped)
	}
	if scoped.TaskUsage.InputTokens != 8 || scoped.TaskUsage.OutputTokens != 4 {
		t.Fatalf("unexpected scoped task usage: %+v", scoped.TaskUsage)
	}
	if scoped.HelperRuns != 1 || scoped.HelperUsage.InputTokens != 7 || scoped.HelperUsage.OutputTokens != 3 {
		t.Fatalf("unexpected scoped helper metrics: runs=%d usage=%+v", scoped.HelperRuns, scoped.HelperUsage)
	}

	other, err := eng.ComputeOverviewMetrics(ctx, "arch-b")
	if err != nil {
		t.Fatalf("ComputeOverviewMetrics arch-b: %v", err)
	}
	if other.TotalGroups != 1 || other.DoneTasks != 0 || other.HelperRuns != 0 || other.TaskUsage.InputTokens != 0 {
		t.Fatalf("unexpected arch-b metrics: %+v", other)
	}

	all, err := eng.ComputeOverviewMetrics(ctx, "")
	if err != nil {
		t.Fatalf("ComputeOverviewMetrics global: %v", err)
	}
	if all.TotalGroups != 2 || all.TotalTasks != 2 || all.DoneTasks != 1 {
		t.Fatalf("unexpected global metrics: %+v", all)
	}
}
