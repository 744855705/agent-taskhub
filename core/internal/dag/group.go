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

// CreateGroup 注册任务组：校验 DAG → 写组与任务 → 追加 group_created 事件，全部在一个事务内。
//
// 依赖校验先于任何写入，环/未知依赖/重复 ID 一律整体回滚，不留半建状态。
func (e *Engine) CreateGroup(ctx context.Context, in CreateGroupInput) (*model.Group, []model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, nil, err
	}
	if len(in.Tasks) == 0 {
		return nil, nil, fmt.Errorf("%w: group %s has no tasks", model.ErrInvalidTransition, in.GroupID)
	}
	if _, err := validateDAG(in.Tasks); err != nil {
		return nil, nil, err
	}
	// 派发模式是组的固定属性：空值取默认 gated（逐波次人工确认），
	// 显式传入非 gated/auto 一律拒绝，避免脏值落库后无法判定派发语义。
	dispatchMode := strings.TrimSpace(in.DispatchMode)
	if dispatchMode == "" {
		dispatchMode = model.DispatchGated
	}
	if !model.IsValidDispatchMode(dispatchMode) {
		return nil, nil, fmt.Errorf("%w: unknown dispatch mode %q", model.ErrInvalidTransition, in.DispatchMode)
	}
	isolationMode := strings.TrimSpace(in.IsolationMode)
	if !model.IsValidIsolationMode(isolationMode) {
		return nil, nil, fmt.Errorf("%w: unknown isolation mode %q", model.ErrInvalidTransition, in.IsolationMode)
	}

	var (
		group model.Group
		tasks []model.Task
	)
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		groupID := strings.TrimSpace(in.GroupID)
		if groupID == "" {
			ids, err := listGroupIDsTx(ctx, tx)
			if err != nil {
				return err
			}
			groupID = nextGroupID(ids)
		} else {
			existing, err := getGroupTx(ctx, tx, groupID)
			if err != nil && !errors.Is(err, model.ErrNotFound) {
				return err
			}
			if existing != nil {
				return fmt.Errorf("%w: group %s", model.ErrDuplicateID, groupID)
			}
		}

		branch := strings.TrimSpace(in.IntegrationBranch)
		if branch == "" {
			branch = "taskhub/" + groupID
		}
		now := model.Now()
		group = model.Group{
			GroupID:                groupID,
			RepoPath:               in.RepoPath,
			BaseCommit:             in.BaseCommit,
			IntegrationBranch:      branch,
			Title:                  in.Title,
			Notes:                  in.Notes,
			Purpose:                in.Purpose,
			Goal:                   in.Goal,
			ImpactScope:            in.ImpactScope,
			DesignDocPath:          strings.TrimSpace(in.DesignDocPath),
			ManifestPath:           strings.TrimSpace(in.ManifestPath),
			OwnerArchitect:         strings.TrimSpace(in.OwnerArchitect),
			DefaultExecutor:        strings.TrimSpace(in.DefaultExecutor),
			DefaultModel:           strings.TrimSpace(in.DefaultModel),
			DefaultModelProvider:   strings.TrimSpace(in.DefaultModelProvider),
			DefaultReasoningEffort: strings.TrimSpace(in.DefaultReasoningEffort),
			Status:                 model.GroupStaged,
			DispatchMode:           dispatchMode,
			IsolationMode:          isolationMode,
			MaxTokens:              in.MaxTokens,
			MaxDurationSec:         in.MaxDurationSec,
			CreatedAt:              now,
			UpdatedAt:              now,
		}
		if err := insertGroupTx(ctx, tx, group); err != nil {
			return err
		}

		tasks = make([]model.Task, 0, len(in.Tasks))
		for _, t := range in.Tasks {
			targetExecutor := strings.TrimSpace(t.TargetExecutor)
			if targetExecutor == "" {
				targetExecutor = group.DefaultExecutor
			}
			targetModel := strings.TrimSpace(t.TargetModel)
			if targetModel == "" {
				targetModel = group.DefaultModel
			}
			targetModelProvider := strings.TrimSpace(t.TargetModelProvider)
			if targetModelProvider == "" {
				targetModelProvider = group.DefaultModelProvider
			}
			targetReasoningEffort := strings.TrimSpace(t.TargetReasoningEffort)
			if targetReasoningEffort == "" {
				targetReasoningEffort = group.DefaultReasoningEffort
			}
			task := model.Task{
				TaskID:                t.TaskID,
				GroupID:               groupID,
				Title:                 t.Title,
				Notes:                 t.Notes,
				Purpose:               t.Purpose,
				Goal:                  t.Goal,
				ImpactScope:           t.ImpactScope,
				ManualHold:            t.ManualHold,
				ManualHoldReason:      strings.TrimSpace(t.ManualHoldReason),
				TaskDir:               t.TaskDir,
				TargetExecutor:        targetExecutor,
				TargetModel:           targetModel,
				TargetModelProvider:   targetModelProvider,
				TargetReasoningEffort: targetReasoningEffort,
				Status:                model.StatusStaged,
				DependsOn:             dedupeDeps(t.DependsOn),
				MaxRejects:            defaultIfNotPositive(t.MaxRejects, defaultMaxRejects),
				MaxReworks:            defaultIfNotPositive(t.MaxReworks, defaultMaxReworks),
				CreatedAt:             now,
				UpdatedAt:             now,
			}
			if err := insertTaskTx(ctx, tx, task); err != nil {
				return err
			}
			if err := insertDepsTx(ctx, tx, task.TaskID, task.DependsOn); err != nil {
				return err
			}
			tasks = append(tasks, task)
		}

		_, err := appendEventTx(ctx, tx, groupID, "", eventGroupCreated, eventPayload(
			"title", in.Title,
			"base_commit", in.BaseCommit,
			"task_count", strconv.Itoa(len(tasks)),
			"integration_branch", branch,
			"dispatch_mode", dispatchMode,
		), "architect")
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return &group, tasks, nil
}

