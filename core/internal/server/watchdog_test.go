package server

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// newWatchdogTestServer 用极短看门狗节拍构造隔离服务；Cleanup 保证 goroutine 干净退出。
func newWatchdogTestServer(t *testing.T, opts Options) *Server {
	t.Helper()
	if opts.HomeDir == "" {
		opts.HomeDir = t.TempDir()
	}
	if opts.ArchitectToken == "" {
		opts.ArchitectToken = testArchitectToken
	}
	if opts.ExecutorToken == "" {
		opts.ExecutorToken = testExecutorToken
	}
	opts.Addr = "127.0.0.1:0"
	opts.Version = "test"
	if opts.Logger == nil {
		opts.Logger = log.New(io.Discard, "", 0)
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := srv.Close(); closeErr != nil {
			t.Logf("close watchdog server: %v", closeErr)
		}
	})
	return srv
}

// seedWatchdogTask 建一个已认领（planning、绑定 sess-wd）的任务。
func seedWatchdogTask(t *testing.T, srv *Server, groupID string) string {
	t.Helper()
	ctx := context.Background()
	taskID := groupID + "-T01"
	if _, _, err := srv.engine.CreateGroup(ctx, dag.CreateGroupInput{
		GroupID: groupID, RepoPath: t.TempDir(), BaseCommit: "c386d8b", Title: "watchdog",
		Tasks: []dag.CreateTaskInput{{TaskID: taskID, Title: "One", TaskDir: ".tasks/" + groupID + "/" + taskID}},
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := srv.engine.StartGroup(ctx, groupID); err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	if _, _, err := srv.engine.ClaimTask(ctx, taskID, "dsh", "sess-wd"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	return taskID
}

// pollRuntimeState 轮询运行态直到条件满足或超时；禁止裸 sleep 赌后台调度。
func pollRuntimeState(t *testing.T, srv *Server, taskID string, timeout time.Duration, cond func(*model.TaskRuntimeState) bool) *model.TaskRuntimeState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		state, err := srv.engine.GetRuntimeState(context.Background(), taskID)
		if err != nil {
			t.Fatalf("GetRuntimeState: %v", err)
		}
		if cond(state) {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("runtime state condition not met within %s: %+v", timeout, state)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// assertNoLauncherFrameDuring 在观察窗口内断言 launcher 通道零帧且状态不被抽动。
func assertNoLauncherFrameDuring(t *testing.T, srv *Server, sub *subscriber, taskID string, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		select {
		case f, ok := <-sub.frames:
			if ok {
				t.Fatalf("unexpected launcher frame %s during guard window: %s", f.name, f.data)
			}
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	state, err := srv.engine.GetRuntimeState(context.Background(), taskID)
	if err != nil {
		t.Fatalf("GetRuntimeState: %v", err)
	}
	if state.NudgeCount != 0 || state.StalledEmitted {
		t.Fatalf("guard window must not nudge or stall: %+v", state)
	}
}

// drainLauncherFrames 非阻塞取走当前已入队的 launcher 帧。
func drainLauncherFrames(sub *subscriber) []frame {
	frames := []frame{}
	for {
		select {
		case f, ok := <-sub.frames:
			if !ok {
				return frames
			}
			frames = append(frames, f)
		default:
			return frames
		}
	}
}

// TestWatchdogZeroNudgeWhileRunningAndWaitingQuestion 覆盖 AC5：running / waiting_question 零误抽。
func TestWatchdogZeroNudgeWhileRunningAndWaitingQuestion(t *testing.T) {
	srv := newWatchdogTestServer(t, Options{
		WatchdogTick: 5 * time.Millisecond, IdleGrace: 25 * time.Millisecond,
		NudgeCooldown: 25 * time.Millisecond, MaxAutoNudges: 2, BridgeSilenceTimeout: 10 * time.Minute,
	})
	taskID := seedWatchdogTask(t, srv, "G200")
	sub := srv.hub.subscribe(eventChannelLauncher)
	defer srv.hub.unsubscribe(eventChannelLauncher, sub)
	ctx := context.Background()
	if _, err := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", model.RuntimeRunning, "", "reading many files...", ""); err != nil {
		t.Fatalf("report running: %v", err)
	}
	assertNoLauncherFrameDuring(t, srv, sub, taskID, 140*time.Millisecond)
	if _, err := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", model.RuntimeWaitingQuestion, "question", "waiting", ""); err != nil {
		t.Fatalf("report waiting_question: %v", err)
	}
	assertNoLauncherFrameDuring(t, srv, sub, taskID, 140*time.Millisecond)
}

// waitLauncherFrame 等待一帧满足条件的 launcher 事件（避免轮询状态与发布帧竞态）。
func waitLauncherFrame(t *testing.T, sub *subscriber, timeout time.Duration, cond func(frame) bool) frame {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-sub.frames:
			if !ok {
				t.Fatal("launcher subscriber closed while waiting for frame")
			}
			if cond(f) {
				return f
			}
		case <-timer.C:
			t.Fatal("timed out waiting for matching launcher frame")
		}
	}
}

// TestWatchdogZeroNudgeWithActiveWatchAndObserver 覆盖 AC5：活跃 watch/observer 存在时零误抽，摘除后恢复。
func TestWatchdogZeroNudgeWithActiveWatchAndObserver(t *testing.T) {
	srv := newWatchdogTestServer(t, Options{
		WatchdogTick: 5 * time.Millisecond, IdleGrace: 20 * time.Millisecond,
		NudgeCooldown: 20 * time.Millisecond, MaxAutoNudges: 2, BridgeSilenceTimeout: 10 * time.Minute,
	})
	taskID := seedWatchdogTask(t, srv, "G201")
	sub := srv.hub.subscribe(eventChannelLauncher)
	defer srv.hub.unsubscribe(eventChannelLauncher, sub)
	ctx := context.Background()
	if _, err := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", model.RuntimeIdle, "", "stopped", ""); err != nil {
		t.Fatalf("report idle: %v", err)
	}
	srv.hub.addWatcher(taskID)
	assertNoLauncherFrameDuring(t, srv, sub, taskID, 140*time.Millisecond)
	srv.hub.removeWatcher(taskID)

	observer := model.Observer{
		ObserverID: "obs-v12", TaskID: taskID, Kind: "watch", PID: os.Getpid(),
		Status: model.ObserverActive, ConnectedAt: model.Now(), LastHeartbeat: model.Now(),
	}
	if err := srv.store.UpsertObserver(ctx, observer); err != nil {
		t.Fatalf("UpsertObserver: %v", err)
	}
	assertNoLauncherFrameDuring(t, srv, sub, taskID, 140*time.Millisecond)
	if err := srv.store.DetachObserver(ctx, observer.ObserverID); err != nil {
		t.Fatalf("DetachObserver: %v", err)
	}
	frame := waitLauncherFrame(t, sub, time.Second, func(f frame) bool {
		if f.name != "wake_session" {
			return false
		}
		var payload map[string]any
		if err := json.Unmarshal(f.data, &payload); err != nil {
			return false
		}
		if payload["session_id"] != "sess-wd" {
			return false
		}
		msg, _ := payload["message"].(string)
		return strings.Contains(msg, "submit-plan")
	})
	var payload map[string]any
	if err := json.Unmarshal(frame.data, &payload); err != nil {
		t.Fatalf("decode wake_session: %v", err)
	}
	state, err := srv.engine.GetRuntimeState(ctx, taskID)
	if err != nil || state.NudgeCount < 1 {
		t.Fatalf("watch removal should allow watchdog auto nudge: %+v err=%v", state, err)
	}
}

