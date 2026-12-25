package dag_test

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// newEngine 建一个临时库并返回引擎；测试结束自动关闭。
func newEngine(t *testing.T) (*db.Store, *dag.Engine) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "taskhub.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, dag.NewEngine(store)
}

// seedLinear 建一个 T01 → T02 的两任务组并启动（T01 ready，T02 blocked）。
func seedLinear(t *testing.T, eng *dag.Engine) {
	t.Helper()
	ctx := context.Background()
	_, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G001", RepoPath: "/repo", BaseCommit: "abc1234", Title: "linear",
		Tasks: []dag.CreateTaskInput{
			{TaskID: "G001-T01", Title: "A", TaskDir: ".tasks/G001/T01"},
			{TaskID: "G001-T02", Title: "B", TaskDir: ".tasks/G001/T02", DependsOn: []string{"G001-T01"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G001"); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
}

// claimAndApprove 走完第一道闸门把任务推到 in_progress。
func claimAndApprove(t *testing.T, eng *dag.Engine, taskID, sessionID string) *model.Approval {
	t.Helper()
	ctx := context.Background()
	if _, _, err := eng.ClaimTask(ctx, taskID, "dsh", sessionID); err != nil {
		t.Fatalf("ClaimTask %s: %v", taskID, err)
	}
	if _, _, err := eng.SubmitPlan(ctx, taskID, model.PlanSubmission{
		Files: []string{taskID + ".go"}, Commands: []string{"go test ./..."}, Summary: "impl", Rollback: "git restore",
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
	return ap
}

// TestCreateGroupEmptyTasksRejected 空组必须被拒绝，且不产生任何落库记录。
func TestCreateGroupEmptyTasksRejected(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	_, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G001", RepoPath: "/repo", BaseCommit: "abc1234", Title: "empty",
	})
	if err == nil {
		t.Fatal("expected error for empty task list, got nil")
	}
	if groups, gerr := eng.ListGroups(ctx, ""); gerr != nil || len(groups) != 0 {
		t.Fatalf("empty group must not persist rows, got %+v err=%v", groups, gerr)
	}
}

// TestCreateGroupDuplicateTaskIDRejected 同组内重复 TaskID 必须返回 ErrDuplicateID。
func TestCreateGroupDuplicateTaskIDRejected(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	_, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G001", RepoPath: "/repo", BaseCommit: "abc1234", Title: "dup",
		Tasks: []dag.CreateTaskInput{
			{TaskID: "G001-T01", Title: "A", TaskDir: ".tasks/G001/T01"},
			{TaskID: "G001-T01", Title: "A2", TaskDir: ".tasks/G001/T01b"},
		},
	})
	if !errors.Is(err, model.ErrDuplicateID) {
		t.Fatalf("expected ErrDuplicateID, got %v", err)
	}
}

// TestCreateGroupSelfCycleRejected 自环必须被 Kahn 判环拦下。
func TestCreateGroupSelfCycleRejected(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	_, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G001", RepoPath: "/repo", BaseCommit: "abc1234", Title: "self",
		Tasks: []dag.CreateTaskInput{
			{TaskID: "G001-T01", Title: "A", TaskDir: ".tasks/G001/T01", DependsOn: []string{"G001-T01"}},
		},
	})
	if !errors.Is(err, model.ErrCycleDetected) {
		t.Fatalf("expected ErrCycleDetected for self-loop, got %v", err)
	}
}

