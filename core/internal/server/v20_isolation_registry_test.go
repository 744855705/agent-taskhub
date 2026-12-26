package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// doWithHeaders 发起带自定义请求头的 HTTP 请求，用于跨架构师隔离测试。
func (h *harness) doWithHeaders(method, path, token string, headers map[string]string, body any) (int, map[string]any) {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("encode body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	request, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := h.http.Client().Do(request)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		h.t.Fatalf("read %s %s: %v", method, path, err)
	}
	parsed := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			h.t.Fatalf("%s %s returned non-JSON %q: %v", method, path, string(raw), err)
		}
	}
	return response.StatusCode, parsed
}

// createOwnedGroup 用指定架构师身份创建一个任务组并断言归属写回。
func (h *harness) createOwnedGroup(groupID, owner string, tasks []map[string]any) {
	h.t.Helper()
	payload := map[string]any{
		"group_id":    groupID,
		"repo_path":   h.repo,
		"base_commit": h.base,
		"title":       "Owned " + groupID,
		"tasks":       tasks,
	}
	code, body := h.doWithHeaders(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]string{
		architectHeader: owner,
	}, payload)
	if code != http.StatusCreated {
		h.t.Fatalf("create owned group %s: got %d (%v)", groupID, code, body)
	}
	group, _ := body["group"].(map[string]any)
	if group["owner_architect"] != owner {
		h.t.Fatalf("owner_architect = %v want %s", group["owner_architect"], owner)
	}
}

