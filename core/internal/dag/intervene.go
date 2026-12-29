package dag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// RecordAutoNudgeIfEligible 在单事务内复核任务与运行态仍处于可自动推动状态后再记录一次
// 自动抽动，避免看门狗读取快照后任务已因 SubmitPlan 等正向推进而把旧抽动写回。
func (e *Engine) RecordAutoNudgeIfEligible(ctx context.Context, taskID, message string, maxNudges int) (*model.TaskRuntimeState, int64, bool, error) {
	if err := e.ready(); err != nil {
		return nil, 0, false, err
	}
	if strings.TrimSpace(message) == "" {
		return nil, 0, false, fmt.Errorf("%w: nudge message must not be empty", model.ErrInvalidTransition)
	}
	var (
		out     *model.TaskRuntimeState
		seq     int64
		applied bool
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		switch t.Status {
		case model.StatusReady, model.StatusPlanning, model.StatusApproved,
			model.StatusInProgress, model.StatusPlanRejected, model.StatusRework:
		default:
			return nil
		}
		state, err := getRuntimeStateTx(ctx, tx, taskID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return nil
			}
			return err
		}
		if state.RuntimeStatus != model.RuntimeIdle && state.RuntimeStatus != model.RuntimeError {
			return nil
		}
		if strings.TrimSpace(state.PendingInput) != "" || strings.TrimSpace(state.IdleSince) == "" {
			return nil
		}
		if maxNudges > 0 && state.NudgeCount >= maxNudges {
			return nil
		}
		now := model.Now()
		state.NudgeCount++
		state.LastNudgedAt = now
		state.UpdatedAt = now
		if err := upsertRuntimeStateTx(ctx, tx, *state); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventSessionNudged, eventPayload(
			"message", message,
			"nudge_count", strconv.Itoa(state.NudgeCount),
			"automatic", "true",
		), "system")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		out, seq, applied = state, s, true
		return nil
	})
	if err != nil {
		return nil, 0, false, err
	}
	return out, seq, applied, nil
}

// ErrTerminalTaskCannotIntervene 表示 done/cancelled 终态任务禁止任何人工介入动作（HTTP 层映射 409）。
var ErrTerminalTaskCannotIntervene = errors.New("dag: task is terminal and cannot be intervened")

// recurrenceResetRuntimeTx 彻底清空任务的旧会话与运行态卡点，供全新上下文重跑。
func resetTaskRuntimeForRerunTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	now := model.Now()
	_, err := tx.ExecContext(ctx,
		`UPDATE task_runtime_state
		 SET session_id = '', runtime_status = 'unknown', pending_input = '',
		     last_assistant_excerpt = '', last_error = '', idle_since = '',
		     nudge_count = 0, stalled_emitted = 0, last_nudged_at = '',
		     last_heartbeat_at = '', updated_at = ?
		 WHERE task_id = ?`, now, taskID)
	if err != nil {
		return fmt.Errorf("dag: reset runtime state for rerun %s: %w", taskID, err)
	}
	return nil
}

// resetTaskRuntimeStallTx 只清理抽动/停摆/错误卡点，保留已绑定会话与心跳（原地恢复用）。
func resetTaskRuntimeStallTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	now := model.Now()
	_, err := tx.ExecContext(ctx,
		`UPDATE task_runtime_state
		 SET nudge_count = 0, stalled_emitted = 0, idle_since = '', pending_input = '',
		     last_error = '', updated_at = ?
		 WHERE task_id = ?`, now, taskID)
	if err != nil {
		return fmt.Errorf("dag: reset runtime stall of %s: %w", taskID, err)
	}
	return nil
}

// restoreStatusAfterManualPause 根据会话/审批/工作区推断升级任务恢复后的状态。
func restoreStatusAfterManualPause(t *model.Task) model.TaskStatus {
	if strings.TrimSpace(t.SessionID) != "" && strings.TrimSpace(t.WorktreePath) != "" && strings.TrimSpace(t.ApprovalID) != "" {
		return model.StatusInProgress
	}
	if strings.TrimSpace(t.SessionID) != "" && strings.TrimSpace(t.WorktreePath) != "" {
		return model.StatusPlanning
	}
	return model.StatusReady
}

func rejectTerminalIntervene(t *model.Task) error {
	if t.Status == model.StatusDone || t.Status == model.StatusCancelled {
		return fmt.Errorf("%w: task %s is %s", ErrTerminalTaskCannotIntervene, t.TaskID, t.Status)
	}
	return nil
}

