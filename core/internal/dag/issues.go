package dag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// issueColumns 固定 task_issues 的读取列顺序，供 dag 内各事务读取共用。
const issueColumns = `task_id, issue_id, group_id, source, severity, location, summary, status, resolution, created_at, updated_at`

// AddIssue 在任务下登记一条问题（架构师评审提出或执行器自陈），返回账本条目与事件 seq。
//
// 编号按本任务已有 ISS-<NN> 的最大号 +1 生成，且与写入同处一个事务：单写者模型下
// 并发登记不会撞号，也不会出现「已扣号但未落库」的空洞。
func (e *Engine) AddIssue(ctx context.Context, taskID, source, severity, location, summary string) (*model.TaskIssue, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	if strings.TrimSpace(summary) == "" {
		return nil, 0, fmt.Errorf("%w: issue summary must not be empty", model.ErrInvalidTransition)
	}
	source = normalizedIssueSource(source)
	if !model.IsValidIssueSource(source) {
		return nil, 0, fmt.Errorf("%w: unknown issue source %q", model.ErrInvalidTransition, source)
	}
	severity = normalizedSeverity(severity)
	if !model.IsValidSeverity(severity) {
		return nil, 0, fmt.Errorf("%w: unknown issue severity %q", model.ErrInvalidTransition, severity)
	}
	var (
		issue *model.TaskIssue
		seq   int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		nextID, err := nextIssueIDTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		now := model.Now()
		is := model.TaskIssue{
			IssueID:   nextID,
			TaskID:    taskID,
			GroupID:   t.GroupID,
			Source:    source,
			Severity:  severity,
			Location:  location,
			Summary:   summary,
			Status:    model.IssueOpen,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := insertIssueTx(ctx, tx, is); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventIssueRecorded, eventPayload(
			"issue_id", is.IssueID,
			"severity", severity,
			"location", location,
			"summary", summary,
			"status", is.Status,
		), source)
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		issue, seq = &is, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return issue, seq, nil
}

// UpdateIssue 更新问题状态与处理说明，并追加 issue_updated 事件。
//
// 只允许 open/resolved/wontfix 三个取值；resolution 允许为空（例如重新打开时清空），
// 但每次状态变更都留痕，便于回溯「谁在什么时候认定此问题已解决」。
func (e *Engine) UpdateIssue(ctx context.Context, taskID, issueID, status, resolution string) (*model.TaskIssue, int64, error) {
	if !model.IsValidIssueStatus(status) {
		return nil, 0, fmt.Errorf("%w: unknown issue status %q", model.ErrInvalidTransition, status)
	}
	var (
		issue *model.TaskIssue
		seq   int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		current, err := getIssueTx(ctx, tx, taskID, issueID)
		if err != nil {
			return err
		}
		current.Status = status
		current.Resolution = resolution
		current.UpdatedAt = model.Now()
		if err := updateIssueTx(ctx, tx, *current); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventIssueUpdated, eventPayload(
			"issue_id", issueID,
			"status", status,
			"resolution", resolution,
		), "architect")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		issue, seq = current, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return issue, seq, nil
}

// ListIssues 列出任务的问题账本；statusFilter 非空时精确过滤，始终返回非 nil 切片。
func (e *Engine) ListIssues(ctx context.Context, taskID, statusFilter string) ([]model.TaskIssue, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out []model.TaskIssue
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		issues, err := listIssuesTx(ctx, tx, taskID, statusFilter)
		if err != nil {
			return err
		}
		out = issues
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// insertIssueTx 写入问题账本行。
func insertIssueTx(ctx context.Context, tx *sql.Tx, is model.TaskIssue) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO task_issues (`+issueColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		is.TaskID, is.IssueID, is.GroupID, is.Source, is.Severity, is.Location,
		is.Summary, is.Status, is.Resolution, is.CreatedAt, is.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dag: insert issue %s/%s: %w", is.TaskID, is.IssueID, err)
	}
	return nil
}

// updateIssueTx 覆盖问题账本行的可变列（状态、处理说明与更新时间）。
func updateIssueTx(ctx context.Context, tx *sql.Tx, is model.TaskIssue) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE task_issues SET status = ?, resolution = ?, updated_at = ?`+
			` WHERE task_id = ? AND issue_id = ?`,
		is.Status, is.Resolution, is.UpdatedAt, is.TaskID, is.IssueID)
	if err != nil {
		return fmt.Errorf("dag: update issue %s/%s: %w", is.TaskID, is.IssueID, err)
	}
	return nil
}

// getIssueTx 在事务内读取单条问题；不存在时返回 model.ErrNotFound。
func getIssueTx(ctx context.Context, tx *sql.Tx, taskID, issueID string) (*model.TaskIssue, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+issueColumns+` FROM task_issues WHERE task_id = ? AND issue_id = ?`, taskID, issueID)
	var is model.TaskIssue
	err := row.Scan(&is.TaskID, &is.IssueID, &is.GroupID, &is.Source, &is.Severity,
		&is.Location, &is.Summary, &is.Status, &is.Resolution, &is.CreatedAt, &is.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: issue %s of task %s", model.ErrNotFound, issueID, taskID)
		}
		return nil, fmt.Errorf("dag: get issue %s/%s: %w", taskID, issueID, err)
	}
	return &is, nil
}

