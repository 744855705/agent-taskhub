package dag

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// HoldTask 手动 Block（锁定）指定任务：仅允许对 staged / blocked / ready（尚未认领开工）的任务加人工闸门。
//
// 若任务当前为 ready，会立即撤回 blocked 状态，防止被 dispatch 或认领。
func (e *Engine) HoldTask(ctx context.Context, taskID, reason string) (*model.Task, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	var (
		task *model.Task
		seq  int64
	)
	trimmedReason := strings.TrimSpace(reason)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		switch t.Status {
		case model.StatusStaged, model.StatusBlocked:
			// 保持原状态，仅打上人工闸门标记。
		case model.StatusReady:
			if strings.TrimSpace(t.SessionID) != "" {
				return fmt.Errorf("%w: task %s already has a bound session and cannot be held", model.ErrInvalidTransition, taskID)
			}
			t.Status = model.StatusBlocked
		default:
			return fmt.Errorf("%w: only staged/blocked/ready tasks can be manually held, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		t.ManualHold = true
		t.ManualHoldReason = trimmedReason
		t.ManualReleasedAt = ""
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskManualHeld, eventPayload(
			"reason", trimmedReason,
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

// ReleaseTask 手动放行指定任务的人工闸门。
//
// 放行后的状态判定：
//   - 若任务为 staged（组未启动）：解除 manual_hold，保持 staged；
//   - 若任务为 blocked 且全部 depends_on 已 done（含无前置）：立刻转 ready 并追加 task_unlocked 事件；
//   - 若任务为 blocked 但仍有上游未完成：解除 manual_hold，保持 blocked 等待上游完成自动解锁。
func (e *Engine) ReleaseTask(ctx context.Context, taskID, reason string) (updated *model.Task, unlockedToReady bool, seq int64, err error) {
	if err := e.ready(); err != nil {
		return nil, false, 0, err
	}
	trimmedReason := strings.TrimSpace(reason)
	err = e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if !t.ManualHold {
			return fmt.Errorf("%w: task %s is not manually held", model.ErrInvalidTransition, taskID)
		}
		t.ManualHold = false
		t.ManualReleasedAt = model.Now()

		if t.Status == model.StatusBlocked {
			statuses, err := taskStatusesTx(ctx, tx, t.GroupID)
			if err != nil {
				return err
			}
			satisfied := true
			for _, dep := range t.DependsOn {
				if statuses[dep] != model.StatusDone {
					satisfied = false
					break
				}
			}
			if satisfied {
				t.Status = model.StatusReady
				unlockedToReady = true
			}
		}

		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskManualReleased, eventPayload(
			"reason", trimmedReason,
			"status", string(t.Status),
			"unlocked", strconv.FormatBool(unlockedToReady),
		), "human")
		if err != nil {
			return err
		}
		if unlockedToReady {
			us, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUnlocked, eventPayload(
				"trigger", "manual_release",
			), "human")
			if err != nil {
				return err
			}
			s = us
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		updated, seq = t, s
		return nil
	})
	if err != nil {
		return nil, false, 0, err
	}
	return updated, unlockedToReady, seq, nil
}