// ResetTaskForRerun 把任务重置为 ready 以便全新上下文重跑：
// 清空 session_id / plan_rev / approval_id / stalled_emitted / nudge_count / last_error，
// 并解除人工闸门与旧升级原因。preserveWorktree 为 false 时一并清空 worktree 与分支登记
// （磁盘上的目录与临时分支由 server 层在调用前安全销毁）。
func (e *Engine) ResetTaskForRerun(ctx context.Context, taskID, reason string, preserveWorktree bool) (*model.Task, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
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
		if err := rejectTerminalIntervene(t); err != nil {
			return err
		}
		t.Status = model.StatusReady
		t.SessionID = ""
		t.PlanRev = 0
		t.ApprovalID = ""
		t.ApprovedScopeJSON = ""
		t.EscalationReason = ""
		t.ManualHold = false
		t.ManualHoldReason = ""
		t.ManualReleasedAt = ""
		t.LastFailureFingerprint = ""
		t.SameFailureStreak = 0
		if !preserveWorktree {
			t.WorktreePath = ""
			t.BranchName = ""
		}
		if err := resetTaskRuntimeForRerunTx(ctx, tx, taskID); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUpdated, eventPayload(
			"action", "intervene_reset",
			"reason", strings.TrimSpace(reason),
			"status", string(t.Status),
			"preserve_worktree", fmt.Sprintf("%t", preserveWorktree),
		), "human")
		if err != nil {
			return err
		}
		t.LastSeq = s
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

