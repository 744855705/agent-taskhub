package dag

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// questionColumns 固定 task_questions 的读取列顺序。
const questionColumns = `question_id, task_id, group_id, source, questions_json, status, answers_json, answer_text, created_at, answered_at`

// scanQuestionRow 按 questionColumns 顺序解出一行托管提问。
func scanQuestionRow(row *sql.Row) (*model.TaskQuestion, error) {
	var q model.TaskQuestion
	if err := row.Scan(&q.QuestionID, &q.TaskID, &q.GroupID, &q.Source, &q.QuestionsJSON,
		&q.Status, &q.AnswersJSON, &q.AnswerText, &q.CreatedAt, &q.AnsweredAt); err != nil {
		return nil, err
	}
	return &q, nil
}

// CreateQuestion 发起一条托管提问：分配 Q-<NN> 编号、落库并追加 executor_question 事件。
//
// 编号按任务已有 Q-<NN> 最大号 +1 生成，与写入同处一个事务，单写者模型下不会撞号。
func (e *Engine) CreateQuestion(ctx context.Context, taskID, source, questionsJSON string) (*model.TaskQuestion, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	source = strings.TrimSpace(source)
	if source == "" {
		source = model.QuestionSourceCLIAsk
	}
	if !model.IsValidQuestionSource(source) {
		return nil, 0, fmt.Errorf("%w: unknown question source %q", model.ErrInvalidTransition, source)
	}
	questionsJSON = strings.TrimSpace(questionsJSON)
	if questionsJSON == "" || !json.Valid([]byte(questionsJSON)) {
		return nil, 0, fmt.Errorf("%w: questions_json must be valid non-empty JSON", model.ErrInvalidTransition)
	}
	var (
		out *model.TaskQuestion
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		nextID, err := nextQuestionIDTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		now := model.Now()
		q := model.TaskQuestion{
			QuestionID:    nextID,
			TaskID:        taskID,
			GroupID:       t.GroupID,
			Source:        source,
			QuestionsJSON: questionsJSON,
			Status:        model.QuestionPending,
			CreatedAt:     now,
		}
		if err := insertQuestionTx(ctx, tx, q); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventExecutorQuestion, eventPayload(
			"question_id", q.QuestionID,
			"source", source,
			"questions_json", questionsJSON,
		), "executor")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		out, seq = &q, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}

// AnswerQuestion 答复托管提问：只允许 pending 问题被回答，同事务回写答案并清零抽动计数。
func (e *Engine) AnswerQuestion(ctx context.Context, taskID, questionID, answersJSON, answerText string) (*model.TaskQuestion, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	questionID = strings.TrimSpace(questionID)
	if questionID == "" {
		return nil, 0, fmt.Errorf("%w: question id must not be empty", model.ErrInvalidTransition)
	}
	var (
		out *model.TaskQuestion
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		q, err := getQuestionTx(ctx, tx, taskID, questionID)
		if err != nil {
			return err
		}
		if q.Status != model.QuestionPending {
			return fmt.Errorf("%w: question %s of task %s is %s, only pending can be answered", model.ErrInvalidTransition, questionID, taskID, q.Status)
		}
		now := model.Now()
		q.Status = model.QuestionAnswered
		q.AnswersJSON = answersJSON
		q.AnswerText = answerText
		q.AnsweredAt = now
		if err := updateQuestionTx(ctx, tx, *q); err != nil {
			return err
		}
		if err := resetRuntimeProgressTx(ctx, tx, taskID); err != nil {
			return err
		}
		if err := resetRuntimePendingInputTx(ctx, tx, taskID); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventQuestionAnswered, eventPayload(
			"question_id", questionID,
			"answers_json", answersJSON,
			"answer_text", answerText,
		), "architect")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		out, seq = q, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}

