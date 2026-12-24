package dag_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// lastEvent 返回事件列表最后一条（按 seq 升序）。
func lastEvent(t *testing.T, eng *dag.Engine, taskID string) model.Event {
	t.Helper()
	events, err := eng.ListEventsSince(context.Background(), "", taskID, 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("ListEventsSince: %v len=%d", err, len(events))
	}
	return events[len(events)-1]
}

// TestUpdateRuntimeStateLifecycleAndExcerpt 校验运行态更新、摘要截断与状态字段语义。
func TestUpdateRuntimeStateLifecycleAndExcerpt(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G100", "G100-T01")
	defaultState, err := eng.GetRuntimeState(ctx, "G100-T01")
	if err != nil {
		t.Fatalf("GetRuntimeState default: %v", err)
	}
	if defaultState.TaskID != "G100-T01" || defaultState.RuntimeStatus != model.RuntimeUnknown {
		t.Fatalf("unreported task must return unknown default: %+v", defaultState)
	}
	if _, err := eng.GetRuntimeState(ctx, "G100-404"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing task must return ErrNotFound, got %v", err)
	}
	if _, _, err := eng.ClaimTask(ctx, "G100-T01", "dsh", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if _, err := eng.UpdateRuntimeState(ctx, "G100-T01", "sess-1", "bogus", "", "", ""); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("invalid runtime status must fail, got %v", err)
	}
	if _, err := eng.UpdateRuntimeState(ctx, "G100-T01", "sess-other", model.RuntimeRunning, "", "", ""); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("session mismatch must fail, got %v", err)
	}
	if _, err := eng.UpdateRuntimeState(ctx, "G100-404", "", model.RuntimeRunning, "", "", ""); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing task update must return ErrNotFound, got %v", err)
	}
	longExcerpt := strings.Repeat("中", 400)
	running, err := eng.UpdateRuntimeState(ctx, "G100-T01", "sess-1", model.RuntimeRunning, "", longExcerpt, "")
	if err != nil {
		t.Fatalf("update running: %v", err)
	}
	if len(running.LastAssistantExcerpt) > 600 || !utf8.ValidString(running.LastAssistantExcerpt) {
		t.Fatalf("excerpt must be valid UTF-8 and <=600 bytes, len=%d", len(running.LastAssistantExcerpt))
	}
	if !strings.HasPrefix(running.LastAssistantExcerpt, "中") {
		t.Fatalf("excerpt must keep rune boundary content: %q", running.LastAssistantExcerpt[:6])
	}
	if running.LastHeartbeatAt == "" || running.UpdatedAt == "" || running.IdleSince != "" {
		t.Fatalf("running state timestamps wrong: %+v", running)
	}
	if last := lastEvent(t, eng, "G100-T01"); last.EventType != "session_state_updated" || last.ActorRole != "executor" {
		t.Fatalf("expected session_state_updated event, got %+v", last)
	}
	idle, err := eng.UpdateRuntimeState(ctx, "G100-T01", "sess-1", model.RuntimeIdle, "", "stopped", "")
	if err != nil || idle.IdleSince == "" {
		t.Fatalf("idle must set idle_since: %+v err=%v", idle, err)
	}
	idleSince := idle.IdleSince
	errState, err := eng.UpdateRuntimeState(ctx, "G100-T01", "sess-1", model.RuntimeError, "", "stopped", "boom")
	if err != nil || errState.IdleSince != idleSince {
		t.Fatalf("error must preserve existing idle_since: %+v err=%v", errState, err)
	}
	if errState.LastError != "boom" {
		t.Fatalf("last_error must be stored: %+v", errState)
	}
	if _, _, err := eng.RecordNudge(ctx, "G100-T01", "nudge", true); err != nil {
		t.Fatalf("RecordNudge: %v", err)
	}
	if _, _, err := eng.RecordSessionStalled(ctx, "G100-T01", "stalled", false); err != nil {
		t.Fatalf("RecordSessionStalled: %v", err)
	}
	waiting, err := eng.UpdateRuntimeState(ctx, "G100-T01", "sess-1", model.RuntimeWaitingQuestion, "question", "q", "")
	if err != nil {
		t.Fatalf("update waiting_question: %v", err)
	}
	if waiting.IdleSince != "" || waiting.StalledEmitted || waiting.PendingInput != "question" {
		t.Fatalf("waiting_question must clear idle_since/stalled_emitted and keep pending_input: %+v", waiting)
	}
}

