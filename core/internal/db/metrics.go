package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// 阶段耗时重放使用的内部阶段标识。
const (
	stageNone = iota
	stagePlanning
	stageWaitApproval
	stageExecution
	stageWaitVerify
	stageRework
)

// GroupMetrics 基于 events 时间戳与任务/运行态记录，聚合某任务组的成本、阶段耗时与质量指标。
func (s *Store) GroupMetrics(ctx context.Context, groupID string) (*model.GroupMetrics, error) {
	var (
		metrics     model.GroupMetrics
		status      string
		maxTokens   int64
		maxDuration int64
	)
	row := s.db.QueryRowContext(ctx,
		`SELECT group_id, title, status, max_tokens, max_duration_sec FROM groups WHERE group_id = ?`, groupID)
	if err := row.Scan(&metrics.GroupID, &metrics.Title, &status, &maxTokens, &maxDuration); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: group %s", model.ErrNotFound, groupID)
		}
		return nil, fmt.Errorf("db: read group metrics %s: %w", groupID, err)
	}
	metrics.Status = model.GroupStatus(status)
	metrics.Tasks = []model.TaskMetrics{}

	tasks, err := s.listTaskMetrics(ctx, groupID)
	if err != nil {
		return nil, err
	}
	nudges, err := s.taskNudgeCounts(ctx, groupID)
	if err != nil {
		return nil, err
	}
	var taskSecTotal int64
	for i := range tasks {
		task := &tasks[i]
		stages, err := s.taskStageDurations(ctx, task.TaskID)
		if err != nil {
			return nil, err
		}
		task.Stages = stages
		task.NudgeCount = nudges[task.TaskID]
		task.FirstPass = task.Status == model.StatusDone && task.RejectCount == 0 && task.ReworkCount == 0

		metrics.TotalTasks++
		if task.Status == model.StatusDone {
			metrics.DoneTasks++
		}
		if task.FirstPass {
			metrics.FirstPassTasks++
		}
		metrics.TotalRejects += task.RejectCount
		metrics.TotalReworks += task.ReworkCount
		metrics.TotalNudges += task.NudgeCount
		metrics.Usage.InputTokens += task.Usage.InputTokens
		metrics.Usage.OutputTokens += task.Usage.OutputTokens
		metrics.Usage.CachedInputTokens += task.Usage.CachedInputTokens
		taskSecTotal += stages.TotalSec
	}
	metrics.Tasks = tasks
	if metrics.DoneTasks > 0 {
		metrics.FirstPassRate = float64(metrics.FirstPassTasks) / float64(metrics.DoneTasks)
	}
	if metrics.TotalTasks > 0 {
		metrics.AvgTaskSec = taskSecTotal / int64(metrics.TotalTasks)
	}
	totalDuration, err := s.groupDurationSec(ctx, groupID)
	if err != nil {
		return nil, err
	}
	metrics.TotalDurationSec = totalDuration

	// 预算校验：Token 预算按 input+output 计，耗时预算按组墙钟总历时计。
	totalTokens := metrics.Usage.InputTokens + metrics.Usage.OutputTokens
	reasons := []string{}
	if maxTokens > 0 && totalTokens > maxTokens {
		reasons = append(reasons, fmt.Sprintf("token budget exceeded: %d > %d", totalTokens, maxTokens))
	}
	if maxDuration > 0 && metrics.TotalDurationSec > maxDuration {
		reasons = append(reasons, fmt.Sprintf("duration budget exceeded: %ds > %ds", metrics.TotalDurationSec, maxDuration))
	}
	if len(reasons) > 0 {
		metrics.BudgetExceeded = true
		metrics.BudgetReason = strings.Join(reasons, "; ")
	}
	return &metrics, nil
}

// listTaskMetrics 读取组内任务的基础度量列（不在此处计算阶段耗时，避免占用单连接）。
func (s *Store) listTaskMetrics(ctx context.Context, groupID string) ([]model.TaskMetrics, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id, group_id, title, status, input_tokens, output_tokens, cached_input_tokens,
		        reject_count, rework_count
		   FROM tasks WHERE group_id = ? ORDER BY task_id`, groupID)
	if err != nil {
		return nil, fmt.Errorf("db: list task metrics of %s: %w", groupID, err)
	}
	defer func() { _ = rows.Close() }()
	out := []model.TaskMetrics{}
	for rows.Next() {
		var (
			t     model.TaskMetrics
			state string
		)
		if err := rows.Scan(&t.TaskID, &t.GroupID, &t.Title, &state,
			&t.Usage.InputTokens, &t.Usage.OutputTokens, &t.Usage.CachedInputTokens,
			&t.RejectCount, &t.ReworkCount); err != nil {
			return nil, fmt.Errorf("db: scan task metrics of %s: %w", groupID, err)
		}
		t.Status = model.TaskStatus(state)
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate task metrics of %s: %w", groupID, err)
	}
	return out, nil
}

// taskNudgeCounts 返回组内各任务的看门狗抽动次数（无运行态记录的任务不出现在 map 中）。
func (s *Store) taskNudgeCounts(ctx context.Context, groupID string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.task_id, s.nudge_count FROM task_runtime_state s
		   JOIN tasks t ON t.task_id = s.task_id
		  WHERE t.group_id = ?`, groupID)
	if err != nil {
		return nil, fmt.Errorf("db: nudge counts of %s: %w", groupID, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var (
			taskID string
			count  int
		)
		if err := rows.Scan(&taskID, &count); err != nil {
			return nil, fmt.Errorf("db: scan nudge count of %s: %w", groupID, err)
		}
		out[taskID] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate nudge counts of %s: %w", groupID, err)
	}
	return out, nil
}

