package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// issueColumns 固定 task_issues 的读取列顺序，供 scanIssue 与各查询共用。
const issueColumns = `task_id, issue_id, group_id, source, severity, location, summary, status, resolution, created_at, updated_at`

// issueScanner 抽象 *sql.Row 与 *sql.Rows 的扫描能力，让单行与多行读取共用一套 scan。
type issueScanner interface {
	Scan(dest ...any) error
}

// scanIssue 按 issueColumns 顺序解出一行问题账本记录。
func scanIssue(sc issueScanner) (*model.TaskIssue, error) {
	var is model.TaskIssue
	if err := sc.Scan(&is.TaskID, &is.IssueID, &is.GroupID, &is.Source, &is.Severity,
		&is.Location, &is.Summary, &is.Status, &is.Resolution, &is.CreatedAt, &is.UpdatedAt); err != nil {
		return nil, err
	}
	return &is, nil
}

// UpsertIssue 写入或覆盖一条问题账本记录（主键为 task_id + issue_id）。
//
// 只覆盖可变字段，created_at 仅在首次插入时取值；空时间自动补当前 UTC 时间，
// 保证账本不会出现无法排序的空时间行。
func (s *Store) UpsertIssue(ctx context.Context, issue model.TaskIssue) error {
	if issue.TaskID == "" || issue.IssueID == "" {
		return fmt.Errorf("%w: issue requires task id and issue id", model.ErrInvalidTransition)
	}
	now := model.Now()
	createdAt := issue.CreatedAt
	if createdAt == "" {
		createdAt = now
	}
	updatedAt := issue.UpdatedAt
	if updatedAt == "" {
		updatedAt = now
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO task_issues (`+issueColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id, issue_id) DO UPDATE SET
		   group_id   = excluded.group_id,
		   source     = excluded.source,
		   severity   = excluded.severity,
		   location   = excluded.location,
		   summary    = excluded.summary,
		   status     = excluded.status,
		   resolution = excluded.resolution,
		   updated_at = excluded.updated_at`,
		issue.TaskID, issue.IssueID, issue.GroupID, issue.Source, issue.Severity,
		issue.Location, issue.Summary, issue.Status, issue.Resolution, createdAt, updatedAt)
	if err != nil {
		return fmt.Errorf("db: upsert issue %s/%s: %w", issue.TaskID, issue.IssueID, err)
	}
	return nil
}

// GetIssue 读取单条问题；不存在时返回 model.ErrNotFound。
func (s *Store) GetIssue(ctx context.Context, taskID, issueID string) (*model.TaskIssue, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+issueColumns+` FROM task_issues WHERE task_id = ? AND issue_id = ?`, taskID, issueID)
	is, err := scanIssue(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: issue %s of task %s", model.ErrNotFound, issueID, taskID)
		}
		return nil, fmt.Errorf("db: get issue %s/%s: %w", taskID, issueID, err)
	}
	return is, nil
}

// ListIssues 列出某任务的问题账本；statusFilter 非空时精确过滤状态。
//
// 始终返回非 nil 切片并按 issue_id 升序，调用方可直接遍历、可直接序列化成 []。
func (s *Store) ListIssues(ctx context.Context, taskID, statusFilter string) ([]model.TaskIssue, error) {
	query := `SELECT ` + issueColumns + ` FROM task_issues WHERE task_id = ?`
	args := []any{taskID}
	if statusFilter != "" {
		query += ` AND status = ?`
		args = append(args, statusFilter)
	}
	query += ` ORDER BY issue_id ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list issues of %s: %w", taskID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.TaskIssue{}
	for rows.Next() {
		is, err := scanIssue(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan issue of %s: %w", taskID, err)
		}
		out = append(out, *is)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate issues of %s: %w", taskID, err)
	}
	return out, nil
}
