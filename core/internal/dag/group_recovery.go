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

// 组级恢复状态与事件类型。
//
// 一个任务组最多只保留一行 group_recovery：active 表示梯度重试定时器正在运行，
// exhausted 表示 6 档全部失败后全线暂停等待人工，quota_paused 表示额度/配额耗尽
// 暂停等待人工（绝不自动切换模型或供应商）。行被删除即代表恢复完成/人工解除。
const (
	GroupRecoveryActive      = "active"
	GroupRecoveryExhausted   = "exhausted"
	GroupRecoveryQuotaPaused = "quota_paused"

	eventGroupRecoveryUpdated = "group_recovery_updated"
)

// RecoveryTaskState 记录挂靠到组级恢复器的单个任务及其暂停前状态。
type RecoveryTaskState struct {
	TaskID      string `json:"task_id"`
	PriorStatus string `json:"prior_status"`
	Reason      string `json:"reason"`
	AttachedAt  string `json:"attached_at"`
}

// GroupRecovery 是任务组级唯一恢复器的持久化快照。
type GroupRecovery struct {
	GroupID          string              `json:"group_id"`
	State            string              `json:"state"`
	Reason           string              `json:"reason"`
	Tier             int                 `json:"tier"`
	AttemptCount     int                 `json:"attempt_count"`
	NextAttemptAt    string              `json:"next_attempt_at"`
	AttemptStartedAt string              `json:"attempt_started_at"`
	EvaluateAt       string              `json:"evaluate_at"`
	StartedAt        string              `json:"started_at"`
	UpdatedAt        string              `json:"updated_at"`
	LastError        string              `json:"last_error"`
	LastAttemptAt    string              `json:"last_attempt_at"`
	RecoveredAt      string              `json:"recovered_at"`
	AttachedTasks    []RecoveryTaskState `json:"attached_tasks"`
}

// StartGroupRecoveryInput 是触发/挂靠组级恢复器的输入。
type StartGroupRecoveryInput struct {
	GroupID       string
	TaskID        string
	State         string
	Reason        string
	LastError     string
	NextAttemptAt string
}

const groupRecoverySchema = `CREATE TABLE IF NOT EXISTS group_recovery (
	group_id           TEXT PRIMARY KEY,
	state              TEXT NOT NULL DEFAULT '',
	reason             TEXT NOT NULL DEFAULT '',
	tier               INTEGER NOT NULL DEFAULT 0,
	attempt_count      INTEGER NOT NULL DEFAULT 0,
	next_attempt_at    TEXT NOT NULL DEFAULT '',
	attempt_started_at TEXT NOT NULL DEFAULT '',
	evaluate_at        TEXT NOT NULL DEFAULT '',
	started_at         TEXT NOT NULL DEFAULT '',
	updated_at         TEXT NOT NULL DEFAULT '',
	last_error         TEXT NOT NULL DEFAULT '',
	last_attempt_at    TEXT NOT NULL DEFAULT '',
	recovered_at       TEXT NOT NULL DEFAULT '',
	attached_json      TEXT NOT NULL DEFAULT '[]'
)`

const groupRecoveryColumns = `group_id, state, reason, tier, attempt_count, next_attempt_at,
	attempt_started_at, evaluate_at, started_at, updated_at, last_error, last_attempt_at,
	recovered_at, attached_json`

// ensureGroupRecoverySchema 幂等建表。表归 dag 包所有（而不是 db 包），
// 这样所有恢复状态读写仍集中在本包，不改动 db 包即可平滑升级旧库。
func (e *Engine) ensureGroupRecoverySchema(ctx context.Context) error {
	if err := e.ready(); err != nil {
		return err
	}
	if _, err := e.store.DB().ExecContext(ctx, groupRecoverySchema); err != nil {
		return fmt.Errorf("dag: ensure group_recovery schema: %w", err)
	}
	return nil
}

type recoveryScanner interface {
	Scan(dest ...any) error
}

