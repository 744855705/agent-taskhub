package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// helperRunSelectColumns 固定 helper_runs 查询列顺序，与 scanHelperRun 一一对应。
const helperRunSelectColumns = `run_id, architect_id, executor_id, model_id, provider, reasoning_effort,
	kind, exec_mode, repo_path, worktree_path, group_id, task_id, prompt_excerpt,
	status, claimed_by, error_code, error_message, accessed_files_cnt, commands_cnt,
	workspace_mutated, artifact_rel_dir, result_rel_path, started_at, finished_at,
	elapsed_ms, input_tokens, output_tokens`

// helperRouteSelectColumns 固定 helper_routes 查询列顺序。
const helperRouteSelectColumns = `architect_id, executor_id, model_id, provider, reasoning_effort, updated_at`

// scanHelperRoute 按 helperRouteSelectColumns 解出一行路由配置。
func scanHelperRoute(sc executorScanner) (*model.HelperRoute, error) {
	var route model.HelperRoute
	if err := sc.Scan(&route.ArchitectID, &route.ExecutorID, &route.ModelID,
		&route.Provider, &route.ReasoningEffort, &route.UpdatedAt); err != nil {
		return nil, err
	}
	return &route, nil
}

// scanHelperRun 按 helperRunSelectColumns 解出一行运行记录。
func scanHelperRun(sc executorScanner) (*model.HelperRunRecord, error) {
	var (
		rec     model.HelperRunRecord
		mutated int
	)
	if err := sc.Scan(&rec.RunID, &rec.ArchitectID, &rec.ExecutorID, &rec.ModelID,
		&rec.Provider, &rec.ReasoningEffort, &rec.Kind, &rec.ExecMode, &rec.RepoPath,
		&rec.WorktreePath, &rec.GroupID, &rec.TaskID, &rec.PromptExcerpt, &rec.Status,
		&rec.ClaimedBy, &rec.ErrorCode, &rec.ErrorMessage, &rec.AccessedFilesCnt,
		&rec.CommandsCnt, &mutated, &rec.ArtifactRelDir, &rec.ResultRelPath,
		&rec.StartedAt, &rec.FinishedAt, &rec.ElapsedMs, &rec.InputTokens,
		&rec.OutputTokens); err != nil {
		return nil, err
	}
	rec.WorkspaceMutated = mutated != 0
	return &rec, nil
}

