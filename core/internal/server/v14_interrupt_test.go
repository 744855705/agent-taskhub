package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// readSSEEventUntil reads SSE frames from a persistent scanner until an event with wantName arrives.
func readSSEEventUntil(t *testing.T, scanner *bufio.Scanner, wantName string, timeout time.Duration) map[string]any {
	t.Helper()
	type result struct {
		payload map[string]any
		err     error
	}
	ch := make(chan result, 1)
	go func() {
		var eventName string
		var dataLines []string
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if eventName == wantName && len(dataLines) > 0 {
					var obj map[string]any
					if err := json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &obj); err != nil {
						ch <- result{err: err}
						return
					}
					ch <- result{payload: obj}
					return
				}
				eventName = ""
				dataLines = nil
				continue
			}
			if strings.HasPrefix(line, "event:") {
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		ch <- result{err: scanner.Err()}
	}()
	select {
	case res := <-ch:
		if res.err != nil || res.payload == nil {
			t.Fatalf("SSE %s failed: err=%v payload=%v", wantName, res.err, res.payload)
		}
		return res.payload
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for SSE event %q", wantName)
		return nil
	}
}

func openLauncherStream(t *testing.T, h *harness) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, h.http.URL+"/api/v1/events/launcher?executor_id=dsh", nil)
	if err != nil {
		t.Fatalf("new launcher req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testExecutorToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open launcher stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("launcher status = %d", resp.StatusCode)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// TestInterruptVsSteerAndCancelSession verifies:
// 1. ordinary message sends wake_session without interrupt;
// 2. message with interrupt=true validates mode/session and sends wake_session with interrupt=true;
// 3. nudge with interrupt=true sends wake_session with interrupt=true;
// 4. POST /interrupt emits cancel_session (remove_managed=false) and forbids executor token;
// 5. POST /cancel emits cancel_session (remove_managed=true) so cancelling a task stops the live session.
func TestInterruptVsSteerAndCancelSession(t *testing.T) {
	h := newHarness(t)
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":                 "G261226-001",
		"repo_path":                h.repo,
		"base_commit":              h.base,
		"title":                    "Interrupt And Cancel",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{
			{"task_id": "G261226-001-T01", "title": "Deadlock Recovery", "task_dir": ".tasks/G261226-001/T01"},
		},
	}, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/G261226-001/start", testArchitectToken, map[string]any{}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261226-001-T01/claim", testExecutorToken, map[string]any{
		"executor":   "test-exec",
		"session_id": "sess-live-1",
	}, http.StatusOK)

	// Reject interrupt + mode=watch (cannot interrupt via watch-only channel).
	if code, _ := h.do(http.MethodPost, "/api/v1/tasks/G261226-001-T01/message", testArchitectToken, map[string]any{
		"message":   "invalid combo",
		"mode":      "watch",
		"interrupt": true,
	}); code != http.StatusBadRequest {
		t.Fatalf("interrupt+watch must return 400, got %d", code)
	}

	// Executor is forbidden from calling /interrupt.
	if code, _ := h.do(http.MethodPost, "/api/v1/tasks/G261226-001-T01/interrupt", testExecutorToken, map[string]any{
		"reason": "unauthorized",
	}); code != http.StatusForbidden {
		t.Fatalf("executor /interrupt must return 403, got %d", code)
	}

	stream := openLauncherStream(t, h)
	scanner := bufio.NewScanner(stream.Body)
	time.Sleep(40 * time.Millisecond)

	// 1. Ordinary steer message (interrupt=false).
	body := h.mustDo(http.MethodPost, "/api/v1/tasks/G261226-001-T01/message", testArchitectToken, map[string]any{
		"message": "普通插话：调整参数",
	}, http.StatusOK)
	if body["interrupt"] != false {
		t.Fatalf("ordinary message interrupt = %v, want false", body["interrupt"])
	}
	wake1 := readSSEEventUntil(t, scanner, "wake_session", 3*time.Second)
	if wake1["interrupt"] == true {
		t.Fatalf("ordinary message must not set interrupt=true: %v", wake1)
	}
	if wake1["prompt_mode"] != "steer" {
		t.Fatalf("ordinary message must set prompt_mode=steer: %v", wake1)
	}

	// 2. Force-interrupt message (interrupt=true).
	body = h.mustDo(http.MethodPost, "/api/v1/tasks/G261226-001-T01/message", testArchitectToken, map[string]any{
		"message":   "检测到死锁，立刻中止并切换单线程",
		"interrupt": true,
	}, http.StatusOK)
	if body["interrupt"] != true || body["delivery_channel"] != "session" {
		t.Fatalf("interrupt message response wrong: %v", body)
	}
	wake2 := readSSEEventUntil(t, scanner, "wake_session", 3*time.Second)
	if wake2["interrupt"] != true {
		t.Fatalf("interrupt message must broadcast wake_session with interrupt=true: %v", wake2)
	}
	if !strings.Contains(wake2["message"].(string), "强制打断指示") {
		t.Fatalf("interrupt message should carry force-interrupt prefix: %v", wake2["message"])
	}

	// 3. Force-interrupt nudge.
	body = h.mustDo(http.MethodPost, "/api/v1/tasks/G261226-001-T01/nudge", testArchitectToken, map[string]any{
		"message":   "强停并继续",
		"interrupt": true,
	}, http.StatusOK)
	if body["interrupt"] != true {
		t.Fatalf("interrupt nudge response wrong: %v", body)
	}
	wake3 := readSSEEventUntil(t, scanner, "wake_session", 3*time.Second)
	if wake3["interrupt"] != true {
		t.Fatalf("interrupt nudge must broadcast wake_session with interrupt=true: %v", wake3)
	}

	// 4. Standalone POST /interrupt emits cancel_session with remove_managed=false.
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261226-001-T01/interrupt", testArchitectToken, map[string]any{
		"reason": "卡死急停",
	}, http.StatusOK)
	cancel1 := readSSEEventUntil(t, scanner, "cancel_session", 3*time.Second)
	if cancel1["session_id"] != "sess-live-1" || cancel1["remove_managed"] != false {
		t.Fatalf("unexpected standalone cancel_session payload: %v", cancel1)
	}

	// 5. POST /cancel automatically emits cancel_session with remove_managed=true.
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261226-001-T01/cancel", testArchitectToken, map[string]any{
		"reason": "终止失控任务",
	}, http.StatusOK)
	cancel2 := readSSEEventUntil(t, scanner, "cancel_session", 3*time.Second)
	if cancel2["session_id"] != "sess-live-1" || cancel2["remove_managed"] != true {
		t.Fatalf("task cancel must emit cancel_session with remove_managed=true: %v", cancel2)
	}
}