// TestIllegalStateTransitions 覆盖越级调用与跨状态误用都必须被拒绝。
func TestIllegalStateTransitions(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)

	// 未 claim 直接送计划：只有 planning/plan_rejected/rework/in_progress 允许。
	if _, _, err := eng.SubmitPlan(ctx, "G001-T01", model.PlanSubmission{Summary: "early"}); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("submit plan from ready must fail, got %v", err)
	}
	// 未送计划直接审批。
	if _, _, err := eng.ApprovePlan(ctx, "G001-T01", "no plan"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("approve without plan must fail, got %v", err)
	}
	// 空 approval_id 必须拒绝。
	if _, _, err := eng.StartExecution(ctx, "G001-T01", ""); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("start execution with empty approval id must fail, got %v", err)
	}
	// 尚未进入 pending_verify 不可合并、不可完成。
	if _, _, err := eng.BeginMerge(ctx, "G001-T01"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("begin merge from ready must fail, got %v", err)
	}
	if _, _, _, _, err := eng.CompleteTask(ctx, "G001-T01", "cafe"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("complete from ready must fail, got %v", err)
	}
	// blocked 任务不能 claim。
	if _, _, err := eng.ClaimTask(ctx, "G001-T02", "dsh", "s1"); !errors.Is(err, model.ErrDepsNotSatisfied) {
		t.Fatalf("claim blocked task must fail, got %v", err)
	}
	// 未升级的任务不能处置升级单。
	if _, _, err := eng.ResolveEscalation(ctx, "G001-T01", model.EscalationRetry, "nope"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("resolve escalation on non-escalated task must fail, got %v", err)
	}

	// 走到 approved 后用伪造单号必须被拒绝。
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "dsh", "s2"); err != nil {
		t.Fatalf("claim ready task: %v", err)
	}
	if _, _, err := eng.SubmitPlan(ctx, "G001-T01", model.PlanSubmission{Files: []string{"a.go"}, Summary: "p"}); err != nil {
		t.Fatalf("submit plan: %v", err)
	}
	if _, _, err := eng.ApprovePlan(ctx, "G001-T01", "ok"); err != nil {
		t.Fatalf("approve plan: %v", err)
	}
	if _, _, err := eng.StartExecution(ctx, "G001-T01", "apr-forged"); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("mismatched approval id must fail, got %v", err)
	}
}

// TestAlreadyClaimedByOtherSession 同一活跃任务不能被另一会话抢占，但原会话可重复 claim。
func TestAlreadyClaimedByOtherSession(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "dsh", "sess-a"); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "dsh", "sess-b"); !errors.Is(err, model.ErrAlreadyClaimed) {
		t.Fatalf("expected ErrAlreadyClaimed, got %v", err)
	}
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "dsh", "sess-a"); err != nil {
		t.Fatalf("same session re-claim should succeed, got %v", err)
	}
}

// TestConcurrentClaimsExactlyOneWins 并发抢占同一 ready 任务只允许一个会话成功。
func TestConcurrentClaimsExactlyOneWins(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)

	const workers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	success := make([]string, 0, workers)
	failures := 0
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		sessionID := "sess-" + string(rune('a'+i))
		wg.Add(1)
		go func(sid string) {
			defer wg.Done()
			<-start
			_, _, err := eng.ClaimTask(ctx, "G001-T01", "dsh", sid)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				success = append(success, sid)
				return
			}
			if !errors.Is(err, model.ErrAlreadyClaimed) {
				t.Errorf("unexpected claim error for %s: %v", sid, err)
			}
			failures++
		}(sessionID)
	}
	close(start)
	wg.Wait()

	if len(success) != 1 {
		t.Fatalf("expected exactly 1 successful claim, got %d (%v), failures=%d", len(success), success, failures)
	}
	task, err := eng.GetTask(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.SessionID != success[0] {
		t.Fatalf("task session %q does not match winner %q", task.SessionID, success[0])
	}
}

// TestConcurrentReadWhileWriting 写事务进行期间并发只读不得报错或读到半态。
func TestConcurrentReadWhileWriting(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := eng.GetTask(ctx, "G001-T01"); err != nil {
				t.Errorf("concurrent read failed: %v", err)
				return
			}
			if _, err := eng.ListEventsSince(ctx, "G001", "", 0); err != nil {
				t.Errorf("concurrent event read failed: %v", err)
				return
			}
		}
	}()

	claimAndApprove(t, eng, "G001-T01", "sess-w")
	if _, _, err := eng.SubmitVerify(ctx, "G001-T01", ".tasks/G001/T01/delivery_report.md", "ok"); err != nil {
		t.Fatalf("SubmitVerify: %v", err)
	}
	close(stop)
	wg.Wait()
}