// TestWatchdogIdleAutoNudgeThenStalledNoThird 覆盖 AC5：idle 自动抽动 <=2 次后熔断 session_stalled 且不再抽第 3 次。
func TestWatchdogIdleAutoNudgeThenStalledNoThird(t *testing.T) {
	srv := newWatchdogTestServer(t, Options{
		WatchdogTick: 5 * time.Millisecond, IdleGrace: 20 * time.Millisecond,
		NudgeCooldown: 20 * time.Millisecond, MaxAutoNudges: 2, BridgeSilenceTimeout: 10 * time.Minute,
	})
	taskID := seedWatchdogTask(t, srv, "G202")
	sub := srv.hub.subscribe(eventChannelLauncher)
	defer srv.hub.unsubscribe(eventChannelLauncher, sub)
	ctx := context.Background()
	if _, err := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", model.RuntimeIdle, "", "Stopped without submit-plan.", ""); err != nil {
		t.Fatalf("report idle: %v", err)
	}
	state := pollRuntimeState(t, srv, taskID, 2*time.Second, func(st *model.TaskRuntimeState) bool {
		return st.NudgeCount == 2 && st.StalledEmitted
	})
	if state.RuntimeStatus != model.RuntimeIdle {
		t.Fatalf("stall must keep idle runtime_status: %+v", state)
	}
	frames := drainLauncherFrames(sub)
	wakeCount := 0
	for _, f := range frames {
		if f.name == "wake_session" {
			wakeCount++
		}
	}
	if wakeCount != 2 {
		t.Fatalf("expected exactly 2 wake_session auto nudges, got %d", wakeCount)
	}
	deadline := time.Now().Add(140 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, f := range drainLauncherFrames(sub) {
			if f.name == "wake_session" {
				t.Fatalf("must not send a 3rd nudge after stalled: %s", f.data)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	after, err := srv.engine.GetRuntimeState(ctx, taskID)
	if err != nil {
		t.Fatalf("GetRuntimeState after stall: %v", err)
	}
	if after.NudgeCount != 2 || !after.StalledEmitted {
		t.Fatalf("bounded auto nudges must stop at 2: %+v", after)
	}
	events, err := srv.engine.ListEventsSince(ctx, "", taskID, 0)
	if err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	nudges, stalls := 0, 0
	for _, ev := range events {
		switch ev.EventType {
		case "session_nudged":
			nudges++
			var payload map[string]any
			if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
				t.Fatalf("decode session_nudged: %v", err)
			}
			if payload["automatic"] != "true" {
				t.Fatalf("watchdog nudge must be automatic=true: %v", payload)
			}
		case "session_stalled":
			stalls++
			var payload map[string]any
			if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
				t.Fatalf("decode session_stalled: %v", err)
			}
			if payload["nudge_count"] != "2" || payload["reason"] == "" {
				t.Fatalf("session_stalled payload must carry count/reason: %v", payload)
			}
			if excerpt, _ := payload["last_assistant_excerpt"].(string); !strings.Contains(excerpt, "Stopped") {
				t.Fatalf("session_stalled payload must carry excerpt: %v", payload)
			}
		}
	}
	if nudges != 2 || stalls != 1 {
		t.Fatalf("expected 2 nudge events and 1 stall event, got nudges=%d stalls=%d", nudges, stalls)
	}
}

