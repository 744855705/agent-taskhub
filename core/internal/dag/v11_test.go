package dag_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// seedGroupWithTask 建一个单任务组并启动，返回引擎供各边界用例复用。
func seedGroupWithTask(t *testing.T, groupID, taskID string) *dag.Engine {
	t.Helper()
	_, eng := newEngine(t)
	ctx := context.Background()
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: groupID, RepoPath: "/repo", BaseCommit: "9662051", Title: "seed",
		Tasks: []dag.CreateTaskInput{{TaskID: taskID, Title: "A", TaskDir: ".tasks/" + taskID}},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := eng.StartGroup(ctx, groupID); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	return eng
}

// TestCreateGroupDispatchModeValidation 派发模式：空取默认 gated，非法值拒绝且不落库。
func TestCreateGroupDispatchModeValidation(t *testing.T) {
	ctx := context.Background()
	_, eng := newEngine(t)

	// 坏样本：非法派发模式必须被拒绝，且不得留下半建状态
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G900", RepoPath: "/repo", BaseCommit: "9662051", Title: "bad", DispatchMode: "bogus",
		Tasks: []dag.CreateTaskInput{{TaskID: "G900-T01", Title: "A", TaskDir: ".tasks/G900/T01"}},
	}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("invalid dispatch mode must return ErrInvalidTransition, got %v", err)
	}
	if _, err := eng.GetGroup(ctx, "G900"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("rejected group must not persist, got %v", err)
	}

	// 正样本：显式 auto 与空值（默认 gated）都必须成功且可回读
	auto, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G901", RepoPath: "/repo", BaseCommit: "9662051", Title: "auto", DispatchMode: model.DispatchAuto,
		Tasks: []dag.CreateTaskInput{{TaskID: "G901-T01", Title: "A", TaskDir: ".tasks/G901/T01"}},
	})
	if err != nil || auto.DispatchMode != model.DispatchAuto {
		t.Fatalf("explicit auto dispatch mode failed: %+v err=%v", auto, err)
	}
	got, err := eng.GetGroup(ctx, "G901")
	if err != nil || got.DispatchMode != model.DispatchAuto {
		t.Fatalf("GetGroup must read back auto: %+v err=%v", got, err)
	}
	def, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G902", RepoPath: "/repo", BaseCommit: "9662051", Title: "default",
		Tasks: []dag.CreateTaskInput{{TaskID: "G902-T01", Title: "A", TaskDir: ".tasks/G902/T01"}},
	})
	if err != nil || def.DispatchMode != model.DispatchGated {
		t.Fatalf("default dispatch mode must be gated: %+v err=%v", def, err)
	}
	list, err := eng.ListGroups(ctx, "/repo")
	if err != nil {
		t.Fatalf("ListGroups: %v", err)
	}
	for _, g := range list {
		if g.DispatchMode == "" {
			t.Fatalf("ListGroups returned empty dispatch mode for %s", g.GroupID)
		}
	}
}

// finishTask 把任务一路推到 done，用于构造「前置已完成后追加任务」的场景。
func finishTask(t *testing.T, eng *dag.Engine, taskID, mergeCommit string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := eng.ClaimTask(ctx, taskID, "dsh", "sess-"+taskID); err != nil {
		t.Fatalf("ClaimTask %s: %v", taskID, err)
	}
	if _, _, err := eng.SubmitPlan(ctx, taskID, model.PlanSubmission{Files: []string{taskID + ".go"}, Summary: "impl"}); err != nil {
		t.Fatalf("SubmitPlan %s: %v", taskID, err)
	}
	ap, _, err := eng.ApprovePlan(ctx, taskID, "ok")
	if err != nil {
		t.Fatalf("ApprovePlan %s: %v", taskID, err)
	}
	if _, _, err := eng.StartExecution(ctx, taskID, ap.ApprovalID); err != nil {
		t.Fatalf("StartExecution %s: %v", taskID, err)
	}
	if _, _, err := eng.SubmitVerify(ctx, taskID, ".tasks/"+taskID+"/delivery_report.md", "done"); err != nil {
		t.Fatalf("SubmitVerify %s: %v", taskID, err)
	}
	if _, _, err := eng.BeginMerge(ctx, taskID); err != nil {
		t.Fatalf("BeginMerge %s: %v", taskID, err)
	}
	if _, _, _, _, err := eng.CompleteTask(ctx, taskID, mergeCommit); err != nil {
		t.Fatalf("CompleteTask %s: %v", taskID, err)
	}
}

