package dag_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

func findGroupEvent(t *testing.T, eng *dag.Engine, groupID, eventType string) *model.Event {
	t.Helper()
	events, err := eng.ListEventsSince(context.Background(), groupID, "", 0)
	if err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	for i := range events {
		if events[i].EventType == eventType {
			return &events[i]
		}
	}
	return nil
}

func countGroupEvents(t *testing.T, eng *dag.Engine, groupID, eventType string) int {
	t.Helper()
	events, err := eng.ListEventsSince(context.Background(), groupID, "", 0)
	if err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	count := 0
	for i := range events {
		if events[i].EventType == eventType {
			count++
		}
	}
	return count
}

func mustGroupStatus(t *testing.T, eng *dag.Engine, groupID string, want model.GroupStatus) {
	t.Helper()
	g, err := eng.GetGroup(context.Background(), groupID)
	if err != nil {
		t.Fatalf("GetGroup %s: %v", groupID, err)
	}
	if g.Status != want {
		t.Fatalf("group %s status = %s, want %s", groupID, g.Status, want)
	}
}

// TestCancelledSingleTaskConvergesGroupToAbandoned 单任务组取消后立即收敛为 abandoned。
func TestCancelledSingleTaskConvergesGroupToAbandoned(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G901", RepoPath: "/repo", BaseCommit: "abc1234", Title: "single",
		Tasks: []dag.CreateTaskInput{{TaskID: "G901-T01", Title: "Only", TaskDir: ".tasks/G901/T01"}},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G901"); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	if _, _, err := eng.CancelTask(ctx, "G901-T01", "all attempts failed"); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	mustGroupStatus(t, eng, "G901", model.GroupAbandoned)
	ev := findGroupEvent(t, eng, "G901", "group_abandoned")
	if ev == nil {
		t.Fatal("expected group_abandoned event")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("group_abandoned payload invalid json: %v (%s)", err, ev.PayloadJSON)
	}
	if payload["task_count"] != "1" || payload["cancelled_count"] != "1" || payload["trigger_task_id"] != "G901-T01" {
		t.Fatalf("unexpected group_abandoned payload: %v", payload)
	}
	// 幂等：重复取消同一任务不得重复发 group_abandoned 事件。
	if _, _, err := eng.CancelTask(ctx, "G901-T01", "again"); err != nil {
		t.Fatalf("second CancelTask: %v", err)
	}
	if got := countGroupEvents(t, eng, "G901", "group_abandoned"); got != 1 {
		t.Fatalf("group_abandoned event count = %d, want 1", got)
	}
}

// TestCancelledUpstreamChainConvergesGroupToAbandoned 链式 A->B 取消 A：B 保持 blocked 且组收敛。
func TestCancelledUpstreamChainConvergesGroupToAbandoned(t *testing.T) {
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
		t.Fatalf("downstream must stay blocked after upstream cancel, got %s", downstream.Status)
	}
	mustGroupStatus(t, eng, "G001", model.GroupAbandoned)
	if findGroupEvent(t, eng, "G001", "group_abandoned") == nil {
		t.Fatal("expected group_abandoned event for chain group")
	}
}

// TestCancelParallelWaitsForIndependentTaskThenConvergesOnComplete
// 并行分支 A->B + C：取消 A 时 C 仍可推进故保持 running；C 完成后组自动收敛为 abandoned。
func TestCancelParallelWaitsForIndependentTaskThenConvergesOnComplete(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G902", RepoPath: "/repo", BaseCommit: "abc1234", Title: "parallel",
		Tasks: []dag.CreateTaskInput{
			{TaskID: "G902-T01", Title: "A", TaskDir: ".tasks/G902/T01"},
			{TaskID: "G902-T02", Title: "B", TaskDir: ".tasks/G902/T02", DependsOn: []string{"G902-T01"}},
			{TaskID: "G902-T03", Title: "C", TaskDir: ".tasks/G902/T03"},
		},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G902"); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	if _, _, err := eng.CancelTask(ctx, "G902-T01", "fail A"); err != nil {
		t.Fatalf("CancelTask A: %v", err)
	}
	mustGroupStatus(t, eng, "G902", model.GroupRunning)
	claimAndApprove(t, eng, "G902-T03", "sess-c")
	if _, _, err := eng.SubmitVerify(ctx, "G902-T03", ".tasks/G902/T03/delivery_report.md", "ok"); err != nil {
		t.Fatalf("SubmitVerify C: %v", err)
	}
	if _, _, err := eng.BeginMerge(ctx, "G902-T03"); err != nil {
		t.Fatalf("BeginMerge C: %v", err)
	}
	_, unlocked, groupDone, _, err := eng.CompleteTask(ctx, "G902-T03", "deadbee")
	if err != nil {
		t.Fatalf("CompleteTask C: %v", err)
	}
	if len(unlocked) != 0 {
		t.Fatalf("cancelled upstream must not unlock B, got %+v", unlocked)
	}
	if groupDone {
		t.Fatal("group with cancelled upstream must converge to abandoned, not done")
	}
	mustGroupStatus(t, eng, "G902", model.GroupAbandoned)
	if findGroupEvent(t, eng, "G902", "group_abandoned") == nil {
		t.Fatal("expected group_abandoned event after completing independent task")
	}
}

// TestResolveEscalationCancelConvergesGroupToAbandoned 升级单 cancel 处置同样触发组终态收敛。
func TestResolveEscalationCancelConvergesGroupToAbandoned(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	if _, _, err := eng.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: "G903", RepoPath: "/repo", BaseCommit: "abc1234", Title: "escalate",
		Tasks: []dag.CreateTaskInput{{TaskID: "G903-T01", Title: "Only", TaskDir: ".tasks/G903/T01"}},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := eng.StartGroup(ctx, "G903"); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	if _, _, err := eng.ClaimTask(ctx, "G903-T01", "dsh", "sess-esc"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	// 每次驳回使用语义不同的原因，避免触发失败指纹提前熔断，从而验证 4 次不同原因
	// 走满 max_rejects=3 后的升级与 cancel 收敛语义。
	reasons := []string{"missing tests", "scope violation", "invalid plan", "conflicting requirements"}
	for i := 0; i < 4; i++ {
		if _, _, err := eng.SubmitPlan(ctx, "G903-T01", model.PlanSubmission{
			Files: []string{"a.go"}, Commands: []string{"go test ./..."}, Summary: "impl", Rollback: "git restore a.go",
		}); err != nil {
			t.Fatalf("SubmitPlan #%d: %v", i+1, err)
		}
		if _, _, err := eng.RejectPlan(ctx, "G903-T01", reasons[i]); err != nil {
			t.Fatalf("RejectPlan #%d: %v", i+1, err)
		}
	}
	task, err := eng.GetTask(ctx, "G903-T01")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.Status != model.StatusEscalated {
		t.Fatalf("task status = %s, want escalated after 4 rejects", task.Status)
	}
	if _, _, err := eng.ResolveEscalation(ctx, "G903-T01", model.EscalationCancel, "cancel after escalation"); err != nil {
		t.Fatalf("ResolveEscalation cancel: %v", err)
	}
	mustGroupStatus(t, eng, "G903", model.GroupAbandoned)
	if findGroupEvent(t, eng, "G903", "group_abandoned") == nil {
		t.Fatal("expected group_abandoned event after ResolveEscalation cancel")
	}
}