// groupDurationSec 以组内最早/最晚事件时间戳计算墙钟总历时（并发任务不重复计）。
func (s *Store) groupDurationSec(ctx context.Context, groupID string) (int64, error) {
	var first, last sql.NullString
	if err := s.db.QueryRowContext(ctx,
		`SELECT MIN(created_at), MAX(created_at) FROM events WHERE group_id = ?`, groupID).Scan(&first, &last); err != nil {
		return 0, fmt.Errorf("db: group duration of %s: %w", groupID, err)
	}
	if !first.Valid || !last.Valid {
		return 0, nil
	}
	start, okStart := parseEventTime(first.String)
	end, okEnd := parseEventTime(last.String)
	if !okStart || !okEnd {
		return 0, nil
	}
	return secondsBetween(start, end), nil
}

// taskStageDurations 按事件流重放单个任务的状态跃迁，确定性汇总各阶段耗时。
//
// 阶段映射：task_claimed→规划；plan_submitted→等审批；plan_rejected→回到规划；
// plan_approved/execution_started→施工；verify_submitted→等终验；rework_requested→返工；
// task_done/task_escalated/task_cancelled 结束当前阶段。人工重试后会从新的 task_claimed 重新累计。
func (s *Store) taskStageDurations(ctx context.Context, taskID string) (model.TaskStageDurations, error) {
	var stages model.TaskStageDurations
	rows, err := s.db.QueryContext(ctx,
		`SELECT event_type, created_at FROM events WHERE task_id = ? ORDER BY seq ASC`, taskID)
	if err != nil {
		return stages, fmt.Errorf("db: task events of %s: %w", taskID, err)
	}
	type taskEvent struct {
		eventType string
		createdAt string
	}
	events := []taskEvent{}
	for rows.Next() {
		var ev taskEvent
		if err := rows.Scan(&ev.eventType, &ev.createdAt); err != nil {
			_ = rows.Close()
			return stages, fmt.Errorf("db: scan task event of %s: %w", taskID, err)
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return stages, fmt.Errorf("db: iterate task events of %s: %w", taskID, err)
	}
	_ = rows.Close()

	var (
		first, last time.Time
		hasTime     bool
		current     = stageNone
		stageStart  time.Time
	)
	addDuration := func(stage int, seconds int64) {
		if seconds <= 0 {
			return
		}
		switch stage {
		case stagePlanning:
			stages.PlanningSec += seconds
		case stageWaitApproval:
			stages.WaitApprovalSec += seconds
		case stageExecution:
			stages.ExecutionSec += seconds
		case stageWaitVerify:
			stages.WaitVerifySec += seconds
		case stageRework:
			stages.ReworkSec += seconds
		}
	}
	switchStage := func(next int, at time.Time) {
		if current != stageNone && current != next {
			addDuration(current, secondsBetween(stageStart, at))
		}
		if current != next {
			stageStart = at
		}
		current = next
	}
	for _, ev := range events {
		at, ok := parseEventTime(ev.createdAt)
		if !ok {
			continue
		}
		if !hasTime {
			first = at
			hasTime = true
		}
		last = at
		switch ev.eventType {
		case "task_claimed":
			switchStage(stagePlanning, at)
		case "plan_submitted":
			switchStage(stageWaitApproval, at)
		case "plan_rejected":
			switchStage(stagePlanning, at)
		case "plan_approved", "execution_started":
			switchStage(stageExecution, at)
		case "verify_submitted":
			switchStage(stageWaitVerify, at)
		case "rework_requested":
			switchStage(stageRework, at)
		case "task_done", "task_escalated", "task_cancelled":
			if current != stageNone {
				addDuration(current, secondsBetween(stageStart, at))
				current = stageNone
			}
		}
	}
	if current != stageNone {
		addDuration(current, secondsBetween(stageStart, last))
	}
	if hasTime {
		stages.TotalSec = secondsBetween(first, last)
	}
	return stages, nil
}

// OverviewMetrics 按架构师作用域（空为全局）汇总全部组、任务与 Helper 的效能与 Token 统计。
func (s *Store) OverviewMetrics(ctx context.Context, ownerArchitect string) (*model.OverviewMetrics, error) {
	metrics := &model.OverviewMetrics{}
	owner := strings.TrimSpace(ownerArchitect)

	groupQuery := `SELECT group_id, status FROM groups`
	groupArgs := []any{}
	if owner != "" {
		groupQuery += ` WHERE owner_architect = ?`
		groupArgs = append(groupArgs, owner)
	}
	groupQuery += ` ORDER BY group_id`
	rows, err := s.db.QueryContext(ctx, groupQuery, groupArgs...)
	if err != nil {
		return nil, fmt.Errorf("db: overview groups: %w", err)
	}
	groupIDs := []string{}
	for rows.Next() {
		var groupID, status string
		if err := rows.Scan(&groupID, &status); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("db: scan overview group: %w", err)
		}
		groupIDs = append(groupIDs, groupID)
		metrics.TotalGroups++
		switch model.GroupStatus(status) {
		case model.GroupRunning:
			metrics.ActiveGroups++
		case model.GroupDone:
			metrics.DoneGroups++
		case model.GroupAbandoned:
			metrics.AbandonedGroups++
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("db: iterate overview groups: %w", err)
	}
	_ = rows.Close()

	if len(groupIDs) > 0 {
		marks := sqlPlaceholders(len(groupIDs))
		inArgs := make([]any, 0, len(groupIDs))
		for _, id := range groupIDs {
			inArgs = append(inArgs, id)
		}

		taskRows, err := s.db.QueryContext(ctx,
			`SELECT status, reject_count, rework_count, input_tokens, output_tokens, cached_input_tokens
			   FROM tasks WHERE group_id IN (`+marks+`)`, inArgs...)
		if err != nil {
			return nil, fmt.Errorf("db: overview tasks: %w", err)
		}
		firstPassTasks := 0
		for taskRows.Next() {
			var (
				status                string
				rejects, reworks      int
				input, output, cached int64
			)
			if err := taskRows.Scan(&status, &rejects, &reworks, &input, &output, &cached); err != nil {
				_ = taskRows.Close()
				return nil, fmt.Errorf("db: scan overview task: %w", err)
			}
			metrics.TotalTasks++
			metrics.TotalRejects += rejects
			metrics.TotalReworks += reworks
			metrics.TaskUsage.InputTokens += input
			metrics.TaskUsage.OutputTokens += output
			metrics.TaskUsage.CachedInputTokens += cached
			if model.TaskStatus(status) == model.StatusDone {
				metrics.DoneTasks++
				if rejects == 0 && reworks == 0 {
					firstPassTasks++
				}
			}
		}
		if err := taskRows.Err(); err != nil {
			_ = taskRows.Close()
			return nil, fmt.Errorf("db: iterate overview tasks: %w", err)
		}
		_ = taskRows.Close()
		if metrics.DoneTasks > 0 {
			metrics.FirstPassRate = float64(firstPassTasks) / float64(metrics.DoneTasks)
		}

		var nudges int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(s.nudge_count), 0) FROM task_runtime_state s
			   JOIN tasks t ON t.task_id = s.task_id
			  WHERE t.group_id IN (`+marks+`)`, inArgs...).Scan(&nudges); err != nil {
			return nil, fmt.Errorf("db: overview nudges: %w", err)
		}
		metrics.TotalNudges = nudges
	}

	helperQuery := `SELECT COUNT(*), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0) FROM helper_runs`
	helperArgs := []any{}
	if owner != "" {
		helperQuery += ` WHERE architect_id = ?`
		helperArgs = append(helperArgs, owner)
	}
	var (
		helperRuns                int64
		helperInput, helperOutput int64
	)
	if err := s.db.QueryRowContext(ctx, helperQuery, helperArgs...).Scan(&helperRuns, &helperInput, &helperOutput); err != nil {
		return nil, fmt.Errorf("db: overview helper runs: %w", err)
	}
	metrics.HelperRuns = int(helperRuns)
	metrics.HelperUsage = model.TaskUsage{InputTokens: helperInput, OutputTokens: helperOutput}
	return metrics, nil
}

// sqlPlaceholders 生成 n 个以逗号分隔的 SQL 占位符。
func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// parseEventTime 解析事件时间戳（兼容带小数的 RFC3339）。
func parseEventTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts, true
	}
	if ts, err := time.Parse(model.TimeFormat, raw); err == nil {
		return ts, true
	}
	return time.Time{}, false
}

// secondsBetween 返回两时刻之间的整秒差，倒序或相等时返回 0。
func secondsBetween(start, end time.Time) int64 {
	if end.Before(start) {
		return 0
	}
	return int64(end.Sub(start) / time.Second)
}