// TestAddTaskReopensDoneGroup 对已 done 的组追加任务必须把组切回 running，否则新任务无派发窗口。
func TestAddTaskReopensDoneGroup(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	finishTask(t, eng, "G001-T01", "c0ffee1")

	grp, err := eng.GetGroup(ctx, "G001")
	if err != nil || grp.Status != model.GroupDone {
		t.Fatalf("group must be done before append: %+v err=%v", grp, err)
	}
	added, seq, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T02", Title: "Wave2", TaskDir: ".tasks/G001/T02",
	})
	if err != nil || seq <= 0 {
		t.Fatalf("AddTask to done group: %+v seq=%d err=%v", added, seq, err)
	}
	// 无前置 -> 立即 ready，可被直接 claim
	if added.Status != model.StatusReady {
		t.Fatalf("task appended to done group without deps must be ready, got %s", added.Status)
	}
	if added.LastSeq != seq {
		t.Fatalf("LastSeq = %d, want event seq %d", added.LastSeq, seq)
	}
	reopened, err := eng.GetGroup(ctx, "G001")
	if err != nil || reopened.Status != model.GroupRunning {
		t.Fatalf("appending to done group must reopen it as running, got %+v err=%v", reopened, err)
	}
}

// TestAddTaskRejectsSelfDependency 自依赖必须按环拒绝，且不得写入任何行。
func TestAddTaskRejectsSelfDependency(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	if _, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T02", Title: "self", TaskDir: ".tasks/G001/T02", DependsOn: []string{"G001-T02"},
	}); !errors.Is(err, model.ErrCycleDetected) {
		t.Fatalf("self dependency must return ErrCycleDetected, got %v", err)
	}
	if _, err := eng.GetTask(ctx, "G001-T02"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("rejected task must not persist, got %v", err)
	}
}

// TestAddTaskRejectsDuplicateAndForeignDeps 重复 ID、跨组依赖与未知依赖都必须被拒绝。
func TestAddTaskRejectsDuplicateAndForeignDeps(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G002", RepoPath: "/repo", BaseCommit: "9662051", Title: "other",
		Tasks: []dag.CreateTaskInput{{TaskID: "G002-T01", Title: "B", TaskDir: ".tasks/G002/T01"}},
	}); err != nil {
		t.Fatalf("CreateGroup G002: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G002"); err != nil {
		t.Fatalf("StartGroup G002: %v", err)
	}

	// 坏样本 1：TaskID 全局重复
	if _, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T01", Title: "dup", TaskDir: ".tasks/G001/T01",
	}); !errors.Is(err, model.ErrDuplicateID) {
		t.Fatalf("duplicate task id must return ErrDuplicateID, got %v", err)
	}
	// 坏样本 2：前置属于另一个组
	if _, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T02", Title: "foreign", TaskDir: ".tasks/G001/T02", DependsOn: []string{"G002-T01"},
	}); !errors.Is(err, model.ErrUnknownDependency) {
		t.Fatalf("cross-group dependency must return ErrUnknownDependency, got %v", err)
	}
	// 坏样本 3：前置根本不存在
	if _, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T02", Title: "ghost", TaskDir: ".tasks/G001/T02", DependsOn: []string{"G001-T99"},
	}); !errors.Is(err, model.ErrUnknownDependency) {
		t.Fatalf("unknown dependency must return ErrUnknownDependency, got %v", err)
	}
	// 坏样本 4：空 TaskID
	if _, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		Title: "empty", TaskDir: ".tasks/G001/T02",
	}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("empty task id must return ErrInvalidTransition, got %v", err)
	}
	// 坏样本 5：组不存在
	if _, _, err := eng.AddTask(ctx, "G999", dag.CreateTaskInput{
		TaskID: "G999-T01", Title: "nogroup", TaskDir: ".tasks/G999/T01",
	}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing group must return ErrNotFound, got %v", err)
	}
}

