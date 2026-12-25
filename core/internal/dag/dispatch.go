package dag

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// MarkTaskDispatched 记录「任务已派发给执行器」并锁定本次派发所用的基线提交。
//
// 只允许 ready 任务调用：派发是 ready→planning 之前的一道登记动作，若任务已进入施工
// 链路（planning 及以后）再派发会造成基线覆盖，因此直接拒绝。这里不改动任务状态——
// 真正的状态跃迁仍由 ClaimTask 完成，避免同一动作两处改状态而产生竞态。
func (e *Engine) MarkTaskDispatched(ctx context.Context, taskID, effectiveBaseCommit string) (*model.Task, int64, error) {
	var (
		task *model.Task
		seq  int64
	)
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != model.StatusReady {
			return fmt.Errorf("%w: dispatch requires ready, task %s is %s", model.ErrInvalidTransition, taskID, t.Status)
		}
		if effectiveBaseCommit != "" {
			t.EffectiveBaseCommit = effectiveBaseCommit
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventTaskDispatched, eventPayload(
			"effective_base_commit", t.EffectiveBaseCommit,
		), "architect")
		if err != nil {
			return err
		}
		t.LastSeq = s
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

// RecordArchitectMessage 记录架构师在执行期发出的自由消息（含对问题清单的引用）。
//
// 消息不改变任务状态，只做审计留痕：payload 必须是合法 JSON 对象，因此这里用
// json.Marshal 生成而不是手工拼串，保证 message 里的引号、换行与中文都能正确转义。
// issue_ids 统一输出为字符串数组（空则 []），approved_scope_json 内嵌任务当前授权范围原文。
func (e *Engine) RecordArchitectMessage(ctx context.Context, taskID, message, deliveryMode string, issueIDs []string) (*model.Task, int64, error) {
	return e.RecordArchitectMessageWithOptions(ctx, taskID, message, deliveryMode, issueIDs, false)
}

// RecordArchitectMessageWithOptions 记录架构师消息，并审计是否要求强制打断执行端当前回合。
func (e *Engine) RecordArchitectMessageWithOptions(ctx context.Context, taskID, message, deliveryMode string, issueIDs []string, interrupt bool) (*model.Task, int64, error) {
	if strings.TrimSpace(message) == "" {
		return nil, 0, fmt.Errorf("%w: architect message must not be empty", model.ErrInvalidTransition)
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
		if t.Status == model.StatusCancelled {
			return fmt.Errorf("%w: task %s is cancelled", model.ErrInvalidTransition, taskID)
		}
		payload, err := architectMessagePayload(message, deliveryMode, issueIDs, t.ApprovedScopeJSON, interrupt)
		if err != nil {
			return err
		}
		s, err := appendEventTx(ctx, tx, t.GroupID, t.TaskID, eventArchitectMessage, payload, "architect")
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

// architectMessagePayload 生成 architect_message 事件负载。
//
// approved_scope_json 内嵌的是任务当前已批准的授权范围原文；原文为空或不是合法 JSON 时
// 退化为空对象 {}，绝不让嵌套的脏字符串把整条事件的 JSON 弄坏（下游要直接 Unmarshal）。
func architectMessagePayload(message, deliveryMode string, issueIDs []string, approvedScopeJSON string, interrupt bool) (string, error) {
	ids := nonNilStrings(issueIDs)
	scope := json.RawMessage("{}")
	if trimmed := strings.TrimSpace(approvedScopeJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
		scope = json.RawMessage(trimmed)
	}
	payload := struct {
		Message           string          `json:"message"`
		DeliveryMode      string          `json:"delivery_mode"`
		IssueIDs          []string        `json:"issue_ids"`
		ApprovedScopeJSON json.RawMessage `json:"approved_scope_json"`
		Interrupt         bool            `json:"interrupt,omitempty"`
	}{
		Message:           message,
		DeliveryMode:      deliveryMode,
		IssueIDs:          ids,
		ApprovedScopeJSON: scope,
		Interrupt:         interrupt,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("dag: encode architect message payload: %w", err)
	}
	return string(raw), nil
}
