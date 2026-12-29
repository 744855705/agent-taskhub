package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/notify"
)

// 5 档统一分级介入动作。
const (
	InterveneResume    = "resume"
	InterveneReset     = "reset"
	InterveneReassign  = "reassign"
	InterveneHardBlock = "hard_block"
	InterveneCancel    = "cancel"
)

// DiagnosisRecommendation 是一条带优先级的故障诊断推荐动作。
type DiagnosisRecommendation struct {
	Action    string `json:"action"`
	Label     string `json:"label"`
	Reason    string `json:"reason"`
	Highlight bool   `json:"highlight"`
}

// TaskDiagnosis 是任务故障诊断与推荐动作快照（供 API 与 Web 控制台展示）。
type TaskDiagnosis struct {
	Category          string                    `json:"category"`
	RecommendedAction string                    `json:"recommended_action"`
	RecommendedLabel  string                    `json:"recommended_label"`
	Reason            string                    `json:"reason"`
	LastError         string                    `json:"last_error"`
	SameFailureStreak int                       `json:"same_failure_streak"`
	Recommendations   []DiagnosisRecommendation `json:"recommendations"`
	Ladder            string                    `json:"ladder"`
}

// interveneRequest 是 POST /intervene 与 /reset-session 的统一请求体。
type interveneRequest struct {
	Action           string `json:"action"`
	Reason           string `json:"reason"`
	InterruptFirst   bool   `json:"interrupt_first"`
	AutoDispatch     *bool  `json:"auto_dispatch"`
	Executor         string `json:"executor"`
	Model            string `json:"model"`
	Provider         string `json:"provider"`
	ReasoningEffort  string `json:"reasoning_effort"`
	KeepSession      *bool  `json:"keep_session"`
	PreserveWorktree *bool  `json:"preserve_worktree"`
}

var interveneActionLabels = map[string]string{
	InterveneResume:    "原地恢复",
	InterveneReset:     "重置会话重跑",
	InterveneReassign:  "切换执行配置",
	InterveneHardBlock: "硬阻断保留现场",
	InterveneCancel:    "终止任务",
}

// guardIntervene 兼容四类架构师身份并严格拒绝执行器：
//   - 本地 Architect Bearer Token / 执行器 Bearer（执行器 403）；
//   - 架构师 Node Token（执行器角色节点 403）；
//   - 看板 UI Cookie（guardWithUICookie 同款）；
//   - Admin Session Cookie（写操作要求 X-CSRF-Token）。
func (s *Server) guardIntervene(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			if level, ok := s.authenticate(r); ok {
				if level < roleArchitect {
					writeError(w, http.StatusForbidden, "forbidden", "this endpoint requires the architect token")
					return
				}
				fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
				return
			}
			token := bearerTokenFromHeader(r.Header.Get("Authorization"))
			if token != "" {
				if _, node, err := s.authSvc.AuthenticateNodeToken(r.Context(), token); err == nil {
					if node.Role != RoleArchitect {
						writeError(w, http.StatusForbidden, "forbidden", "this endpoint requires an architect identity")
						return
					}
					fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
					return
				}
			}
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		if s.hasValidUICookie(r) {
			fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
			return
		}
		sess, ok := s.adminSession(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid admin session")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !s.authSvc.VerifyCSRF(sess, strings.TrimSpace(r.Header.Get(csrfHeader))) {
				writeError(w, http.StatusForbidden, "csrf_invalid", "missing or invalid CSRF token")
				return
			}
		}
		fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
	}
}

// handleIntervene 是 5 档统一分级介入入口。
func (s *Server) handleIntervene(w http.ResponseWriter, r *http.Request) {
	s.handleInterveneInternal(w, r, "")
}

// handleResetSession 是 action="reset" 的快捷别名。
func (s *Server) handleResetSession(w http.ResponseWriter, r *http.Request) {
	s.handleInterveneInternal(w, r, InterveneReset)
}