// TestAddTaskInitialStatusMatrix 初始状态矩阵：staged 组保持 staged，running 组按前置完成度判定。
func TestAddTaskInitialStatusMatrix(t *testing.T) {
	ctx := context.Background()
	_, eng := newEngine(t)
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G001", RepoPath: "/repo", BaseCommit: "9662051", Title: "matrix",
		Tasks: []dag.CreateTaskInput{{TaskID: "G001-T01", Title: "A", TaskDir: ".tasks/G001/T01"}},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}

	// staged 组：追加任务一律 staged，等 StartGroup 统一开工
	staged, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T02", Title: "staged", TaskDir: ".tasks/G001/T02", DependsOn: []string{"G001-T01"},
	})
	if err != nil || staged.Status != model.StatusStaged {
		t.Fatalf("append to staged group must stay staged: %+v err=%v", staged, err)
	}
	if _, err := eng.StartGroup(ctx, "G001"); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}

	// running 组 + 前置未完成 -> blocked
	blocked, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T03", Title: "blocked", TaskDir: ".tasks/G001/T03", DependsOn: []string{"G001-T01"},
	})
	if err != nil || blocked.Status != model.StatusBlocked {
		t.Fatalf("append with incomplete dep must be blocked: %+v err=%v", blocked, err)
	}

	// 前置完成后追加 -> ready
	finishTask(t, eng, "G001-T01", "abc1234")
	ready, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T04", Title: "ready", TaskDir: ".tasks/G001/T04", DependsOn: []string{"G001-T01"},
	})
	if err != nil || ready.Status != model.StatusReady {
		t.Fatalf("append with done dep must be ready: %+v err=%v", ready, err)
	}
}

// TestAddTaskRejectsAbandonedGroup 已放弃的组不允许再追加任务。
func TestAddTaskRejectsAbandonedGroup(t *testing.T) {
	ctx := context.Background()
	store, eng := newEngine(t)
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G001", RepoPath: "/repo", BaseCommit: "9662051", Title: "abandon",
		Tasks: []dag.CreateTaskInput{{TaskID: "G001-T01", Title: "A", TaskDir: ".tasks/G001/T01"}},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := store.DB().Exec(`UPDATE groups SET status = ? WHERE group_id = ?`, model.GroupAbandoned, "G001"); err != nil {
		t.Fatalf("mark abandoned: %v", err)
	}
	if _, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T02", Title: "nope", TaskDir: ".tasks/G001/T02",
	}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("abandoned group must reject AddTask, got %v", err)
	}
}

// TestMarkTaskDispatchedRequiresReady 派发只允许 ready：非 ready 一律 ErrInvalidTransition。
func TestMarkTaskDispatchedRequiresReady(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")

	if err := eng.SetTaskWorktreeWithBase(ctx, "G001-T01", "taskhub/G001/G001-T01", "/repo/wt/G001-T01", "9662051"); err != nil {
		t.Fatalf("SetTaskWorktreeWithBase: %v", err)
	}
	dispatched, seq, err := eng.MarkTaskDispatched(ctx, "G001-T01", "9662051")
	if err != nil || seq <= 0 || dispatched.EffectiveBaseCommit != "9662051" {
		t.Fatalf("MarkTaskDispatched: %+v seq=%d err=%v", dispatched, seq, err)
	}
	// 派发不改状态：任务仍是 ready，ClaimTask 才能继续推进。
	if dispatched.Status != model.StatusReady {
		t.Fatalf("dispatch must not change status, got %s", dispatched.Status)
	}
	if dispatched.WorktreePath != "/repo/wt/G001-T01" || dispatched.BranchName != "taskhub/G001/G001-T01" {
		t.Fatalf("worktree metadata lost: %+v", dispatched)
	}

	// 坏样本：claim 之后再派发必须被拒绝
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "dsh", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if _, _, err := eng.MarkTaskDispatched(ctx, "G001-T01", "deadbee"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("dispatch on non-ready task must return ErrInvalidTransition, got %v", err)
	}
}

