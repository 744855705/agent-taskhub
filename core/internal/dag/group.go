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
			GroupID:           groupID,
			RepoPath:          in.RepoPath,
			BaseCommit:        in.BaseCommit,
			IntegrationBranch: branch,
			Title:             in.Title,
			Status:            model.GroupStaged,
			DispatchMode:      dispatchMode,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		if err := insertGroupTx(ctx, tx, group); err != nil {
			return err
		}

		tasks = make([]model.Task, 0, len(in.Tasks))
		for _, t := range in.Tasks {
			task := model.Task{
				TaskID:     t.TaskID,
				GroupID:    groupID,
				Title:      t.Title,
				TaskDir:    t.TaskDir,
				Status:     model.StatusStaged,
				DependsOn:  dedupeDeps(t.DependsOn),
				MaxRejects: defaultIfNotPositive(t.MaxRejects, defaultMaxRejects),
				MaxReworks: defaultIfNotPositive(t.MaxReworks, defaultMaxReworks),
				CreatedAt:  now,
				UpdatedAt:  now,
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
		tasks, err := listTasksTx(ctx, tx, groupID, "")
		if err != nil {
			return err
		}
		for i := range tasks {
			t := &tasks[i]
			if len(t.DependsOn) == 0 {
				t.Status = model.StatusReady
			} else {
				t.Status = model.StatusBlocked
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
	const cols = `SELECT group_id, repo_path, base_commit, integration_branch, title, status, dispatch_mode, created_at, updated_at FROM groups`
	query := cols + ` ORDER BY group_id`
	args := []any{}
	if strings.TrimSpace(repoPath) != "" {
		query = cols + ` WHERE repo_path = ? ORDER BY group_id`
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
			&g.Title, &g.Status, &g.DispatchMode, &g.CreatedAt, &g.UpdatedAt); err != nil {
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
		`INSERT INTO groups (group_id, repo_path, base_commit, integration_branch, title, status, dispatch_mode, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.GroupID, g.RepoPath, g.BaseCommit, g.IntegrationBranch, g.Title,
		string(g.Status), normalizeDispatchMode(g.DispatchMode), g.CreatedAt, g.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dag: insert group %s: %w", g.GroupID, err)
	}
	return nil
}

// updateGroupTx 写回任务组行。
func updateGroupTx(ctx context.Context, tx *sql.Tx, g model.Group) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE groups SET repo_path = ?, base_commit = ?, integration_branch = ?,
		   title = ?, status = ?, dispatch_mode = ?, updated_at = ? WHERE group_id = ?`,
		g.RepoPath, g.BaseCommit, g.IntegrationBranch, g.Title, string(g.Status),
		normalizeDispatchMode(g.DispatchMode), g.UpdatedAt, g.GroupID)
	if err != nil {
		return fmt.Errorf("dag: update group %s: %w", g.GroupID, err)
	}
	return nil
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
