package server

import (
	"bufio"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// createGroupWithMode 注册一个双任务组（T02 依赖 T01）并指定派发模式，返回首任务 ID。
func (h *harness) createGroupWithMode(groupID, dispatchMode string) string {
	h.t.Helper()
	taskID := groupID + "-T01"
	payload := map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              h.base,
		"title":                    "Test Group",
		"dispatch_mode":            dispatchMode,
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{
			{
				"task_id":    taskID,
				"title":      "One",
				"task_dir":   ".tasks/" + groupID + "/" + taskID,
				"depends_on": []string{},
			},
			{
				"task_id":    groupID + "-T02",
				"title":      "Two",
				"task_dir":   ".tasks/" + groupID + "/" + groupID + "-T02",
				"depends_on": []string{taskID},
			},
		},
	}
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, payload, http.StatusCreated)
	return taskID
}

// finishTask 把任务一路推到 pending_verify（认领 → 计划 → 批准 → 施工 → 交验）。
func (h *harness) finishTask(groupID, taskID, sessionID string) {
	h.t.Helper()
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", testExecutorToken, map[string]any{
		"executor":   "tester",
		"session_id": sessionID,
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-plan", testExecutorToken, map[string]any{
		"files":    []string{"README.md"},
		"commands": []string{"true"},
		"summary":  "edit readme",
		"rollback": "git restore README.md",
	}, http.StatusOK)
	approvalID := h.approvePlan(taskID)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/start-execution", testExecutorToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)
	snapshot := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID, testExecutorToken, nil, http.StatusOK)
	worktree, _ := snapshot["worktree_path"].(string)
	if worktree == "" {
		h.t.Fatalf("task %s has no worktree: %v", taskID, snapshot)
	}
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte("from "+taskID+"\n"), 0o644); err != nil {
		h.t.Fatalf("write worktree file: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(h.repo, ".tasks", groupID, taskID), 0o755); err != nil {
		h.t.Fatalf("create task dir: %v", err)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": ".tasks/" + groupID + "/" + taskID + "/delivery_report.md",
		"summary":              "ready for merge",
	}, http.StatusOK)
}

// TestGatedDispatchDefersDownstreamLaunch 覆盖契约模块 1.4：gated 组在下游解锁后
// 既不建 worktree 也不广播 launch_session，必须由显式 dispatch 才开门。
func TestGatedDispatchDefersDownstreamLaunch(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroupWithMode("G010", "gated")
	downstream := "G010-T02"

	h.mustDo(http.MethodPost, "/api/v1/groups/G010/start", testArchitectToken, nil, http.StatusOK)
	h.finishTask("G010", taskID, "sess-gated")

	stream := h.openStream(t, "/api/v1/events/launcher?executor_id=dsh", testExecutorToken)
	result := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery", testArchitectToken, map[string]any{
		"summary": "PASS",
	}, http.StatusOK)

	awaiting, _ := result["awaiting_dispatch"].([]any)
	if len(awaiting) != 1 || awaiting[0] != downstream {
		t.Fatalf("gated delivery must report awaiting_dispatch=[%s], got %v", downstream, result)
	}
	snapshot := h.mustDo(http.MethodGet, "/api/v1/tasks/"+downstream, testExecutorToken, nil, http.StatusOK)
	if snapshot["status"] != string(model.StatusReady) {
		t.Fatalf("downstream should be ready, got %v", snapshot["status"])
	}
	if path, _ := snapshot["worktree_path"].(string); path != "" {
		t.Fatalf("gated mode must not create a downstream worktree, got %q", path)
	}
	assertNoEventWithin(t, stream, "launch_session", 400*time.Millisecond)
}