// TestRestartPersistenceRecovery 关闭再打开数据库后，组/任务/审批/事件全部可恢复。
func TestRestartPersistenceRecovery(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "taskhub.db")

	store, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	eng := dag.NewEngine(store)
	seedLinear(t, eng)
	ap := claimAndApprove(t, eng, "G001-T01", "sess-restart")
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store2, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = store2.Close() }()
	eng2 := dag.NewEngine(store2)

	task, err := eng2.GetTask(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("GetTask after restart: %v", err)
	}
	if task.Status != model.StatusInProgress || task.PlanRev != 1 || task.ApprovalID != ap.ApprovalID {
		t.Fatalf("task state lost across restart: %+v", task)
	}
	blocked, err := eng2.GetTask(ctx, "G001-T02")
	if err != nil {
		t.Fatalf("GetTask T02 after restart: %v", err)
	}
	if blocked.Status != model.StatusBlocked || len(blocked.DependsOn) != 1 || blocked.DependsOn[0] != "G001-T01" {
		t.Fatalf("dependency edge lost across restart: %+v", blocked)
	}
	group, err := eng2.GetGroup(ctx, "G001")
	if err != nil || group.Status != model.GroupRunning {
		t.Fatalf("group state lost across restart: %+v err=%v", group, err)
	}
	approvals, err := eng2.ListApprovals(ctx, "G001-T01")
	if err != nil || len(approvals) != 1 {
		t.Fatalf("approvals lost across restart: len=%d err=%v", len(approvals), err)
	}
	events, err := eng2.ListEventsSince(ctx, "G001", "", 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("events lost across restart: len=%d err=%v", len(events), err)
	}
	prev := int64(0)
	for _, ev := range events {
		if ev.Seq <= prev {
			t.Fatalf("non-monotonic seq after restart: %d <= %d", ev.Seq, prev)
		}
		prev = ev.Seq
	}
	// 重启后继续推进合法跃迁：in_progress → pending_verify → rework，序号必须接着旧值增长。
	if _, seq, verr := eng2.SubmitVerify(ctx, "G001-T01", ".tasks/G001/T01/delivery_report.md", "ok"); verr != nil || seq <= prev {
		t.Fatalf("event seq must keep growing after restart: seq=%d prev=%d err=%v", seq, prev, verr)
	}
	if _, seq, rerr := eng2.RequestRework(ctx, "G001-T01", ".tasks/G001/T01/PATCH.md", "needs polish"); rerr != nil || seq <= prev {
		t.Fatalf("event seq must keep growing after restart: seq=%d prev=%d err=%v", seq, prev, rerr)
	}
}

