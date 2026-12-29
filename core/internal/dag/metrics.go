package dag

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// RecordTaskUsage 持久化正式任务累计 Token 用量。
//
// mode 支持 "add"（增量累加）与 "set"（默认；逐字段取 max(old, new)，防止同一会话
// 重复上报导致用量回退）；任何负数用量一律拒绝。
func (e *Engine) RecordTaskUsage(ctx context.Context, taskID string, usage model.TaskUsage, mode string) (*model.Task, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	if usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.CachedInputTokens < 0 {
		return nil, fmt.Errorf("%w: task usage must not be negative", model.ErrInvalidTransition)
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "set"
	}
	if mode != "add" && mode != "set" {
		return nil, fmt.Errorf("%w: unknown task usage mode %q", model.ErrInvalidTransition, mode)
	}
	var updated *model.Task
	err := e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if mode == "add" {
			t.InputTokens += usage.InputTokens
			t.OutputTokens += usage.OutputTokens
			t.CachedInputTokens += usage.CachedInputTokens
		} else {
			if usage.InputTokens > t.InputTokens {
				t.InputTokens = usage.InputTokens
			}
			if usage.OutputTokens > t.OutputTokens {
				t.OutputTokens = usage.OutputTokens
			}
			if usage.CachedInputTokens > t.CachedInputTokens {
				t.CachedInputTokens = usage.CachedInputTokens
			}
		}
		if err := touchTask(ctx, tx, t); err != nil {
			return err
		}
		updated = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// SaveTaskScopeCheck 持久化最近一次确定性 Scope/Guardrail 校验 JSON 快照。
func (e *Engine) SaveTaskScopeCheck(ctx context.Context, taskID, scopeCheckJSON string) error {
	if err := e.ready(); err != nil {
		return err
	}
	return e.mutate(ctx, func(tx *sql.Tx) error {
		t, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		t.ScopeCheckJSON = scopeCheckJSON
		return touchTask(ctx, tx, t)
	})
}

// ComputeGroupMetrics 聚合任务组的 Token、阶段耗时、一次通过率与预算使用情况。
func (e *Engine) ComputeGroupMetrics(ctx context.Context, groupID string) (*model.GroupMetrics, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	return e.store.GroupMetrics(ctx, groupID)
}

// ComputeOverviewMetrics 按架构师作用域（空为全局）汇总全部组、任务与 Helper 指标。
func (e *Engine) ComputeOverviewMetrics(ctx context.Context, ownerArchitect string) (*model.OverviewMetrics, error) {
	if err := e.ready(); err != nil {
		return nil, err
	}
	return e.store.OverviewMetrics(ctx, ownerArchitect)
}
