package dag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// runtimeStateSelectColumns 固定 task_runtime_state 读取列顺序（与 db 层保持同一列序）。
const runtimeStateSelectColumns = `task_id, session_id, runtime_status, pending_input, last_assistant_excerpt,
	last_error, idle_since, nudge_count, stalled_emitted, last_nudged_at, last_heartbeat_at, updated_at`

// maxRuntimeExcerptBytes 是末条助手回复摘要的字节上限（≤600 字节，不截断 UTF-8 码点）。
const maxRuntimeExcerptBytes = 600

// getRuntimeStateTx 在事务内读取运行态；行不存在时返回 model.ErrNotFound。
func getRuntimeStateTx(ctx context.Context, tx *sql.Tx, taskID string) (*model.TaskRuntimeState, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+runtimeStateSelectColumns+` FROM task_runtime_state WHERE task_id = ?`, taskID)
	var (
		s       model.TaskRuntimeState
		stalled int
	)
	err := row.Scan(&s.TaskID, &s.SessionID, &s.RuntimeStatus, &s.PendingInput,
		&s.LastAssistantExcerpt, &s.LastError, &s.IdleSince, &s.NudgeCount, &stalled,
		&s.LastNudgedAt, &s.LastHeartbeatAt, &s.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: runtime state of %s", model.ErrNotFound, taskID)
		}
		return nil, fmt.Errorf("dag: get runtime state %s: %w", taskID, err)
	}
	s.StalledEmitted = stalled != 0
	return &s, nil
}

// upsertRuntimeStateTx 写入或覆盖任务运行态行（调用方负责保证在同一事务内）。
func upsertRuntimeStateTx(ctx context.Context, tx *sql.Tx, s model.TaskRuntimeState) error {
	stalled := 0
	if s.StalledEmitted {
		stalled = 1
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO task_runtime_state (`+runtimeStateSelectColumns+`)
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
		s.TaskID, s.SessionID, s.RuntimeStatus, s.PendingInput, s.LastAssistantExcerpt,
		s.LastError, s.IdleSince, s.NudgeCount, stalled, s.LastNudgedAt, s.LastHeartbeatAt, s.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dag: upsert runtime state %s: %w", s.TaskID, err)
	}
	return nil
}

