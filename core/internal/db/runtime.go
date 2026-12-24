package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// runtimeStateColumns 固定 task_runtime_state 的读取列顺序，供 scan 与各查询共用。
const runtimeStateColumns = `task_id, session_id, runtime_status, pending_input, last_assistant_excerpt,
	last_error, idle_since, nudge_count, stalled_emitted, last_nudged_at, last_heartbeat_at, updated_at`

// runtimeScanner 抽象 *sql.Row 与 *sql.Rows 的扫描能力，让运行态读取复用同一套 scan。
type runtimeScanner interface {
	Scan(dest ...any) error
}

// scanRuntimeState 按 runtimeStateColumns 顺序解出一行运行态快照。
func scanRuntimeState(sc runtimeScanner) (*model.TaskRuntimeState, error) {
	var (
		s       model.TaskRuntimeState
		stalled int
	)
	if err := sc.Scan(&s.TaskID, &s.SessionID, &s.RuntimeStatus, &s.PendingInput,
		&s.LastAssistantExcerpt, &s.LastError, &s.IdleSince, &s.NudgeCount, &stalled,
		&s.LastNudgedAt, &s.LastHeartbeatAt, &s.UpdatedAt); err != nil {
		return nil, err
	}
	s.StalledEmitted = stalled != 0
	return &s, nil
}

// UpsertRuntimeState 写入或覆盖任务运行态（主键 task_id）。
//
// 不存在则插入、存在则覆盖全部可变列，保留 ON CONFLICT 语义使重复上报天然幂等。
func (s *Store) UpsertRuntimeState(ctx context.Context, state model.TaskRuntimeState) error {
	if strings.TrimSpace(state.TaskID) == "" {
		return fmt.Errorf("%w: runtime state requires task id", model.ErrInvalidTransition)
	}
	status := strings.TrimSpace(state.RuntimeStatus)
	if status == "" {
		status = model.RuntimeUnknown
	}
	if !model.IsValidRuntimeStatus(status) {
		return fmt.Errorf("%w: unknown runtime status %q", model.ErrInvalidTransition, state.RuntimeStatus)
	}
	stalled := 0
	if state.StalledEmitted {
		stalled = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO task_runtime_state (`+runtimeStateColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id) DO UPDATE SET
		   session_id             = excluded.session_id,
		   runtime_status         = excluded.runtime_status,
		   pending_input          = excluded.pending_input,
		   last_assistant_excerpt = excluded.last_assistant_excerpt,
		   last_error             = excluded.last_error,
		   idle_since             = excluded.idle_since,
		   nudge_count            = excluded.nudge_count,
		   stalled_emitted        = excluded.stalled_emitted,
		   last_nudged_at         = excluded.last_nudged_at,
		   last_heartbeat_at      = excluded.last_heartbeat_at,
		   updated_at             = excluded.updated_at`,
		state.TaskID, state.SessionID, status, state.PendingInput,
		state.LastAssistantExcerpt, state.LastError, state.IdleSince, state.NudgeCount, stalled,
		state.LastNudgedAt, state.LastHeartbeatAt, state.UpdatedAt)
	if err != nil {
		return fmt.Errorf("db: upsert runtime state %s: %w", state.TaskID, err)
	}
	return nil
}

// GetRuntimeState 读取任务运行态；行不存在时返回 model.ErrNotFound。
func (s *Store) GetRuntimeState(ctx context.Context, taskID string) (*model.TaskRuntimeState, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runtimeStateColumns+` FROM task_runtime_state WHERE task_id = ?`, taskID)
	state, err := scanRuntimeState(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: runtime state of %s", model.ErrNotFound, taskID)
		}
		return nil, fmt.Errorf("db: get runtime state %s: %w", taskID, err)
	}
	return state, nil
}