// TestGatedReplaySkipsUndispatchedReady 覆盖契约模块 1.5：桥接插件重连补推时，
// 未派发的 ready 任务绝不补推 launch_session，否则一次重连就能绕过门控提前开窗。
func TestGatedReplaySkipsUndispatchedReady(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroupWithMode("G011", "gated")
	downstream := "G011-T02"

	h.mustDo(http.MethodPost, "/api/v1/groups/G011/start", testArchitectToken, nil, http.StatusOK)
	h.finishTask("G011", taskID, "sess-replay")
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery", testArchitectToken, map[string]any{
		"summary": "PASS",
	}, http.StatusOK)

	// 重连 launcher：T01 已 done、T02 未派发，补推里不应出现任何 launch_session。
	stream := h.openStream(t, "/api/v1/events/launcher?executor_id=dsh", testExecutorToken)
	assertNoEventWithin(t, stream, "launch_session", 500*time.Millisecond)
	snapshot := h.mustDo(http.MethodGet, "/api/v1/tasks/"+downstream, testExecutorToken, nil, http.StatusOK)
	if path, _ := snapshot["worktree_path"].(string); path != "" {
		t.Fatalf("replay must not create a worktree for %s", downstream)
	}
	if snapshot["status"] != string(model.StatusReady) {
		t.Fatalf("downstream should stay ready while awaiting dispatch, got %v", snapshot["status"])
	}
}

// TestDispatchChainsEffectiveBaseCommit 覆盖契约模块 1.3：显式派发必须把集成枝
// 当前 HEAD 记为 effective_base_commit，并在响应与任务快照里都能读到。
func TestDispatchChainsEffectiveBaseCommit(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroupWithMode("G012", "gated")
	downstream := "G012-T02"

	h.mustDo(http.MethodPost, "/api/v1/groups/G012/start", testArchitectToken, nil, http.StatusOK)
	h.finishTask("G012", taskID, "sess-chain")
	delivery := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery", testArchitectToken, map[string]any{
		"summary": "PASS",
	}, http.StatusOK)
	mergeSHA, _ := delivery["commit"].(string)
	if mergeSHA == "" {
		t.Fatalf("delivery should report the merge commit: %v", delivery)
	}

	dispatched := h.mustDo(http.MethodPost, "/api/v1/groups/G012/dispatch", testArchitectToken, map[string]any{}, http.StatusOK)
	if head, _ := dispatched["effective_base_commit"].(string); head != mergeSHA {
		t.Fatalf("dispatch should chain to %s, got %v", mergeSHA, dispatched["effective_base_commit"])
	}
	snapshot := h.mustDo(http.MethodGet, "/api/v1/tasks/"+downstream, testExecutorToken, nil, http.StatusOK)
	if snapshot["effective_base_commit"] != mergeSHA {
		t.Fatalf("task effective_base_commit should be %s, got %v", mergeSHA, snapshot["effective_base_commit"])
	}
	path, _ := snapshot["worktree_path"].(string)
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Fatalf("dispatch should create the worktree at %q: %v", path, err)
	}
}

// TestDispatchSingleTaskRequiresReady 覆盖契约模块 1.3：单任务派发只接受 ready，其余 409。
func TestDispatchSingleTaskRequiresReady(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroupWithMode("G013", "gated")
	downstream := "G013-T02"

	h.mustDo(http.MethodPost, "/api/v1/groups/G013/start", testArchitectToken, nil, http.StatusOK)
	// 下游此刻仍是 blocked：必须 409，且不得留下 worktree。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+downstream+"/dispatch", testArchitectToken, nil, http.StatusConflict)
	snapshot := h.mustDo(http.MethodGet, "/api/v1/tasks/"+downstream, testExecutorToken, nil, http.StatusOK)
	if path, _ := snapshot["worktree_path"].(string); path != "" {
		t.Fatalf("rejected dispatch must not create a worktree, got %q", path)
	}
	// 首任务处于 ready，单任务派发应成功。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/dispatch", testArchitectToken, nil, http.StatusOK)
}

