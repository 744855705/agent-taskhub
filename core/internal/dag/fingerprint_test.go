package dag_test

import (
	"context"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

func submitSimplePlan(t *testing.T, eng *dag.Engine, taskID string) {
	t.Helper()
	if _, _, err := eng.SubmitPlan(context.Background(), taskID, model.PlanSubmission{
		Files: []string{"a.go"}, Commands: []string{"go test ./..."}, Summary: "impl", Rollback: "git restore a.go",
	}); err != nil {
		t.Fatalf("SubmitPlan %s: %v", taskID, err)
	}
}

func TestComputeFailureFingerprintNormalizesNoise(t *testing.T) {
	base := dag.ComputeFailureFingerprint("plan_reject", "Missing test at 12:34:56 in file.go:123")
	if len(base) != 16 {
		t.Fatalf("expected 16 hex chars, got %q", base)
	}
	same := dag.ComputeFailureFingerprint("PLAN_REJECT", "  missing   TEST at 23:59:59 in FILE.go:9876 ")
	if same != base {
		t.Fatalf("normalized fingerprint mismatch: %q vs %q", same, base)
	}
	if other := dag.ComputeFailureFingerprint("plan_reject", "scope violation"); other == base {
		t.Fatal("different failure reasons must produce different fingerprints")
	}
	if otherKind := dag.ComputeFailureFingerprint("rework_request", "Missing test at 12:34:56 in file.go:123"); otherKind == base {
		t.Fatal("different failure kinds must produce different fingerprints")
	}
	if empty := dag.ComputeFailureFingerprint("plan_reject", "  12:34:56 :123  "); empty != "" {
		t.Fatalf("noise-only reason must yield empty fingerprint, got %q", empty)
	}
	if empty := dag.ComputeFailureFingerprint("", ""); empty != "" {
		t.Fatalf("empty reason must yield empty fingerprint, got %q", empty)
	}
}

func TestRejectPlanSameFingerprintEscalatesAfterTwo(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "exec", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	submitSimplePlan(t, eng, "G001-T01")
	first, _, err := eng.RejectPlan(ctx, "G001-T01", "missing test at 12:34:56 in file.go:123")
	if err != nil {
		t.Fatalf("first RejectPlan: %v", err)
	}
	if first.Status != model.StatusPlanRejected || first.SameFailureStreak != 1 {
		t.Fatalf("first rejection: status=%s streak=%d", first.Status, first.SameFailureStreak)
	}
	submitSimplePlan(t, eng, "G001-T01")
	second, _, err := eng.RejectPlan(ctx, "G001-T01", "MISSING TEST at 13:00:00 in file.go:999")
	if err != nil {
		t.Fatalf("second RejectPlan: %v", err)
	}
	if second.Status != model.StatusEscalated {
		t.Fatalf("same fingerprint must escalate on second hit, got %s", second.Status)
	}
	if second.SameFailureStreak != 2 {
		t.Fatalf("expected streak 2, got %d", second.SameFailureStreak)
	}
	if !strings.Contains(second.EscalationReason, "repeated failure fingerprint") {
		t.Fatalf("escalation reason must mention repeated failure fingerprint, got %q", second.EscalationReason)
	}
	if !strings.Contains(second.EscalationReason, "MISSING TEST") {
		t.Fatalf("escalation reason must include the triggering reason, got %q", second.EscalationReason)
	}
}

func TestRejectPlanDifferentReasonsKeepMaxRejectCount(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "exec", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	reasons := []string{"missing tests", "scope violation", "invalid plan", "fourth distinct reason"}
	for i := 0; i < 3; i++ {
		submitSimplePlan(t, eng, "G001-T01")
		task, _, err := eng.RejectPlan(ctx, "G001-T01", reasons[i])
		if err != nil {
			t.Fatalf("RejectPlan #%d: %v", i+1, err)
		}
		if task.Status != model.StatusPlanRejected {
			t.Fatalf("reject #%d with distinct reason must stay plan_rejected, got %s", i+1, task.Status)
		}
		if task.SameFailureStreak != 1 {
			t.Fatalf("reject #%d: expected streak 1, got %d", i+1, task.SameFailureStreak)
		}
	}
	submitSimplePlan(t, eng, "G001-T01")
	fourth, _, err := eng.RejectPlan(ctx, "G001-T01", reasons[3])
	if err != nil {
		t.Fatalf("fourth RejectPlan: %v", err)
	}
	if fourth.Status != model.StatusEscalated {
		t.Fatalf("fourth distinct rejection must escalate via max_rejects=3, got %s", fourth.Status)
	}
	if !strings.Contains(fourth.EscalationReason, "plan rejected 4 times") {
		t.Fatalf("expected count-based escalation reason, got %q", fourth.EscalationReason)
	}
}

func TestRejectPlanEmptyReasonKeepsLegacyCountdown(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "exec", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	for i := 0; i < 2; i++ {
		submitSimplePlan(t, eng, "G001-T01")
		task, _, err := eng.RejectPlan(ctx, "G001-T01", "")
		if err != nil {
			t.Fatalf("RejectPlan #%d: %v", i+1, err)
		}
		if task.Status != model.StatusPlanRejected {
			t.Fatalf("empty reason must not trigger fingerprint escalation, got %s", task.Status)
		}
		if task.SameFailureStreak != 1 {
			t.Fatalf("empty reason must keep streak 1, got %d", task.SameFailureStreak)
		}
	}
}

func TestApprovePlanClearsFailureFingerprint(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "exec", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	submitSimplePlan(t, eng, "G001-T01")
	if _, _, err := eng.RejectPlan(ctx, "G001-T01", "missing tests"); err != nil {
		t.Fatalf("RejectPlan: %v", err)
	}
	submitSimplePlan(t, eng, "G001-T01")
	ap, _, err := eng.ApprovePlan(ctx, "G001-T01", "ok")
	if err != nil {
		t.Fatalf("ApprovePlan: %v", err)
	}
	got, err := eng.GetTask(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.SameFailureStreak != 0 || got.LastFailureFingerprint != "" {
		t.Fatalf("ApprovePlan must clear fingerprint state, got streak=%d fp=%q", got.SameFailureStreak, got.LastFailureFingerprint)
	}
	if _, _, err := eng.StartExecution(ctx, "G001-T01", ap.ApprovalID); err != nil {
		t.Fatalf("StartExecution: %v", err)
	}
	submitSimplePlan(t, eng, "G001-T01")
	rejected, _, err := eng.RejectPlan(ctx, "G001-T01", "missing tests")
	if err != nil {
		t.Fatalf("RejectPlan after approve: %v", err)
	}
	if rejected.Status != model.StatusPlanRejected || rejected.SameFailureStreak != 1 {
		t.Fatalf("approve must reset streak so next same failure is #1, got status=%s streak=%d", rejected.Status, rejected.SameFailureStreak)
	}
}

func TestRequestReworkRecordsFingerprintAndApproveClears(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "exec", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	submitSimplePlan(t, eng, "G001-T01")
	ap, _, err := eng.ApprovePlan(ctx, "G001-T01", "ok")
	if err != nil {
		t.Fatalf("ApprovePlan: %v", err)
	}
	if _, _, err := eng.StartExecution(ctx, "G001-T01", ap.ApprovalID); err != nil {
		t.Fatalf("StartExecution: %v", err)
	}
	if _, _, err := eng.SubmitVerify(ctx, "G001-T01", "report.md", "done"); err != nil {
		t.Fatalf("SubmitVerify: %v", err)
	}
	first, _, err := eng.RequestRework(ctx, "G001-T01", "PATCH.md", "tests failing at 10:00:00 line :55")
	if err != nil {
		t.Fatalf("first RequestRework: %v", err)
	}
	if first.Status != model.StatusRework || first.SameFailureStreak != 1 {
		t.Fatalf("first rework: status=%s streak=%d", first.Status, first.SameFailureStreak)
	}
	if first.LastFailureFingerprint == "" {
		t.Fatal("first rework must record a non-empty failure fingerprint")
	}
	submitSimplePlan(t, eng, "G001-T01")
	ap2, _, err := eng.ApprovePlan(ctx, "G001-T01", "ok")
	if err != nil {
		t.Fatalf("ApprovePlan #2: %v", err)
	}
	approved, err := eng.GetTask(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("GetTask after approve: %v", err)
	}
	if approved.SameFailureStreak != 0 || approved.LastFailureFingerprint != "" {
		t.Fatalf("ApprovePlan must clear rework fingerprint state, got streak=%d fp=%q", approved.SameFailureStreak, approved.LastFailureFingerprint)
	}
	if _, _, err := eng.StartExecution(ctx, "G001-T01", ap2.ApprovalID); err != nil {
		t.Fatalf("StartExecution #2: %v", err)
	}
	if _, _, err := eng.SubmitVerify(ctx, "G001-T01", "report.md", "done again"); err != nil {
		t.Fatalf("SubmitVerify #2: %v", err)
	}
	second, _, err := eng.RequestRework(ctx, "G001-T01", "PATCH.md", "TESTS FAILING at 11:11:11 line :66")
	if err != nil {
		t.Fatalf("second RequestRework: %v", err)
	}
	if second.Status != model.StatusRework || second.SameFailureStreak != 1 {
		t.Fatalf("approve must reset streak so next same rework is #1, got status=%s streak=%d", second.Status, second.SameFailureStreak)
	}
}

func TestResolveEscalationRetryClearsFailureFingerprint(t *testing.T) {
	_, eng := newEngine(t)
	ctx := context.Background()
	seedLinear(t, eng)
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "exec", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	submitSimplePlan(t, eng, "G001-T01")
	if _, _, err := eng.RejectPlan(ctx, "G001-T01", "missing tests"); err != nil {
		t.Fatalf("first RejectPlan: %v", err)
	}
	submitSimplePlan(t, eng, "G001-T01")
	escalated, _, err := eng.RejectPlan(ctx, "G001-T01", "missing tests")
	if err != nil {
		t.Fatalf("second RejectPlan: %v", err)
	}
	if escalated.Status != model.StatusEscalated {
		t.Fatalf("same fingerprint must escalate on second hit, got %s", escalated.Status)
	}
	retried, _, err := eng.ResolveEscalation(ctx, "G001-T01", model.EscalationRetry, "retry")
	if err != nil {
		t.Fatalf("ResolveEscalation retry: %v", err)
	}
	if retried.SameFailureStreak != 0 || retried.LastFailureFingerprint != "" {
		t.Fatalf("retry must clear fingerprint state, got streak=%d fp=%q", retried.SameFailureStreak, retried.LastFailureFingerprint)
	}
	if _, _, err := eng.ClaimTask(ctx, "G001-T01", "exec", "sess-2"); err != nil {
		t.Fatalf("ClaimTask after retry: %v", err)
	}
	submitSimplePlan(t, eng, "G001-T01")
	rejected, _, err := eng.RejectPlan(ctx, "G001-T01", "missing tests")
	if err != nil {
		t.Fatalf("RejectPlan after retry: %v", err)
	}
	if rejected.Status != model.StatusPlanRejected || rejected.SameFailureStreak != 1 {
		t.Fatalf("retry must reset streak so next failure is #1, got status=%s streak=%d", rejected.Status, rejected.SameFailureStreak)
	}
}