func (s *Server) handleInterveneInternal(w http.ResponseWriter, r *http.Request, forcedAction string) {
	var req interveneRequest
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
	if task.Status == model.StatusDone || task.Status == model.StatusCancelled {
		writeError(w, http.StatusConflict, "task_terminal_cannot_intervene",
			"task "+taskID+" is in terminal status "+string(task.Status)+" and cannot be intervened")
		return
	}
	action := strings.TrimSpace(req.Action)
	if forcedAction != "" {
		action = forcedAction
	}
	if _, ok := interveneActionLabels[action]; !ok {
		writeError(w, http.StatusBadRequest, "invalid_action",
			"action must be one of resume, reset, reassign, hard_block, cancel")
		return
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "人工介入 " + action
	}
	warnings := make([]string, 0)
	var updated *model.Task
	seq := int64(0)

	switch action {
	case InterveneResume:
		if req.InterruptFirst && strings.TrimSpace(task.SessionID) != "" {
			s.recordInterruptAndCancel(ctx, task, reason, false)
		}
		if err := s.liftGroupRecovery(ctx, task.GroupID, "人工介入 resume："+reason); err != nil {
			s.writeErr(w, err)
			return
		}
		updated, seq, err = s.engine.ResumeTask(ctx, taskID, reason)
		if err != nil {
			s.writeInterveneErr(w, err)
			return
		}
		s.publishNewEvents(ctx)
		if strings.TrimSpace(updated.SessionID) != "" {
			msg := fmt.Sprintf("[人工介入 resume] 任务 %s 已原地恢复（保留原会话与 worktree），请立即继续推进。原因：%s", updated.TaskID, reason)
			s.publishWakeWithOptions(updated, string(updated.Status), seq, msg, false)
		}
		updated, seq, warnings = s.maybeAutoDispatchAfterIntervene(ctx, group, updated, req, reason, seq, warnings)
	case InterveneReset:
		s.recordInterruptAndCancel(ctx, task, reason, true)
		if err := s.liftGroupRecovery(ctx, task.GroupID, "人工介入 reset："+reason); err != nil {
			s.writeErr(w, err)
			return
		}
		if err := s.destroyTaskWorktree(ctx, group, task, false); err != nil {
			writeError(w, http.StatusInternalServerError, "worktree_cleanup_failed", err.Error())
			return
		}
		updated, seq, err = s.engine.ResetTaskForRerun(ctx, taskID, reason, false)
		if err != nil {
			s.writeInterveneErr(w, err)
			return
		}
		s.publishNewEvents(ctx)
		updated, seq, warnings = s.maybeAutoDispatchAfterIntervene(ctx, group, updated, req, reason, seq, warnings)
	case InterveneReassign:
		keepSession := req.KeepSession != nil && *req.KeepSession
		preserve := req.PreserveWorktree != nil && *req.PreserveWorktree
		if req.InterruptFirst && strings.TrimSpace(task.SessionID) != "" {
			s.recordInterruptAndCancel(ctx, task, reason, false)
		}
		if !keepSession {
			s.recordInterruptAndCancel(ctx, task, reason, true)
		}
		if err := s.liftGroupRecovery(ctx, task.GroupID, "人工介入 reassign："+reason); err != nil {
			s.writeErr(w, err)
			return
		}
		if !keepSession && !preserve {
			if err := s.destroyTaskWorktree(ctx, group, task, false); err != nil {
				writeError(w, http.StatusInternalServerError, "worktree_cleanup_failed", err.Error())
				return
			}
		}
		updated, seq, err = s.engine.ReassignTask(ctx, dag.ReassignTaskInput{
			TaskID:           taskID,
			Executor:         req.Executor,
			Model:            req.Model,
			Provider:         req.Provider,
			Effort:           req.ReasoningEffort,
			KeepSession:      keepSession,
			PreserveWorktree: preserve,
			Reason:           reason,
		})
		if err != nil {
			s.writeInterveneErr(w, err)
			return
		}
		s.publishNewEvents(ctx)
		if keepSession && strings.TrimSpace(updated.SessionID) != "" {
			msg := fmt.Sprintf("[人工介入 reassign] 已切换执行配置（provider=%s model=%s executor=%s effort=%s），保留原会话与 worktree，请原地重新预填充续跑。原因：%s",
				updated.TargetModelProvider, updated.TargetModel, updated.TargetExecutor, updated.TargetReasoningEffort, reason)
			s.publishWakeWithOptions(updated, string(updated.Status), seq, msg, false)
		} else {
			updated, seq, warnings = s.maybeAutoDispatchAfterIntervene(ctx, group, updated, req, reason, seq, warnings)
		}
	case InterveneHardBlock:
		if strings.TrimSpace(task.SessionID) != "" {
			s.recordInterruptAndCancel(ctx, task, reason, false)
		}
		if _, _, derr := s.engine.DetachTaskFromGroupRecovery(ctx, task.GroupID, taskID); derr != nil {
			s.logger.Printf("detach %s from group recovery: %v", taskID, derr)
		}
		updated, seq, err = s.engine.HardBlockTask(ctx, taskID, reason)
		if err != nil {
			s.writeInterveneErr(w, err)
			return
		}
		s.publishNewEvents(ctx)
		s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, taskID, "⛔ 任务已硬阻断，需人工处理",
			fmt.Sprintf("任务 %s 已强停并置为 escalated + manual_hold，worktree 现场与诊断日志已保留，禁止自动重跑。原因：%s", taskID, reason))
	case InterveneCancel:
		s.recordInterruptAndCancel(ctx, task, reason, true)
		if _, _, derr := s.engine.DetachTaskFromGroupRecovery(ctx, task.GroupID, taskID); derr != nil {
			s.logger.Printf("detach %s from group recovery: %v", taskID, derr)
		}
		if err := s.destroyTaskWorktree(ctx, group, task, false); err != nil {
			writeError(w, http.StatusInternalServerError, "worktree_cleanup_failed", err.Error())
			return
		}
		updated, seq, err = s.engine.InterveneCancelTask(ctx, taskID, reason)
		if err != nil {
			s.writeInterveneErr(w, err)
			return
		}
		s.publishNewEvents(ctx)
		s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, taskID, "任务已人工终止",
			fmt.Sprintf("任务 %s 已终止并归档旧会话、销毁未合入 worktree。原因：%s", taskID, reason))
	}

	if updated == nil {
		updated, err = s.engine.GetTask(ctx, taskID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
	}
	recovery, _ := s.engine.GetGroupRecovery(ctx, updated.GroupID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"task":           updated,
		"task_id":        taskID,
		"action":         action,
		"status":         string(updated.Status),
		"seq":            seq,
		"warnings":       warnings,
		"diagnosis":      s.buildTaskDiagnosis(ctx, updated),
		"group_recovery": recovery,
	})
}