// TestAddTaskAndDispatchForbiddenForExecutor 覆盖安全红线：执行器对追加任务与
// 派发端点必须严格 403，且被拒时不留下任何任务行。
func TestAddTaskAndDispatchForbiddenForExecutor(t *testing.T) {
	h := newHarness(t)
	h.createGroup("G014")

	for _, path := range []string{"/api/v1/groups/G014/tasks", "/api/v1/groups/G014/dispatch"} {
		h.mustDo(http.MethodPost, path, testExecutorToken, map[string]any{
			"task_id":  "G014-T99",
			"title":    "spoof",
			"task_dir": ".tasks/G014/G014-T99",
		}, http.StatusForbidden)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/G014-T01/dispatch", testExecutorToken, nil, http.StatusForbidden)
	h.mustDo(http.MethodGet, "/api/v1/tasks/G014-T99", testExecutorToken, nil, http.StatusNotFound)
}

// TestAddTaskLandingStatus 覆盖契约模块 1.2：gated 下追加任务只落库、不建树、不广播。
func TestAddTaskLandingStatus(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G015")
	h.mustDo(http.MethodPost, "/api/v1/groups/G015/start", testArchitectToken, nil, http.StatusOK)

	stream := h.openStream(t, "/api/v1/events/launcher?executor_id=dsh", testExecutorToken)
	created := h.mustDo(http.MethodPost, "/api/v1/groups/G015/tasks", testArchitectToken, map[string]any{
		"task_id":    "G015-T02",
		"title":      "appended",
		"task_dir":   ".tasks/G015/G015-T02",
		"depends_on": []string{taskID},
	}, http.StatusCreated)
	if created["status"] != string(model.StatusBlocked) {
		t.Fatalf("appended task with unfinished dependency must be blocked: %v", created)
	}
	// 重连 launcher 会补推「已派发」的 G015-T01（这是预期行为），
	// 但追加出来的 G015-T02 绝不能被补推——它尚未派发。
	for _, frame := range drainFrames(t, stream, 500*time.Millisecond) {
		if strings.Contains(frame, "G015-T02") {
			t.Fatalf("add-task must not broadcast a launch_session for the new task: %s", frame)
		}
	}
}

// drainFrames 在窗口期内读完所有 SSE 帧并返回「event␟data」形式的原始文本，
// 供测试断言「某个任务没有被补推」这类否定命题（不断言完全无帧）。
func drainFrames(t *testing.T, response *http.Response, window time.Duration) []string {
	t.Helper()
	type frame struct {
		raw string
	}
	frames := make(chan frame, 64)
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(response.Body)
		event := ""
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				frames <- frame{raw: event + "\u241f" + strings.TrimPrefix(line, "data: ")}
				event = ""
			}
		}
	}()
	out := make([]string, 0, 8)
	deadline := time.After(window)
	for {
		select {
		case received, ok := <-frames:
			if !ok {
				return out
			}
			if strings.HasPrefix(received.raw, "launch_session") {
				out = append(out, received.raw)
			}
		case <-deadline:
			return out
		}
	}
}

// TestAutoModeStillLaunchesDownstream 覆盖契约模块 1.4 的另一分支：auto 组在下游
// 解锁时沿用 v1.0 的自动开窗行为，且基线记为该次合并的 commit。
func TestAutoModeStillLaunchesDownstream(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroupWithMode("G016", "auto")
	downstream := "G016-T02"

	h.mustDo(http.MethodPost, "/api/v1/groups/G016/start", testArchitectToken, nil, http.StatusOK)
	h.finishTask("G016", taskID, "sess-auto")
	delivery := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery", testArchitectToken, map[string]any{
		"summary": "PASS",
	}, http.StatusOK)
	if _, exists := delivery["awaiting_dispatch"]; exists {
		t.Fatalf("auto mode must not defer dispatch: %v", delivery)
	}
	snapshot := h.mustDo(http.MethodGet, "/api/v1/tasks/"+downstream, testExecutorToken, nil, http.StatusOK)
	if path, _ := snapshot["worktree_path"].(string); path == "" {
		t.Fatalf("auto mode should auto-create the downstream worktree: %v", snapshot)
	}
	if snapshot["effective_base_commit"] != delivery["commit"] {
		t.Fatalf("auto dispatch should chain to %v, got %v", delivery["commit"], snapshot["effective_base_commit"])
	}
}
