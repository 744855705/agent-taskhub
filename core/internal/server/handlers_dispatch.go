package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/gitwt"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// 消息投递渠道（/message 响应的 delivery_channel，同时作为审计口径）。
const (
	deliveryChannelSession   = "session"
	deliveryChannelWatch     = "watch"
	deliveryChannelEventOnly = "event_only"
)

// 架构师消息的三种投递模式（与 dag.architect_message 的 delivery_mode 取值一致）。
const (
	messageModeAuto    = "auto"
	messageModeSession = "session"
	messageModeWatch   = "watch"
)

// handleAddTask 在既有任务组下动态追加任务（v1.1 渐进式派发入口）。
//
// 只写数据库与事件：gated 模式下的开门必须由架构师显式调 /dispatch 完成，
// 因此这里绝不创建 worktree、绝不广播 launch_session。
func (s *Server) handleAddTask(w http.ResponseWriter, r *http.Request) {
	var req createTaskRequest
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	task, seq, err := s.engine.AddTask(ctx, groupID, dag.CreateTaskInput{
		TaskID:                strings.TrimSpace(req.TaskID),
		Title:                 req.Title,
		Notes:                 req.Notes,
		Purpose:               req.Purpose,
		Goal:                  req.Goal,
		ImpactScope:           req.ImpactScope,
		ManualHold:            req.ManualHold,
		ManualHoldReason:      req.ManualHoldReason,
		TaskDir:               req.TaskDir,
		TargetExecutor:        req.TargetExecutor,
		TargetModel:           req.TargetModel,
		TargetModelProvider:   req.TargetModelProvider,
		TargetReasoningEffort: req.TargetReasoningEffort,
		DependsOn:             req.DependsOn,
		MaxRejects:            req.MaxRejects,
		MaxReworks:            req.MaxReworks,
	})
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	if task.ManualHold {
		s.notifyManualGateCreated(ctx, groupID, []model.Task{*task})
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":      true,
		"task":    task,
		"task_id": task.TaskID,
		"status":  string(task.Status),
		"seq":     seq,
	})
}

// validateExecutionTriple 强制校验执行前的三元组（执行器 -> 模型 -> 推理强度），无静默默认回退。
func validateExecutionTriple(taskID, executor, modelName, effort string) (string, string) {
	if strings.TrimSpace(executor) == "" {
		return "missing_executor", "task " + taskID + " requires selecting an executor (target_executor) before execution"
	}
	if strings.TrimSpace(modelName) == "" {
		return "missing_model", "task " + taskID + " requires selecting a model (target_model) after selecting an executor"
	}
	if strings.TrimSpace(effort) == "" {
		return "missing_reasoning_effort", "task " + taskID + " requires selecting a reasoning effort (target_reasoning_effort) after selecting a model"
	}
	return "", ""
}