// UpsertHelperRoute 写入或更新某架构师的 Helper 路由（主键 architect_id）。
func (s *Store) UpsertHelperRoute(ctx context.Context, route model.HelperRoute) (*model.HelperRoute, error) {
	architectID := strings.TrimSpace(route.ArchitectID)
	if architectID == "" {
		return nil, fmt.Errorf("%w: helper route architect_id must not be empty", model.ErrInvalidTransition)
	}
	route.ArchitectID = architectID
	route.UpdatedAt = strings.TrimSpace(route.UpdatedAt)
	if route.UpdatedAt == "" {
		route.UpdatedAt = model.Now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO helper_routes (architect_id, executor_id, model_id, provider, reasoning_effort, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(architect_id) DO UPDATE SET
		   executor_id      = excluded.executor_id,
		   model_id         = excluded.model_id,
		   provider         = excluded.provider,
		   reasoning_effort = excluded.reasoning_effort,
		   updated_at       = excluded.updated_at`,
		architectID, strings.TrimSpace(route.ExecutorID), strings.TrimSpace(route.ModelID),
		strings.TrimSpace(route.Provider), strings.TrimSpace(route.ReasoningEffort), route.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("db: upsert helper route %s: %w", architectID, err)
	}
	return s.GetHelperRoute(ctx, architectID)
}

// GetHelperRoute 读取架构师的 Helper 路由；不存在返回 model.ErrNotFound。
func (s *Store) GetHelperRoute(ctx context.Context, architectID string) (*model.HelperRoute, error) {
	architectID = strings.TrimSpace(architectID)
	row := s.db.QueryRowContext(ctx,
		`SELECT `+helperRouteSelectColumns+` FROM helper_routes WHERE architect_id = ?`, architectID)
	route, err := scanHelperRoute(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: helper route %s", model.ErrNotFound, architectID)
		}
		return nil, fmt.Errorf("db: get helper route %s: %w", architectID, err)
	}
	return route, nil
}

// ListHelperRoutes 列出全部架构师的 Helper 路由（按 architect_id 升序）。
func (s *Store) ListHelperRoutes(ctx context.Context) ([]model.HelperRoute, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+helperRouteSelectColumns+` FROM helper_routes ORDER BY architect_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("db: list helper routes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.HelperRoute{}
	for rows.Next() {
		route, err := scanHelperRoute(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan helper route: %w", err)
		}
		out = append(out, *route)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate helper routes: %w", err)
	}
	return out, nil
}

// CreateHelperRun 插入一条 pending_claim 的 Helper 运行记录。
func (s *Store) CreateHelperRun(ctx context.Context, rec model.HelperRunRecord) (*model.HelperRunRecord, error) {
	runID := strings.TrimSpace(rec.RunID)
	if runID == "" {
		return nil, fmt.Errorf("%w: helper run_id must not be empty", model.ErrInvalidTransition)
	}
	rec.RunID = runID
	if strings.TrimSpace(rec.Status) == "" {
		rec.Status = model.HelperStatusPendingClaim
	}
	if strings.TrimSpace(rec.StartedAt) == "" {
		rec.StartedAt = model.Now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO helper_runs (`+helperRunSelectColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.RunID, rec.ArchitectID, rec.ExecutorID, rec.ModelID, rec.Provider,
		rec.ReasoningEffort, rec.Kind, rec.ExecMode, rec.RepoPath, rec.WorktreePath,
		rec.GroupID, rec.TaskID, rec.PromptExcerpt, rec.Status, rec.ClaimedBy,
		rec.ErrorCode, rec.ErrorMessage, rec.AccessedFilesCnt, rec.CommandsCnt,
		boolInt(rec.WorkspaceMutated), rec.ArtifactRelDir, rec.ResultRelPath,
		rec.StartedAt, rec.FinishedAt, rec.ElapsedMs, rec.InputTokens, rec.OutputTokens)
	if err != nil {
		return nil, fmt.Errorf("db: create helper run %s: %w", runID, err)
	}
	return s.GetHelperRun(ctx, runID)
}

// ClaimHelperRun 抢占认领：仅当记录仍为 pending_claim 且目标执行器匹配时原子置为 running。
//
// 0 行影响时区分「记录不存在」（ErrNotFound）与「已被认领/目标不匹配」（ErrAlreadyClaimed），
// 调用方据此返回 404 或 409，不依赖字符串比较。
func (s *Store) ClaimHelperRun(ctx context.Context, runID, instanceID, executorID string) (*model.HelperRunRecord, error) {
	runID = strings.TrimSpace(runID)
	executorID = strings.TrimSpace(executorID)
	res, err := s.db.ExecContext(ctx,
		`UPDATE helper_runs SET status = ?, claimed_by = ?
		 WHERE run_id = ? AND status = ? AND executor_id = ?`,
		model.HelperStatusRunning, strings.TrimSpace(instanceID), runID,
		model.HelperStatusPendingClaim, executorID)
	if err != nil {
		return nil, fmt.Errorf("db: claim helper run %s: %w", runID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("db: claim helper run %s rows: %w", runID, err)
	}
	if affected == 0 {
		var status, owner string
		err := s.db.QueryRowContext(ctx,
			`SELECT status, executor_id FROM helper_runs WHERE run_id = ?`, runID).Scan(&status, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: helper run %s", model.ErrNotFound, runID)
		}
		if err != nil {
			return nil, fmt.Errorf("db: read helper run %s state: %w", runID, err)
		}
		return nil, fmt.Errorf("%w: helper run %s status=%s executor=%s",
			model.ErrAlreadyClaimed, runID, status, owner)
	}
	return s.GetHelperRun(ctx, runID)
}

// UpdateHelperRunResult 回写运行终态、错误与用量字段；记录不存在返回 ErrNotFound。
func (s *Store) UpdateHelperRunResult(ctx context.Context, rec model.HelperRunRecord) (*model.HelperRunRecord, error) {
	runID := strings.TrimSpace(rec.RunID)
	if runID == "" {
		return nil, fmt.Errorf("%w: helper run_id must not be empty", model.ErrInvalidTransition)
	}
	if strings.TrimSpace(rec.FinishedAt) == "" {
		rec.FinishedAt = model.Now()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE helper_runs SET
		   status = ?, error_code = ?, error_message = ?,
		   accessed_files_cnt = ?, commands_cnt = ?, workspace_mutated = ?,
		   artifact_rel_dir = ?, result_rel_path = ?, finished_at = ?,
		   elapsed_ms = ?, input_tokens = ?, output_tokens = ?
		 WHERE run_id = ?`,
		rec.Status, rec.ErrorCode, rec.ErrorMessage,
		rec.AccessedFilesCnt, rec.CommandsCnt, boolInt(rec.WorkspaceMutated),
		rec.ArtifactRelDir, rec.ResultRelPath, rec.FinishedAt,
		rec.ElapsedMs, rec.InputTokens, rec.OutputTokens, runID)
	if err != nil {
		return nil, fmt.Errorf("db: update helper run %s: %w", runID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("db: update helper run %s rows: %w", runID, err)
	}
	if affected == 0 {
		return nil, fmt.Errorf("%w: helper run %s", model.ErrNotFound, runID)
	}
	return s.GetHelperRun(ctx, runID)
}

// GetHelperRun 读取单条 Helper 运行记录；不存在返回 model.ErrNotFound。
func (s *Store) GetHelperRun(ctx context.Context, runID string) (*model.HelperRunRecord, error) {
	runID = strings.TrimSpace(runID)
	row := s.db.QueryRowContext(ctx,
		`SELECT `+helperRunSelectColumns+` FROM helper_runs WHERE run_id = ?`, runID)
	rec, err := scanHelperRun(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: helper run %s", model.ErrNotFound, runID)
		}
		return nil, fmt.Errorf("db: get helper run %s: %w", runID, err)
	}
	return rec, nil
}

// ListHelperRuns 按过滤条件列出运行记录，按 started_at 倒序（同刻按 run_id 倒序）。
func (s *Store) ListHelperRuns(ctx context.Context, filter model.HelperRunFilter) ([]model.HelperRunRecord, error) {
	conditions := []string{}
	args := []any{}
	if v := strings.TrimSpace(filter.RepoPath); v != "" {
		conditions = append(conditions, "repo_path = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.Kind); v != "" {
		conditions = append(conditions, "kind = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.GroupID); v != "" {
		conditions = append(conditions, "group_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.TaskID); v != "" {
		conditions = append(conditions, "task_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.Status); v != "" {
		conditions = append(conditions, "status = ?")
		args = append(args, v)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	query := `SELECT ` + helperRunSelectColumns + ` FROM helper_runs`
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY started_at DESC, run_id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list helper runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.HelperRunRecord{}
	for rows.Next() {
		rec, err := scanHelperRun(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan helper run: %w", err)
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate helper runs: %w", err)
	}
	return out, nil
}