func (s *Server) writeInterveneErr(w http.ResponseWriter, err error) {
	if errors.Is(err, dag.ErrTerminalTaskCannotIntervene) {
		writeError(w, http.StatusConflict, "task_terminal_cannot_intervene", err.Error())
		return
	}
	s.writeErr(w, err)
}

// recordInterruptAndCancel 强停并可选归档当前绑定会话（归档=removeManaged true，由桥接删除旧会话）。
func (s *Server) recordInterruptAndCancel(ctx context.Context, task *model.Task, reason string, removeManaged bool) {
	if task == nil || strings.TrimSpace(task.SessionID) == "" {
		return
	}
	recorded, seq, err := s.engine.RecordSessionInterrupted(ctx, task.TaskID, reason)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("record interrupt %s: %v", task.TaskID, err)
		}
		recorded, seq = task, task.LastSeq
	}
	s.publishNewEvents(ctx)
	s.publishCancelSession(recorded, seq, reason, removeManaged)
}

// liftGroupRecovery 手动解除任务组级梯度恢复/全线暂停并恢复其它挂靠任务。
func (s *Server) liftGroupRecovery(ctx context.Context, groupID, reason string) error {
	rec, err := s.engine.GetGroupRecovery(ctx, groupID)
	if err != nil || rec == nil {
		return err
	}
	restored, _, seq, err := s.engine.CompleteGroupRecovery(ctx, groupID, "cleared", reason)
	if err != nil {
		return err
	}
	s.publishNewEvents(ctx)
	for i := range restored {
		if strings.TrimSpace(restored[i].SessionID) != "" &&
			restored[i].Status != model.StatusDone && restored[i].Status != model.StatusCancelled {
			s.publishWakeWithOptions(&restored[i], string(restored[i].Status), seq,
				fmt.Sprintf("[人工介入] 任务组 %s 的组级恢复阻塞已解除，请继续推进任务 %s。", groupID, restored[i].TaskID), false)
		}
	}
	return nil
}