// TestRecordNudgeAndStallAuditEvents 校验抽动/停摆原语的计数、事件载荷与断开标记。
func TestRecordNudgeAndStallAuditEvents(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G101", "G101-T01")
	if _, _, err := eng.ClaimTask(ctx, "G101-T01", "dsh", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if _, err := eng.UpdateRuntimeState(ctx, "G101-T01", "sess-1", model.RuntimeIdle, "", "Stopped at planning", "boom"); err != nil {
		t.Fatalf("UpdateRuntimeState: %v", err)
	}
	state, seq, err := eng.RecordNudge(ctx, "G101-T01", "please submit-plan", true)
	if err != nil {
		t.Fatalf("RecordNudge: %v", err)
	}
	if state.NudgeCount != 1 || state.LastNudgedAt == "" || seq <= 0 {
		t.Fatalf("first nudge state wrong: %+v seq=%d", state, seq)
	}
	events, _ := eng.ListEventsSince(ctx, "", "G101-T01", 0)
	nudgeEvent := events[len(events)-1]
	if nudgeEvent.EventType != "session_nudged" || nudgeEvent.ActorRole != "system" {
		t.Fatalf("expected system session_nudged event, got %+v", nudgeEvent)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(nudgeEvent.PayloadJSON), &payload); err != nil {
		t.Fatalf("decode nudge payload: %v", err)
	}
	if payload["message"] != "please submit-plan" || payload["nudge_count"] != "1" || payload["automatic"] != "true" {
		t.Fatalf("nudge payload mismatch: %v", payload)
	}
	manual, seq2, err := eng.RecordNudge(ctx, "G101-T01", "manual nudge", false)
	if err != nil || manual.NudgeCount != 2 || seq2 <= seq {
		t.Fatalf("manual nudge wrong: %+v seq=%d err=%v", manual, seq2, err)
	}
	if last := lastEvent(t, eng, "G101-T01"); last.ActorRole != "architect" {
		t.Fatalf("manual nudge event must be architect: %+v", last)
	}
	if _, _, err := eng.RecordNudge(ctx, "G101-T01", "   ", true); !errors.Is(err, model.ErrInvalidTransition) {
		t.Fatalf("empty nudge message must fail, got %v", err)
	}
	if _, _, err := eng.RecordNudge(ctx, "G101-404", "x", true); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing task nudge must return ErrNotFound, got %v", err)
	}
	stalled, seq3, err := eng.RecordSessionStalled(ctx, "G101-T01", "max nudges reached", false)
	if err != nil {
		t.Fatalf("RecordSessionStalled: %v", err)
	}
	if !stalled.StalledEmitted || stalled.RuntimeStatus != model.RuntimeIdle || seq3 <= seq2 {
		t.Fatalf("stall state wrong: %+v seq=%d", stalled, seq3)
	}
	stallEvent := lastEvent(t, eng, "G101-T01")
	if stallEvent.EventType != "session_stalled" || stallEvent.ActorRole != "system" {
		t.Fatalf("expected session_stalled event, got %+v", stallEvent)
	}
	payload = nil
	if err := json.Unmarshal([]byte(stallEvent.PayloadJSON), &payload); err != nil {
		t.Fatalf("decode stall payload: %v", err)
	}
	if payload["runtime_status"] != model.RuntimeIdle || payload["last_assistant_excerpt"] != "Stopped at planning" ||
		payload["last_error"] != "boom" || payload["nudge_count"] != "2" || payload["reason"] != "max nudges reached" {
		t.Fatalf("stall payload mismatch: %v", payload)
	}
	disconnected, _, err := eng.RecordSessionStalled(ctx, "G101-T01", "heartbeat timeout", true)
	if err != nil || disconnected.RuntimeStatus != model.RuntimeDisconnected || !disconnected.StalledEmitted {
		t.Fatalf("disconnected stall wrong: %+v err=%v", disconnected, err)
	}
	if last := lastEvent(t, eng, "G101-T01"); last.EventType != "session_stalled" {
		t.Fatalf("disconnected stall must emit event: %+v", last)
	}
}

// TestForwardTransitionsResetRuntimeProgress 校验六个正向推进事务内自动清零抽动计数与状态现场。
func TestForwardTransitionsResetRuntimeProgress(t *testing.T) {
	ctx := context.Background()
	eng := seedGroupWithTask(t, "G102", "G102-T01")
	primeRuntime := func(sessionID string) {
		t.Helper()
		if _, err := eng.UpdateRuntimeState(ctx, "G102-T01", sessionID, model.RuntimeIdle, "", "stopped", ""); err != nil {
			t.Fatalf("prime runtime: %v", err)
		}
		if _, _, err := eng.RecordNudge(ctx, "G102-T01", "n1", true); err != nil {
			t.Fatalf("prime nudge: %v", err)
		}
		if _, _, err := eng.RecordSessionStalled(ctx, "G102-T01", "prime stall", false); err != nil {
			t.Fatalf("prime stall: %v", err)
		}
	}
	assertReset := func(label string) {
		t.Helper()
		state, err := eng.GetRuntimeState(ctx, "G102-T01")
		if err != nil {
			t.Fatalf("%s: GetRuntimeState: %v", label, err)
		}
		if state.NudgeCount != 0 || state.StalledEmitted || state.IdleSince != "" {
			t.Fatalf("%s must reset nudge_count/stalled_emitted/idle_since: %+v", label, state)
		}
	}
	primeRuntime("")
	if _, _, err := eng.ClaimTask(ctx, "G102-T01", "dsh", "sess-1"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	assertReset("ClaimTask")
	primeRuntime("sess-1")
	if _, _, err := eng.SubmitPlan(ctx, "G102-T01", model.PlanSubmission{Files: []string{"a.go"}, Commands: []string{"true"}, Summary: "s", Rollback: "git restore"}); err != nil {
		t.Fatalf("SubmitPlan: %v", err)
	}
	assertReset("SubmitPlan")
	approval, _, err := eng.ApprovePlan(ctx, "G102-T01", "ok")
	if err != nil {
		t.Fatalf("ApprovePlan: %v", err)
	}
	primeRuntime("sess-1")
	if _, _, err := eng.StartExecution(ctx, "G102-T01", approval.ApprovalID); err != nil {
		t.Fatalf("StartExecution: %v", err)
	}
	assertReset("StartExecution")
	primeRuntime("sess-1")
	if _, _, err := eng.SubmitVerify(ctx, "G102-T01", ".tasks/G102/delivery_report.md", "done"); err != nil {
		t.Fatalf("SubmitVerify: %v", err)
	}
	assertReset("SubmitVerify")
	primeRuntime("sess-1")
	if _, _, err := eng.RecordArchitectMessage(ctx, "G102-T01", "please continue", "auto", nil); err != nil {
		t.Fatalf("RecordArchitectMessage: %v", err)
	}
	assertReset("RecordArchitectMessage")
}