// TestWatchdogForwardTransitionResetsNudgeCount 覆盖 AC5：状态推进后 nudge_count 清零。
func TestWatchdogForwardTransitionResetsNudgeCount(t *testing.T) {
	srv := newWatchdogTestServer(t, Options{
		WatchdogTick: 5 * time.Millisecond, IdleGrace: 15 * time.Millisecond,
		NudgeCooldown: 500 * time.Millisecond, MaxAutoNudges: 2, BridgeSilenceTimeout: 10 * time.Minute,
	})
	taskID := seedWatchdogTask(t, srv, "G203")
	ctx := context.Background()
	if _, err := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", model.RuntimeIdle, "", "stopped", ""); err != nil {
		t.Fatalf("report idle: %v", err)
	}
	before := pollRuntimeState(t, srv, taskID, time.Second, func(st *model.TaskRuntimeState) bool { return st.NudgeCount == 1 })
	if before.StalledEmitted {
		t.Fatalf("must not stall after first nudge: %+v", before)
	}
	if _, _, err := srv.engine.SubmitPlan(ctx, taskID, model.PlanSubmission{
		Files: []string{"README.md"}, Commands: []string{"true"}, Summary: "s", Rollback: "git restore",
	}); err != nil {
		t.Fatalf("SubmitPlan: %v", err)
	}
	after, err := srv.engine.GetRuntimeState(ctx, taskID)
	if err != nil {
		t.Fatalf("GetRuntimeState: %v", err)
	}
	if after.NudgeCount != 0 || after.StalledEmitted || after.IdleSince != "" {
		t.Fatalf("forward transition must reset runtime progress: %+v", after)
	}
}