// truncateUTF8Bytes 把字符串截断到不超过 max 字节且落在 UTF-8 码点边界上。
func truncateUTF8Bytes(value string, max int) string {
	if max <= 0 || len(value) <= max {
		return value
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// resetRuntimeProgressTx 在正向状态跃迁或显式进度/消息推进的同一事务内清零抽动计数与停摆现场。
//
// 若此前因服务重启/桥接短断被标为 disconnected/error，正向推进说明任务已恢复活跃：
// 必须同步把 runtime_status 恢复为 running 并刷新 last_heartbeat_at，避免看门狗 5 秒后
// 拿着旧心跳时间戳再次把它打回「停摆需介入 / 桥接失联」。
func resetRuntimeProgressTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	now := model.Now()
	_, err := tx.ExecContext(ctx,
		`UPDATE task_runtime_state
		 SET nudge_count = 0,
		     stalled_emitted = 0,
		     idle_since = '',
		     last_error = CASE WHEN runtime_status IN ('disconnected', 'error') THEN '' ELSE last_error END,
		     runtime_status = CASE WHEN runtime_status IN ('disconnected', 'error') THEN 'running' ELSE runtime_status END,
		     last_heartbeat_at = ?,
		     updated_at = ?
		 WHERE task_id = ?`, now, now, taskID)
	if err != nil {
		return fmt.Errorf("dag: reset runtime progress of %s: %w", taskID, err)
	}
	return nil
}

// resetRuntimePendingInputTx 在回答托管提问后清空 pending_input（仍属正向推进）。
func resetRuntimePendingInputTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE task_runtime_state SET pending_input = '', updated_at = ? WHERE task_id = ?`,
		model.Now(), taskID)
	if err != nil {
		return fmt.Errorf("dag: clear runtime pending input of %s: %w", taskID, err)
	}
	return nil
}

// UpdateRuntimeState 幂等更新托管会话运行态并追加 session_state_updated 事件。
//
// 校验：runtime_status 必须合法；任务已绑定会话时上报的 session_id 必须一致；
// 摘要截断到 600 字节以内。idle/error 首次进入记录 idle_since，切回
// running/waiting_question 清空 idle_since 与 stalled_emitted。
func (e *Engine) UpdateRuntimeState(ctx context.Context, taskID, sessionID, runtimeStatus, pendingInput, excerpt, lastError string) (*model.TaskRuntimeState, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	runtimeStatus = strings.TrimSpace(runtimeStatus)
	if !model.IsValidRuntimeStatus(runtimeStatus) {
		return nil, fmt.Errorf("%w: unknown runtime status %q", model.ErrInvalidTransition, runtimeStatus)
	}
	excerpt = truncateUTF8Bytes(excerpt, maxRuntimeExcerptBytes)
	sessionID = strings.TrimSpace(sessionID)
	var out *model.TaskRuntimeState
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if bound := strings.TrimSpace(t.SessionID); bound != "" && sessionID != bound {
			return fmt.Errorf("%w: session %q does not match bound session of task %s", model.ErrInvalidTransition, sessionID, taskID)
		}
		isNew := false
		state, err := getRuntimeStateTx(ctx, tx, taskID)
		if err != nil {
			if !errors.Is(err, model.ErrNotFound) {
				return err
			}
			isNew = true
			state = &model.TaskRuntimeState{TaskID: taskID, SessionID: sessionID, RuntimeStatus: model.RuntimeUnknown}
		}
		if state.SessionID == "" {
			state.SessionID = firstNonEmptyValue(sessionID, t.SessionID)
		}
		now := model.Now()
		trimmedPending := strings.TrimSpace(pendingInput)
		// 纯保活心跳（持续 running 且摘要/错误/pending 均无变化）：只刷新 last_heartbeat_at，
		// 保留 updated_at 记录最后一次真实进展时间，使看门狗能识别工具调用死锁，且不反复刷屏事件。
		identicalRunningHeartbeat := !isNew &&
			state.RuntimeStatus == model.RuntimeRunning &&
			runtimeStatus == model.RuntimeRunning &&
			state.PendingInput == trimmedPending &&
			state.LastAssistantExcerpt == excerpt &&
			state.LastError == lastError
		if identicalRunningHeartbeat {
			state.LastHeartbeatAt = now
			if state.UpdatedAt == "" {
				state.UpdatedAt = now
			}
			if err := upsertRuntimeStateTx(ctx, tx, *state); err != nil {
				return err
			}
			out = state
			return nil
		}
		state.RuntimeStatus = runtimeStatus
		state.PendingInput = trimmedPending
		state.LastAssistantExcerpt = excerpt
		state.LastError = lastError
		switch runtimeStatus {
		case model.RuntimeIdle, model.RuntimeError:
			if state.IdleSince == "" {
				state.IdleSince = now
			}
		case model.RuntimeRunning, model.RuntimeWaitingQuestion:
			state.IdleSince = ""
			state.StalledEmitted = false
		}
		state.LastHeartbeatAt = now
		state.UpdatedAt = now
		if err := upsertRuntimeStateTx(ctx, tx, *state); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventSessionStateUpdated, eventPayload(
			"session_id", state.SessionID,
			"runtime_status", state.RuntimeStatus,
			"pending_input", state.PendingInput,
			"last_assistant_excerpt", state.LastAssistantExcerpt,
			"last_error", state.LastError,
			"nudge_count", strconv.Itoa(state.NudgeCount),
		), "executor")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		out = state
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetRuntimeState 读取任务运行态；任务不存在返回 model.ErrNotFound，未上报过返回默认 unknown。
func (e *Engine) GetRuntimeState(ctx context.Context, taskID string) (*model.TaskRuntimeState, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	var out *model.TaskRuntimeState
	err := e.store.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := getTaskTx(ctx, tx, taskID); err != nil {
			return err
		}
		state, err := getRuntimeStateTx(ctx, tx, taskID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				out = &model.TaskRuntimeState{TaskID: taskID, RuntimeStatus: model.RuntimeUnknown}
				return nil
			}
			return err
		}
		out = state
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RecordNudge 记录一次抽动（自动或架构师手动）：nudge_count++ 并追加 session_nudged 事件。
func (e *Engine) RecordNudge(ctx context.Context, taskID, message string, automatic bool) (*model.TaskRuntimeState, int64, error) {
	return e.RecordNudgeWithOptions(ctx, taskID, message, automatic, false)
}

// RecordNudgeWithOptions 记录抽动，并标记是否携带强制打断（interrupt=true）。
func (e *Engine) RecordNudgeWithOptions(ctx context.Context, taskID, message string, automatic, interrupt bool) (*model.TaskRuntimeState, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	if strings.TrimSpace(message) == "" {
		return nil, 0, fmt.Errorf("%w: nudge message must not be empty", model.ErrInvalidTransition)
	}
	var (
		out *model.TaskRuntimeState
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		state, err := getRuntimeStateTx(ctx, tx, taskID)
		if err != nil {
			if !errors.Is(err, model.ErrNotFound) {
				return err
			}
			state = &model.TaskRuntimeState{TaskID: taskID, SessionID: t.SessionID, RuntimeStatus: model.RuntimeUnknown}
		}
		now := model.Now()
		state.NudgeCount++
		state.LastNudgedAt = now
		state.UpdatedAt = now
		if err := upsertRuntimeStateTx(ctx, tx, *state); err != nil {
			return err
		}
		actor := "architect"
		if automatic {
			actor = "system"
		}
		kv := []string{
			"message", message,
			"nudge_count", strconv.Itoa(state.NudgeCount),
			"automatic", strconv.FormatBool(automatic),
		}
		if interrupt {
			kv = append(kv, "interrupt", "true")
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventSessionNudged, eventPayload(kv...), actor)
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		out, seq = state, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}

// RecordSessionInterrupted 记录架构师发起的一次纯强制急停（只停当前执行回合，不改任务状态、不发新消息）。
func (e *Engine) RecordSessionInterrupted(ctx context.Context, taskID, reason string) (*model.Task, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" {
		trimmedReason = "架构师手动强制停止当前执行回合"
	}
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status == model.StatusCancelled || t.Status == model.StatusDone {
			return fmt.Errorf("%w: task %s is in terminal status %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventSessionInterrupted, eventPayload(
			"reason", trimmedReason,
			"session_id", t.SessionID,
		), "architect")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := resetRuntimeProgressTx(ctx, tx, taskID); err != nil {
			return err
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		task, seq = t, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return task, seq, nil
}

// RecordSessionStalled 记录停摆熔断事件，并可选把运行态标为 disconnected。
//
// 只读/重试原因都走本原语；绝不回滚任何代码或 worktree 改动。
func (e *Engine) RecordSessionStalled(ctx context.Context, taskID, reason string, markDisconnected bool) (*model.TaskRuntimeState, int64, error) {
	if err := e.ready(); err != nil {
		return nil, 0, err
	}
	var (
		out *model.TaskRuntimeState
		seq int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		state, err := getRuntimeStateTx(ctx, tx, taskID)
		if err != nil {
			if !errors.Is(err, model.ErrNotFound) {
				return err
			}
			state = &model.TaskRuntimeState{TaskID: taskID, SessionID: t.SessionID, RuntimeStatus: model.RuntimeUnknown}
		}
		now := model.Now()
		state.StalledEmitted = true
		if markDisconnected {
			state.RuntimeStatus = model.RuntimeDisconnected
		}
		// UpdatedAt 只记录最后一次真实进展时间：停摆标记本身不是进展，
		// 覆盖它会把「无进展」计时重置，也会让执行端随后上报的同构心跳
		// 看起来像覆盖了 UpdatedAt。仅在历史行缺值时补写。
		if state.UpdatedAt == "" {
			state.UpdatedAt = now
		}
		if err := upsertRuntimeStateTx(ctx, tx, *state); err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventSessionStalled, eventPayload(
			"runtime_status", state.RuntimeStatus,
			"last_assistant_excerpt", state.LastAssistantExcerpt,
			"last_error", state.LastError,
			"nudge_count", strconv.Itoa(state.NudgeCount),
			"reason", reason,
		), "system")
		if err != nil {
			return err
		}
		t.LastSeq = s
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		out, seq = state, s
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, seq, nil
}

// firstNonEmptyValue 返回第一个非空字符串（本文件内部辅助）。
func firstNonEmptyValue(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