// listIssuesTx 读取任务的问题账本（可按状态过滤），按 issue_id 升序返回。
func listIssuesTx(ctx context.Context, tx *sql.Tx, taskID, statusFilter string) ([]model.TaskIssue, error) {
	query := `SELECT ` + issueColumns + ` FROM task_issues WHERE task_id = ?`
	args := []any{taskID}
	if statusFilter != "" {
		query += ` AND status = ?`
		args = append(args, statusFilter)
	}
	query += ` ORDER BY issue_id ASC`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dag: list issues of %s: %w", taskID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.TaskIssue{}
	for rows.Next() {
		var is model.TaskIssue
		if err := rows.Scan(&is.TaskID, &is.IssueID, &is.GroupID, &is.Source, &is.Severity,
			&is.Location, &is.Summary, &is.Status, &is.Resolution, &is.CreatedAt, &is.UpdatedAt); err != nil {
			return nil, fmt.Errorf("dag: scan issue of %s: %w", taskID, err)
		}
		out = append(out, is)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate issues of %s: %w", taskID, err)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].IssueID < out[j].IssueID })
	return out, nil
}

// nextIssueIDTx 按本任务已有 ISS-<NN> 的最大号 +1 生成下一个问题编号。
//
// 只认严格 ISS-<数字> 形式：解析失败的历史脏值直接跳过，避免一条异常记录把编号带偏。
func nextIssueIDTx(ctx context.Context, tx *sql.Tx, taskID string) (string, error) {
	issues, err := listIssuesTx(ctx, tx, taskID, "")
	if err != nil {
		return "", err
	}
	max := 0
	for _, is := range issues {
		n, ok := parseIssueSeq(is.IssueID)
		if !ok {
			continue
		}
		if n > max {
			max = n
		}
	}
	return formatIssueID(max + 1), nil
}

// parseIssueSeq 解析 ISS-<NN> 形式的编号，返回其整数部分。
func parseIssueSeq(id string) (int, bool) {
	trimmed := strings.TrimSpace(id)
	if !strings.HasPrefix(trimmed, "ISS-") {
		return 0, false
	}
	digits := trimmed[len("ISS-"):]
	if digits == "" {
		return 0, false
	}
	for _, r := range digits {
		if r < 48 || r > 57 {
			return 0, false
		}
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// formatIssueID 左补零成两位：1 -> ISS-01，100 -> ISS-100。
func formatIssueID(n int) string {
	digits := strconv.Itoa(n)
	if len(digits) < 2 {
		digits = "0" + digits
	}
	return "ISS-" + digits
}

// normalizedIssueSource 把空来源收敛为默认值 architect（架构师评审提出）。
func normalizedIssueSource(source string) string {
	trimmed := strings.TrimSpace(source)
	if trimmed == "" {
		return model.IssueSourceArchitect
	}
	return trimmed
}

// normalizedSeverity 把空级别收敛为默认值 suggestion（不阻塞当前交付）。
func normalizedSeverity(severity string) string {
	trimmed := strings.TrimSpace(severity)
	if trimmed == "" {
		return model.SeveritySuggestion
	}
	return trimmed
}