// TestSetTaskWorktreeKeepsLegacySignature 旧签名 SetTaskWorktree 保持可用且不覆盖基线。
func TestSetTaskWorktreeKeepsLegacySignature(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	if err := eng.SetTaskWorktreeWithBase(ctx, "G001-T01", "b1", "/wt/1", "base111"); err != nil {
		t.Fatalf("SetTaskWorktreeWithBase: %v", err)
	}
	if err := eng.SetTaskWorktree(ctx, "G001-T01", "b2", "/wt/2"); err != nil {
		t.Fatalf("SetTaskWorktree: %v", err)
	}
	tk, err := eng.GetTask(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if tk.BranchName != "b2" || tk.WorktreePath != "/wt/2" {
		t.Fatalf("legacy SetTaskWorktree must still update branch/path: %+v", tk)
	}
	if tk.EffectiveBaseCommit != "base111" {
		t.Fatalf("legacy SetTaskWorktree must not clobber effective base commit, got %q", tk.EffectiveBaseCommit)
	}
}

// TestAddIssueRejectsInvalidSeverityAndSource 非法来源/级别与空摘要一律拒绝，且不写任何行。
func TestAddIssueRejectsInvalidSeverityAndSource(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")

	if _, _, err := eng.AddIssue(ctx, "G001-T01", model.IssueSourceArchitect, "critical", "a.go:1", "x"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("invalid severity must return ErrInvalidTransition, got %v", err)
	}
	if _, _, err := eng.AddIssue(ctx, "G001-T01", "human", model.SeveritySuggestion, "a.go:1", "x"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("invalid source must return ErrInvalidTransition, got %v", err)
	}
	if _, _, err := eng.AddIssue(ctx, "G001-T01", model.IssueSourceArchitect, model.SeveritySuggestion, "a.go:1", "   "); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("blank summary must return ErrInvalidTransition, got %v", err)
	}
	if _, _, err := eng.AddIssue(ctx, "G999-T99", model.IssueSourceArchitect, model.SeveritySuggestion, "a.go:1", "x"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing task must return ErrNotFound, got %v", err)
	}
	issues, err := eng.ListIssues(ctx, "G001-T01", "")
	if err != nil {
		t.Fatalf("ListIssues: %v", err)
	}
	if issues == nil || len(issues) != 0 {
		t.Fatalf("rejected issues must not persist, got %#v", issues)
	}
}

// TestAddIssueDefaultsAndMonotonicIDs 空来源/级别取默认值，编号从 ISS-01 起单调递增。
func TestAddIssueDefaultsAndMonotonicIDs(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")

	first, seq1, err := eng.AddIssue(ctx, "G001-T01", "", "", "core/a.go:42", "missing edge check")
	if err != nil {
		t.Fatalf("AddIssue #1: %v", err)
	}
	if first.IssueID != "ISS-01" || first.Status != model.IssueOpen {
		t.Fatalf("first issue must be ISS-01/open, got %+v", first)
	}
	if first.Source != model.IssueSourceArchitect || first.Severity != model.SeveritySuggestion {
		t.Fatalf("empty source/severity must default to architect/suggestion, got %+v", first)
	}
	if first.GroupID != "G001" || seq1 <= 0 || first.CreatedAt == "" {
		t.Fatalf("issue must carry group id, seq and timestamp: %+v seq=%d", first, seq1)
	}

	second, seq2, err := eng.AddIssue(ctx, "G001-T01", model.IssueSourceExecutor, model.SeverityDeferred, "core/b.go:10", "follow-up")
	if err != nil {
		t.Fatalf("AddIssue #2: %v", err)
	}
	if second.IssueID != "ISS-02" || seq2 <= seq1 {
		t.Fatalf("second issue must be ISS-02 with larger seq, got %+v seq=%d", second, seq2)
	}

	// 事件必须是 issue_recorded 且 actor_role 等于来源
	evs, err := eng.ListEventsSince(ctx, "G001", "G001-T01", seq1-1)
	if err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	foundArchitect := false
	for _, ev := range evs {
		if ev.EventType != "issue_recorded" {
			continue
		}
		if ev.ActorRole == model.IssueSourceArchitect {
			foundArchitect = true
		}
	}
	if !foundArchitect {
		t.Fatalf("issue_recorded event with actor_role=architect missing: %+v", evs)
	}
}