func scanGroupRecovery(sc recoveryScanner) (*GroupRecovery, error) {
	var (
		rec  GroupRecovery
		json string
	)
	if err := sc.Scan(&rec.GroupID, &rec.State, &rec.Reason, &rec.Tier, &rec.AttemptCount,
		&rec.NextAttemptAt, &rec.AttemptStartedAt, &rec.EvaluateAt, &rec.StartedAt,
		&rec.UpdatedAt, &rec.LastError, &rec.LastAttemptAt, &rec.RecoveredAt, &json); err != nil {
		return nil, err
	}
	rec.AttachedTasks = []RecoveryTaskState{}
	if strings.TrimSpace(json) != "" {
		if err := jsonUnmarshalAttached(json, &rec.AttachedTasks); err != nil {
			return nil, fmt.Errorf("dag: decode attached tasks of %s: %w", rec.GroupID, err)
		}
	}
	return &rec, nil
}

func jsonUnmarshalAttached(raw string, out *[]RecoveryTaskState) error {
	return json.Unmarshal([]byte(raw), out)
}

func getGroupRecoveryTx(ctx context.Context, tx *sql.Tx, groupID string) (*GroupRecovery, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+groupRecoveryColumns+` FROM group_recovery WHERE group_id = ?`, groupID)
	rec, err := scanGroupRecovery(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.ErrNotFound
		}
		return nil, fmt.Errorf("dag: get group recovery %s: %w", groupID, err)
	}
	return rec, nil
}

