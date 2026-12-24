package dag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// GetTask 读取单个任务快照（含依赖列表）。
func (e *Engine) GetTask(ctx context.Context, taskID string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out *model.Task
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		out = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListTasks 按组列出任务；statusFilter 非空时精确过滤状态。
func (e *Engine) ListTasks(ctx context.Context, groupID, statusFilter string) ([]model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out []model.Task
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		tasks, err := listTasksTx(ctx, tx, groupID, statusFilter)
		if err != nil {
			return err
		}
		out = tasks
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListApprovals 返回某任务的全部审批单（按 plan_rev 升序）。
func (e *Engine) ListApprovals(ctx context.Context, taskID string) ([]model.Approval, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	rows, err := e.store.DB().QueryContext(ctx,
		`SELECT approval_id, task_id, plan_rev, plan_json, decision, reason, decided_at, created_at
		 FROM approvals WHERE task_id = ? ORDER BY plan_rev, id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("dag: list approvals of %s: %w", taskID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.Approval{}
	for rows.Next() {
		var a model.Approval
		if err := rows.Scan(&a.ApprovalID, &a.TaskID, &a.PlanRev, &a.PlanJSON,
			&a.Decision, &a.Reason, &a.DecidedAt, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("dag: scan approval: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate approvals: %w", err)
	}
	return out, nil
}

// ListEventsSince 返回 seq 严格大于 sinceSeq 的事件（groupID/taskID 为空则不过滤）。
//
// watch 与 SSE 断线续传都靠它：seq 单调递增，客户端只需记住最后收到的 seq。
func (e *Engine) ListEventsSince(ctx context.Context, groupID, taskID string, sinceSeq int64) ([]model.Event, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	query := `SELECT seq, group_id, task_id, event_type, payload_json, actor_role, created_at FROM events WHERE seq > ?`
	args := []any{sinceSeq}
	if strings.TrimSpace(groupID) != "" {
		query += ` AND group_id = ?`
		args = append(args, groupID)
	}
	if strings.TrimSpace(taskID) != "" {
		query += ` AND task_id = ?`
		args = append(args, taskID)
	}
	query += ` ORDER BY seq`
	rows, err := e.store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dag: list events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.Event{}
	for rows.Next() {
		var ev model.Event
		if err := rows.Scan(&ev.Seq, &ev.GroupID, &ev.TaskID, &ev.EventType,
			&ev.PayloadJSON, &ev.ActorRole, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("dag: scan event: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate events: %w", err)
	}
	return out, nil
}

// latestPendingApprovalTx 取当前任务最新一条 pending 审批单。
//
// 用 max(plan_rev) 定位而不是「最后一行」：补申与裁决交错时仍能锁到正确的那一单。
func latestPendingApprovalTx(ctx context.Context, tx *sql.Tx, taskID string) (*model.Approval, int64, error) {
	var a model.Approval
	var id int64
	err := tx.QueryRowContext(ctx,
		`SELECT id, approval_id, task_id, plan_rev, plan_json, decision, reason, decided_at, created_at
		 FROM approvals WHERE task_id = ? AND decision = ? ORDER BY plan_rev DESC, id DESC LIMIT 1`,
		taskID, model.DecisionPending).
		Scan(&id, &a.ApprovalID, &a.TaskID, &a.PlanRev, &a.PlanJSON, &a.Decision,
			&a.Reason, &a.DecidedAt, &a.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, fmt.Errorf("%w: no pending approval for task %s", model.ErrNotFound, taskID)
		}
		return nil, 0, fmt.Errorf("dag: latest pending approval of %s: %w", taskID, err)
	}
	return &a, id, nil
}

// decideApprovalTx 写入裁决结果；approvalID 非空时同时签发业务单号。
func decideApprovalTx(ctx context.Context, tx *sql.Tx, rowID int64, approvalID, decision, reason, decidedAt string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE approvals SET approval_id = ?, decision = ?, reason = ?, decided_at = ? WHERE id = ?`,
		approvalID, decision, reason, decidedAt, rowID)
	if err != nil {
		return fmt.Errorf("dag: decide approval %d: %w", rowID, err)
	}
	return nil
}

// insertApprovalTx 写入一条送审记录（默认 pending、无业务单号）。
func insertApprovalTx(ctx context.Context, tx *sql.Tx, a model.Approval) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO approvals (approval_id, task_id, plan_rev, plan_json, decision, reason, decided_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ApprovalID, a.TaskID, a.PlanRev, a.PlanJSON, a.Decision, a.Reason, a.DecidedAt, a.CreatedAt)
	if err != nil {
		return fmt.Errorf("dag: insert approval for %s: %w", a.TaskID, err)
	}
	return nil
}

// mutate 是全部写操作的事务外壳：统一做引擎可用性校验后交由 db.InTx 原子提交。
func (e *Engine) mutate(ctx context.Context, fn func(*sql.Tx) error) error {
	if err := e.ready(); err != nil {
		return err
	}
	return e.store.InTx(ctx, fn)
}