// handleDispatchGroup 组级门控派发：把 ready 且未绑定会话的任务按集成枝当前 HEAD 开门。
//
// 请求体可选 {"task_ids": [...], "executor": "...", "model": "...", "model_provider": "...", "reasoning_effort": "..."}；
// 派发前严格校验每个目标任务的三元组均非空。
func (s *Server) handleDispatchGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TaskIDs         []string `json:"task_ids"`
		Executor        string   `json:"executor"`
		Model           string   `json:"model"`
		ModelProvider   string   `json:"model_provider"`
		ReasoningEffort string   `json:"reasoning_effort"`
		GitUserName     string   `json:"git_user_name"`
		GitUserEmail    string   `json:"git_user_email"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if rec := s.groupRecoveryBlocked(ctx, groupID); rec != nil {
		writeError(w, http.StatusConflict, "group_recovery_active",
			"任务组 "+groupID+" 正处于组级恢复状态（"+rec.State+"），后续任务派发已阻塞；请人工 intervene resume/reassign 后再派发")
		return
	}
	targets := make([]string, 0, len(req.TaskIDs))
	for _, raw := range req.TaskIDs {
		if id := strings.TrimSpace(raw); id != "" {
			targets = append(targets, id)
		}
	}
	explicit := len(targets) > 0
	extraWarnings := make([]string, 0)
	if len(targets) == 0 {
		tasks, listErr := s.engine.ListTasks(ctx, groupID, string(model.StatusReady))
		if listErr != nil {
			s.writeErr(w, listErr)
			return
		}
		for _, task := range tasks {
			if strings.TrimSpace(task.SessionID) != "" {
				continue
			}
			// 已经派发过（已有 worktree）的 ready 任务不重复开窗，保证 start+dispatch 幂等。
			if strings.TrimSpace(task.WorktreePath) != "" {
				continue
			}
			targets = append(targets, task.TaskID)
		}
	}
	// v2.3 并发上限护栏：未显式指定 task_ids 时按 max_parallel_tasks 截断本次派发。
	if limit := s.maxParallelTasks(); !explicit && limit > 0 && len(targets) > 0 {
		allTasks, listErr := s.engine.ListTasks(ctx, groupID, "")
		if listErr != nil {
			s.writeErr(w, listErr)
			return
		}
		active := 0
		for i := range allTasks {
			if isActiveExecutionTask(allTasks[i]) {
				active++
			}
		}
		remaining := limit - active
		if remaining < 0 {
			remaining = 0
		}
		if len(targets) > remaining {
			skipped := targets[remaining:]
			targets = targets[:remaining]
			extraWarnings = append(extraWarnings, fmt.Sprintf(
				"max_parallel_tasks=%d: active=%d, dispatched=%d, deferred=%d (%s)",
				limit, active, len(targets), len(skipped), strings.Join(skipped, ",")))
		}
	}
	gitOverride := gitwt.GitIdentity{
		Name:  strings.TrimSpace(req.GitUserName),
		Email: strings.TrimSpace(req.GitUserEmail),
	}
	if !s.validateAndApplyDispatchTargets(ctx, w, group, targets, req.Executor, req.Model, req.ModelProvider, req.ReasoningEffort, gitOverride) {
		return
	}
	if gitOverride.Valid() {
		s.setGroupGitOverride(groupID, gitOverride)
	}
	s.dispatchTasks(ctx, w, group, targets, extraWarnings...)
}

// isActiveExecutionTask 判断任务是否占用活跃执行名额（已进入执行流程或已绑定会话的 ready）。
func isActiveExecutionTask(task model.Task) bool {
	if task.Status == model.StatusReady {
		return strings.TrimSpace(task.SessionID) != ""
	}
	switch task.Status {
	case model.StatusPendingApproval, model.StatusPlanning, model.StatusApproved,
		model.StatusInProgress, model.StatusPlanRejected, model.StatusRework,
		model.StatusPendingVerify, model.StatusMerging:
		return true
	}
	return false
}

// handleDispatchTask 单任务门控派发：任务必须当前为 ready 且三元组完整，否则 400/409。
func (s *Server) handleDispatchTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Executor        string `json:"executor"`
		Model           string `json:"model"`
		ModelProvider   string `json:"model_provider"`
		ReasoningEffort string `json:"reasoning_effort"`
		GitUserName     string `json:"git_user_name"`
		GitUserEmail    string `json:"git_user_email"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if task.ManualHold {
		writeError(w, http.StatusConflict, "manual_hold",
			"task "+taskID+" is held by manual gate; release it before dispatching")
		return
	}
	if rec := s.groupRecoveryBlocked(ctx, task.GroupID); rec != nil {
		writeError(w, http.StatusConflict, "group_recovery_active",
			"任务组 "+task.GroupID+" 正处于组级恢复状态（"+rec.State+"），后续任务派发已阻塞")
		return
	}
	if task.Status != model.StatusReady {
		writeError(w, http.StatusConflict, "invalid_transition",
			"dispatch requires ready, task "+taskID+" is "+string(task.Status))
		return
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	gitOverride := gitwt.GitIdentity{
		Name:  strings.TrimSpace(req.GitUserName),
		Email: strings.TrimSpace(req.GitUserEmail),
	}
	if !s.validateAndApplyDispatchTargets(ctx, w, group, []string{taskID}, req.Executor, req.Model, req.ModelProvider, req.ReasoningEffort, gitOverride) {
		return
	}
	if gitOverride.Valid() {
		s.setGroupGitOverride(group.GroupID, gitOverride)
	}
	s.dispatchTasks(ctx, w, group, []string{taskID})
}