// TestUpdateIssueRejectsInvalidStatus 非法状态、缺失问题都必须拒绝。
func TestUpdateIssueRejectsInvalidStatus(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	if _, _, err := eng.AddIssue(ctx, "G001-T01", model.IssueSourceArchitect, model.SeverityBlocker, "a.go:1", "blocker"); err != nil {
		t.Fatalf("AddIssue: %v", err)
	}
	if _, _, err := eng.UpdateIssue(ctx, "G001-T01", "ISS-01", "closed", "x"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("invalid status must return ErrInvalidTransition, got %v", err)
	}
	if _, _, err := eng.UpdateIssue(ctx, "G001-T01", "ISS-99", model.IssueResolved, "x"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing issue must return ErrNotFound, got %v", err)
	}
	// 拒绝后原记录必须保持不变
	issues, err := eng.ListIssues(ctx, "G001-T01", model.IssueOpen)
	if err != nil || len(issues) != 1 {
		t.Fatalf("rejected update must not change issue: %+v err=%v", issues, err)
	}
}

// TestUpdateIssueResolvesAndFilters 状态更新落库并可被过滤器区分。
func TestUpdateIssueResolvesAndFilters(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	if _, _, err := eng.AddIssue(ctx, "G001-T01", model.IssueSourceArchitect, model.SeverityBlocker, "a.go:1", "blocker"); err != nil {
		t.Fatalf("AddIssue #1: %v", err)
	}
	if _, _, err := eng.AddIssue(ctx, "G001-T01", model.IssueSourceExecutor, model.SeverityDeferred, "b.go:2", "later"); err != nil {
		t.Fatalf("AddIssue #2: %v", err)
	}
	resolved, seq, err := eng.UpdateIssue(ctx, "G001-T01", "ISS-01", model.IssueResolved, "added guard")
	if err != nil || resolved.Status != model.IssueResolved || resolved.Resolution != "added guard" || seq <= 0 {
		t.Fatalf("UpdateIssue: %+v seq=%d err=%v", resolved, seq, err)
	}
	open, err := eng.ListIssues(ctx, "G001-T01", model.IssueOpen)
	if err != nil || len(open) != 1 || open[0].IssueID != "ISS-02" {
		t.Fatalf("open filter failed: %+v err=%v", open, err)
	}
	all, err := eng.ListIssues(ctx, "G001-T01", "")
	if err != nil || len(all) != 2 || all[0].IssueID != "ISS-01" || all[1].IssueID != "ISS-02" {
		t.Fatalf("issues must be sorted by issue_id: %+v err=%v", all, err)
	}
}

// TestRecordArchitectMessageRejectsBlank 空消息/纯空白必须拒绝且不产生事件。
func TestRecordArchitectMessageRejectsBlank(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	before, err := eng.ListEventsSince(ctx, "G001", "G001-T01", 0)
	if err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	if _, _, err := eng.RecordArchitectMessage(ctx, "G001-T01", "   ", "session", nil); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("blank message must return ErrInvalidTransition, got %v", err)
	}
	after, err := eng.ListEventsSince(ctx, "G001", "G001-T01", 0)
	if err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("rejected message must not append events: before=%d after=%d", len(before), len(after))
	}
	if _, _, err := eng.RecordArchitectMessage(ctx, "G999-T99", "hi", "session", nil); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing task must return ErrNotFound, got %v", err)
	}
}

// TestRecordArchitectMessagePayloadIsValidJSON payload 必须含 message/delivery_mode/issue_ids/approved_scope_json 且为合法 JSON 对象。
func TestRecordArchitectMessagePayloadIsValidJSON(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	if _, _, err := eng.AddIssue(ctx, "G001-T01", model.IssueSourceArchitect, model.SeveritySuggestion, "a.go:1", "x"); err != nil {
		t.Fatalf("AddIssue: %v", err)
	}

	_, seq, err := eng.RecordArchitectMessage(ctx, "G001-T01", "请顺手处理 ISS-01", "session", []string{"ISS-01"})
	if err != nil || seq <= 0 {
		t.Fatalf("RecordArchitectMessage: seq=%d err=%v", seq, err)
	}
	evs, err := eng.ListEventsSince(ctx, "G001", "G001-T01", seq-1)
	if err != nil || len(evs) == 0 {
		t.Fatalf("ListEventsSince: len=%d err=%v", len(evs), err)
	}
	last := evs[len(evs)-1]
	if last.EventType != "architect_message" || last.ActorRole != "architect" {
		t.Fatalf("expected architect_message by architect, got %+v", last)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(last.PayloadJSON), &payload); err != nil {
		t.Fatalf("payload must be valid json object: %v (%s)", err, last.PayloadJSON)
	}
	if payload["message"] != "请顺手处理 ISS-01" {
		t.Fatalf("payload message mismatch: %v", payload["message"])
	}
	if payload["delivery_mode"] != "session" {
		t.Fatalf("payload delivery_mode mismatch: %v", payload["delivery_mode"])
	}
	ids, ok := payload["issue_ids"].([]any)
	if !ok || len(ids) != 1 || ids[0] != "ISS-01" {
		t.Fatalf("payload issue_ids must be a json array with ISS-01: %v", payload["issue_ids"])
	}
	if _, ok := payload["approved_scope_json"]; !ok {
		t.Fatalf("payload must carry approved_scope_json: %s", last.PayloadJSON)
	}
}