// StartGroup 启动 staged 组：无前置的任务转 ready，有前置的转 blocked。
//
// 返回本次进入 ready 的任务（即第一批可被 claim 的窗口）。
func (e *Engine) StartGroup(ctx context.Context, groupID string) ([]model.Task, error) {
	return e.StartGroupWithBase(ctx, groupID, "")
}

// StartGroupWithBase 启动 staged 组，允许在启动瞬间刷新 base_commit（例如暂存后主干已有新提交）。
func (e *Engine) StartGroupWithBase(ctx context.Context, groupID, baseCommitOverride string) ([]model.Task, error) {
	return e.StartGroupWithOptions(ctx, groupID, StartGroupOptions{BaseCommit: baseCommitOverride})
}

// StartGroupWithOptions 启动 staged 组，并允许在启动瞬间刷新 base_commit 与组级执行器/模型/推理强度。
func (e *Engine) StartGroupWithOptions(ctx context.Context, groupID string, opts StartGroupOptions) ([]model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	ready := []model.Task{}
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, err := getGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if g.Status != model.GroupStaged {
			return fmt.Errorf("%w: group %s is %s, only staged can start", model.ErrInvalidTransition, groupID, g.Status)
		}
		if trimmed := strings.TrimSpace(opts.BaseCommit); trimmed != "" {
			g.BaseCommit = trimmed
		}
		if trimmed := strings.TrimSpace(opts.DefaultExecutor); trimmed != "" {
			g.DefaultExecutor = trimmed
		}
		if trimmed := strings.TrimSpace(opts.DefaultModel); trimmed != "" {
			g.DefaultModel = trimmed
		}
		if trimmed := strings.TrimSpace(opts.DefaultModelProvider); trimmed != "" {
			g.DefaultModelProvider = trimmed
		}
		if trimmed := strings.TrimSpace(opts.DefaultReasoningEffort); trimmed != "" {
			g.DefaultReasoningEffort = trimmed
		}
		tasks, err := listTasksTx(ctx, tx, groupID, "")
		if err != nil {
			return err
		}
		for i := range tasks {
			t := &tasks[i]
			if strings.TrimSpace(t.TargetExecutor) == "" && g.DefaultExecutor != "" {
				t.TargetExecutor = g.DefaultExecutor
			}
			if strings.TrimSpace(t.TargetModel) == "" && g.DefaultModel != "" {
				t.TargetModel = g.DefaultModel
			}
			if strings.TrimSpace(t.TargetModelProvider) == "" && g.DefaultModelProvider != "" {
				t.TargetModelProvider = g.DefaultModelProvider
			}
			if strings.TrimSpace(t.TargetReasoningEffort) == "" && g.DefaultReasoningEffort != "" {
				t.TargetReasoningEffort = g.DefaultReasoningEffort
			}
			if len(t.DependsOn) == 0 && !t.ManualHold {
				t.Status = model.StatusReady
			} else {
				t.Status = model.StatusBlocked
			}
			if len(t.DependsOn) == 0 && t.ManualHold {
				ms, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskManualGateWaiting, eventPayload(
					"trigger", "group_started",
					"reason", t.ManualHoldReason,
				), "system")
				if err != nil {
					return err
				}
				t.LastSeq = ms
			}
			if err := touchTask(ctx, tx, t); err != nil {
				return err
			}
			if t.Status == model.StatusReady {
				ready = append(ready, *t)
			}
		}
		_, err = appendEventTx(ctx, tx, groupID, "", eventGroupStarted, eventPayload(
			"ready_count", strconv.Itoa(len(ready)),
			"task_count", strconv.Itoa(len(tasks)),
			"base_commit", g.BaseCommit,
		), "architect")
		if err != nil {
			return err
		}
		g.Status = model.GroupRunning
		g.UpdatedAt = model.Now()
		return updateGroupTx(ctx, tx, *g)
	})
	if err != nil {
		return nil, err
	}
	return ready, nil
}

