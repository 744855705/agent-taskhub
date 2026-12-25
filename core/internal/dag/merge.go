package dag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// BeginMerge 进入合并阶段（终验通过后由 Architect 触发），仅限 pending_verify。
func (e *Engine) BeginMerge(ctx context.Context, taskID string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusPendingVerify {
			return fmt.Errorf("%w: begin merge requires pending_verify, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		t.Status = model.StatusMerging
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventMergeStarted, eventPayload(), "architect")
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

// RevertMergeToPendingVerify 是容灾自愈通道：进程在 merging 瞬间中断后，
//
// 启动对账发现残留 MERGE_HEAD 时把任务安全退回 pending_verify，避免卡死在半合并态。
func (e *Engine) RevertMergeToPendingVerify(ctx context.Context, taskID, reason string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusMerging {
			return fmt.Errorf("%w: revert merge requires merging, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		t.Status = model.StatusPendingVerify
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventMergeReverted, eventPayload(
			"reason", reason,
		), "system")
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

// CompleteTask 完成任务并原子解锁下游：
//
//  1. 任务转 done；
//  2. 扫描本组全部 blocked 任务，前置全 done 的转 ready 并写 task_unlocked 事件；
//  3. 本组全部 done 时把组置为 done 并写 group_done 事件。
//
// 三步与事件追加在同一事务内提交，避免「任务已 done 但下游未解锁」或反向的中间态。
func (e *Engine) CompleteTask(ctx context.Context, taskID, commitSHA string) (completed *model.Task, unlocked []model.Task, groupDone bool, seq int64, err error) {
	unlocked = []model.Task{}
	err = e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusMerging && t.Status != model.StatusPendingVerify {
			return fmt.Errorf("%w: complete requires merging or pending_verify, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		t.Status = model.StatusDone
		// 合并提交是链式推进下一波任务的基线来源，必须随 done 一起持久化。
		t.MergeCommit = commitSHA
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskDone, eventPayload(
			"commit", commitSHA,
		), "system")
		if err != nil {
			return err
		}
		t.LastSeq = s
		seq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		completed = t

		// 先把本次完成写进内存视图，再据此判定解锁，保证判定基于最新状态。
		statuses, err := taskStatusesTx(ctx, tx, t.GroupID)
		if err != nil {
			return err
		}
		statuses[t.TaskID] = model.StatusDone
		done := len(statuses) > 0
		for _, st := range statuses {
			if st != model.StatusDone {
				done = false
				break
			}
		}

		blocked, err := listTasksTx(ctx, tx, t.GroupID, string(model.StatusBlocked))
		if err != nil {
			return err
		}
		for i := range blocked {
			cand := &blocked[i]
			satisfied := true
			for _, dep := range cand.DependsOn {
				if statuses[dep] != model.StatusDone {
					satisfied = false
					break
				}
			}
			if !satisfied {
				continue
			}
			if cand.ManualHold {
				// 上游依赖已全部完成，但该任务设了人工前置闸门：保持 blocked 并记录等待人工放行事件。
				ms, err := appendEventTx(ctx, tx, cand.GroupID, cand.TaskID, eventTaskManualGateWaiting, eventPayload(
					"trigger", t.TaskID,
					"reason", cand.ManualHoldReason,
				), "system")
				if err != nil {
					return err
				}
				cand.LastSeq = ms
				if err := touchTask(ctx, tx, cand); err != nil {
					return err
				}
				continue
			}
			cand.Status = model.StatusReady
			us, err := appendEventTx(ctx, tx, cand.GroupID, cand.TaskID, eventTaskUnlocked, eventPayload(
				"trigger", t.TaskID,
			), "system")
			if err != nil {
				return err
			}
			cand.LastSeq = us
			if err := touchTask(ctx, tx, cand); err != nil {
				return err
			}
			statuses[cand.TaskID] = model.StatusReady
			unlocked = append(unlocked, *cand)
		}

		if !done {
			return nil
		}
		g, err := getGroupTx(ctx, tx, t.GroupID)
		if err != nil {
			// 组缺失不应阻断任务完成：任务已 done，仅跳过组完成收敛。
			if errors.Is(err, model.ErrNotFound) {
				return nil
			}
			return err
		}
		g.Status = model.GroupDone
		g.UpdatedAt = model.Now()
		if err := updateGroupTx(ctx, tx, *g); err != nil {
			return err
		}
		if _, err := appendEventTx(ctx, tx, t.GroupID, "", eventGroupDone, eventPayload(
			"task_count", strconv.Itoa(len(statuses)),
		), "system"); err != nil {
			return err
		}
		groupDone = true
		return nil
	})
	if err != nil {
		return nil, nil, false, 0, err
	}
	return completed, unlocked, groupDone, seq, nil
}

// ResolveEscalation 人工处置升级单：retry 清零计数回 ready，cancel 终止任务。
//
// cancel 不解锁任何下游：上游没有产出成果，下游必须继续 blocked 等人工决策，
// 否则会把未施工的依赖当成已完成放行。
func (e *Engine) ResolveEscalation(ctx context.Context, taskID, action, reason string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusEscalated {
			return fmt.Errorf("%w: resolve escalation requires escalated, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		switch action {
		case model.EscalationRetry:
			t.RejectCount = 0
			t.ReworkCount = 0
			t.SessionID = ""
			t.EscalationReason = ""
			t.Status = model.StatusReady
		case model.EscalationCancel:
			t.Status = model.StatusCancelled
		default:
			return fmt.Errorf("%w: unknown escalation action %q", model.ErrInvalidTransition, action)
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUpdated, eventPayload(
			"action", action,
			"reason", reason,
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

// CancelTask 终止任务；下游 blocked 任务保持 blocked（不因上游终止而放行）。
func (e *Engine) CancelTask(ctx context.Context, taskID, reason string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status == model.StatusDone {
			return fmt.Errorf("%w: task %s is already done", model.ErrInvalidTransition, taskID)
		}
		t.Status = model.StatusCancelled
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskCancelled, eventPayload(
			"reason", reason,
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

// canSubmitPlan 描述第一道闸门的合法入口状态。
//
// in_progress 允许补申，是「打包审批 + 合理补申」契约的落点；
// pending_approval 允许在架构师批复前原地修订重交（旧单标 superseded，不计打回次数）。
func canSubmitPlan(s model.TaskStatus) bool {
	switch s {
	case model.StatusPlanning, model.StatusPendingApproval, model.StatusPlanRejected,
		model.StatusRework, model.StatusInProgress:
		return true
	}
	return false
}