// TestRecordArchitectMessageRejectsCancelled 已取消任务不再接收架构师消息。
func TestRecordArchitectMessageRejectsCancelled(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	if _, _, err := eng.CancelTask(ctx, "G001-T01", "abort"); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	if _, _, err := eng.RecordArchitectMessage(ctx, "G001-T01", "late", "session", nil); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("cancelled task must return ErrInvalidTransition, got %v", err)
	}
}

// TestSubmitVerifyIncrementsReportRev 每次提交终验 ReportRev 自增，CompleteTask 持久化基线。
func TestSubmitVerifyIncrementsReportRev(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	ap := claimAndApprove(t, eng, "G001-T01", "sess-1")
	_ = ap

	v1, _, err := eng.SubmitVerify(ctx, "G001-T01", ".tasks/G001/T01/delivery_report.md", "first")
	if err != nil || v1.ReportRev != 1 {
		t.Fatalf("first SubmitVerify ReportRev must be 1, got %+v err=%v", v1, err)
	}
	// 驳回后重新提交：ReportRev 递增到 2
	if _, _, err := eng.RequestRework(ctx, "G001-T01", ".tasks/G001/T01/PATCH.md", "fix"); err != nil {
		t.Fatalf("RequestRework: %v", err)
	}
	if _, _, err := eng.SubmitPlan(ctx, "G001-T01", model.PlanSubmission{Files: []string{"a.go"}, Summary: "again"}); err != nil {
		t.Fatalf("SubmitPlan: %v", err)
	}
	ap2, _, err := eng.ApprovePlan(ctx, "G001-T01", "ok")
	if err != nil {
		t.Fatalf("ApprovePlan: %v", err)
	}
	if _, _, err := eng.StartExecution(ctx, "G001-T01", ap2.ApprovalID); err != nil {
		t.Fatalf("StartExecution: %v", err)
	}
	v2, _, err := eng.SubmitVerify(ctx, "G001-T01", ".tasks/G001/T01/delivery_report.md", "second")
	if err != nil || v2.ReportRev != 2 {
		t.Fatalf("second SubmitVerify ReportRev must be 2, got %+v err=%v", v2, err)
	}

	if _, _, err := eng.BeginMerge(ctx, "G001-T01"); err != nil {
		t.Fatalf("BeginMerge: %v", err)
	}
	done, _, _, _, err := eng.CompleteTask(ctx, "G001-T01", "c0ffee1")
	if err != nil || done.MergeCommit != "c0ffee1" || done.ReportRev != 2 {
		t.Fatalf("CompleteTask must persist merge commit and keep report rev: %+v err=%v", done, err)
	}
	// 重新读取必须仍然一致（落库而非内存）
	reread, err := eng.GetTask(ctx, "G001-T01")
	if err != nil || reread.MergeCommit != "c0ffee1" || reread.ReportRev != 2 {
		t.Fatalf("persisted metadata mismatch: %+v err=%v", reread, err)
	}
}

// TestAddTaskRejectsEmptyDependency 空前置必须与建组路径一致地拒绝，而不是被静默丢弃。
func TestAddTaskRejectsEmptyDependency(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G001", "G001-T01")
	if _, _, err := eng.AddTask(ctx, "G001", dag.CreateTaskInput{
		TaskID: "G001-T02", Title: "empty-dep", TaskDir: ".tasks/G001/T02", DependsOn: []string{"   "},
	}); !errors.Is(err, model.ErrUnknownDependency) {
		t.Fatalf("empty dependency must return ErrUnknownDependency, got %v", err)
	}
	if _, err := eng.GetTask(ctx, "G001-T02"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("rejected task must not persist, got %v", err)
	}
}
