package dag

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// ClaimTask 认领任务：blocked 直接拒绝，被其他会话占用拒绝，ready 转 planning。
//
// 返回最新任务快照与本次事件 seq，供执行器 watch --since-seq 续接。
func (e *Engine) ClaimTask(ctx context.Context, taskID, executor, sessionID string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.ManualHold {
			return fmt.Errorf("%w: task %s is held by manual gate (%s)", model.ErrDepsNotSatisfied, taskID, t.ManualHoldReason)
		}
		switch t.Status {
		case model.StatusBlocked:
			// 前置未完成：此时既不能施工也不能抢占，直接拒绝，下游保持原状等待解锁。
			return fmt.Errorf("%w: task %s is blocked", model.ErrDepsNotSatisfied, taskID)
		case model.StatusPlanning, model.StatusPendingApproval, model.StatusApproved,
			model.StatusInProgress, model.StatusPendingVerify, model.StatusMerging:
			if t.SessionID != "" && t.SessionID != sessionID {
				return fmt.Errorf("%w: task %s is held by session %s", model.ErrAlreadyClaimed, taskID, t.SessionID)
			}
		case model.StatusReady:
			t.Status = model.StatusPlanning
		default:
			return fmt.Errorf("%w: cannot claim task %s in status %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		t.Executor = executor
		if sessionID != "" {
			t.SessionID = sessionID
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskClaimed, eventPayload(
			"executor", executor,
			"session_id", t.SessionID,
			"status", string(t.Status),
		), "executor")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := resetRuntimeProgressTx(ctx, tx, taskID); err != nil {
			return err
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		task, seq = t, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return task, seq, nil
}

// SetTaskWorktree 记录 worktree 分支与路径（建树/清理共用）。
func (e *Engine) SetTaskWorktree(ctx context.Context, taskID, branchName, worktreePath string) error {
	return e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		t.BranchName = branchName
		t.WorktreePath = worktreePath
		if _, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUpdated, eventPayload(
			"branch_name", branchName,
			"worktree_path", worktreePath,
		), "system"); err != nil {
			return err
		}
		return touchTask(ctx, tx, t)
	})
}

// SetTaskWorktreeWithBase 在记录 worktree 分支与路径的同时写入链式基线。
//
// 与 SetTaskWorktree 的区别只在于多持久化一个 effective_base_commit：链式推进时
// 该基线是上游任务的 merge_commit（而非组的 Base Commit），任务从哪一版开工必须可回溯。
func (e *Engine) SetTaskWorktreeWithBase(ctx context.Context, taskID, branchName, worktreePath, effectiveBaseCommit string) error {
	return e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		t.BranchName = branchName
		t.WorktreePath = worktreePath
		if effectiveBaseCommit != "" {
			t.EffectiveBaseCommit = effectiveBaseCommit
		}
		if _, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUpdated, eventPayload(
			"branch_name", branchName,
			"worktree_path", worktreePath,
			"effective_base_commit", effectiveBaseCommit,
		), "system"); err != nil {
			return err
		}
		return touchTask(ctx, tx, t)
	})
}

// BindSession 记录桥接插件创建并绑定的同级会话 ID。
func (e *Engine) BindSession(ctx context.Context, taskID, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: BindSession requires a non-empty session id", model.ErrInvalidTransition)
	}
	return e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		t.SessionID = sessionID
		if _, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUpdated, eventPayload(
			"session_id", sessionID,
		), "system"); err != nil {
			return err
		}
		return touchTask(ctx, tx, t)
	})
}