func upsertGroupRecoveryTx(ctx context.Context, tx *sql.Tx, rec GroupRecovery) error {
	if rec.AttachedTasks == nil {
		rec.AttachedTasks = []RecoveryTaskState{}
	}
	raw, err := json.Marshal(rec.AttachedTasks)
	if err != nil {
		return fmt.Errorf("dag: encode attached tasks of %s: %w", rec.GroupID, err)
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO group_recovery (`+groupRecoveryColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(group_id) DO UPDATE SET
		   state = excluded.state,
		   reason = excluded.reason,
		   tier = excluded.tier,
		   attempt_count = excluded.attempt_count,
		   next_attempt_at = excluded.next_attempt_at,
		   attempt_started_at = excluded.attempt_started_at,
		   evaluate_at = excluded.evaluate_at,
		   started_at = excluded.started_at,
		   updated_at = excluded.updated_at,
		   last_error = excluded.last_error,
		   last_attempt_at = excluded.last_attempt_at,
		   recovered_at = excluded.recovered_at,
		   attached_json = excluded.attached_json`,
		rec.GroupID, rec.State, rec.Reason, rec.Tier, rec.AttemptCount,
		rec.NextAttemptAt, rec.AttemptStartedAt, rec.EvaluateAt, rec.StartedAt,
		rec.UpdatedAt, rec.LastError, rec.LastAttemptAt, rec.RecoveredAt, string(raw))
	if err != nil {
		return fmt.Errorf("dag: upsert group recovery %s: %w", rec.GroupID, err)
	}
	return nil
}

func deleteGroupRecoveryTx(ctx context.Context, tx *sql.Tx, groupID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM group_recovery WHERE group_id = ?`, groupID); err != nil {
		return fmt.Errorf("dag: delete group recovery %s: %w", groupID, err)
	}
	return nil
}

// GetGroupRecovery 读取任务组的恢复器快照；不存在返回 nil, nil。
func (e *Engine) GetGroupRecovery(ctx context.Context, groupID string) (*GroupRecovery, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return nil, nil
	}
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, err
	}
	var out *GroupRecovery
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		rec, err := getGroupRecoveryTx(ctx, tx, groupID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return nil
			}
			return err
		}
		out = rec
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListGroupRecoveries 列出满足状态过滤条件的恢复器；states 为空时返回全部。
func (e *Engine) ListGroupRecoveries(ctx context.Context, states ...string) ([]GroupRecovery, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, err
	}
	query := `SELECT ` + groupRecoveryColumns + ` FROM group_recovery`
	args := []any{}
	if len(states) > 0 {
		placeholders := make([]string, 0, len(states))
		for _, s := range states {
			placeholders = append(placeholders, "?")
			args = append(args, s)
		}
		query += ` WHERE state IN (` + strings.Join(placeholders, ",") + `)`
	}
	query += ` ORDER BY group_id ASC`
	rows, err := e.store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dag: list group recoveries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []GroupRecovery{}
	for rows.Next() {
		rec, err := scanGroupRecovery(rows)
		if err != nil {
			return nil, fmt.Errorf("dag: scan group recovery: %w", err)
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dag: iterate group recoveries: %w", err)
	}
	return out, nil
}

// GroupRecoveryBlocking 返回阻塞本组派发的恢复器（存在即阻塞），不存在返回 nil。
func (e *Engine) GroupRecoveryBlocking(ctx context.Context, groupID string) (*GroupRecovery, error) {
	return e.GetGroupRecovery(ctx, strings.TrimSpace(groupID))
}

// StartGroupRecovery 触发任务组的唯一恢复器，或把新失败任务挂靠到既有恢复器。
//
// 返回值 created 表示本次是否新建了恢复器（即是否新建定时器）；同一任务组任何时刻
// 只会有一行记录，因此第二个失败任务只会挂靠，不会重复建定时器。
func (e *Engine) StartGroupRecovery(ctx context.Context, in StartGroupRecoveryInput) (*GroupRecovery, bool, int64, error) {
	if err := e.ready(); err != nil {
		return nil, false, 0, err
	}
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, false, 0, err
	}
	taskID := strings.TrimSpace(in.TaskID)
	state := strings.TrimSpace(in.State)
	if state == "" {
		state = GroupRecoveryActive
	}
	if state != GroupRecoveryActive && state != GroupRecoveryExhausted && state != GroupRecoveryQuotaPaused {
		return nil, false, 0, fmt.Errorf("%w: unknown group recovery state %q", model.ErrInvalidTransition, state)
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "组级恢复器触发"
	}
	var (
		out     *GroupRecovery
		created bool
		seq     int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status == model.StatusDone || t.Status == model.StatusCancelled {
			return fmt.Errorf("%w: terminal task %s cannot enter group recovery", model.ErrInvalidTransition, taskID)
		}
		groupID := t.GroupID
		if trimmed := strings.TrimSpace(in.GroupID); trimmed != "" && trimmed != groupID {
			return fmt.Errorf("%w: task %s does not belong to group %s", model.ErrInvalidTransition, taskID, trimmed)
		}
		now := model.Now()
		existing, err := getGroupRecoveryTx(ctx, tx, groupID)
		if err != nil && !errors.Is(err, model.ErrNotFound) {
			return err
		}
		if existing == nil {
			created = true
			out = &GroupRecovery{
				GroupID:       groupID,
				State:         state,
				Reason:        reason,
				NextAttemptAt: strings.TrimSpace(in.NextAttemptAt),
				StartedAt:     now,
				UpdatedAt:     now,
				LastError:     strings.TrimSpace(in.LastError),
				AttachedTasks: []RecoveryTaskState{},
			}
		} else {
			out = existing
			if state == GroupRecoveryQuotaPaused && out.State != GroupRecoveryExhausted {
				out.State = GroupRecoveryQuotaPaused
				out.NextAttemptAt = ""
				out.AttemptStartedAt = ""
				out.EvaluateAt = ""
			}
		}
		attached := false
		for i := range out.AttachedTasks {
			if out.AttachedTasks[i].TaskID == taskID {
				attached = true
				break
			}
		}
		if !attached {
			prior := string(t.Status)
			if t.Status == model.StatusEscalated || t.Status == "" {
				prior = string(model.StatusReady)
			}
			out.AttachedTasks = append(out.AttachedTasks, RecoveryTaskState{
				TaskID:      taskID,
				PriorStatus: prior,
				Reason:      reason,
				AttachedAt:  now,
			})
			if t.Status != model.StatusEscalated {
				t.Status = model.StatusEscalated
			}
			t.EscalationReason = "组级恢复挂起：" + reason
			t.UpdatedAt = now
			if err := updateTaskTx(ctx, tx, t); err != nil {
				return err
			}
		}
		out.UpdatedAt = now
		if out.LastError == "" {
			out.LastError = strings.TrimSpace(in.LastError)
		}
		if err := upsertGroupRecoveryTx(ctx, tx, *out); err != nil {
			return err
		}
		action := "attached"
		if created {
			action = "started"
		}
		payload := eventPayload(
			"action", action,
			"state", out.State,
			"reason", out.Reason,
			"tier", strconv.Itoa(out.Tier),
			"task_id", taskID,
			"next_attempt_at", out.NextAttemptAt,
			"attached_count", strconv.Itoa(len(out.AttachedTasks)),
		)
		s, err := appendEventTx(ctx, tx, groupID, taskID, eventGroupRecoveryUpdated, payload, "system")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		seq = s
		return nil
	})
	if err != nil {
		return nil, false, 0, err
	}
	return out, created, seq, nil
}

// RecordRecoveryAttemptStart 记录一次梯度恢复尝试已发出（进入观察窗口）。
func (e *Engine) RecordRecoveryAttemptStart(ctx context.Context, groupID string, tier int, startedAt, evaluateAt string) (*GroupRecovery, int64, error) {
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, 0, err
	}
	var (
		out *GroupRecovery
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		rec, err := getGroupRecoveryTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if rec.State != GroupRecoveryActive {
			return fmt.Errorf("%w: group %s recovery is %s, not active", model.ErrInvalidTransition, groupID, rec.State)
		}
		rec.Tier = tier
		rec.AttemptCount++
		rec.AttemptStartedAt = startedAt
		rec.EvaluateAt = evaluateAt
		rec.LastAttemptAt = startedAt
		rec.UpdatedAt = startedAt
		if err := upsertGroupRecoveryTx(ctx, tx, *rec); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, groupID, "", eventGroupRecoveryUpdated, eventPayload(
			"action", "attempt_started",
			"state", rec.State,
			"tier", strconv.Itoa(tier),
			"attempt_count", strconv.Itoa(rec.AttemptCount),
			"started_at", startedAt,
			"evaluate_at", evaluateAt,
		), "system")
		if err != nil {
			return err
		}
		out, seq = rec, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}

// ScheduleRecoveryNext 记录当前档位尝试失败并排期下一档。
func (e *Engine) ScheduleRecoveryNext(ctx context.Context, groupID string, tier int, nextAttemptAt, lastError, reason string) (*GroupRecovery, int64, error) {
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, 0, err
	}
	var (
		out *GroupRecovery
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		rec, err := getGroupRecoveryTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		now := model.Now()
		rec.State = GroupRecoveryActive
		rec.Tier = tier
		rec.NextAttemptAt = nextAttemptAt
		rec.AttemptStartedAt = ""
		rec.EvaluateAt = ""
		rec.LastError = strings.TrimSpace(lastError)
		if strings.TrimSpace(reason) != "" {
			rec.Reason = strings.TrimSpace(reason)
		}
		rec.UpdatedAt = now
		if err := upsertGroupRecoveryTx(ctx, tx, *rec); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, groupID, "", eventGroupRecoveryUpdated, eventPayload(
			"action", "attempt_failed",
			"state", rec.State,
			"tier", strconv.Itoa(tier),
			"next_attempt_at", nextAttemptAt,
			"last_error", rec.LastError,
		), "system")
		if err != nil {
			return err
		}
		out, seq = rec, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}

// ExhaustGroupRecovery 把恢复器置为 6 档耗尽的全线暂停态：停止定时重试，等待人工介入。
func (e *Engine) ExhaustGroupRecovery(ctx context.Context, groupID, lastError, reason string) (*GroupRecovery, int64, error) {
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, 0, err
	}
	var (
		out *GroupRecovery
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		rec, err := getGroupRecoveryTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		rec.State = GroupRecoveryExhausted
		rec.NextAttemptAt = ""
		rec.AttemptStartedAt = ""
		rec.EvaluateAt = ""
		rec.LastError = strings.TrimSpace(lastError)
		if strings.TrimSpace(reason) != "" {
			rec.Reason = strings.TrimSpace(reason)
		}
		rec.UpdatedAt = model.Now()
		if err := upsertGroupRecoveryTx(ctx, tx, *rec); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, groupID, "", eventGroupRecoveryUpdated, eventPayload(
			"action", "exhausted",
			"state", rec.State,
			"tier", strconv.Itoa(rec.Tier),
			"last_error", rec.LastError,
		), "system")
		if err != nil {
			return err
		}
		out, seq = rec, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}

// restoreRecoveryTaskTx 把因组级恢复被暂停的任务恢复到暂停前状态并清理运行态卡点。
func restoreRecoveryTaskTx(ctx context.Context, tx *sql.Tx, entry RecoveryTaskState, reason string) (*model.Task, error) {
	t, err := getTaskTx(ctx, tx, entry.TaskID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if t.Status == model.StatusDone || t.Status == model.StatusCancelled {
		return t, nil
	}
	if t.Status == model.StatusEscalated {
		target := model.TaskStatus(strings.TrimSpace(entry.PriorStatus))
		switch target {
		case model.StatusReady, model.StatusPlanning, model.StatusPendingApproval,
			model.StatusApproved, model.StatusInProgress, model.StatusRework,
			model.StatusPendingVerify, model.StatusMerging:
			t.Status = target
		default:
			if strings.TrimSpace(t.SessionID) != "" && strings.TrimSpace(t.WorktreePath) != "" {
				t.Status = model.StatusInProgress
			} else {
				t.Status = model.StatusReady
			}
		}
	}
	if strings.HasPrefix(t.EscalationReason, "组级恢复挂起") || strings.HasPrefix(t.EscalationReason, "额度耗尽暂停") {
		t.EscalationReason = ""
	}
	t.UpdatedAt = model.Now()
	if err := updateTaskTx(ctx, tx, t); err != nil {
		return nil, err
	}
	now := model.Now()
	if _, err := tx.ExecContext(ctx,
		`UPDATE task_runtime_state
		 SET nudge_count = 0, stalled_emitted = 0, idle_since = '', pending_input = '',
		     last_error = CASE WHEN last_error <> '' THEN '' ELSE last_error END,
		     updated_at = ?
		 WHERE task_id = ?`, now, t.TaskID); err != nil {
		return nil, fmt.Errorf("dag: reset runtime for recovered task %s: %w", t.TaskID, err)
	}
	return t, nil
}

// CompleteGroupRecovery 在任意档位恢复成功或人工解除时删除恢复器并自动恢复挂靠任务，
// 从而解除本组派发阻塞。action 用于事件审计：recovered / cleared。
func (e *Engine) CompleteGroupRecovery(ctx context.Context, groupID, action, reason string) ([]model.Task, *GroupRecovery, int64, error) {
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, nil, 0, err
	}
	if action == "" {
		action = "recovered"
	}
	var (
		restored []model.Task
		rec      *GroupRecovery
		seq      int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		found, err := getGroupRecoveryTx(ctx, tx, groupID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return nil
			}
			return err
		}
		now := model.Now()
		for _, entry := range found.AttachedTasks {
			t, err := restoreRecoveryTaskTx(ctx, tx, entry, reason)
			if err != nil {
				return err
			}
			if t != nil {
				restored = append(restored, *t)
			}
		}
		if err := deleteGroupRecoveryTx(ctx, tx, groupID); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, groupID, "", eventGroupRecoveryUpdated, eventPayload(
			"action", action,
			"reason", reason,
			"recovered_at", now,
			"restored_count", strconv.Itoa(len(restored)),
		), "system")
		if err != nil {
			return err
		}
		found.RecoveredAt = now
		found.UpdatedAt = now
		rec, seq = found, s
		return nil
	})
	if err != nil {
		return nil, nil, 0, err
	}
	return restored, rec, seq, nil
}

// UpdateGroupRecoveryState 把既有恢复器切换到新状态（例如活跃梯度恢复升级为额度暂停）。
func (e *Engine) UpdateGroupRecoveryState(ctx context.Context, groupID, state, reason, lastError string) (*GroupRecovery, int64, error) {
	if err := e.ensureGroupRecoverySchema(ctx); err != nil {
		return nil, 0, err
	}
	var (
		out *GroupRecovery
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		rec, err := getGroupRecoveryTx(ctx, tx, groupID)
		if err != nil {
			return err
		}
		rec.State = state
		if state != GroupRecoveryActive {
			rec.NextAttemptAt = ""
			rec.AttemptStartedAt = ""
			rec.EvaluateAt = ""
		}
		if strings.TrimSpace(reason) != "" {
			rec.Reason = strings.TrimSpace(reason)
		}
		if strings.TrimSpace(lastError) != "" {
			rec.LastError = strings.TrimSpace(lastError)
		}
		rec.UpdatedAt = model.Now()
		if err := upsertGroupRecoveryTx(ctx, tx, *rec); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, groupID, "", eventGroupRecoveryUpdated, eventPayload(
			"action", "state_changed",
			"state", rec.State,
			"reason", rec.Reason,
			"tier", strconv.Itoa(rec.Tier),
		), "system")
		if err != nil {
			return err
		}
		out, seq = rec, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}
