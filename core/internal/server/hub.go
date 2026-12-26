package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	subscriberBuffer  = 512
	observerKindWatch = "watch"

	// eventTypeArchitectMessage 是架构师自由消息的审计事件类型；它不改任务状态，
	// 但必须能单独唤醒执行端会话，因此在这里与其它事件常量并列声明。
	eventTypeArchitectMessage = "architect_message"
)

// frame 是推给单个订阅者的一帧 SSE：event 名 + 已序列化的 data。
type frame struct {
	name string
	data []byte
	seq  int64
}

// subscriber 是单个 SSE 连接的写缓冲。
type subscriber struct {
	frames chan frame
}

// hub 是进程内事件总线：按主题（task:/group:/launcher/ui）扇出，并记录事件水位与观察者计数。
type hub struct {
	mu       sync.Mutex
	channels map[string]map[*subscriber]struct{}
	watchers map[string]int
	lastSeq  int64
}

func newHub() *hub {
	return &hub{
		channels: make(map[string]map[*subscriber]struct{}),
		watchers: make(map[string]int),
	}
}

// subscribe 注册一个订阅者；帧缓冲满时由 publish 侧丢弃而不是阻塞写事务。
func (h *hub) subscribe(channel string) *subscriber {
	sub := &subscriber{frames: make(chan frame, subscriberBuffer)}
	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.channels[channel]
	if !ok {
		set = make(map[*subscriber]struct{})
		h.channels[channel] = set
	}
	set[sub] = struct{}{}
	return sub
}

// unsubscribe 注销订阅者并关闭其缓冲（只由该连接自己的 handler 消费，关闭安全）。
func (h *hub) unsubscribe(channel string, sub *subscriber) {
	if sub == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.channels[channel]
	if !ok {
		return
	}
	if _, exists := set[sub]; !exists {
		return
	}
	delete(set, sub)
	if len(set) == 0 {
		delete(h.channels, channel)
	}
	close(sub.frames)
}

// publish 向一个主题投递一帧；订阅者缓冲已满时丢弃该帧（客户端可通过 seq 续传补齐）。
func (h *hub) publish(channel string, f frame) {
	h.mu.Lock()
	set := h.channels[channel]
	subs := make([]*subscriber, 0, len(set))
	for sub := range set {
		subs = append(subs, sub)
	}
	h.mu.Unlock()
	for _, sub := range subs {
		select {
		case sub.frames <- f:
		default:
		}
	}
}

// publishChannels 把同一帧投递到多个主题（去重后逐个发）。
func (h *hub) publishChannels(channels []string, f frame) {
	seen := make(map[string]struct{}, len(channels))
	for _, ch := range channels {
		if _, dup := seen[ch]; dup {
			continue
		}
		seen[ch] = struct{}{}
		h.publish(ch, f)
	}
}

// addWatcher / removeWatcher 维护「本进程内活跃 watch 订阅」的计数。
func (h *hub) addWatcher(taskID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.watchers[taskID]++
}

func (h *hub) removeWatcher(taskID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watchers[taskID] <= 1 {
		delete(h.watchers, taskID)
		return
	}
	h.watchers[taskID]--
}

func (h *hub) watcherCount(taskID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.watchers[taskID]
}

// eventData 是推给客户端的事件信封（task / group / ui 三个主题共用）。
type eventData struct {
	Seq                int64           `json:"seq"`
	GroupID            string          `json:"group_id"`
	TaskID             string          `json:"task_id"`
	EventType          string          `json:"event_type"`
	Status             string          `json:"status"`
	TaskStatus         string          `json:"task_status,omitempty"`
	ActorRole          string          `json:"actor_role"`
	CreatedAt          string          `json:"created_at"`
	Payload            json.RawMessage `json:"payload"`
	ApprovalID         string          `json:"approval_id"`
	PatchPath          string          `json:"patch_path"`
	DeliveryReportPath string          `json:"delivery_report_path,omitempty"`
	PlanRev            int             `json:"plan_rev,omitempty"`
	Reason             string          `json:"reason"`
	SessionID          string          `json:"session_id,omitempty"`
	Message            string          `json:"message,omitempty"`
	IssueIDs           []string        `json:"issue_ids,omitempty"`
	QuestionID         string          `json:"question_id,omitempty"`
	AnswerText         string          `json:"answer_text,omitempty"`
	AnswersJSON        string          `json:"answers_json,omitempty"`
}