// maybeAutoDispatchAfterIntervene 在 reset/reassign 之后按需以全新上下文派发任务（auto_dispatch=true）。
func (s *Server) maybeAutoDispatchAfterIntervene(ctx context.Context, group *model.Group, task *model.Task, req interveneRequest, reason string, seq int64, warnings []string) (*model.Task, int64, []string) {
	wantAuto := req.AutoDispatch != nil && *req.AutoDispatch
	if !wantAuto || task == nil || group == nil {
		return task, seq, warnings
	}
	if task.Status != model.StatusReady || strings.TrimSpace(task.SessionID) != "" {
		return task, seq, warnings
	}
	if rec := s.groupRecoveryBlocked(ctx, task.GroupID); rec != nil {
		warnings = append(warnings, task.TaskID+": 任务组级恢复器仍处于 "+rec.State+" 状态，已跳过自动派发")
		return task, seq, warnings
	}
	execVal := firstNonEmpty(strings.TrimSpace(task.TargetExecutor), strings.TrimSpace(group.DefaultExecutor))
	modVal := firstNonEmpty(strings.TrimSpace(task.TargetModel), strings.TrimSpace(group.DefaultModel))
	effVal := firstNonEmpty(strings.TrimSpace(task.TargetReasoningEffort), strings.TrimSpace(group.DefaultReasoningEffort))
	if code, msg := validateExecutionTriple(task.TaskID, execVal, modVal, effVal); code != "" {
		warnings = append(warnings, task.TaskID+": "+msg)
		return task, seq, warnings
	}
	launched, _, dispatchErr := s.ensureDispatchedWorktree(ctx, group, task.TaskID)
	if dispatchErr != nil {
		warnings = append(warnings, task.TaskID+": "+dispatchErr.Error())
		return task, seq, warnings
	}
	s.launchTask(ctx, group, launched)
	s.publishNewEvents(ctx)
	return launched, seq, warnings
}

// actualTaskBranchName 复刻 gitwt 内部把逻辑任务分支折叠成实际 ref 的规则。
func actualTaskBranchName(integrationBranch, taskBranch string) string {
	base := strings.TrimSuffix(integrationBranch, "/")
	if taskBranch == base {
		return base + "--task"
	}
	rest, nested := strings.CutPrefix(taskBranch, base+"/")
	if !nested {
		return taskBranch
	}
	rest = strings.ReplaceAll(rest, "/", "--")
	if rest == "" {
		return base + "--task"
	}
	return base + "--" + rest
}

// destroyTaskWorktree 安全销毁未合入的脏 worktree 与临时任务分支。
func (s *Server) destroyTaskWorktree(ctx context.Context, group *model.Group, task *model.Task, preserve bool) error {
	if preserve || group == nil || task == nil {
		return nil
	}
	if s.groupIsolationMode(group) == model.IsolationNone {
		return nil
	}
	wt := strings.TrimSpace(task.WorktreePath)
	repo := strings.TrimSpace(group.RepoPath)
	if wt == "" || repo == "" {
		return nil
	}
	if filepath.Clean(wt) == filepath.Clean(repo) {
		return nil
	}
	if err := s.git.RemoveWorktree(ctx, repo, wt); err != nil {
		return fmt.Errorf("remove worktree %s: %w", wt, err)
	}
	branch := strings.TrimSpace(task.BranchName)
	if branch == "" {
		return nil
	}
	actual := actualTaskBranchName(strings.TrimSpace(group.IntegrationBranch), branch)
	if actual == "" || actual == strings.TrimSuffix(strings.TrimSpace(group.IntegrationBranch), "/") {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "branch", "-D", actual)
	out, err := cmd.CombinedOutput()
	if err != nil {
		text := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(text), "not found") {
			return nil
		}
		return fmt.Errorf("delete task branch %s: %v (%s)", actual, err, text)
	}
	return nil
}