// SubmitPlan 提交施工计划（第一道闸门）：plan_rev++ 并生成一条 pending 审批单。
//
// 允许 in_progress 补申：执行中拆细补跑构建/测试属于合理增量授权，不是越权。
func (e *Engine) SubmitPlan(ctx context.Context, taskID string, plan model.PlanSubmission) (*model.Approval, int64, error) {
	var (
		approval *model.Approval
		seq      int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if !canSubmitPlan(t.Status) {
			return fmt.Errorf("%w: cannot submit plan for %s in status %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		wasPending := t.Status == model.StatusPendingApproval
		t.PlanRev++
		t.Status = model.StatusPendingApproval
		now := model.Now()
		if wasPending {
			// 审批前修订重交：把上一条未批的 pending 单标为 superseded，不计打回次数。
			if _, err := tx.ExecContext(ctx,
				`UPDATE approvals SET decision = 'superseded', reason = ?, decided_at = ? WHERE task_id = ? AND decision = ?`,
				fmt.Sprintf("superseded by revised plan_rev %d", t.PlanRev), now, taskID, model.DecisionPending); err != nil {
				return fmt.Errorf("dag: supersede pending approvals for %s: %w", taskID, err)
			}
		}
		a := model.Approval{
			TaskID:    taskID,
			PlanRev:   t.PlanRev,
			PlanJSON:  planToJSON(plan),
			Decision:  model.DecisionPending,
			CreatedAt: now,
		}
		if err := insertApprovalTx(ctx, tx, a); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventPlanSubmitted, eventPayload(
			"plan_rev", strconv.Itoa(t.PlanRev),
			"files", strconv.Itoa(len(plan.Files)),
			"commands", strconv.Itoa(len(plan.Commands)),
			"summary", plan.Summary,
		), "executor")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := resetRuntimeProgressTx(ctx, tx, taskID); err != nil {
			return err
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		a.CreatedAt = now
		approval, seq = &a, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return approval, seq, nil
}

// ApprovePlan 签发一次性授权：写入唯一非空 approval_id 并把计划快照锁进 approved_scope_json。
func (e *Engine) ApprovePlan(ctx context.Context, taskID, reason string) (*model.Approval, int64, error) {
	var (
		approval *model.Approval
		seq      int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusPendingApproval {
			return fmt.Errorf("%w: approve requires pending_approval, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		a, approvalRowID, err := latestPendingApprovalTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		approvalID, err := newApprovalID()
		if err != nil {
			return err
		}
		now := model.Now()
		if err := decideApprovalTx(ctx, tx, approvalRowID, approvalID, model.DecisionApproved, reason, now); err != nil {
			return err
		}
		t.ApprovalID = approvalID
		// approved_scope 就是本次被批准的计划原文，执行器只能在该范围内施工。
		t.ApprovedScopeJSON = a.PlanJSON
		t.Status = model.StatusApproved
		// 计划获批属于正向推进：失败指纹连续计数清零，后续驳回重新开始。
		clearFailureFingerprint(t)
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventPlanApproved, eventPayload(
			"approval_id", approvalID,
			"plan_rev", strconv.Itoa(t.PlanRev),
			"reason", reason,
		), "architect")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		a.ApprovalID = approvalID
		a.Decision = model.DecisionApproved
		a.Reason = reason
		a.DecidedAt = now
		approval, seq = a, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return approval, seq, nil
}

// RejectPlan 驳回计划：reject_count++，超过上限直接熔断转 escalated。
func (e *Engine) RejectPlan(ctx context.Context, taskID, reason string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusPendingApproval {
			return fmt.Errorf("%w: reject requires pending_approval, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		a, approvalRowID, err := latestPendingApprovalTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		now := model.Now()
		if err := decideApprovalTx(ctx, tx, approvalRowID, "", model.DecisionRejected, reason, now); err != nil {
			return err
		}
		t.RejectCount++
		repeatedFailure := recordFailureFingerprint(t, "plan_reject", reason)
		maxRejects := defaultIfNotPositive(t.MaxRejects, defaultMaxRejects)
		escalate := t.RejectCount > maxRejects || repeatedFailure
		if escalate {
			t.Status = model.StatusEscalated
			if repeatedFailure {
				t.EscalationReason = fmt.Sprintf("repeated failure fingerprint (streak %d, plan rejected %d times, max %d): %s", t.SameFailureStreak, t.RejectCount, maxRejects, reason)
			} else {
				t.EscalationReason = fmt.Sprintf("plan rejected %d times (max %d): %s", t.RejectCount, maxRejects, reason)
			}
		} else {
			t.Status = model.StatusPlanRejected
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		payload := eventPayload(
			"approval_id", a.ApprovalID,
			"plan_rev", strconv.Itoa(t.PlanRev),
			"reject_count", strconv.Itoa(t.RejectCount),
			"reason", reason,
		)
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventPlanRejected, payload, "architect")
		if err != nil {
			return err
		}
		if escalate {
			escSeq, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskEscalated, eventPayload(
				"kind", "plan_rejects",
				"count", strconv.Itoa(t.RejectCount),
				"reason", t.EscalationReason,
			), "system")
			if err != nil {
				return err
			}
			s = escSeq
		}
		t.LastSeq = s
		if err := updateTaskTx(ctx, tx, t); err != nil {
			return err
		}
		task, seq = t, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return task, seq, nil
}

// StartExecution 核销授权单：approval_id 必须与任务当前值严格一致才允许施工。
func (e *Engine) StartExecution(ctx context.Context, taskID, approvalID string) (*model.Task, int64, error) {
	if strings.TrimSpace(approvalID) == "" {
		return nil, 0, fmt.Errorf("%w: StartExecution requires a non-empty approval id", model.ErrInvalidTransition)
	}
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusApproved {
			return fmt.Errorf("%w: start execution requires approved, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		if t.ApprovalID == "" || t.ApprovalID != approvalID {
			return fmt.Errorf("%w: approval id %q does not match current authorization for task %s", model.ErrInvalidTransition, approvalID, taskID)
		}
		t.Status = model.StatusInProgress
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventExecutionStart, eventPayload(
			"approval_id", approvalID,
		), "executor")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := resetRuntimeProgressTx(ctx, tx, taskID); err != nil {
			return err
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		task, seq = t, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return task, seq, nil
}

// SubmitVerify 提交终验（第二道闸门）：记录交付报告路径并转 pending_verify。
func (e *Engine) SubmitVerify(ctx context.Context, taskID, deliveryReportPath, summary string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusInProgress && t.Status != model.StatusApproved && t.Status != model.StatusPendingVerify {
			return fmt.Errorf("%w: submit verify requires in_progress, approved, or pending_verify, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		t.DeliveryReportPath = deliveryReportPath
		// 每次提交终验都算一次报告版本：被驳回后重交时 rev 递增，便于区分是第几稿。
		t.ReportRev++
		t.Status = model.StatusPendingVerify
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventVerifySubmitted, eventPayload(
			"delivery_report_path", deliveryReportPath,
			"summary", summary,
			"report_rev", strconv.Itoa(t.ReportRev),
		), "executor")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := resetRuntimeProgressTx(ctx, tx, taskID); err != nil {
			return err
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		task, seq = t, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return task, seq, nil
}

// RequestRework 终验驳回：保存 PATCH 路径，rework_count++，超过上限直接熔断转 escalated。
func (e *Engine) RequestRework(ctx context.Context, taskID, patchPath, reason string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusPendingVerify && t.Status != model.StatusMerging {
			return fmt.Errorf("%w: request rework requires pending_verify or merging, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		t.PatchPath = patchPath
		t.ReworkCount++
		repeatedFailure := recordFailureFingerprint(t, "rework_request", reason)
		maxReworks := defaultIfNotPositive(t.MaxReworks, defaultMaxReworks)
		escalate := t.ReworkCount > maxReworks || repeatedFailure
		if escalate {
			t.Status = model.StatusEscalated
			if repeatedFailure {
				t.EscalationReason = fmt.Sprintf("repeated failure fingerprint (streak %d, rework requested %d times, max %d): %s", t.SameFailureStreak, t.ReworkCount, maxReworks, reason)
			} else {
				t.EscalationReason = fmt.Sprintf("rework requested %d times (max %d): %s", t.ReworkCount, maxReworks, reason)
			}
		} else {
			t.Status = model.StatusRework
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventReworkRequested, eventPayload(
			"patch_path", patchPath,
			"rework_count", strconv.Itoa(t.ReworkCount),
			"reason", reason,
		), "architect")
		if err != nil {
			return err
		}
		if escalate {
			escSeq, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskEscalated, eventPayload(
				"kind", "reworks",
				"count", strconv.Itoa(t.ReworkCount),
				"reason", t.EscalationReason,
			), "system")
			if err != nil {
				return err
			}
			s = escSeq
		}
		t.LastSeq = s
		if err := updateTaskTx(ctx, tx, t); err != nil {
			return err
		}
		task, seq = t, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return task, seq, nil
}

// RecordProgress 记录执行端在长耗时任务中的阶段性进度里程碑：不改任务状态、写入审计时间线并重置防停摆计数。
func (e *Engine) RecordProgress(ctx context.Context, taskID, message, actorRole string) (int64, error) {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return 0, fmt.Errorf("%w: progress message must not be empty", model.ErrInvalidTransition)
	}
	if strings.TrimSpace(actorRole) == "" {
		actorRole = "executor"
	}
	var seq int64
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status == model.StatusDone || t.Status == model.StatusCancelled {
			return fmt.Errorf("%w: cannot record progress for terminal task %s (%s)", model.ErrInvalidTransition, taskID, t.Status)
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskProgress, eventPayload(
			"message", trimmed,
			"status", string(t.Status),
		), actorRole)
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := resetRuntimeProgressTx(ctx, tx, taskID); err != nil {
			return err
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		seq = s
		return nil
	})
	if err != nil {
		return 0, err
	}
	return seq, nil
}