// UpdateGroupNotes 仅更新任务组的人类备注（notes）；严禁修改标题（title）。
func (e *Engine) UpdateGroupNotes(ctx context.Context, groupID, notes string) (*model.Group, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var updated *model.Group
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, err := getGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		g.Notes = notes
		g.UpdatedAt = model.Now()
		if err := updateGroupTx(ctx, tx, *g); err != nil {
			return err
		}
		if _, err := appendEventTx(ctx, tx, groupID, "", eventGroupUpdated, eventPayload(
			"notes", notes,
		), "architect"); err != nil {
			return err
		}
		updated = g
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// UpdateTaskNotes 仅更新子任务的人类备注（notes）；严禁修改标题（title）。
func (e *Engine) UpdateTaskNotes(ctx context.Context, taskID, notes string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var updated *model.Task
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		t.Notes = notes
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		if _, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskUpdated, eventPayload(
			"notes", notes,
		), "architect"); err != nil {
			return err
		}
		updated = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// DeleteStagedGroup 删除尚未启动的 staged 暂存组；running/done 历史组一律拒绝删除。
func (e *Engine) DeleteStagedGroup(ctx context.Context, groupID string) error {
	if err := e.ready(); err != nil {
		return err
	}
	return e.store.InTx(ctx, func(tx *sql.Tx) error {
		g, err := getGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if g.Status != model.GroupStaged {
			return fmt.Errorf("%w: group %s is %s, only staged groups can be deleted", model.ErrInvalidTransition, groupID, g.Status)
		}
		// 清理该组下所有外键关联子表后再删 tasks 与 groups。
		for _, stmt := range []string{
			`DELETE FROM task_questions WHERE task_id IN (SELECT task_id FROM tasks WHERE group_id = ?)`,
			`DELETE FROM task_runtime_state WHERE task_id IN (SELECT task_id FROM tasks WHERE group_id = ?)`,
			`DELETE FROM task_issues WHERE task_id IN (SELECT task_id FROM tasks WHERE group_id = ?)`,
			`DELETE FROM approvals WHERE task_id IN (SELECT task_id FROM tasks WHERE group_id = ?)`,
			`DELETE FROM task_deps WHERE task_id IN (SELECT task_id FROM tasks WHERE group_id = ?)`,
			`DELETE FROM tasks WHERE group_id = ?`,
			`DELETE FROM groups WHERE group_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, groupID); err != nil {
				return fmt.Errorf("dag: delete staged group %s: %w", groupID, err)
			}
		}
		_, err = appendEventTx(ctx, tx, groupID, "", eventGroupDeleted, eventPayload(
			"group_id", groupID,
			"title", g.Title,
		), "architect")
		return err
	})
}

// GetGroup 读取任务组。
func (e *Engine) GetGroup(ctx context.Context, groupID string) (*model.Group, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var g *model.Group
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		got, err := getGroupTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		g = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return g, nil
}

// ListGroups 列出任务组；repoPath 非空时只返回该仓库的组。
func (e *Engine) ListGroups(ctx context.Context, repoPath string) ([]model.Group, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	const cols = `SELECT group_id, repo_path, base_commit, integration_branch, title, notes, purpose, goal, impact_scope, design_doc_path, manifest_path, owner_architect, default_executor, default_model, default_model_provider, default_reasoning_effort, status, dispatch_mode, isolation_mode, max_tokens, max_duration_sec, created_at, updated_at FROM groups`
	query := cols + ` ORDER BY created_at DESC, group_id DESC`
	args := []any{}
	if strings.TrimSpace(repoPath) != "" {
		query = cols + ` WHERE repo_path = ? ORDER BY created_at DESC, group_id DESC`
		args = append(args, repoPath)
	}
	rows, err := e.store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dag: list groups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.Group{}
	for rows.Next() {
		var g model.Group
		if err := rows.Scan(&g.GroupID, &g.RepoPath, &g.BaseCommit, &g.IntegrationBranch,
			&g.Title, &g.Notes, &g.Purpose, &g.Goal, &g.ImpactScope, &g.DesignDocPath, &g.ManifestPath,
			&g.OwnerArchitect, &g.DefaultExecutor, &g.DefaultModel, &g.DefaultModelProvider, &g.DefaultReasoningEffort,
			&g.Status, &g.DispatchMode, &g.IsolationMode, &g.MaxTokens, &g.MaxDurationSec, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("dag: scan group: %w", err)
		}
		// 旧库补列后理论上不会出现空值；仍兜底回退 gated，避免空串逃过上层判定。
		if g.DispatchMode == "" {
			g.DispatchMode = model.DispatchGated
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate groups: %w", err)
	}
	return out, nil
}

// insertGroupTx 写入任务组行。
func insertGroupTx(ctx context.Context, tx *sql.Tx, g model.Group) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO groups (group_id, repo_path, base_commit, integration_branch, title, notes, purpose, goal, impact_scope, design_doc_path, manifest_path, owner_architect, default_executor, default_model, default_model_provider, default_reasoning_effort, status, dispatch_mode, isolation_mode, max_tokens, max_duration_sec, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.GroupID, g.RepoPath, g.BaseCommit, g.IntegrationBranch, g.Title, g.Notes, g.Purpose, g.Goal, g.ImpactScope, g.DesignDocPath, g.ManifestPath,
		g.OwnerArchitect, g.DefaultExecutor, g.DefaultModel, g.DefaultModelProvider, g.DefaultReasoningEffort,
		string(g.Status), normalizeDispatchMode(g.DispatchMode), g.IsolationMode, g.MaxTokens, g.MaxDurationSec, g.CreatedAt, g.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dag: insert group %s: %w", g.GroupID, err)
	}
	return nil
}

// updateGroupTx 写回任务组行（严禁修改 title，保证标题建组后锁定不可改）。
func updateGroupTx(ctx context.Context, tx *sql.Tx, g model.Group) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE groups SET repo_path = ?, base_commit = ?, integration_branch = ?,
		   notes = ?, purpose = ?, goal = ?, impact_scope = ?, design_doc_path = ?, manifest_path = ?,
		   default_executor = ?, default_model = ?, default_model_provider = ?, default_reasoning_effort = ?,
		   status = ?, dispatch_mode = ?, isolation_mode = ?, max_tokens = ?, max_duration_sec = ?, updated_at = ? WHERE group_id = ?`,
		g.RepoPath, g.BaseCommit, g.IntegrationBranch, g.Notes, g.Purpose, g.Goal, g.ImpactScope, g.DesignDocPath, g.ManifestPath,
		g.DefaultExecutor, g.DefaultModel, g.DefaultModelProvider, g.DefaultReasoningEffort,
		string(g.Status), normalizeDispatchMode(g.DispatchMode), g.IsolationMode, g.MaxTokens, g.MaxDurationSec, g.UpdatedAt, g.GroupID)
	if err != nil {
		return fmt.Errorf("dag: update group %s: %w", g.GroupID, err)
	}
	return nil
}

// UpdateTaskExecutionTarget 更新单个任务的执行器、模型与推理强度（仅允许派发前配置）。
func (e *Engine) UpdateTaskExecutionTarget(ctx context.Context, taskID, executor, modelName, provider, effort string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var updated *model.Task
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if v := strings.TrimSpace(executor); v != "" {
			t.TargetExecutor = v
		}
		if v := strings.TrimSpace(modelName); v != "" {
			t.TargetModel = v
		}
		if v := strings.TrimSpace(provider); v != "" {
			t.TargetModelProvider = v
		}
		if v := strings.TrimSpace(effort); v != "" {
			t.TargetReasoningEffort = v
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		updated = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// listGroupIDsTx 取出全部组号，供自动分配下一组号使用。
func listGroupIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT group_id FROM groups`)
	if err != nil {
		return nil, fmt.Errorf("dag: list group ids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("dag: scan group id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate group ids: %w", err)
	}
	return ids, nil
}
