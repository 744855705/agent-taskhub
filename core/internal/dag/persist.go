package dag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

const taskColumns = `task_id, group_id, title, notes, purpose, goal, impact_scope, task_dir, status,
	manual_hold, manual_hold_reason, manual_released_at, worktree_path, branch_name,
	executor, target_executor, target_model, target_model_provider, target_reasoning_effort,
	session_id, plan_rev, approval_id, approved_scope_json, patch_path,
	delivery_report_path, reject_count, rework_count, max_rejects, max_reworks,
	last_seq, escalation_reason, effective_base_commit, merge_commit, report_rev,
	input_tokens, output_tokens, cached_input_tokens, last_failure_fingerprint,
	same_failure_streak, scope_check_json,
	created_at, updated_at`

// rowScanner 抽象 *sql.Row 与 *sql.Rows 的扫描能力，让单行与多行读取共用一套 scan。
type rowScanner interface {
	Scan(dest ...any) error
}

// scanTask 按 taskColumns 的顺序解出一行任务；DependsOn 由调用方补全。
func scanTask(sc rowScanner) (*model.Task, error) {
	var t model.Task
	var holdInt int
	err := sc.Scan(&t.TaskID, &t.GroupID, &t.Title, &t.Notes, &t.Purpose, &t.Goal, &t.ImpactScope, &t.TaskDir, &t.Status,
		&holdInt, &t.ManualHoldReason, &t.ManualReleasedAt,
		&t.WorktreePath, &t.BranchName, &t.Executor, &t.TargetExecutor, &t.TargetModel, &t.TargetModelProvider, &t.TargetReasoningEffort,
		&t.SessionID, &t.PlanRev,
		&t.ApprovalID, &t.ApprovedScopeJSON, &t.PatchPath, &t.DeliveryReportPath,
		&t.RejectCount, &t.ReworkCount, &t.MaxRejects, &t.MaxReworks,
		&t.LastSeq, &t.EscalationReason, &t.EffectiveBaseCommit, &t.MergeCommit,
		&t.ReportRev,
		&t.InputTokens, &t.OutputTokens, &t.CachedInputTokens, &t.LastFailureFingerprint,
		&t.SameFailureStreak, &t.ScopeCheckJSON,
		&t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("dag: scan task: %w", err)
	}
	t.ManualHold = holdInt != 0
	t.DependsOn = []string{}
	return &t, nil
}

// loadDepsTx 读取某任务的全部前置依赖（按字典序，保证测试与导出稳定）。
func loadDepsTx(ctx context.Context, tx *sql.Tx, taskID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT depends_on FROM task_deps WHERE task_id = ? ORDER BY depends_on`, taskID)
	if err != nil {
		return nil, fmt.Errorf("dag: load deps of %s: %w", taskID, err)
	}
	defer func() { _ = rows.Close() }()
	deps := []string{}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, fmt.Errorf("dag: scan dep of %s: %w", taskID, err)
		}
		deps = append(deps, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate deps of %s: %w", taskID, err)
	}
	return deps, nil
}

// getTaskTx 在事务内读取任务快照（含依赖）；不存在时返回 model.ErrNotFound。
func getTaskTx(ctx context.Context, tx *sql.Tx, taskID string) (*model.Task, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
	t, err := scanTask(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: task %s", model.ErrNotFound, taskID)
		}
		return nil, err
	}
	deps, err := loadDepsTx(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}
	t.DependsOn = deps
	return t, nil
}

// updateTaskTx 把任务快照整体写回（严禁改 title，保留主键与创建时间不动）。
func updateTaskTx(ctx context.Context, tx *sql.Tx, t *model.Task) error {
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET
		  group_id = ?, notes = ?, purpose = ?, goal = ?, impact_scope = ?, task_dir = ?, status = ?,
		  manual_hold = ?, manual_hold_reason = ?, manual_released_at = ?, worktree_path = ?,
		  branch_name = ?, executor = ?, target_executor = ?, target_model = ?, target_model_provider = ?, target_reasoning_effort = ?,
		  session_id = ?, plan_rev = ?, approval_id = ?,
		  approved_scope_json = ?, patch_path = ?, delivery_report_path = ?,
		  reject_count = ?, rework_count = ?, max_rejects = ?, max_reworks = ?,
		  last_seq = ?, escalation_reason = ?, effective_base_commit = ?,
		  merge_commit = ?, report_rev = ?,
		  input_tokens = ?, output_tokens = ?, cached_input_tokens = ?,
		  last_failure_fingerprint = ?, same_failure_streak = ?, scope_check_json = ?,
		  updated_at = ?
		WHERE task_id = ?`,
		t.GroupID, t.Notes, t.Purpose, t.Goal, t.ImpactScope, t.TaskDir, string(t.Status),
		boolToInt(t.ManualHold), t.ManualHoldReason, t.ManualReleasedAt, t.WorktreePath,
		t.BranchName, t.Executor, t.TargetExecutor, t.TargetModel, t.TargetModelProvider, t.TargetReasoningEffort,
		t.SessionID, t.PlanRev, t.ApprovalID,
		t.ApprovedScopeJSON, t.PatchPath, t.DeliveryReportPath,
		t.RejectCount, t.ReworkCount, t.MaxRejects, t.MaxReworks,
		t.LastSeq, t.EscalationReason, t.EffectiveBaseCommit, t.MergeCommit,
		t.ReportRev,
		t.InputTokens, t.OutputTokens, t.CachedInputTokens, t.LastFailureFingerprint,
		t.SameFailureStreak, t.ScopeCheckJSON,
		t.UpdatedAt, t.TaskID)
	if err != nil {
		return fmt.Errorf("dag: update task %s: %w", t.TaskID, err)
	}
	return nil
}

