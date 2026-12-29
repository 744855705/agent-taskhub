package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// executorSelectColumns 固定 executors 查询列顺序，并附带实时 active_tasks 统计。
//
// 活跃任务口径由 v2.0 契约锁定：非终态且任务定向到该执行器，或已被该执行器认领。
const executorSelectColumns = `e.executor_id, e.display_name, e.kind, e.profile,
	e.auto_session, e.steer, e.interrupt, e.question_modal, e.helper,
	e.models_json, e.git_identity_json,
	e.status, e.last_seen_at, e.created_at, e.updated_at,
	(SELECT COUNT(*) FROM tasks t
	  WHERE (t.target_executor = e.executor_id OR t.executor = e.executor_id)
	    AND t.status NOT IN ('done', 'cancelled', 'staged', 'blocked')) AS active_tasks`

// executorScanner 抽象 *sql.Row 与 *sql.Rows 的扫描能力。
type executorScanner interface {
	Scan(dest ...any) error
}

// scanExecutor 按 executorSelectColumns 的顺序解出一行执行器快照。
func scanExecutor(sc executorScanner) (*model.ExecutorRecord, error) {
	var (
		rec             model.ExecutorRecord
		auto            int
		steer           int
		interrupt       int
		modal           int
		helperCap       int
		modelsJSON      string
		gitIdentityJSON string
	)
	if err := sc.Scan(&rec.ExecutorID, &rec.DisplayName, &rec.Kind, &rec.Profile,
		&auto, &steer, &interrupt, &modal, &helperCap, &modelsJSON, &gitIdentityJSON,
		&rec.Status, &rec.LastSeenAt, &rec.CreatedAt, &rec.UpdatedAt,
		&rec.ActiveTasks); err != nil {
		return nil, err
	}
	rec.Capabilities = model.ExecutorCapabilities{
		AutoSession:   auto != 0,
		Steer:         steer != 0,
		Interrupt:     interrupt != 0,
		QuestionModal: modal != 0,
		Helper:        helperCap != 0,
	}
	rec.Models = []model.ExecutorModelInfo{}
	if strings.TrimSpace(modelsJSON) != "" {
		var parsed []model.ExecutorModelInfo
		if err := json.Unmarshal([]byte(modelsJSON), &parsed); err == nil && parsed != nil {
			rec.Models = parsed
		}
	}
	if strings.TrimSpace(gitIdentityJSON) != "" {
		var gitID model.ExecutorGitIdentity
		if err := json.Unmarshal([]byte(gitIdentityJSON), &gitID); err == nil {
			rec.GitIdentity = &gitID
		}
	}
	return &rec, nil
}