// eventStatus 把事件类型映射成它造成的任务状态，watch 与看板都以此为准。
func eventStatus(eventType string) string {
	switch eventType {
	case "group_created":
		return "staged"
	case "group_started":
		return "running"
	case "group_done":
		return "group_done"
	case "group_abandoned":
		return "abandoned"
	case "task_claimed":
		return "planning"
	case "task_unlocked":
		return "ready"
	case "plan_submitted":
		return "pending_approval"
	case "plan_approved":
		return "approved"
	case "plan_rejected":
		return "plan_rejected"
	case "execution_started":
		return "in_progress"
	case "verify_submitted":
		return "pending_verify"
	case "rework_requested":
		return "rework"
	case "merge_started":
		return "merging"
	case "merge_reverted":
		return "pending_verify"
	case "task_done":
		return "done"
	case "task_escalated":
		return "escalated"
	case "task_cancelled":
		return "cancelled"
	case eventTypeArchitectMessage:
		// 与事件类型同名：watch 命中后必须原样输出 architect_message，
		// 不得被任务当前状态覆盖（消息本身不产生状态跃迁）。
		return eventTypeArchitectMessage
	case "executor_question":
		return "executor_question"
	case "question_answered":
		return "question_answered"
	case "session_stalled":
		return "session_stalled"
	case "session_nudged":
		return "session_nudged"
	}
	return ""
}

// wakeStatuses 是「兜底唤醒」关心的裁决态：进入这些状态时必须确保原会话被叫醒。
// 注意：task_cancelled 不再发送 wake_session，改由 cancel_session 强制中止运行中回合。
var wakeStatuses = map[string]string{
	"plan_approved":    "approved",
	"plan_rejected":    "plan_rejected",
	"rework_requested": "rework",
	"task_done":        "done",
}

// publishNewEvents 把数据库中尚未推送的事件全部扇出到总线。
//
// 每次状态跃迁之后调用：先落库再推送，保证客户端拿到的事件一定可被 ListEventsSince 复现。
func (s *Server) publishNewEvents(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	events, err := s.engine.ListEventsSince(ctx, "", "", s.hub.lastSeq)
	if err != nil {
		s.logger.Printf("publish events: %v", err)
		return
	}
	for _, ev := range events {
		if ev.Seq <= s.hub.lastSeq {
			continue
		}
		s.hub.lastSeq = ev.Seq
		s.publishEvent(ctx, ev)
	}
}

// eventRecord 把数据库事件整理成对外信封：补上任务当前状态、审批号与回滚路径。
func (s *Server) eventRecord(ctx context.Context, ev model.Event) eventData {
	data := eventData{
		Seq:       ev.Seq,
		GroupID:   ev.GroupID,
		TaskID:    ev.TaskID,
		EventType: ev.EventType,
		ActorRole: ev.ActorRole,
		CreatedAt: ev.CreatedAt,
		Payload:   json.RawMessage(payloadOrEmpty(ev.PayloadJSON)),
		Reason:    payloadString(ev.PayloadJSON, "reason"),
	}
	data.Status = eventStatus(ev.EventType)
	if data.Status == "" {
		data.Status = ev.EventType
	}
	if ev.TaskID != "" {
		if task, err := s.engine.GetTask(ctx, ev.TaskID); err == nil {
			data.TaskStatus = string(task.Status)
			data.ApprovalID = task.ApprovalID
			data.PatchPath = task.PatchPath
			data.DeliveryReportPath = task.DeliveryReportPath
			data.PlanRev = task.PlanRev
			data.SessionID = task.SessionID
			if data.PatchPath == "" {
				data.PatchPath = payloadString(ev.PayloadJSON, "patch_path")
			}
		}
	}
	// architect_message 的正文与关联问题只存在于事件负载里：任务本身不保存消息，
	// 因此必须从 payload 解析，watch 才能把原文交给执行端。
	if ev.EventType == eventTypeArchitectMessage {
		data.Message = payloadString(ev.PayloadJSON, "message")
		data.IssueIDs = payloadStringSlice(ev.PayloadJSON, "issue_ids")
	}
	data.QuestionID = payloadString(ev.PayloadJSON, "question_id")
	data.AnswerText = payloadString(ev.PayloadJSON, "answer_text")
	data.AnswersJSON = payloadString(ev.PayloadJSON, "answers_json")
	return data
}