// GetQuestion 读取单条托管提问；不存在时返回 model.ErrNotFound。
func (e *Engine) GetQuestion(ctx context.Context, taskID, questionID string) (*model.TaskQuestion, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out *model.TaskQuestion
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		q, err := getQuestionTx(ctx, tx, taskID, questionID)
		if err != nil {
			return err
		}
		out = q
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListQuestions 列出任务托管提问；statusFilter 非空时按状态过滤，始终返回非 nil 切片并按编号升序。
func (e *Engine) ListQuestions(ctx context.Context, taskID, statusFilter string) ([]model.TaskQuestion, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out []model.TaskQuestion
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		list, err := listQuestionsTx(ctx, tx, taskID, statusFilter)
		if err != nil {
			return err
		}
		out = list
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// insertQuestionTx 写入一条 pending 托管提问。
func insertQuestionTx(ctx context.Context, tx *sql.Tx, q model.TaskQuestion) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO task_questions (`+questionColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		q.QuestionID, q.TaskID, q.GroupID, q.Source, q.QuestionsJSON,
		q.Status, q.AnswersJSON, q.AnswerText, q.CreatedAt, q.AnsweredAt)
	if err != nil {
		return fmt.Errorf("dag: insert question %s/%s: %w", q.TaskID, q.QuestionID, err)
	}
	return nil
}

// updateQuestionTx 回写提问状态与答复内容。
func updateQuestionTx(ctx context.Context, tx *sql.Tx, q model.TaskQuestion) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE task_questions SET status = ?, answers_json = ?, answer_text = ?, answered_at = ?
		 WHERE task_id = ? AND question_id = ?`,
		q.Status, q.AnswersJSON, q.AnswerText, q.AnsweredAt, q.TaskID, q.QuestionID)
	if err != nil {
		return fmt.Errorf("dag: update question %s/%s: %w", q.TaskID, q.QuestionID, err)
	}
	return nil
}

// getQuestionTx 在事务内读取单条提问；不存在时返回 model.ErrNotFound。
func getQuestionTx(ctx context.Context, tx *sql.Tx, taskID, questionID string) (*model.TaskQuestion, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+questionColumns+` FROM task_questions WHERE task_id = ? AND question_id = ?`,
		taskID, questionID)
	q, err := scanQuestionRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: question %s of task %s", model.ErrNotFound, questionID, taskID)
		}
		return nil, fmt.Errorf("dag: get question %s/%s: %w", taskID, questionID, err)
	}
	return q, nil
}

// listQuestionsTx 读取任务提问列表（可按状态过滤），按 question_id 升序且始终非 nil。
func listQuestionsTx(ctx context.Context, tx *sql.Tx, taskID, statusFilter string) ([]model.TaskQuestion, error) {
	query := `SELECT ` + questionColumns + ` FROM task_questions WHERE task_id = ?`
	args := []any{taskID}
	if trimmed := strings.TrimSpace(statusFilter); trimmed != "" {
		query += ` AND status = ?`
		args = append(args, trimmed)
	}
	query += ` ORDER BY question_id ASC`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dag: list questions of %s: %w", taskID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.TaskQuestion{}
	for rows.Next() {
		var q model.TaskQuestion
		if err := rows.Scan(&q.QuestionID, &q.TaskID, &q.GroupID, &q.Source, &q.QuestionsJSON,
			&q.Status, &q.AnswersJSON, &q.AnswerText, &q.CreatedAt, &q.AnsweredAt); err != nil {
			return nil, fmt.Errorf("dag: scan question of %s: %w", taskID, err)
		}
		out = append(out, q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate questions of %s: %w", taskID, err)
	}
	return out, nil
}

// nextQuestionIDTx 按本任务已有 Q-<NN> 最大号 +1 生成下一个提问编号。
func nextQuestionIDTx(ctx context.Context, tx *sql.Tx, taskID string) (string, error) {
	questions, err := listQuestionsTx(ctx, tx, taskID, "")
	if err != nil {
		return "", err
	}
	max := 0
	for _, q := range questions {
		n, ok := parseQuestionSeq(q.QuestionID)
		if !ok {
			continue
		}
		if n > max {
			max = n
		}
	}
	return formatQuestionID(max + 1), nil
}

// parseQuestionSeq 解析 Q-<数字> 形式编号；脏值返回 false 并跳过，避免把最大号带偏。
func parseQuestionSeq(id string) (int, bool) {
	trimmed := strings.TrimSpace(id)
	if !strings.HasPrefix(trimmed, "Q-") {
		return 0, false
	}
	digits := trimmed[len("Q-"):]
	if digits == "" {
		return 0, false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// formatQuestionID 左补零成两位：1 -> Q-01，100 -> Q-100。
func formatQuestionID(n int) string {
	digits := strconv.Itoa(n)
	if len(digits) < 2 {
		digits = "0" + digits
	}
	return "Q-" + digits
}