// ListActiveRuntimeStates 列出非终态任务的运行态行（看门狗巡检输入）。
//
// 始终返回非 nil 切片并按 task_id 升序；staged/blocked/done/cancelled/escalated
// 不参与防停摆巡检，避免对尚未开工或已关单的任务误抽。
func (s *Store) ListActiveRuntimeStates(ctx context.Context) ([]model.TaskRuntimeState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.task_id, s.session_id, s.runtime_status, s.pending_input, s.last_assistant_excerpt,
		        s.last_error, s.idle_since, s.nudge_count, s.stalled_emitted, s.last_nudged_at,
		        s.last_heartbeat_at, s.updated_at
		   FROM task_runtime_state s
		   JOIN tasks t ON t.task_id = s.task_id
		  WHERE t.status NOT IN ('done', 'cancelled', 'escalated', 'staged', 'blocked')
		  ORDER BY s.task_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("db: list active runtime states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.TaskRuntimeState{}
	for rows.Next() {
		state, err := scanRuntimeState(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan active runtime state: %w", err)
		}
		out = append(out, *state)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate active runtime states: %w", err)
	}
	return out, nil
}

// questionColumns 固定 task_questions 的读取列顺序。
const questionColumns = `question_id, task_id, group_id, source, questions_json, status, answers_json, answer_text, created_at, answered_at`

// scanQuestion 按 questionColumns 顺序解出一行托管提问记录。
func scanQuestion(sc runtimeScanner) (*model.TaskQuestion, error) {
	var q model.TaskQuestion
	if err := sc.Scan(&q.QuestionID, &q.TaskID, &q.GroupID, &q.Source, &q.QuestionsJSON,
		&q.Status, &q.AnswersJSON, &q.AnswerText, &q.CreatedAt, &q.AnsweredAt); err != nil {
		return nil, err
	}
	return &q, nil
}

// UpsertQuestion 写入或覆盖一条托管提问（主键 task_id + question_id）。
func (s *Store) UpsertQuestion(ctx context.Context, q model.TaskQuestion) error {
	if strings.TrimSpace(q.TaskID) == "" || strings.TrimSpace(q.QuestionID) == "" {
		return fmt.Errorf("%w: question requires task id and question id", model.ErrInvalidTransition)
	}
	status := strings.TrimSpace(q.Status)
	if status == "" {
		status = model.QuestionPending
	}
	createdAt := q.CreatedAt
	if strings.TrimSpace(createdAt) == "" {
		createdAt = model.Now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO task_questions (`+questionColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id, question_id) DO UPDATE SET
		   group_id       = excluded.group_id,
		   source         = excluded.source,
		   questions_json = excluded.questions_json,
		   status         = excluded.status,
		   answers_json   = excluded.answers_json,
		   answer_text    = excluded.answer_text,
		   answered_at    = excluded.answered_at`,
		q.QuestionID, q.TaskID, q.GroupID, q.Source, q.QuestionsJSON,
		status, q.AnswersJSON, q.AnswerText, createdAt, q.AnsweredAt)
	if err != nil {
		return fmt.Errorf("db: upsert question %s/%s: %w", q.TaskID, q.QuestionID, err)
	}
	return nil
}

// GetQuestion 读取单条托管提问；不存在时返回 model.ErrNotFound。
func (s *Store) GetQuestion(ctx context.Context, taskID, questionID string) (*model.TaskQuestion, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+questionColumns+` FROM task_questions WHERE task_id = ? AND question_id = ?`,
		taskID, questionID)
	q, err := scanQuestion(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: question %s of task %s", model.ErrNotFound, questionID, taskID)
		}
		return nil, fmt.Errorf("db: get question %s/%s: %w", taskID, questionID, err)
	}
	return q, nil
}

// ListQuestions 列出任务的全部托管提问（可按状态过滤），按 question_id 升序、始终非 nil。
func (s *Store) ListQuestions(ctx context.Context, taskID, statusFilter string) ([]model.TaskQuestion, error) {
	query := `SELECT ` + questionColumns + ` FROM task_questions WHERE task_id = ?`
	args := []any{taskID}
	if strings.TrimSpace(statusFilter) != "" {
		query += ` AND status = ?`
		args = append(args, strings.TrimSpace(statusFilter))
	}
	query += ` ORDER BY question_id ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list questions of %s: %w", taskID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.TaskQuestion{}
	for rows.Next() {
		q, err := scanQuestion(rows)
		if err != nil {
			return nil, fmt.Errorf("db: scan question of %s: %w", taskID, err)
		}
		out = append(out, *q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate questions of %s: %w", taskID, err)
	}
	return out, nil
}
