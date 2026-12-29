package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// sseReplay 把 sinceSeq 之后的历史事件按序补发给客户端，返回已推送到的最大 seq。
func (s *Server) sseReplay(w http.ResponseWriter, taskID, groupID string, sinceSeq int64) (int64, error) {
	events, err := s.engine.ListEventsSince(context.Background(), groupID, taskID, sinceSeq)
	if err != nil {
		return sinceSeq, err
	}
	last := sinceSeq
	for _, ev := range events {
		f, frameErr := s.frameForEvent(context.Background(), ev)
		if frameErr != nil {
			continue
		}
		if err := writeFrame(w, f); err != nil {
			return last, err
		}
		if ev.Seq > last {
			last = ev.Seq
		}
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	return last, nil
}

// handleTaskEvents 服务 GET /api/v1/events/task 与 GET /api/v1/tasks/{id}/events。
//
// 反竞态顺序：先登记订阅与观察者，再补发历史，最后进入实时循环；实时帧按 seq 去重，
// 因此「同一 since_seq 重复 watch」会立即命中历史事件并以 rc=0 退出。
func (s *Server) handleTaskEvents(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	if taskID == "" {
		taskID = strings.TrimSpace(r.PathValue("id"))
	}
	if taskID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "task_id is required")
		return
	}
	sinceSeq, ok := parseSinceSeq(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if _, err := s.engine.GetTask(ctx, taskID); err != nil {
		s.writeErr(w, err)
		return
	}
	sub := s.hub.subscribe("task:" + taskID)
	defer s.hub.unsubscribe("task:"+taskID, sub)
	observerID, err := s.registerObserver(ctx, taskID, r)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer s.detachObserver(context.Background(), taskID, observerID)

	s.streamEvents(w, r, "task:"+taskID, sub, func(context.Context) (int64, error) {
		return s.sseReplay(w, taskID, "", sinceSeq)
	})
}

// handleGroupEvents 服务 GET /api/v1/events/group（Architect watch-group 订阅整组）。
func (s *Server) handleGroupEvents(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.URL.Query().Get("group_id"))
	if groupID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "group_id is required")
		return
	}
	sinceSeq, ok := parseSinceSeq(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if _, err := s.engine.GetGroup(ctx, groupID); err != nil {
		s.writeErr(w, err)
		return
	}
	sub := s.hub.subscribe("group:" + groupID)
	defer s.hub.unsubscribe("group:"+groupID, sub)
	s.streamEvents(w, r, "group:"+groupID, sub, func(context.Context) (int64, error) {
		return s.sseReplay(w, "", groupID, sinceSeq)
	})
}

// handleUIEvents 服务 GET /api/v1/events/ui（本地看板实时刷新）。
func (s *Server) handleUIEvents(w http.ResponseWriter, r *http.Request) {
	sub := s.hub.subscribe(eventChannelUI)
	defer s.hub.unsubscribe(eventChannelUI, sub)
	s.streamEvents(w, r, eventChannelUI, sub, nil)
}

// handleLauncherEvents 服务 GET /api/v1/events/launcher（桥接插件订阅）。
//
// 断线重连后自动补推尚未建会话的 ready 任务，保证 DSH 重启期间的窗口不丢。
func (s *Server) handleLauncherEvents(w http.ResponseWriter, r *http.Request) {
	executorID := strings.TrimSpace(r.URL.Query().Get("executor_id"))
	subscription, err := s.launcher.Subscribe(r.Context(), executorID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if unsubErr := s.launcher.Unsubscribe(cleanupCtx, subscription); unsubErr != nil {
			s.logger.Printf("unsubscribe launcher %q: %v", executorID, unsubErr)
		}
	}()
	channel := eventChannelLauncher
	if executorID != "" {
		channel = launcherExecutorChannel(executorID)
	}
	s.streamEvents(w, r, channel, subscription.sub, func(ctx context.Context) (int64, error) {
		return s.replayPendingLaunches(ctx, w, executorID)
	})
}

// replayPendingLaunches 补推「仍处于 ready 但尚未绑定会话」的任务，并遵守 executor_id 过滤。
func (s *Server) replayPendingLaunches(ctx context.Context, w http.ResponseWriter, executorID string) (int64, error) {
	groups, err := s.engine.ListGroups(ctx, "")
	if err != nil {
		return 0, err
	}
	for _, group := range groups {
		if s.groupRecoveryBlocked(ctx, group.GroupID) != nil {
			// 任务组处于组级梯度恢复/全线暂停/额度暂停时，阻塞所有尚未开启任务的开窗补推。
			continue
		}
		tasks, err := s.engine.ListTasks(ctx, group.GroupID, string(model.StatusReady))
		if err != nil {
			return 0, err
		}
		for _, task := range tasks {
			if strings.TrimSpace(task.SessionID) != "" {
				continue
			}
			target := strings.TrimSpace(task.TargetExecutor)
			if executorID == "" {
				// 旧版默认广播通道只接收未指定目标的兼容任务。
				if target != "" {
					continue
				}
			} else if target != "" && target != executorID {
				// 定向执行器通道只接收自己的任务与空目标的兼容任务。
				continue
			}
			// gated 门控：只补推「已派发」的任务。未派发的 ready 任务必须继续等
			// 架构师显式 dispatch，否则一次重连就能绕过门控提前开窗。
			if group.DispatchMode != model.DispatchAuto && strings.TrimSpace(task.WorktreePath) == "" {
				continue
			}
			payload, err := s.launchPayload(&group, &task)
			if err != nil {
				continue
			}
			if err := writeFrame(w, frame{name: "launch_session", data: payload}); err != nil {
				return 0, err
			}
		}
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	return 0, nil
}

// handleEventHistory 以 JSON 返回历史事件，供 CLI watch 的反竞态预检使用。
func (s *Server) handleEventHistory(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	groupID := strings.TrimSpace(r.URL.Query().Get("group_id"))
	if taskID == "" && groupID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "task_id or group_id is required")
		return
	}
	if taskID != "" {
		if !s.checkTaskAccess(w, r, taskID) {
			return
		}
	} else if groupID != "" && !s.checkGroupAccess(w, r, groupID) {
		return
	}
	sinceSeq, ok := parseSinceSeq(w, r)
	if !ok {
		return
	}
	events, err := s.engine.ListEventsSince(r.Context(), groupID, taskID, sinceSeq)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	records := make([]eventData, 0, len(events))
	for _, ev := range events {
		records = append(records, s.eventRecord(r.Context(), ev))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "events": records})
}

// parseSinceSeq 解析 since_seq；非法值一律 400，避免静默按 0 处理造成重复消费。
func parseSinceSeq(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("since_seq"))
	if raw == "" {
		return 0, true
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "since_seq must be a non-negative integer")
		return 0, false
	}
	return value, true
}

// handleDeliveries 返回最近的出站投递台账（脱敏后仅含渠道与结果，不含凭据）。
func (s *Server) handleDeliveries(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	deliveries, err := s.store.ListDeliveries(r.Context(), limit)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if deliveries == nil {
		deliveries = make([]model.NotificationDelivery, 0)
	}
	writeJSON(w, http.StatusOK, deliveries)
}