// validateAndApplyDispatchTargets 校验目标任务三元组完整与 Git 提交身份就绪，并在请求携带显式覆盖时落库。
func (s *Server) validateAndApplyDispatchTargets(ctx context.Context, w http.ResponseWriter, group *model.Group, targets []string, ovExec, ovModel, ovProvider, ovEffort string, gitOverride gitwt.GitIdentity) bool {
	resolved := make([]struct {
		id, exec, mod, prov, eff string
		changed                  bool
	}, 0, len(targets))
	for _, taskID := range targets {
		t, err := s.engine.GetTask(ctx, taskID)
		if err != nil {
			s.writeErr(w, err)
			return false
		}
		execVal := firstNonEmpty(strings.TrimSpace(ovExec), strings.TrimSpace(t.TargetExecutor), strings.TrimSpace(group.DefaultExecutor))
		modVal := firstNonEmpty(strings.TrimSpace(ovModel), strings.TrimSpace(t.TargetModel), strings.TrimSpace(group.DefaultModel))
		provVal := firstNonEmpty(strings.TrimSpace(ovProvider), strings.TrimSpace(t.TargetModelProvider), strings.TrimSpace(group.DefaultModelProvider))
		effVal := firstNonEmpty(strings.TrimSpace(ovEffort), strings.TrimSpace(t.TargetReasoningEffort), strings.TrimSpace(group.DefaultReasoningEffort))
		if code, msg := validateExecutionTriple(taskID, execVal, modVal, effVal); code != "" {
			writeError(w, http.StatusBadRequest, code, msg)
			return false
		}
		if _, idErr := s.validateGitIdentityForExecution(ctx, group, execVal, gitOverride); idErr != nil {
			s.writeErr(w, idErr)
			return false
		}
		changed := execVal != t.TargetExecutor || modVal != t.TargetModel || provVal != t.TargetModelProvider || effVal != t.TargetReasoningEffort
		resolved = append(resolved, struct {
			id, exec, mod, prov, eff string
			changed                  bool
		}{taskID, execVal, modVal, provVal, effVal, changed})
	}
	for _, item := range resolved {
		if !item.changed {
			continue
		}
		if _, err := s.engine.UpdateTaskExecutionTarget(ctx, item.id, item.exec, item.mod, item.prov, item.eff); err != nil {
			s.writeErr(w, err)
			return false
		}
	}
	return true
}

// dispatchTasks 是组级/单任务派发共用的执行体：逐任务开树并在成功时广播 launch_session。
//
// 单个任务失败只降级为 warning，不影响同批其它任务已完成的派发。
func (s *Server) dispatchTasks(ctx context.Context, w http.ResponseWriter, group *model.Group, targets []string, extraWarnings ...string) {
	dispatched := make([]string, 0, len(targets))
	warnings := make([]string, 0, len(extraWarnings))
	warnings = append(warnings, extraWarnings...)
	effective := ""
	for _, taskID := range targets {
		task, headSHA, err := s.ensureDispatchedWorktree(ctx, group, taskID)
		if err != nil {
			warnings = append(warnings, taskID+": "+err.Error())
			continue
		}
		if effective == "" {
			effective = headSHA
		}
		dispatched = append(dispatched, taskID)
		s.launchTask(ctx, group, task)
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"group_id":              group.GroupID,
		"dispatched":            dispatched,
		"effective_base_commit": effective,
		"warnings":              warnings,
	})
}