// TestWatchdogDetectsRunningDeadlock verifies that identical keep-alive running heartbeats
// do not mask a deadlocked tool call: once runningStallTimeout elapses without progress or
// excerpt change, watchdog emits session_stalled once.
func TestWatchdogDetectsRunningDeadlock(t *testing.T) {
	srv := newWatchdogTestServer(t, Options{
		WatchdogTick:         25 * time.Millisecond,
		IdleGrace:            5 * time.Second,
		NudgeCooldown:        5 * time.Second,
		BridgeSilenceTimeout: 5 * time.Second,
		RunningStallTimeout:  120 * time.Millisecond,
	})
	taskID := seedWatchdogTask(t, srv, "G261226-002")
	ctx := context.Background()

	// Initial running state.
	initial, err := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", "running", "", "开始执行编译命令...", "")
	if err != nil {
		t.Fatalf("initial UpdateRuntimeState: %v", err)
	}
	initialUpdatedAt := initial.UpdatedAt

	// Identical keep-alive heartbeats must NOT bump UpdatedAt.
	for i := 0; i < 4; i++ {
		time.Sleep(45 * time.Millisecond)
		hb, hbErr := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", "running", "", "开始执行编译命令...", "")
		if hbErr != nil {
			t.Fatalf("heartbeat %d: %v", i, hbErr)
		}
		if hb.UpdatedAt != initialUpdatedAt {
			t.Fatalf("identical running heartbeat overwrote UpdatedAt: got %q want %q", hb.UpdatedAt, initialUpdatedAt)
		}
	}

	// Wait for watchdog sweep to emit session_stalled.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, stErr := srv.engine.GetRuntimeState(ctx, taskID)
		if stErr == nil && st.StalledEmitted {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("expected watchdog to emit session_stalled for deadlocked running turn")
}

// TestDisconnectedStallRecoversOnProgressAndRestartGrace verifies two real-world recovery cases:
// 1. After a task is marked disconnected + stalled_emitted, forward activity (progress/message)
//    must restore runtime_status=running, clear stalled_emitted, AND refresh last_heartbeat_at so
//    watchdog does not re-stamp disconnected on the very next sweep;
// 2. A pre-boot last_heartbeat_at older than s.started must be measured from s.started (restart grace),
//    not immediately flagged disconnected 5s after daemon boot.
func TestDisconnectedStallRecoversOnProgressAndRestartGrace(t *testing.T) {
	srv := newWatchdogTestServer(t, Options{
		WatchdogTick:         20 * time.Millisecond,
		IdleGrace:            5 * time.Second,
		NudgeCooldown:        5 * time.Second,
		BridgeSilenceTimeout: 120 * time.Millisecond,
		RunningStallTimeout:  5 * time.Second,
	})
	taskID := seedWatchdogTask(t, srv, "G261226-003")
	ctx := context.Background()

	// Seed an old pre-downtime heartbeat and force disconnected + stalled_emitted.
	if _, err := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", "running", "", "working", ""); err != nil {
		t.Fatalf("UpdateRuntimeState: %v", err)
	}
	if _, _, err := srv.engine.RecordSessionStalled(ctx, taskID, "old downtime disconnect", true); err != nil {
		t.Fatalf("RecordSessionStalled: %v", err)
	}
	// Backdate last_heartbeat_at to 1 hour ago (before daemon started).
	oldStamp := time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339)
	st, err := srv.engine.GetRuntimeState(ctx, taskID)
	if err != nil {
		t.Fatalf("GetRuntimeState: %v", err)
	}
	st.LastHeartbeatAt = oldStamp
	if err := srv.store.UpsertRuntimeState(ctx, *st); err != nil {
		t.Fatalf("UpsertRuntimeState backdate: %v", err)
	}

	// Forward task progress must recover disconnected+stalled back to running and refresh heartbeat.
	if _, err := srv.engine.RecordProgress(ctx, taskID, "executor", "恢复执行中"); err != nil {
		t.Fatalf("RecordProgress: %v", err)
	}
	recovered, err := srv.engine.GetRuntimeState(ctx, taskID)
	if err != nil {
		t.Fatalf("GetRuntimeState recovered: %v", err)
	}
	if recovered.RuntimeStatus != "running" || recovered.StalledEmitted || recovered.LastHeartbeatAt == oldStamp {
		t.Fatalf("forward progress must clear disconnected/stalled and refresh heartbeat: %+v", recovered)
	}

	// Verify watchdog does NOT immediately re-stamp disconnected on the next sweeps (< BridgeSilenceTimeout).
	time.Sleep(60 * time.Millisecond)
	stillHealthy, err := srv.engine.GetRuntimeState(ctx, taskID)
	if err != nil {
		t.Fatalf("GetRuntimeState stillHealthy: %v", err)
	}
	if stillHealthy.RuntimeStatus != "running" || stillHealthy.StalledEmitted {
		t.Fatalf("watchdog falsely re-stalled recovered task: %+v", stillHealthy)
	}

	// Restart grace: start a fresh server with a pre-boot (1h old) last_heartbeat_at;
	// watchdog must measure silence from s.started, NOT immediately stall on the first sweep.
	srv2 := newWatchdogTestServer(t, Options{
		WatchdogTick:         20 * time.Millisecond,
		IdleGrace:            5 * time.Second,
		NudgeCooldown:        5 * time.Second,
		BridgeSilenceTimeout: 180 * time.Millisecond,
		RunningStallTimeout:  5 * time.Second,
	})
	taskID2 := seedWatchdogTask(t, srv2, "G261226-004")
	if _, err := srv2.engine.UpdateRuntimeState(ctx, taskID2, "sess-wd", "running", "", "pre-boot", ""); err != nil {
		t.Fatalf("srv2 UpdateRuntimeState: %v", err)
	}
	st2, err := srv2.engine.GetRuntimeState(ctx, taskID2)
	if err != nil {
		t.Fatalf("srv2 GetRuntimeState: %v", err)
	}
	st2.LastHeartbeatAt = oldStamp
	if err := srv2.store.UpsertRuntimeState(ctx, *st2); err != nil {
		t.Fatalf("srv2 UpsertRuntimeState old heartbeat: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	afterRestartCheck, err := srv2.engine.GetRuntimeState(ctx, taskID2)
	if err != nil {
		t.Fatalf("srv2 GetRuntimeState afterRestartCheck: %v", err)
	}
	if afterRestartCheck.StalledEmitted || afterRestartCheck.RuntimeStatus == "disconnected" {
		t.Fatalf("restart grace violated: pre-boot heartbeat falsely stalled immediately: %+v", afterRestartCheck)
	}
}