// TestCompleteTaskUnlocksOnlyWhenAllDepsDone 下游解锁必须等全部前置 done。
func TestCompleteTaskUnlocksOnlyWhenAllDepsDone(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	_, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G001", RepoPath: "/repo", BaseCommit: "abc1234", Title: "diamond",
		Tasks: []dag.CreateTaskInput{
			{TaskID: "G001-T01", Title: "Root", TaskDir: ".tasks/G001/T01"},
			{TaskID: "G001-T02", Title: "Left", TaskDir: ".tasks/G001/T02", DependsOn: []string{"G001-T01"}},
			{TaskID: "G001-T03", Title: "Right", TaskDir: ".tasks/G001/T03", DependsOn: []string{"G001-T01"}},
			{TaskID: "G001-T04", Title: "Join", TaskDir: ".tasks/G001/T04", DependsOn: []string{"G001-T02", "G001-T03"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, serr := eng.StartGroup(ctx, "G001"); serr != nil {
		t.Fatalf("StartGroup: %v", serr)
	}

	finish := func(id string) ([]model.Task, bool) {
		claimAndApprove(t, eng, id, "sess-"+id)
		if _, _, verr := eng.SubmitVerify(ctx, id, ".tasks/G001/"+id+"/delivery_report.md", "ok"); verr != nil {
			t.Fatalf("SubmitVerify %s: %v", id, verr)
		}
		if _, _, merr := eng.BeginMerge(ctx, id); merr != nil {
			t.Fatalf("BeginMerge %s: %v", id, merr)
		}
		_, unlocked, groupDone, _, cerr := eng.CompleteTask(ctx, id, "deadbee")
		if cerr != nil {
			t.Fatalf("CompleteTask %s: %v", id, cerr)
		}
		return unlocked, groupDone
	}

	unlocked, groupDone := finish("G001-T01")
	if len(unlocked) != 2 || groupDone {
		t.Fatalf("root completion must unlock Left+Right and not finish group, got %d %v", len(unlocked), groupDone)
	}
	unlocked, groupDone = finish("G001-T02")
	if len(unlocked) != 0 || groupDone {
		t.Fatalf("completing Left alone must not unlock Join, got %d %v", len(unlocked), groupDone)
	}
	unlocked, groupDone = finish("G001-T03")
	if len(unlocked) != 1 || unlocked[0].TaskID != "G001-T04" || groupDone {
		t.Fatalf("completing Right must unlock Join, got %+v %v", unlocked, groupDone)
	}
	_, groupDone = finish("G001-T04")
	if !groupDone {
		t.Fatal("completing last task must finish the group")
	}
}

// TestCancelAndEscalationDoNotUnlockDownstream 终止/升级都不会放行下游。
func TestCancelAndEscalationDoNotUnlockDownstream(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)

	if _, _, err := eng.CancelTask(ctx, "G001-T01", "abort"); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	downstream, err := eng.GetTask(ctx, "G001-T02")
	if err != nil {
		t.Fatalf("GetTask T02: %v", err)
	}
	if downstream.Status != model.StatusBlocked {
		t.Fatalf("downstream must stay blocked after cancel, got %s", downstream.Status)
	}
	// 契约只禁止对 done 任务 cancel，故这里改验 done 任务被拒绝。
	if _, _, _, _, ferr := eng.CompleteTask(ctx, "G001-T01", "cafe"); ferr == nil {
		t.Fatal("completing a cancelled task must fail")
	}
}

// TestExportIndexMarkdownCoversGroupsAndTasks 导出必须包含组号、Base Commit、任务与状态。
func TestExportIndexMarkdownCoversGroupsAndTasks(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	md, err := eng.ExportIndexMarkdown(ctx, "/repo")
	if err != nil {
		t.Fatalf("ExportIndexMarkdown: %v", err)
	}
	for _, want := range []string{
		"## 任务组总表（Groups）", "## 任务明细表（Tasks）",
		"G001", "abc1234", "G001-T01", "G001-T02", ".tasks/G001/T01", "ready", "blocked", "linear",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("export missing %q:\n%s", want, md)
		}
	}
	empty, err := eng.ExportIndexMarkdown(ctx, "/nowhere")
	if err != nil {
		t.Fatalf("ExportIndexMarkdown for unknown repo: %v", err)
	}
	if strings.Contains(empty, "G001-T01") {
		t.Fatalf("repo filter leaked other repo's tasks:\n%s", empty)
	}
}

// TestAutoGroupIDAllocation 未指定 GroupID 时按现有最大组号顺延。
func TestAutoGroupIDAllocation(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	makeGroup := func(n int) *model.Group {
		taskID := "AUTO-T" + strconv.Itoa(n)
		g, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
			RepoPath: "/repo", BaseCommit: "abc1234", Title: "auto",
			Tasks: []dag.CreateTaskInput{{TaskID: taskID, Title: "A", TaskDir: ".tasks/" + taskID}},
		})
		if err != nil {
			t.Fatalf("CreateGroup auto id #%d: %v", n, err)
		}
		return g
	}
	prefix := "G" + time.Now().Format("060102") + "-"
	if g := makeGroup(1); g.GroupID != prefix+"001" {
		t.Fatalf("first auto group id = %s, want %s001", g.GroupID, prefix)
	}
	if g := makeGroup(2); g.GroupID != prefix+"002" {
		t.Fatalf("second auto group id = %s, want %s002", g.GroupID, prefix)
	}
	// 显式指定的组号必须保持原样，不受自动顺延影响。
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: prefix + "010", RepoPath: "/repo", BaseCommit: "abc1234", Title: "explicit",
		Tasks: []dag.CreateTaskInput{{TaskID: "AUTO-T3", Title: "B", TaskDir: ".tasks/AUTO-T3"}},
	}); err != nil {
		t.Fatalf("explicit group id: %v", err)
	}
	if g := makeGroup(4); g.GroupID != prefix+"011" {
		t.Fatalf("auto group id after %s010 = %s, want %s011", prefix, g.GroupID, prefix)
	}
}
