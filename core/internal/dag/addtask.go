package dag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// AddTask 在既有任务组下动态追加一个后置任务（渐进式派发/追加波次的核心原语）。
//
// 全部校验与写入在同一事务内完成，因此不会出现「任务已落库但依赖缺失」或
// 「组已重开但任务未写」的中间态。初始状态按组当前状态与前置完成情况判定：
//   - 组仍为 staged（尚未启动）→ staged，等 StartGroup 统一开工；
//   - 前置全部 done（含无前置）→ ready，可被立即 claim；
//   - 否则 → blocked，等上游完成时由 CompleteTask 解锁。
func (e *Engine) AddTask(ctx context.Context, groupID string, in CreateTaskInput) (*model.Task, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		g, err := getGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if g.Status == model.GroupAbandoned {
			return fmt.Errorf("%w: group %s is abandoned, cannot append tasks", model.ErrInvalidTransition, groupID)
		}

		taskID := strings.TrimSpace(in.TaskID)
		if taskID == "" {
			return fmt.Errorf("%w: task id must not be empty", model.ErrInvalidTransition)
		}
		// TaskID 是全局主键（跨组唯一），因此查重要看全表而不是本组。
		if _, err := getTaskTx(ctx, tx, taskID); err == nil {
			return fmt.Errorf("%w: task %s", model.ErrDuplicateID, taskID)
		} else if !errors.Is(err, model.ErrNotFound) {
			return err
		}

		// 空前置属于非法输入：建组路径（validateDAG）会拒绝，追加路径必须同样拒绝，
		// 否则同一种脏输入在两条建任务路径上行为不一致（一条报错、一条静默丢弃）。
		for _, raw := range in.DependsOn {
			if strings.TrimSpace(raw) == "" {
				return fmt.Errorf("%w: task %s has empty dependency", model.ErrUnknownDependency, taskID)
			}
		}
		deps := dedupeDeps(in.DependsOn)
		if err := validateAddedTaskDeps(ctx, tx, groupID, taskID, deps); err != nil {
			return err
		}

		status, err := initialTaskStatus(ctx, tx, groupID, g.Status, deps, in.ManualHold)
		if err != nil {
			return err
		}

		now := model.Now()
		targetExecutor := strings.TrimSpace(in.TargetExecutor)
		if targetExecutor == "" {
			targetExecutor = strings.TrimSpace(g.DefaultExecutor)
		}
		targetModel := strings.TrimSpace(in.TargetModel)
		if targetModel == "" {
			targetModel = strings.TrimSpace(g.DefaultModel)
		}
		targetModelProvider := strings.TrimSpace(in.TargetModelProvider)
		if targetModelProvider == "" {
			targetModelProvider = strings.TrimSpace(g.DefaultModelProvider)
		}
		targetReasoningEffort := strings.TrimSpace(in.TargetReasoningEffort)
		if targetReasoningEffort == "" {
			targetReasoningEffort = strings.TrimSpace(g.DefaultReasoningEffort)
		}
		task = &model.Task{
			TaskID:                taskID,
			GroupID:               groupID,
			Title:                 in.Title,
			Notes:                 in.Notes,
			Purpose:               in.Purpose,
			Goal:                  in.Goal,
			ImpactScope:           in.ImpactScope,
			ManualHold:            in.ManualHold,
			ManualHoldReason:      strings.TrimSpace(in.ManualHoldReason),
			TaskDir:               in.TaskDir,
			TargetExecutor:        targetExecutor,
			TargetModel:           targetModel,
			TargetModelProvider:   targetModelProvider,
			TargetReasoningEffort: targetReasoningEffort,
			Status:                status,
			DependsOn:        deps,
			MaxRejects:       defaultIfNotPositive(in.MaxRejects, defaultMaxRejects),
			MaxReworks:       defaultIfNotPositive(in.MaxReworks, defaultMaxReworks),
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := insertTaskTx(ctx, tx, *task); err != nil {
			return err
		}
		if err := insertDepsTx(ctx, tx, taskID, deps); err != nil {
			return err
		}

		s, err := appendEventTx(ctx, tx, groupID, taskID, eventTaskAdded, eventPayload(
			"title", in.Title,
			"task_dir", in.TaskDir,
			"status", string(status),
			"depends_on", strings.Join(deps, ","),
		), "architect")
		if err != nil {
			return err
		}
		task.LastSeq = s
		if err := updateTaskTx(ctx, tx, task); err != nil {
			return err
		}

		// 对已收尾的 done 组追加任务意味着这个组要重新跑起来，否则新任务无派发窗口。
		if g.Status == model.GroupDone {
			g.Status = model.GroupRunning
			g.UpdatedAt = model.Now()
			if err := updateGroupTx(ctx, tx, *g); err != nil {
				return err
			}
		}
		seq = s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return task, seq, nil
}

// validateAddedTaskDeps 校验追加任务的依赖：必须属于同一组、不得自依赖、不得成环。
//
// 成环判定只需检查「新增任务的某个前置是否已经（直接或间接）依赖本任务」：追加节点只有
// 出边没有入边，因此不可能引入新的其他环；从每个前置向上回溯到本任务即等价于全局环检测。
func validateAddedTaskDeps(ctx context.Context, tx *sql.Tx, groupID, taskID string, deps []string) error {
	for _, dep := range deps {
		if dep == taskID {
			return fmt.Errorf("%w: task %s depends on itself", model.ErrCycleDetected, taskID)
		}
		depTask, err := getTaskTx(ctx, tx, dep)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return fmt.Errorf("%w: task %s depends on unknown %s", model.ErrUnknownDependency, taskID, dep)
			}
			return err
		}
		if depTask.GroupID != groupID {
			return fmt.Errorf("%w: task %s depends on %s of group %s", model.ErrUnknownDependency, taskID, dep, depTask.GroupID)
		}
		reaches, err := dependsTransitivelyOn(ctx, tx, dep, taskID, map[string]struct{}{})
		if err != nil {
			return err
		}
		if reaches {
			return fmt.Errorf("%w: task %s would introduce a cycle through %s", model.ErrCycleDetected, taskID, dep)
		}
	}
	return nil
}