// TestWatchdogBridgeSilenceMarksDisconnectedWithoutRollback 覆盖 AC5：心跳超时标 disconnected 且不回滚任务/文件。
func TestWatchdogBridgeSilenceMarksDisconnectedWithoutRollback(t *testing.T) {
	srv := newWatchdogTestServer(t, Options{
		WatchdogTick: 5 * time.Millisecond, IdleGrace: 5 * time.Second,
		NudgeCooldown: 5 * time.Second, MaxAutoNudges: 2, BridgeSilenceTimeout: 30 * time.Millisecond,
	})
	taskID := seedWatchdogTask(t, srv, "G204")
	ctx := context.Background()
	worktree := t.TempDir()
	sentinel := filepath.Join(worktree, "README.md")
	if err := os.WriteFile(sentinel, []byte("keep me\n"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	if err := srv.engine.SetTaskWorktree(ctx, taskID, "taskhub/G204/G204-T01", worktree); err != nil {
		t.Fatalf("SetTaskWorktree: %v", err)
	}
	if _, err := srv.engine.UpdateRuntimeState(ctx, taskID, "sess-wd", model.RuntimeRunning, "", "still working", ""); err != nil {
		t.Fatalf("report running: %v", err)
	}
	state := pollRuntimeState(t, srv, taskID, time.Second, func(st *model.TaskRuntimeState) bool {
		return st.StalledEmitted && st.RuntimeStatus == model.RuntimeDisconnected
	})
	if state.NudgeCount != 0 {
		t.Fatalf("bridge silence path must not nudge: %+v", state)
	}
	task, err := srv.engine.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.Status != model.StatusPlanning {
		t.Fatalf("watchdog must never roll back task status: %s", task.Status)
	}
	raw, err := os.ReadFile(sentinel)
	if err != nil || string(raw) != "keep me\n" {
		t.Fatalf("watchdog must never roll back worktree files: %q err=%v", string(raw), err)
	}
	events, err := srv.engine.ListEventsSince(ctx, "", taskID, 0)
	if err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	found := false
	for _, ev := range events {
		if ev.EventType != "session_stalled" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
			t.Fatalf("decode session_stalled: %v", err)
		}
		if payload["runtime_status"] == model.RuntimeDisconnected {
			found = true
			if reason, _ := payload["reason"].(string); !strings.Contains(reason, "心跳") {
				t.Fatalf("disconnected reason must mention heartbeat: %v", payload)
			}
		}
	}
	if !found {
		t.Fatalf("expected session_stalled event with disconnected status: %+v", events)
	}
}

// TestServerCloseStopsWatchdogAndIsIdempotent 覆盖硬护栏：Close 取消并等待看门狗 goroutine，零泄漏。
func TestServerCloseStopsWatchdogAndIsIdempotent(t *testing.T) {
	srv := newWatchdogTestServer(t, Options{
		WatchdogTick: 5 * time.Millisecond, IdleGrace: 10 * time.Millisecond,
		NudgeCooldown: 10 * time.Millisecond, MaxAutoNudges: 2, BridgeSilenceTimeout: 10 * time.Minute,
	})
	taskID := seedWatchdogTask(t, srv, "G205")
	if _, err := srv.engine.UpdateRuntimeState(context.Background(), taskID, "sess-wd", model.RuntimeIdle, "", "stopped", ""); err != nil {
		t.Fatalf("report idle: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := srv.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	select {
	case <-srv.watchdogDone:
	default:
		t.Fatal("watchdog goroutine must be stopped before Close returns")
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close must be idempotent: %v", err)
	}
}
