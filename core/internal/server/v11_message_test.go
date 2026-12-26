package server

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// prepareMessageTask 把任务推进到 in_progress 并返回任务 ID 与当前事件 seq。
func (h *harness) prepareMessageTask(groupID, sessionID string) (string, int64) {
	h.t.Helper()
	taskID := h.createGroup(groupID)
	h.claimAndPlan(groupID, taskID, sessionID)
	approvalID := h.approvePlan(taskID)
	payload := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/start-execution", testExecutorToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)
	seq, _ := payload["seq"].(float64)
	return taskID, int64(seq)
}

// TestArchitectMessageSessionInjection 覆盖契约模块 2：mode=session 必须向 launcher
// 广播带原文的 wake_session，且正文包含授权边界提醒与已批准文件清单。
func TestArchitectMessageSessionInjection(t *testing.T) {
	h := newHarness(t)
	taskID, _ := h.prepareMessageTask("G020", "sess-inject")

	stream := h.openStream(t, "/api/v1/events/launcher?executor_id=dsh", testExecutorToken)
	result := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/message", testArchitectToken, map[string]any{
		"message":   "请顺手处理 ISS-01 并更新报告",
		"mode":      "session",
		"issue_ids": []string{"ISS-01"},
	}, http.StatusOK)
	if result["delivery_channel"] != deliveryChannelSession {
		t.Fatalf("mode=session should report session delivery, got %v", result["delivery_channel"])
	}
	data := waitForEvent(t, stream, "wake_session", 5*time.Second)
	if !strings.Contains(data, "sess-inject") {
		t.Fatalf("wake_session should target the bound session: %s", data)
	}
	if !strings.Contains(data, "请顺手处理 ISS-01 并更新报告") {
		t.Fatalf("wake_session must carry the verbatim architect message: %s", data)
	}
	if !strings.Contains(data, "submit-plan") || !strings.Contains(data, "README.md") {
		t.Fatalf("delivered text must state the approved scope boundary: %s", data)
	}
	if !strings.Contains(data, "ISS-01") {
		t.Fatalf("delivered text must echo the related issue ids: %s", data)
	}
}

// TestArchitectMessageAutoPrefersWatch 覆盖契约模块 2：有活跃 watch 观察者时，
// mode=auto 走 task:<id> 事件通道，且事件状态恒为 architect_message。
func TestArchitectMessageAutoPrefersWatch(t *testing.T) {
	h := newHarness(t)
	taskID, seq := h.prepareMessageTask("G021", "sess-watch")

	stream := h.openStream(t, "/api/v1/tasks/"+taskID+"/events?since_seq="+strconv.FormatInt(seq, 10), testExecutorToken)
	h.server.hub.addWatcher(taskID)
	defer h.server.hub.removeWatcher(taskID)

	result := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/message", testArchitectToken, map[string]any{
		"message": "补充验证空输入场景",
	}, http.StatusOK)
	if result["delivery_channel"] != deliveryChannelWatch {
		t.Fatalf("auto with an active watcher should deliver via watch, got %v", result["delivery_channel"])
	}
	data := waitForEvent(t, stream, "architect_message", 5*time.Second)
	if !strings.Contains(data, "architect_message") {
		t.Fatalf("architect_message event status must stay architect_message: %s", data)
	}
	if !strings.Contains(data, "补充验证空输入场景") {
		t.Fatalf("event payload must carry the message: %s", data)
	}
}

// TestArchitectMessageAutoFallsBackToSession 覆盖契约模块 2：没有观察者但已绑定会话时，
// mode=auto 直接唤醒会话。
func TestArchitectMessageAutoFallsBackToSession(t *testing.T) {
	h := newHarness(t)
	taskID, _ := h.prepareMessageTask("G022", "sess-auto")

	stream := h.openStream(t, "/api/v1/events/launcher?executor_id=dsh", testExecutorToken)
	result := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/message", testArchitectToken, map[string]any{
		"message": "无观察者时直推会话",
	}, http.StatusOK)
	if result["delivery_channel"] != deliveryChannelSession {
		t.Fatalf("auto without a watcher should fall back to session, got %v", result["delivery_channel"])
	}
	if data := waitForEvent(t, stream, "wake_session", 5*time.Second); !strings.Contains(data, "无观察者时直推会话") {
		t.Fatalf("wake_session must carry the message: %s", data)
	}
}

// TestArchitectMessageRejectsBadInput 覆盖契约模块 2 的错误语义：403 / 400 / 409。
func TestArchitectMessageRejectsBadInput(t *testing.T) {
	h := newHarness(t)
	taskID, _ := h.prepareMessageTask("G023", "sess-bad")

	// 执行器发消息必须严格 403。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/message", testExecutorToken, map[string]any{
		"message": "spoof",
	}, http.StatusForbidden)
	// 空消息 400（含只有空白的消息）。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/message", testArchitectToken, map[string]any{
		"message": "   ",
	}, http.StatusBadRequest)
	// 非法 mode 400。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/message", testArchitectToken, map[string]any{
		"message": "hi",
		"mode":    "broadcast",
	}, http.StatusBadRequest)
	// 未绑定会话时 mode=session 必须 409。
	other := h.createGroup("G024")
	h.mustDo(http.MethodPost, "/api/v1/groups/G024/start", testArchitectToken, nil, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+other+"/message", testArchitectToken, map[string]any{
		"message": "hi",
		"mode":    "session",
	}, http.StatusConflict)
}

// TestArchitectMessageWatchOnly 覆盖契约模块 2：mode=watch 只走 task SSE，
// 既不写 wake_session 也不改动任务状态。
func TestArchitectMessageWatchOnly(t *testing.T) {
	h := newHarness(t)
	taskID, _ := h.prepareMessageTask("G025", "sess-watchonly")

	launcher := h.openStream(t, "/api/v1/events/launcher?executor_id=dsh", testExecutorToken)
	result := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/message", testArchitectToken, map[string]any{
		"message": "仅事件通道",
		"mode":    "watch",
	}, http.StatusOK)
	if result["delivery_channel"] != deliveryChannelWatch {
		t.Fatalf("mode=watch should report watch delivery, got %v", result["delivery_channel"])
	}
	assertNoEventWithin(t, launcher, "wake_session", 400*time.Millisecond)

	// 消息落库为审计事件：任务快照的 last_seq 与消息响应一致，状态不变。
	snapshot := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID, testExecutorToken, nil, http.StatusOK)
	if messageSeq, _ := result["seq"].(float64); int64(messageSeq) != int64(snapshot["last_seq"].(float64)) {
		t.Fatalf("message seq should match task last_seq: %v vs %v", result["seq"], snapshot["last_seq"])
	}
	if snapshot["status"] != string(model.StatusInProgress) {
		t.Fatalf("architect message must not change the task status, got %v", snapshot["status"])
	}
}

// TestArchitectMessageRejectsCancelledTask 覆盖契约：已终止任务不再接受新指示。
func TestArchitectMessageRejectsCancelledTask(t *testing.T) {
	h := newHarness(t)
	taskID, _ := h.prepareMessageTask("G026", "sess-cancel")
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/cancel", testArchitectToken, map[string]any{
		"reason": "stop",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/message", testArchitectToken, map[string]any{
		"message": "还在吗",
	}, http.StatusConflict)
	if status := h.taskStatus(taskID); status != model.StatusCancelled {
		t.Fatalf("rejected message must not change the task status, got %s", status)
	}
}