// ResumeTask 原地恢复任务：保留原会话与 worktree，解除 escalated/人工闸门卡点并清理停摆计数。
func (e *Engine) ResumeTask(ctx context.Context, taskID, reason string) (*model.Task, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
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
		if err := rejectTerminalIntervene(t); err != nil {
			return err
		}
		switch t.Status {
		case model.StatusEscalated:
			t.Status = restoreStatusAfterManualPause(t)
		case model.StatusReady, model.StatusPlanning, model.StatusPendingApproval,
			model.StatusApproved, model.StatusInProgress, model.StatusPlanRejected,
			model.StatusRework, model.StatusPendingVerify, model.StatusMerging:
			// 状态本身保持，只解除卡点。
		default:
			return fmt.Errorf("%w: cannot resume task %s in status %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		t.EscalationReason = ""
		t.ManualHold = false
		t.ManualHoldReason = ""
		t.ManualReleasedAt = ""
		if err := resetTaskRuntimeStallTx(ctx, tx, taskID); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUpdated, eventPayload(
			"action", "intervene_resume",
			"reason", strings.TrimSpace(reason),
			"status", string(t.Status),
		), "human")
		if err != nil {
			return err
		}
		t.LastSeq = s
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

// HardBlockTask 硬阻断：强停后保留 worktree 现场与诊断日志，置为 escalated + manual_hold，
// 禁止任何自动重跑，等待人工处理。
func (e *Engine) HardBlockTask(ctx context.Context, taskID, reason string) (*model.Task, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" {
		trimmed = "系统/需求硬阻断，需人工介入"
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
		if err := rejectTerminalIntervene(t); err != nil {
			return err
		}
		t.Status = model.StatusEscalated
		t.ManualHold = true
		t.ManualHoldReason = trimmed
		t.ManualReleasedAt = ""
		t.EscalationReason = "硬阻断：" + trimmed
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskEscalated, eventPayload(
			"action", "hard_block",
			"reason", trimmed,
			"status", string(t.Status),
		), "human")
		if err != nil {
			return err
		}
		t.LastSeq = s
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

// ReassignTaskInput 描述人工切换执行配置/执行器的参数。
type ReassignTaskInput struct {
	TaskID           string
	Executor         string
	Model            string
	Provider         string
	Effort           string
	KeepSession      bool
	PreserveWorktree bool
	Reason           string
}

// ReassignTask 按人工指令切换 provider/model/executor/reasoning_effort。
//
// keep_session=true：保留原 session_id 与 worktree，仅更新配置后原地续跑；
// keep_session=false：归档旧会话（清空 session_id 与计划/授权），可选保留或清空 worktree，
// 新会话重跑。
func (e *Engine) ReassignTask(ctx context.Context, in ReassignTaskInput) (*model.Task, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, in.TaskID)
		if err != nil {
			return err
		}
		if err := rejectTerminalIntervene(t); err != nil {
			return err
		}
		if v := strings.TrimSpace(in.Executor); v != "" {
			t.TargetExecutor = v
		}
		if v := strings.TrimSpace(in.Model); v != "" {
			t.TargetModel = v
		}
		if v := strings.TrimSpace(in.Provider); v != "" {
			t.TargetModelProvider = v
		}
		if v := strings.TrimSpace(in.Effort); v != "" {
			t.TargetReasoningEffort = v
		}
		if in.KeepSession {
			if t.Status == model.StatusEscalated {
				t.Status = restoreStatusAfterManualPause(t)
			}
			t.EscalationReason = ""
			t.ManualHold = false
			t.ManualHoldReason = ""
			t.ManualReleasedAt = ""
			if err := resetTaskRuntimeStallTx(ctx, tx, t.TaskID); err != nil {
				return err
			}
		} else {
			t.Status = model.StatusReady
			t.SessionID = ""
			t.PlanRev = 0
			t.ApprovalID = ""
			t.ApprovedScopeJSON = ""
			t.EscalationReason = ""
			t.ManualHold = false
			t.ManualHoldReason = ""
			t.ManualReleasedAt = ""
			t.LastFailureFingerprint = ""
			t.SameFailureStreak = 0
			if !in.PreserveWorktree {
				t.WorktreePath = ""
				t.BranchName = ""
			}
			if err := resetTaskRuntimeForRerunTx(ctx, tx, t.TaskID); err != nil {
				return err
			}
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUpdated, eventPayload(
			"action", "intervene_reassign",
			"reason", strings.TrimSpace(in.Reason),
			"status", string(t.Status),
			"target_executor", t.TargetExecutor,
			"target_model", t.TargetModel,
			"target_model_provider", t.TargetModelProvider,
			"target_reasoning_effort", t.TargetReasoningEffort,
			"keep_session", fmt.Sprintf("%t", in.KeepSession),
			"preserve_worktree", fmt.Sprintf("%t", in.PreserveWorktree),
		), "human")
		if err != nil {
			return err
		}
		t.LastSeq = s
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

// InterveneCancelTask 彻底终止任务：清空会话与 worktree 登记、置为 cancelled。
// 磁盘上的会话归档与未合入 worktree 安全销毁由 server 层在调用前完成。
func (e *Engine) InterveneCancelTask(ctx context.Context, taskID, reason string) (*model.Task, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	trimmed := strings.TrimSpace(reason)
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if err := rejectTerminalIntervene(t); err != nil {
			return err
		}
		t.Status = model.StatusCancelled
		t.SessionID = ""
		t.WorktreePath = ""
		t.BranchName = ""
		t.EscalationReason = ""
		t.ManualHold = false
		t.ManualHoldReason = ""
		t.ManualReleasedAt = ""
		if err := resetTaskRuntimeForRerunTx(ctx, tx, t.TaskID); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskCancelled, eventPayload(
			"reason", trimmed,
			"action", "intervene_cancel",
		), "human")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		if _, err := maybeConvergeGroupTerminalTx(ctx, tx, t.GroupID, t.TaskID); err != nil {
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

// DetachTaskFromGroupRecovery 把已终态/硬阻断的任务从组级恢复器挂靠列表移除；
// 若移除后已无挂靠任务则删除恢复器（解除组级派发阻塞）。
func (e *Engine) DetachTaskFromGroupRecovery(ctx context.Context, groupID, taskID string) (*GroupRecovery, int64, error) {
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, 0, err
	}
	var (
		out *GroupRecovery
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		rec, err := getGroupRecoveryTx(ctx, tx, groupID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return nil
			}
			return err
		}
		kept := make([]RecoveryTaskState, 0, len(rec.AttachedTasks))
		for _, entry := range rec.AttachedTasks {
			if entry.TaskID == taskID {
				continue
			}
			kept = append(kept, entry)
		}
		if len(kept) == 0 {
			if err := deleteGroupRecoveryTx(ctx, tx, groupID); err != nil {
				return err
			}
			s, err := appendEventTx(ctx, tx, groupID, taskID, eventGroupRecoveryUpdated, eventPayload(
				"action", "cleared",
				"reason", "挂靠任务已人工退出恢复队列",
			), "human")
			if err != nil {
				return err
			}
			rec.AttachedTasks = kept
			out, seq = rec, s
			return nil
		}
		rec.AttachedTasks = kept
		rec.UpdatedAt = model.Now()
		if err := upsertGroupRecoveryTx(ctx, tx, *rec); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, groupID, taskID, eventGroupRecoveryUpdated, eventPayload(
			"action", "detached",
			"task_id", taskID,
			"attached_count", fmt.Sprintf("%d", len(kept)),
		), "human")
		if err != nil {
			return err
		}
		out, seq = rec, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}