// publishEvent 把一条事件扇出到 task/group/ui 三个主题，并触发兜底唤醒判定。
func (s *Server) publishEvent(ctx context.Context, ev model.Event) {
	data := s.eventRecord(ctx, ev)
	raw, err := json.Marshal(data)
	if err != nil {
		s.logger.Printf("encode event %d: %v", ev.Seq, err)
		return
	}
	channels := []string{eventChannelUI}
	if ev.TaskID != "" {
		channels = append(channels, "task:"+ev.TaskID)
	}
	if ev.GroupID != "" {
		channels = append(channels, "group:"+ev.GroupID)
	}
	s.hub.publishChannels(channels, frame{name: ev.EventType, data: raw, seq: ev.Seq})
	s.maybeWake(ctx, ev)
}

// maybeWake 落实「兜底唤醒」：任务进入裁决态且当前没有活跃 watch 时，主动叫醒原会话。
func (s *Server) maybeWake(ctx context.Context, ev model.Event) {
	status, ok := wakeStatuses[ev.EventType]
	if !ok || strings.TrimSpace(ev.TaskID) == "" {
		return
	}
	task, err := s.engine.GetTask(ctx, ev.TaskID)
	if err != nil {
		return
	}
	if strings.TrimSpace(task.SessionID) == "" {
		return
	}
	if s.hub.watcherCount(task.TaskID) > 0 {
		return
	}
	if s.hasActiveObserver(ctx, task.TaskID) {
		return
	}
	s.publishWake(task, status, ev.Seq)
}

// publishWake 向 launcher 与 ui 主题推送一条 wake_session。
func (s *Server) publishWake(task *model.Task, status string, seq int64) {
	s.publishWakeWithMessage(task, status, seq,
		fmt.Sprintf("[%s] 状态已变为 %s，请执行 taskhub watch %s --since-seq %d 继续处理（任务组 %s）。",
			task.TaskID, status, task.TaskID, seq, task.GroupID))
}

// publishWakeWithMessage 用调用方给定的正文推送 wake_session（默认普通插话 steer，不强制打断当前步骤）。
//
// 架构师自由消息必须原样投递，不能被「状态已变为 X」的模板替换掉，
// 因此把正文抽成参数，状态唤醒与消息投递共用同一套通道与载荷形状。
func (s *Server) publishWakeWithMessage(task *model.Task, status string, seq int64, message string) {
	s.publishWakeWithOptions(task, status, seq, message, false)
}