// buildTaskDiagnosis 基于 last_error 与连续失败指纹给出故障分类与推荐动作。
func (s *Server) buildTaskDiagnosis(ctx context.Context, task *model.Task) *TaskDiagnosis {
	diag := &TaskDiagnosis{
		Category:        "healthy",
		LastError:       "",
		Ladder:          s.recoveryLadderText(),
		Recommendations: []DiagnosisRecommendation{},
	}
	if task == nil {
		return diag
	}
	runtimeState, err := s.engine.GetRuntimeState(ctx, task.TaskID)
	if err == nil && runtimeState != nil {
		diag.LastError = strings.TrimSpace(runtimeState.LastError)
	}
	if diag.LastError == "" {
		diag.LastError = strings.TrimSpace(task.EscalationReason)
	}
	diag.SameFailureStreak = task.SameFailureStreak

	add := func(action, reason string, highlight bool) {
		label := interveneActionLabels[action]
		diag.Recommendations = append(diag.Recommendations, DiagnosisRecommendation{
			Action: action, Label: label, Reason: reason, Highlight: highlight,
		})
	}
	set := func(category, action, reason string) {
		diag.Category = category
		diag.RecommendedAction = action
		diag.RecommendedLabel = interveneActionLabels[action]
		diag.Reason = reason
		add(action, reason, true)
	}

	lastError := diag.LastError
	switch {
	case task.SameFailureStreak >= 2 && lastError != "":
		set("repeated_failure", InterveneHardBlock,
			fmt.Sprintf("连续同错 %d 次，建议硬阻断保留 worktree 现场与诊断日志，等待人工排查", task.SameFailureStreak))
	case classifyQuotaError(lastError):
		set("quota", InterveneReassign,
			"检测到额度/配额耗尽：系统不会擅自换模型，建议暂停后人工 reassign 切换供应商/模型（keep_session 可原地换供应商）")
	case classifyRepetitionError(lastError):
		set("context_pollution", InterveneReset,
			"检测到重复退化/上下文污染：建议 reset 废弃旧会话、清理 worktree 后以全新上下文重跑")
	case classifyNetworkOrProviderError(lastError):
		set("network_provider", InterveneResume,
			"检测到网络/Provider 不可用：建议 resume 原地恢复；若连续 2 次自动推动仍失败将进入组级梯度恢复（"+diag.Ladder+"）")
	case task.Status == model.StatusEscalated:
		set("escalated", InterveneResume, "任务处于 escalated 暂停态：建议 resume 原地恢复或 reassign 切换执行配置")
	default:
		set("healthy", InterveneResume, "未检测到明显故障指纹；如需重跑可选择 resume 或 reset")
	}
	// 其余动作作为备选展示（不重复推荐项）。
	seen := map[string]bool{diag.RecommendedAction: true}
	for _, action := range []string{InterveneResume, InterveneReset, InterveneReassign, InterveneHardBlock, InterveneCancel} {
		if seen[action] {
			continue
		}
		add(action, "备选分级介入动作："+interveneActionLabels[action], false)
	}
	return diag
}

// groupRecoveryMap 返回 group_id → 恢复器快照，供任务组列表展示「需要介入」徽标。
func (s *Server) groupRecoveryMap(ctx context.Context) map[string]*dag.GroupRecovery {
	out := map[string]*dag.GroupRecovery{}
	recs, err := s.engine.ListGroupRecoveries(ctx)
	if err != nil {
		s.logger.Printf("list group recoveries: %v", err)
		return out
	}
	for i := range recs {
		rec := recs[i]
		out[rec.GroupID] = &rec
	}
	return out
}