// appendEventTx 追加一条审计事件并返回其全局自增 seq。
//
// events.seq 是全系统唯一的单调递增序号，SSE 断线重连靠它续传（ListEventsSince）。
func appendEventTx(ctx context.Context, tx *sql.Tx, groupID, taskID, eventType, payloadJSON, actorRole string) (int64, error) {
	if payloadJSON == "" {
		payloadJSON = "{}"
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO events (group_id, task_id, event_type, payload_json, actor_role, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		groupID, taskID, eventType, payloadJSON, actorRole, model.Now())
	if err != nil {
		return 0, fmt.Errorf("dag: append event %s: %w", eventType, err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("dag: event seq %s: %w", eventType, err)
	}
	return seq, nil
}

// getGroupTx 在事务内读取任务组；不存在时返回 model.ErrNotFound。
func getGroupTx(ctx context.Context, tx *sql.Tx, groupID string) (*model.Group, error) {
	var g model.Group
	err := tx.QueryRowContext(ctx,
		`SELECT group_id, repo_path, base_commit, integration_branch, title, notes, purpose, goal, impact_scope, design_doc_path, manifest_path, owner_architect, default_executor, default_model, default_model_provider, default_reasoning_effort, status, dispatch_mode, isolation_mode, max_tokens, max_duration_sec, created_at, updated_at
		 FROM groups WHERE group_id = ?`, groupID).
		Scan(&g.GroupID, &g.RepoPath, &g.BaseCommit, &g.IntegrationBranch, &g.Title,
			&g.Notes, &g.Purpose, &g.Goal, &g.ImpactScope, &g.DesignDocPath, &g.ManifestPath,
			&g.OwnerArchitect, &g.DefaultExecutor, &g.DefaultModel, &g.DefaultModelProvider, &g.DefaultReasoningEffort,
			&g.Status, &g.DispatchMode, &g.IsolationMode, &g.MaxTokens, &g.MaxDurationSec, &g.CreatedAt, &g.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: group %s", model.ErrNotFound, groupID)
		}
		return nil, fmt.Errorf("dag: get group %s: %w", groupID, err)
	}
	// 旧库刚补列的历史行可能为空串，统一回退为默认派发模式。
	if g.DispatchMode == "" {
		g.DispatchMode = model.DispatchGated
	}
	return &g, nil
}

// taskStatusesTx 一次性取出本组全部任务的 ID→状态映射，供解锁与组完成判定使用。
func taskStatusesTx(ctx context.Context, tx *sql.Tx, groupID string) (map[string]model.TaskStatus, error) {
	rows, err := tx.QueryContext(ctx, `SELECT task_id, status FROM tasks WHERE group_id = ?`, groupID)
	if err != nil {
		return nil, fmt.Errorf("dag: list task statuses of %s: %w", groupID, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]model.TaskStatus{}
	for rows.Next() {
		var id string
		var st model.TaskStatus
		if err := rows.Scan(&id, &st); err != nil {
			return nil, fmt.Errorf("dag: scan task status: %w", err)
		}
		out[id] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate task statuses: %w", err)
	}
	return out, nil
}

// touchTask 填充更新时间并写回，返回最新快照（写操作收尾的统一出口）。
func touchTask(ctx context.Context, tx *sql.Tx, t *model.Task) error {
	t.UpdatedAt = model.Now()
	return updateTaskTx(ctx, tx, t)
}