// TestV20ArchitectIsolationAcrossGroupAndTaskEndpoints 覆盖跨架构师 403 architect_mismatch、
// 列表强制作用域以及禁止修改 owner_architect。
func TestV20ArchitectIsolationAcrossGroupAndTaskEndpoints(t *testing.T) {
	h := newHarness(t)
	groupID := "GISO"
	taskID := groupID + "-T01"
	h.createOwnedGroup(groupID, "arch-alpha", []map[string]any{{
		"task_id":    taskID,
		"title":      "Owned Task",
		"task_dir":   ".tasks/" + groupID + "/" + taskID,
		"depends_on": []string{},
	}})

	// 同一请求头与请求体 owner 冲突必须 400 bad_request。
	conflict := map[string]any{
		"group_id":        "GOWN",
		"repo_path":       h.repo,
		"base_commit":     h.base,
		"title":           "Conflict",
		"owner_architect": "arch-alpha",
		"tasks": []map[string]any{{
			"task_id": "GOWN-T01", "title": "T", "task_dir": ".tasks/GOWN/GOWN-T01",
		}},
	}
	code, body := h.doWithHeaders(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]string{
		architectHeader: "arch-beta",
	}, conflict)
	if code != http.StatusBadRequest || body["error"] != "bad_request" {
		t.Fatalf("owner conflict: got %d %v want 400 bad_request", code, body)
	}

	// 架构师列表只返回自己的组；查询参数不能绕过调用方身份。
	code, body = h.doWithHeaders(http.MethodGet, "/api/v1/groups", testArchitectToken, map[string]string{
		architectHeader: "arch-alpha",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("arch-alpha list groups: got %d (%v)", code, body)
	}
	groups, _ := body["groups"].([]any)
	if len(groups) != 1 || groups[0].(map[string]any)["group_id"] != groupID {
		t.Fatalf("arch-alpha groups = %v want only %s", groups, groupID)
	}
	code, body = h.doWithHeaders(http.MethodGet, "/api/v1/groups?architect=arch-alpha", testArchitectToken, map[string]string{
		architectHeader: "arch-beta",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("arch-beta list groups with query: got %d (%v)", code, body)
	}
	if got, _ := body["groups"].([]any); len(got) != 0 {
		t.Fatalf("arch-beta must not see arch-alpha groups via query param: %v", got)
	}

	// 修改 owner_architect 没有任何入口：notes PATCH 携带该字段也必须拒绝且归属不变。
	code, _ = h.doWithHeaders(http.MethodPatch, "/api/v1/groups/"+groupID+"/notes", testArchitectToken, map[string]string{
		architectHeader: "arch-alpha",
	}, map[string]any{"notes": "updated", "owner_architect": "arch-beta"})
	if code != http.StatusBadRequest {
		t.Fatalf("owner_architect mutation must be rejected, got %d", code)
	}
	code, body = h.doWithHeaders(http.MethodGet, "/api/v1/groups/"+groupID, testArchitectToken, map[string]string{
		architectHeader: "arch-alpha",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("arch-alpha get group after notes: got %d (%v)", code, body)
	}
	if got := body["group"].(map[string]any)["owner_architect"]; got != "arch-alpha" {
		t.Fatalf("owner_architect changed to %v", got)
	}

	groupCases := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/groups/" + groupID, nil},
		{http.MethodGet, "/api/v1/groups/" + groupID + "/detail", nil},
		{http.MethodPatch, "/api/v1/groups/" + groupID + "/notes", map[string]any{"notes": "hijack"}},
		{http.MethodDelete, "/api/v1/groups/" + groupID, nil},
		{http.MethodPost, "/api/v1/groups/" + groupID + "/start", map[string]any{}},
		{http.MethodPost, "/api/v1/groups/" + groupID + "/tasks", map[string]any{
			"task_id": groupID + "-T99", "title": "hijack", "task_dir": ".tasks/hijack",
		}},
		{http.MethodPost, "/api/v1/groups/" + groupID + "/dispatch", map[string]any{}},
		{http.MethodGet, "/api/v1/events/group?group_id=" + groupID, nil},
	}
	taskCases := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/tasks/" + taskID, nil},
		{http.MethodGet, "/api/v1/tasks/" + taskID + "/detail", nil},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/approve-plan", map[string]any{"reason": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/reject-plan", map[string]any{"reason": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/request-rework", map[string]any{"patch_path": ".tasks/PATCH.md", "reason": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/approve-delivery", map[string]any{"summary": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/resolve-escalation", map[string]any{"action": "retry", "reason": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/hold", map[string]any{"reason": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/release", map[string]any{"reason": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/cancel", map[string]any{"reason": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/message", map[string]any{"message": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/nudge", map[string]any{"message": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/interrupt", map[string]any{"reason": "hijack"}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/wake", map[string]any{}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/dispatch", map[string]any{}},
		{http.MethodPost, "/api/v1/tasks/" + taskID + "/questions/Q-01/answer", map[string]any{"answer": "hijack"}},
	}
	for _, tc := range append(groupCases, taskCases...) {
		code, body := h.doWithHeaders(tc.method, tc.path, testArchitectToken, map[string]string{
			architectHeader: "arch-beta",
		}, tc.body)
		if code != http.StatusForbidden || body["error"] != "architect_mismatch" {
			t.Fatalf("%s %s: got %d %v want 403 architect_mismatch", tc.method, tc.path, code, body)
		}
	}
}

// TestV20ExecutorMultiConnectionOffline 覆盖同一 executor 多连接计数与最后一条断连才离线。
func TestV20ExecutorMultiConnectionOffline(t *testing.T) {
	h := newHarness(t)
	code, body := h.do(http.MethodPost, "/api/v1/executors/register", testExecutorToken, map[string]any{
		"executor_id":  "exec-multi",
		"display_name": "Exec Multi",
		"kind":         "dsh",
		"capabilities": map[string]any{
			"auto_session": true, "steer": true, "interrupt": true, "question_modal": true,
		},
	})
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("register executor: got %d %v", code, body)
	}
	stream1 := h.openStream(t, "/api/v1/events/launcher?executor_id=exec-multi", testExecutorToken)
	stream2 := h.openStream(t, "/api/v1/events/launcher?executor_id=exec-multi", testExecutorToken)
	h.waitLauncherCount("exec-multi", 2)
	if !h.executorOnline("exec-multi") {
		t.Fatal("executor should be online while two launcher streams are active")
	}

	_ = stream1.Body.Close()
	h.waitLauncherCount("exec-multi", 1)
	if !h.executorOnline("exec-multi") {
		t.Fatal("closing one connection must keep executor online while another stays active")
	}

	_ = stream2.Body.Close()
	h.waitLauncherCount("exec-multi", 0)
	deadline := time.Now().Add(2 * time.Second)
	for h.executorOnline("exec-multi") {
		if time.Now().After(deadline) {
			t.Fatal("last launcher connection close must mark executor offline")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// launcherTestEvent 是测试收集到的 SSE 帧。
type launcherTestEvent struct {
	name string
	data map[string]any
}

// launcherTestCollector 在后台读取一条 launcher SSE 流并缓存事件。
type launcherTestCollector struct {
	events chan launcherTestEvent
}

func (h *harness) openLauncherCollector(t *testing.T, path string) *launcherTestCollector {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, h.http.URL+path, nil)
	if err != nil {
		t.Fatalf("build launcher request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+testExecutorToken)
	request.Header.Set("Accept", "text/event-stream")
	response, err := (&http.Client{}).Do(request)
	if err != nil {
		t.Fatalf("open launcher stream %s: %v", path, err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		t.Fatalf("launcher stream %s returned %d", path, response.StatusCode)
	}
	collector := &launcherTestCollector{events: make(chan launcherTestEvent, 64)}
	go func() {
		defer close(collector.events)
		scanner := bufio.NewScanner(response.Body)
		eventName := ""
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				eventName = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				var data map[string]any
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &data); err == nil {
					collector.events <- launcherTestEvent{name: eventName, data: data}
				}
				eventName = ""
			}
		}
	}()
	t.Cleanup(func() { _ = response.Body.Close() })
	return collector
}

// readLauncherEvents 读取至少 want 条事件，并在 quiet 窗口内收集可能的多余事件。
func readLauncherEvents(t *testing.T, collector *launcherTestCollector, want int, quiet time.Duration) []launcherTestEvent {
	t.Helper()
	got := make([]launcherTestEvent, 0, want)
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for len(got) < want {
		select {
		case ev, ok := <-collector.events:
			if !ok {
				t.Fatalf("launcher stream closed before %d events (got %d)", want, len(got))
			}
			got = append(got, ev)
		case <-deadline.C:
			t.Fatalf("timed out waiting for %d launcher events, got %d: %v", want, len(got), got)
		}
	}
	if quiet > 0 {
		timer := time.NewTimer(quiet)
		defer timer.Stop()
		for {
			select {
			case ev, ok := <-collector.events:
				if !ok {
					return got
				}
				got = append(got, ev)
			case <-timer.C:
				return got
			}
		}
	}
	return got
}

func launcherTaskIDs(events []launcherTestEvent) []string {
	ids := make([]string, 0, len(events))
	for _, ev := range events {
		id, _ := ev.data["task_id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func requireLauncherSet(t *testing.T, got []launcherTestEvent, wantName string, wantIDs []string) {
	t.Helper()
	if len(got) != len(wantIDs) {
		t.Fatalf("launcher events = %v want %d events %v", launcherTaskIDs(got), len(wantIDs), wantIDs)
	}
	want := make(map[string]struct{}, len(wantIDs))
	for _, id := range wantIDs {
		want[id] = struct{}{}
	}
	for _, ev := range got {
		if ev.name != wantName {
			t.Fatalf("event name = %q want %q", ev.name, wantName)
		}
		taskID, _ := ev.data["task_id"].(string)
		if _, ok := want[taskID]; !ok {
			t.Fatalf("unexpected launcher event task_id = %q, want set %v", taskID, wantIDs)
		}
		delete(want, taskID)
	}
	if len(want) != 0 {
		t.Fatalf("missing launcher events for %v", want)
	}
}

// TestV20TargetedLauncherRoutingAndEmptyTargetCompat 覆盖定向不串推、空 target_executor
// 广播兼容以及 wake/cancel 定向路由。
func TestV20TargetedLauncherRoutingAndEmptyTargetCompat(t *testing.T) {
	h := newHarness(t)
	groupID := "GSSE"
	payload := map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              h.base,
		"title":                    "Targeted Routing",
		"default_model":            "test-model",
		"default_reasoning_effort": "high",
		"tasks": []map[string]any{
			{"task_id": groupID + "-T02", "title": "On ExecAlpha", "task_dir": ".tasks/" + groupID + "/T02", "target_executor": "exec-alpha"},
			{"task_id": groupID + "-T03", "title": "On ExecBeta", "task_dir": ".tasks/" + groupID + "/T03", "target_executor": "exec-beta"},
		},
	}
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, payload, http.StatusCreated)

	defaultCollector := h.openLauncherCollector(t, "/api/v1/events/launcher")
	alphaCollector := h.openLauncherCollector(t, "/api/v1/events/launcher?executor_id=exec-alpha")
	betaCollector := h.openLauncherCollector(t, "/api/v1/events/launcher?executor_id=exec-beta")

	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", testArchitectToken, map[string]any{}, http.StatusOK)

	// 兼容检查：DefaultLauncherRouter 对底层空 target_executor 仍支持广播。
	h.server.launcher.RouteLaunch(context.Background(), &model.Task{TaskID: groupID + "-T01"}, []byte(`{"task_id":"`+groupID+`-T01"}`))

	defaultEvents := readLauncherEvents(t, defaultCollector, 1, 250*time.Millisecond)
	requireLauncherSet(t, defaultEvents, "launch_session", []string{groupID + "-T01"})
	alphaEvents := readLauncherEvents(t, alphaCollector, 2, 250*time.Millisecond)
	requireLauncherSet(t, alphaEvents, "launch_session", []string{groupID + "-T01", groupID + "-T02"})
	betaEvents := readLauncherEvents(t, betaCollector, 2, 250*time.Millisecond)
	requireLauncherSet(t, betaEvents, "launch_session", []string{groupID + "-T01", groupID + "-T03"})

	// 绑定会话后测试 wake / cancel 也只投递给 target_executor。
	for _, id := range []string{groupID + "-T02", groupID + "-T03"} {
		h.mustDo(http.MethodPost, "/api/v1/tasks/"+id+"/session-bound", testExecutorToken, map[string]any{
			"session_id": "sess-" + id,
		}, http.StatusOK)
	}
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/dispatch", testArchitectToken, map[string]any{}, http.StatusOK)

	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T02/wake", testArchitectToken, map[string]any{}, http.StatusOK)
	wakeEvents := readLauncherEvents(t, alphaCollector, 1, 200*time.Millisecond)
	requireLauncherSet(t, wakeEvents, "wake_session", []string{groupID + "-T02"})
	requireLauncherSet(t, readLauncherEvents(t, betaCollector, 0, 200*time.Millisecond), "wake_session", nil)
	requireLauncherSet(t, readLauncherEvents(t, defaultCollector, 0, 200*time.Millisecond), "wake_session", nil)

	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T03/cancel", testArchitectToken, map[string]any{"reason": "test cancel"}, http.StatusOK)
	cancelEvents := readLauncherEvents(t, betaCollector, 1, 200*time.Millisecond)
	requireLauncherSet(t, cancelEvents, "cancel_session", []string{groupID + "-T03"})
	requireLauncherSet(t, readLauncherEvents(t, alphaCollector, 0, 200*time.Millisecond), "cancel_session", nil)
	requireLauncherSet(t, readLauncherEvents(t, defaultCollector, 0, 200*time.Millisecond), "cancel_session", nil)
}

// TestV20PendingActionsAggregatesAllActionTypes 覆盖 pending_actions 的六类待办聚合与作用域隔离。
func TestV20PendingActionsAggregatesAllActionTypes(t *testing.T) {
	h := newHarness(t)
	groupID := "GPA"
	owner := "arch-alpha"
	tasks := make([]map[string]any, 0, 6)
	for i := 1; i <= 4; i++ {
		id := fmtTaskID(groupID, i)
		tasks = append(tasks, map[string]any{
			"task_id": id, "title": "Task " + id, "task_dir": ".tasks/" + groupID + "/" + id,
		})
	}
	tasks = append(tasks,
		map[string]any{"task_id": groupID + "-T05", "title": "Escalated", "task_dir": ".tasks/" + groupID + "/T05", "max_rejects": 1},
		map[string]any{"task_id": groupID + "-T06", "title": "Held", "task_dir": ".tasks/" + groupID + "/T06", "manual_hold": true, "manual_hold_reason": "wait upstream"},
	)
	h.createOwnedGroup(groupID, owner, tasks)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", testArchitectToken, map[string]any{
		"executor":         "exec-alpha",
		"model":            "test-model",
		"reasoning_effort": "medium",
	}, http.StatusOK)

	plan := map[string]any{
		"files": []string{"README.md"}, "commands": []string{"true"},
		"summary": "plan", "rollback": "git restore README.md",
	}
	// T01 -> pending_approval
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T01/claim", testExecutorToken, map[string]any{
		"executor": "exec-alpha", "session_id": "sess-1",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T01/submit-plan", testExecutorToken, plan, http.StatusOK)

	// T02 -> pending_verify
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T02/claim", testExecutorToken, map[string]any{
		"executor": "exec-alpha", "session_id": "sess-2",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T02/submit-plan", testExecutorToken, plan, http.StatusOK)
	code, approval := h.doWithHeaders(http.MethodPost, "/api/v1/tasks/"+groupID+"-T02/approve-plan", testArchitectToken, map[string]string{
		architectHeader: owner,
	}, map[string]any{"reason": "ok"})
	if code != http.StatusOK {
		t.Fatalf("approve-plan T02: got %d %v", code, approval)
	}
	approvalID, _ := approval["approval_id"].(string)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T02/start-execution", testExecutorToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T02/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": ".tasks/" + groupID + "/T02/delivery_report.md",
		"summary":              "ready",
	}, http.StatusOK)

	// T03 -> executor_question（未答复）
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T03/questions", testExecutorToken, map[string]any{
		"source": "cli_ask", "question": "need answer",
	}, http.StatusCreated)

	// T04 -> stalled_emitted
	if _, _, err := h.server.engine.RecordSessionStalled(context.Background(), groupID+"-T04", "test stall", false); err != nil {
		t.Fatalf("record session stalled: %v", err)
	}

	// T05 -> escalated（max_rejects=1，第 2 次驳回熔断）
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T05/claim", testExecutorToken, map[string]any{
		"executor": "exec-alpha", "session_id": "sess-5",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T05/submit-plan", testExecutorToken, plan, http.StatusOK)
	code, rejected := h.doWithHeaders(http.MethodPost, "/api/v1/tasks/"+groupID+"-T05/reject-plan", testArchitectToken, map[string]string{
		architectHeader: owner,
	}, map[string]any{"reason": "needs work"})
	if code != http.StatusOK || rejected["status"] != "plan_rejected" {
		t.Fatalf("first reject T05: got %d %v", code, rejected)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+groupID+"-T05/submit-plan", testExecutorToken, plan, http.StatusOK)
	code, escalated := h.doWithHeaders(http.MethodPost, "/api/v1/tasks/"+groupID+"-T05/reject-plan", testArchitectToken, map[string]string{
		architectHeader: owner,
	}, map[string]any{"reason": "still bad"})
	if code != http.StatusOK || escalated["status"] != "escalated" {
		t.Fatalf("second reject T05: got %d %v", code, escalated)
	}

	// T06 通过 manual_hold=true 在执行组启动后保持 blocked，上游（无前置）已就绪。
	code, actionsPayload := h.doWithHeaders(http.MethodGet, "/api/v1/architect/pending-actions", testArchitectToken, map[string]string{
		architectHeader: owner,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("pending-actions: got %d %v", code, actionsPayload)
	}
	if actionsPayload["architect_id"] != owner {
		t.Fatalf("architect_id = %v want %s", actionsPayload["architect_id"], owner)
	}
	rawActions, _ := actionsPayload["actions"].([]any)
	seen := map[string]map[string]bool{}
	for _, raw := range rawActions {
		item, _ := raw.(map[string]any)
		taskID, _ := item["task_id"].(string)
		kind, _ := item["kind"].(string)
		if seen[taskID] == nil {
			seen[taskID] = map[string]bool{}
		}
		seen[taskID][kind] = true
	}
	want := map[string]string{
		groupID + "-T01": "pending_approval",
		groupID + "-T02": "pending_verify",
		groupID + "-T03": "executor_question",
		groupID + "-T04": "stalled_emitted",
		groupID + "-T05": "escalated",
		groupID + "-T06": "manual_hold",
	}
	for taskID, kind := range want {
		if !seen[taskID][kind] {
			t.Fatalf("pending-actions missing %s for %s: %v", kind, taskID, actionsPayload["actions"])
		}
	}
	if len(want) != 6 {
		t.Fatalf("test bug: expected 6 action types, got %d", len(want))
	}

	code, other := h.doWithHeaders(http.MethodGet, "/api/v1/architect/pending-actions", testArchitectToken, map[string]string{
		architectHeader: "arch-beta",
	}, nil)
	if code != http.StatusOK || other["architect_id"] != "arch-beta" {
		t.Fatalf("arch-beta pending-actions: got %d %v", code, other)
	}
	if got, _ := other["actions"].([]any); len(got) != 0 {
		t.Fatalf("arch-beta must not see arch-alpha pending actions: %v", got)
	}
}

// fmtTaskID 拼接组内标准任务 ID。
func fmtTaskID(groupID string, index int) string {
	return groupID + "-T0" + string(rune('0'+index))
}

// executorOnline 查询执行器是否出现在在线列表。
func (h *harness) executorOnline(executorID string) bool {
	h.t.Helper()
	code, payload := h.do(http.MethodGet, "/api/v1/executors?online=true", testArchitectToken, nil)
	if code != http.StatusOK {
		h.t.Fatalf("list online executors: got %d %v", code, payload)
	}
	list, _ := payload["executors"].([]any)
	for _, raw := range list {
		record, _ := raw.(map[string]any)
		if record["executor_id"] == executorID {
			return true
		}
	}
	return false
}

// waitLauncherCount 轮询内部订阅计数，等待路由状态稳定。
func (h *harness) waitLauncherCount(executorID string, want int) {
	h.t.Helper()
	router, ok := h.server.launcher.(*DefaultLauncherRouter)
	if !ok {
		h.t.Fatalf("unexpected launcher router type %T", h.server.launcher)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		router.mu.Lock()
		got := router.counts[executorID]
		router.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("launcher count for %s = %d want %d", executorID, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