// publishWakeWithOptions 推送 wake_session；当 interrupt=true 时，要求桥接先中止执行端当前阻塞/死锁回合，再立刻注入新消息。
func (s *Server) publishWakeWithOptions(task *model.Task, status string, seq int64, message string, interrupt bool) {
	payload := map[string]any{
		"task_id":     task.TaskID,
		"group_id":    task.GroupID,
		"session_id":  task.SessionID,
		"status":      status,
		"seq":         seq,
		"message":     message,
		"prompt_mode": "steer",
	}
	if interrupt {
		payload["interrupt"] = true
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	// 控制帧使用 seq=0 绕过事件序号去重，避免重复 wake / 同 seq 的 cancel_session 被吞。
	f := frame{name: "wake_session", data: raw}
	s.launcher.RouteWake(context.Background(), task, raw)
	s.hub.publish(eventChannelUI, f)
}

// publishCancelSession 向桥接广播强制中止指令（纯急停或任务终止联动），不发新消息。
func (s *Server) publishCancelSession(task *model.Task, seq int64, reason string, removeManaged bool) {
	if task == nil || strings.TrimSpace(task.SessionID) == "" {
		return
	}
	payload := map[string]any{
		"task_id":        task.TaskID,
		"group_id":       task.GroupID,
		"session_id":     task.SessionID,
		"seq":            seq,
		"reason":         strings.TrimSpace(reason),
		"remove_managed": removeManaged,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	f := frame{name: "cancel_session", data: raw}
	s.launcher.RouteCancel(context.Background(), task, raw)
	s.hub.publish(eventChannelUI, f)
}

// hasActiveObserver 判断该任务当前是否有仍存活的 watch 观察者（跨进程以数据库为准）。
func (s *Server) hasActiveObserver(ctx context.Context, taskID string) bool {
	observers, err := s.store.ListObservers(ctx, taskID)
	if err != nil {
		return false
	}
	for _, obs := range observers {
		if obs.Status == model.ObserverActive && daemon.ProcessAlive(obs.PID) {
			return true
		}
	}
	return false
}

// registerObserver 登记一条 watch 观察者（看板据此显示 🟢 监听中）。
func (s *Server) registerObserver(ctx context.Context, taskID string, r *http.Request) (string, error) {
	id, err := randomID("obs-")
	if err != nil {
		return "", err
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(r.Header.Get("X-Taskhub-Pid")))
	obs := model.Observer{
		ObserverID: id,
		TaskID:     taskID,
		Kind:       observerKindWatch,
		PID:        pid,
		SessionID:  strings.TrimSpace(r.URL.Query().Get("session_id")),
		Status:     model.ObserverActive,
	}
	if err := s.store.UpsertObserver(ctx, obs); err != nil {
		return "", err
	}
	s.hub.addWatcher(taskID)
	return id, nil
}

// detachObserver 在连接断开时把观察者标记为 detached，并释放内存计数。
func (s *Server) detachObserver(ctx context.Context, taskID, observerID string) {
	if taskID != "" {
		s.hub.removeWatcher(taskID)
	}
	if observerID == "" {
		return
	}
	if err := s.store.DetachObserver(ctx, observerID); err != nil {
		s.logger.Printf("detach observer %s: %v", observerID, err)
	}
}

// streamEvents 是四个 SSE 端点共用的写循环：先登记订阅，再补发历史，最后实时推送。
func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request, channel string, sub *subscriber, replay func(context.Context) (int64, error)) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "response writer does not support streaming")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx := r.Context()
	lastSeq := int64(0)
	if replay != nil {
		seq, err := replay(ctx)
		if err != nil {
			s.logger.Printf("replay %s: %v", channel, err)
			return
		}
		lastSeq = seq
		flusher.Flush()
	}

	keepalive := time.NewTicker(sseKeepAlive)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case f, ok := <-sub.frames:
			if !ok {
				return
			}
			if f.seq > 0 && f.seq <= lastSeq {
				continue
			}
			if err := writeFrame(w, f); err != nil {
				return
			}
			if f.seq > lastSeq {
				lastSeq = f.seq
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// writeFrame 输出一帧 SSE；data 内部若含换行会在序列化阶段被转义，不会截断帧。
func writeFrame(w http.ResponseWriter, f frame) error {
	name := f.name
	if name == "" {
		name = "message"
	}
	_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, f.data)
	return err
}

// frameForEvent 把数据库事件包装成可直发的帧（历史补发路径）。
func (s *Server) frameForEvent(ctx context.Context, ev model.Event) (frame, error) {
	data := s.eventRecord(ctx, ev)
	raw, err := json.Marshal(data)
	if err != nil {
		return frame{}, err
	}
	return frame{name: ev.EventType, data: raw, seq: ev.Seq}, nil
}

// payloadOrEmpty 保证 payload 字段始终是合法 JSON。
func payloadOrEmpty(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if !json.Valid([]byte(trimmed)) {
		return "{}"
	}
	return trimmed
}

// payloadString 从事件 payload 中取一个字符串字段，缺失时返回空串。
func payloadString(raw, key string) string {
	var fields map[string]any
	if err := json.Unmarshal([]byte(payloadOrEmpty(raw)), &fields); err != nil {
		return ""
	}
	value, ok := fields[key]
	if !ok {
		return ""
	}
	if str, ok := value.(string); ok {
		return str
	}
	return fmt.Sprint(value)
}

// payloadStringSlice 从事件 payload 中取一个字符串数组字段。
//
// JSON 反序列化后数组元素是 any，必须逐个断言：脏值直接丢弃而不是转成 "<nil>"，
// 免得把畸形 issue_ids 原样透到 watch 的输出里。
func payloadStringSlice(raw, key string) []string {
	var fields map[string]any
	if err := json.Unmarshal([]byte(payloadOrEmpty(raw)), &fields); err != nil {
		return nil
	}
	values, ok := fields[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if str, ok := value.(string); ok && strings.TrimSpace(str) != "" {
			out = append(out, str)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// randomID 生成带前缀的随机标识（观察者 ID 等）。
func randomID(prefix string) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("server: generate id: %w", err)
	}
	return prefix + hex.EncodeToString(buf), nil
}