// UpsertExecutor 写入或更新执行器记录（主键 executor_id），保留首次 created_at。
func (s *Store) UpsertExecutor(ctx context.Context, rec model.ExecutorRecord) (*model.ExecutorRecord, error) {
	executorID := strings.TrimSpace(rec.ExecutorID)
	if executorID == "" {
		return nil, fmt.Errorf("%w: executor id must not be empty", model.ErrInvalidTransition)
	}
	status := strings.TrimSpace(rec.Status)
	if status == "" {
		status = model.ExecutorStatusOffline
	}
	if !model.IsValidExecutorStatus(status) {
		return nil, fmt.Errorf("%w: unknown executor status %q", model.ErrInvalidTransition, rec.Status)
	}
	now := model.Now()
	createdAt := strings.TrimSpace(rec.CreatedAt)
	if createdAt == "" {
		createdAt = now
	}
	updatedAt := strings.TrimSpace(rec.UpdatedAt)
	if updatedAt == "" {
		updatedAt = now
	}
	lastSeenAt := strings.TrimSpace(rec.LastSeenAt)
	if lastSeenAt == "" {
		lastSeenAt = updatedAt
	}
	modelsJSON := "[]"
	if len(rec.Models) > 0 {
		if encoded, err := json.Marshal(rec.Models); err == nil {
			modelsJSON = string(encoded)
		}
	}
	gitIdentityJSON := ""
	if rec.GitIdentity != nil {
		normalized := model.ExecutorGitIdentity{
			Configured: rec.GitIdentity.Configured && strings.TrimSpace(rec.GitIdentity.Name) != "" && strings.TrimSpace(rec.GitIdentity.Email) != "",
			Name:       strings.TrimSpace(rec.GitIdentity.Name),
			Email:      strings.TrimSpace(rec.GitIdentity.Email),
			Source:     strings.TrimSpace(rec.GitIdentity.Source),
		}
		if encoded, err := json.Marshal(normalized); err == nil {
			gitIdentityJSON = string(encoded)
		}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO executors (executor_id, display_name, kind, profile,
		   auto_session, steer, interrupt, question_modal, helper, models_json, git_identity_json,
		   status, last_seen_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(executor_id) DO UPDATE SET
		   display_name      = excluded.display_name,
		   kind              = excluded.kind,
		   profile           = excluded.profile,
		   auto_session      = excluded.auto_session,
		   steer             = excluded.steer,
		   interrupt         = excluded.interrupt,
		   question_modal    = excluded.question_modal,
		   helper            = excluded.helper,
		   models_json       = excluded.models_json,
		   git_identity_json = CASE WHEN excluded.git_identity_json <> '' THEN excluded.git_identity_json ELSE executors.git_identity_json END,
		   status            = excluded.status,
		   last_seen_at      = excluded.last_seen_at,
		   updated_at        = excluded.updated_at`,
		executorID, rec.DisplayName, rec.Kind, rec.Profile,
		boolInt(rec.Capabilities.AutoSession), boolInt(rec.Capabilities.Steer),
		boolInt(rec.Capabilities.Interrupt), boolInt(rec.Capabilities.QuestionModal),
		boolInt(rec.Capabilities.Helper),
		modelsJSON, gitIdentityJSON, status, lastSeenAt, createdAt, updatedAt)
	if err != nil {
		return nil, fmt.Errorf("db: upsert executor %s: %w", executorID, err)
	}
	return s.GetExecutor(ctx, executorID)
}

// boolInt 把 bool 编码为 SQLite 的 0/1 整型列。
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// GetExecutor 读取单个执行器快照；不存在时返回 model.ErrNotFound。
func (s *Store) GetExecutor(ctx context.Context, executorID string) (*model.ExecutorRecord, error) {
	executorID = strings.TrimSpace(executorID)
	row := s.db.QueryRowContext(ctx,
		`SELECT `+executorSelectColumns+` FROM executors e WHERE e.executor_id = ?`, executorID)
	rec, err := scanExecutor(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: executor %s", model.ErrNotFound, executorID)
		}
		return nil, fmt.Errorf("db: get executor %s: %w", executorID, err)
	}
	return rec, nil
}

// ListExecutors 列出执行器；onlineOnly 为 true 时只返回在线记录。
func (s *Store) ListExecutors(ctx context.Context, onlineOnly bool) ([]model.ExecutorRecord, error) {
	query := `SELECT ` + executorSelectColumns + ` FROM executors e`
	args := []any{}
	if onlineOnly {
		query += ` WHERE e.status = ?`
		args = append(args, model.ExecutorStatusOnline)
	}
	query += ` ORDER BY e.executor_id ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list executors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.ExecutorRecord{}
	for rows.Next() {
		rec, err := scanExecutor(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan executor: %w", err)
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate executors: %w", err)
	}
	return out, nil
}

// HeartbeatExecutor 续活执行器为 online 并刷新 last_seen_at；不存在返回 model.ErrNotFound。
func (s *Store) HeartbeatExecutor(ctx context.Context, executorID string) (*model.ExecutorRecord, error) {
	executorID = strings.TrimSpace(executorID)
	now := model.Now()
	res, err := s.db.ExecContext(ctx,
		`UPDATE executors SET status = ?, last_seen_at = ?, updated_at = ? WHERE executor_id = ?`,
		model.ExecutorStatusOnline, now, now, executorID)
	if err != nil {
		return nil, fmt.Errorf("db: heartbeat executor %s: %w", executorID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("db: heartbeat executor %s rows: %w", executorID, err)
	}
	if affected == 0 {
		return nil, fmt.Errorf("%w: executor %s", model.ErrNotFound, executorID)
	}
	return s.GetExecutor(ctx, executorID)
}

// MarkExecutorOffline 把执行器标记为 offline；不存在返回 model.ErrNotFound。
func (s *Store) MarkExecutorOffline(ctx context.Context, executorID string) error {
	executorID = strings.TrimSpace(executorID)
	now := model.Now()
	res, err := s.db.ExecContext(ctx,
		`UPDATE executors SET status = ?, updated_at = ? WHERE executor_id = ?`,
		model.ExecutorStatusOffline, now, executorID)
	if err != nil {
		return fmt.Errorf("db: mark executor offline %s: %w", executorID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: mark executor offline %s rows: %w", executorID, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: executor %s", model.ErrNotFound, executorID)
	}
	return nil
}