// dependsTransitivelyOn 判断 current 是否（直接或间接）依赖 target，用于追加任务的成环检测。
//
// visited 防止历史脏数据（理论上不该出现的环）导致无限递归；已访问节点直接跳过。
func dependsTransitivelyOn(ctx context.Context, tx *sql.Tx, current, target string, visited map[string]struct{}) (bool, error) {
	if current == target {
		return true, nil
	}
	if _, seen := visited[current]; seen {
		return false, nil
	}
	visited[current] = struct{}{}
	deps, err := loadDepsTx(ctx, tx, current)
	if err != nil {
		return false, err
	}
	for _, dep := range deps {
		hit, err := dependsTransitivelyOn(ctx, tx, dep, target, visited)
		if err != nil {
			return false, err
		}
		if hit {
			return true, nil
		}
	}
	return false, nil
}

// initialTaskStatus 判定追加任务的初始状态：staged 组保持 staged；设了人工闸门保持 blocked；否则按前置完成度决定。
func initialTaskStatus(ctx context.Context, tx *sql.Tx, groupID string, groupStatus model.GroupStatus, deps []string, manualHold bool) (model.TaskStatus, error) {
	if groupStatus == model.GroupStaged {
		return model.StatusStaged, nil
	}
	if manualHold {
		return model.StatusBlocked, nil
	}
	for _, dep := range deps {
		var depStatus model.TaskStatus
		// 依赖的组内归属已在校验阶段确认，这里只取状态。
		if err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE task_id = ?`, dep).Scan(&depStatus); err != nil {
			return "", fmt.Errorf("dag: read status of %s: %w", dep, err)
		}
		if depStatus != model.StatusDone {
			return model.StatusBlocked, nil
		}
	}
	return model.StatusReady, nil
}