// handleArchitectMessage 让架构师在执行期自由发消息给执行端（消息本身不改任务状态）。
//
// 三种投递模式：session 强制推送执行端会话；watch 只走 task SSE；auto 优先唤醒活跃
// watch，无观察者时才直推已绑定会话。
// 当 interrupt=true 时，明确表示「先强制打断执行端当前死锁/卡死步骤，再立即注入本消息」，
// 此时必须具备已绑定会话并强制经由 session 通道送达桥接触发 cancel + prompt。
func (s *Server) handleArchitectMessage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message   string   `json:"message"`
		Mode      string   `json:"mode"`
		IssueIDs  []string `json:"issue_ids"`
		Interrupt bool     `json:"interrupt"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	message := strings.TrimSpace(req.Message)
	if message == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "message must not be empty")
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = messageModeAuto
	}
	switch mode {
	case messageModeAuto, messageModeSession, messageModeWatch:
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "mode must be auto, session or watch")
		return
	}
	if req.Interrupt && mode == messageModeWatch {
		writeError(w, http.StatusBadRequest, "bad_request", "interrupt requires session delivery and cannot be used with mode=watch")
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if (mode == messageModeSession || req.Interrupt) && strings.TrimSpace(task.SessionID) == "" {
		writeError(w, http.StatusConflict, "no_session",
			"task "+taskID+" has no bound session for session/interrupt delivery")
		return
	}
	issueIDs := trimNonEmpty(req.IssueIDs)
	// 观察者在投递前采样：事件扇出后 watch 会立即以 rc=0 退出并摘除观察者，
	// 事后判定会把 auto 误判成 session 直推，造成同一消息双投递。
	watchActive := s.hub.watcherCount(taskID) > 0 || s.hasActiveObserver(ctx, taskID)
	delivered := architectDeliveryText(task, issueIDs, message, req.Interrupt)
	recorded, seq, err := s.engine.RecordArchitectMessageWithOptions(ctx, taskID, delivered, mode, issueIDs, req.Interrupt)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	channel := deliveryChannelEventOnly
	switch {
	case req.Interrupt || mode == messageModeSession:
		s.publishWakeWithOptions(recorded, eventTypeArchitectMessage, seq, delivered, req.Interrupt)
		channel = deliveryChannelSession
	case mode == messageModeWatch:
		channel = deliveryChannelWatch
	default:
		if watchActive {
			channel = deliveryChannelWatch
		} else if strings.TrimSpace(recorded.SessionID) != "" {
			s.publishWakeWithOptions(recorded, eventTypeArchitectMessage, seq, delivered, false)
			channel = deliveryChannelSession
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"task_id":          taskID,
		"seq":              seq,
		"delivery_channel": channel,
		"session_id":       recorded.SessionID,
		"issue_ids":        issueIDs,
		"interrupt":        req.Interrupt,
		"message":          delivered,
	})
}

// architectDeliveryText 拼装真正发给执行端的正文：首行标识 + 授权边界提醒 + 架构师原文。
//
// 授权边界必须显式写出已批准的施工范围，否则执行端无法判断「哪些改动无需重新送审」，
// 容易要么擅自扩面、要么把清单内的小修也停下来重走闸门。
func architectDeliveryText(task *model.Task, issueIDs []string, message string, interrupt bool) string {
	var b strings.Builder
	if interrupt {
		b.WriteString("[Architect 强制打断指示｜" + task.TaskID + "]")
	} else {
		b.WriteString("[Architect 指示｜" + task.TaskID + "]")
	}
	if len(issueIDs) > 0 {
		b.WriteString(" 关联问题: " + strings.Join(issueIDs, ", "))
	}
	b.WriteString("\n")
	scope := approvedScopeFiles(task.ApprovedScopeJSON)
	if len(scope) > 0 {
		b.WriteString("已批准文件清单: " + strings.Join(scope, ", ") + "\n")
	} else {
		b.WriteString("已批准文件清单: （当前无已批准的施工范围）\n")
	}
	b.WriteString("授权边界：若本次调整仅涉及当前已批准清单内文件，可直接修改并更新主仓 delivery_report.md；" +
		"若需改动清单外新文件，必须先补交 `taskhub submit-plan` 获批后再动手。\n\n")
	b.WriteString(message)
	return b.String()
}

// approvedScopeFiles 从 approved_scope_json 中取出已批准的文件清单。
//
// 快照可能为空或是历史脏值：解析失败一律退化为「无范围」，绝不把脏串写进给执行端的正文。
func approvedScopeFiles(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var plan model.PlanSubmission
	if err := json.Unmarshal([]byte(trimmed), &plan); err != nil {
		return nil
	}
	return trimNonEmpty(plan.Files)
}

// trimNonEmpty 去除首尾空白并丢弃空项，保持 nil/空切片语义一致。
func trimNonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
