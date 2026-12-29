package dag

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// ready 是每个导出方法的第一道检查：Engine 零值或 store 缺失时给出明确错误而非 panic。
func (e *Engine) ready() error {
	if e == nil || e.store == nil {
		return errors.New("dag: engine is not initialized, use dag.NewEngine")
	}
	return nil
}

// normalizeDispatchMode 把空串收敛为默认派发模式，保证落库列永不为空。
func normalizeDispatchMode(dispatchMode string) string {
	if strings.TrimSpace(dispatchMode) == "" {
		return model.DispatchGated
	}
	return dispatchMode
}

// defaultIfNotPositive 实现「<=0 取默认值」的契约。
func defaultIfNotPositive(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

// dedupeDeps 去重并保持声明顺序，避免同一前置重复入库。
func dedupeDeps(deps []string) []string {
	out := make([]string, 0, len(deps))
	seen := map[string]struct{}{}
	for _, d := range deps {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out
}

// eventPayload 把 k/v 顺序拼成稳定的 JSON 对象，供事件流水与审计回溯。
//
// 手工拼接而非 map 序列化，是为了让同一事件在任意运行中产生完全一致的字节序。
func eventPayload(kv ...string) string {
	if len(kv)%2 != 0 {
		kv = kv[:len(kv)-1]
	}
	parts := make([]string, 0, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		keyJSON, err := json.Marshal(kv[i])
		if err != nil {
			continue
		}
		valJSON, err := json.Marshal(kv[i+1])
		if err != nil {
			continue
		}
		parts = append(parts, string(keyJSON)+":"+string(valJSON))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// newApprovalID 生成一次性授权单号（apr-<hex>）。
//
// 用 crypto/rand 而不是可预测序列：approval_id 是与执行器约定的授权凭证，
// 不可被另一任务猜测复用。
func newApprovalID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("dag: generate approval id: %w", err)
	}
	return "apr-" + hex.EncodeToString(buf), nil
}

// planToJSON 序列化计划提交，作为 approved_scope_json 的原始素材。
func planToJSON(p model.PlanSubmission) string {
	payload := struct {
		Files    []string `json:"files"`
		Commands []string `json:"commands"`
		Summary  string   `json:"summary"`
		Rollback string   `json:"rollback"`
	}{
		Files:    nonNilStrings(p.Files),
		Commands: nonNilStrings(p.Commands),
		Summary:  p.Summary,
		Rollback: p.Rollback,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// 纯字符串切片不可能序列化失败；真发生则退化为空对象，绝不写出半截 JSON。
		return "{}"
	}
	return string(raw)
}

// nonNilStrings 保证序列化出 [] 而不是 null，便于前端直接遍历。
func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// boolToInt 把 bool 编码为 SQLite 的 0/1 整型列。
func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// insertTaskTx 写入任务行。
func insertTaskTx(ctx context.Context, tx *sql.Tx, t model.Task) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO tasks (`+taskColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.TaskID, t.GroupID, t.Title, t.Notes, t.Purpose, t.Goal, t.ImpactScope, t.TaskDir, string(t.Status),
		boolToInt(t.ManualHold), t.ManualHoldReason, t.ManualReleasedAt, t.WorktreePath,
		t.BranchName, t.Executor, t.TargetExecutor, t.TargetModel, t.TargetModelProvider, t.TargetReasoningEffort,
		t.SessionID, t.PlanRev, t.ApprovalID,
		t.ApprovedScopeJSON, t.PatchPath, t.DeliveryReportPath,
		t.RejectCount, t.ReworkCount, t.MaxRejects, t.MaxReworks,
		t.LastSeq, t.EscalationReason, t.EffectiveBaseCommit, t.MergeCommit,
		t.ReportRev,
		t.InputTokens, t.OutputTokens, t.CachedInputTokens, t.LastFailureFingerprint,
		t.SameFailureStreak, t.ScopeCheckJSON,
		t.CreatedAt, t.UpdatedAt)
	if err != nil {
		return fmt.Errorf("dag: insert task %s: %w", t.TaskID, err)
	}
	return nil
}

// insertDepsTx 批量写入任务依赖边。
func insertDepsTx(ctx context.Context, tx *sql.Tx, taskID string, deps []string) error {
	for _, dep := range deps {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO task_deps (task_id, depends_on) VALUES (?, ?)`, taskID, dep); err != nil {
			return fmt.Errorf("dag: insert dep %s -> %s: %w", taskID, dep, err)
		}
	}
	return nil
}

// listTasksTx 读取某组任务（可按状态过滤），并补齐依赖列表。
func listTasksTx(ctx context.Context, tx *sql.Tx, groupID, statusFilter string) ([]model.Task, error) {
	query := `SELECT ` + taskColumns + ` FROM tasks WHERE group_id = ?`
	args := []any{groupID}
	if statusFilter != "" {
		query += ` AND status = ?`
		args = append(args, statusFilter)
	}
	query += ` ORDER BY task_id`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("dag: list tasks of %s: %w", groupID, err)
	}
	tasks := []model.Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		tasks = append(tasks, *t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("dag: iterate tasks of %s: %w", groupID, err)
	}
	_ = rows.Close()

	// 逐任务补依赖：数量级是本组任务数，远小于 join 全表扫描的复杂度代价。
	for i := range tasks {
		deps, err := loadDepsTx(ctx, tx, tasks[i].TaskID)
		if err != nil {
			return nil, err
		}
		tasks[i].DependsOn = deps
	}
	return tasks, nil
}
