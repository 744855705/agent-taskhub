package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	// pendingPlanFile / pendingSubmitFile 是执行器断联期间落盘的离线暂存文件。
	pendingPlanFile   = ".pending_plan.json"
	pendingSubmitFile = ".pending_submit.json"
	// processedSuffix 标记已补交的文件，保证 recover 幂等、绝不重复提交。
	processedSuffix = ".processed"
)

// ReconcileResult 是一次容灾对账的可观测结果。
type ReconcileResult struct {
	DetachedObservers int      `json:"detached_observers"`
	AbortedMerges     []string `json:"aborted_merges"`
	MissingWorktrees  []string `json:"missing_worktrees"`
	RevertedTasks     []string `json:"reverted_tasks"`
	PendingPlans      []string `json:"pending_plans"`
	PendingSubmits    []string `json:"pending_submits"`
	Warnings          []string `json:"warnings"`
}

// pendingPlanPayload 兼容两种暂存写法：{task_id, plan:{...}} 与扁平 {task_id, files,...}。
type pendingPlanPayload struct {
	TaskID string `json:"task_id"`
	Plan   struct {
		Files    []string `json:"files"`
		Commands []string `json:"commands"`
		Summary  string   `json:"summary"`
		Rollback string   `json:"rollback"`
	} `json:"plan"`
	Files    []string `json:"files"`
	Commands []string `json:"commands"`
	Summary  string   `json:"summary"`
	Rollback string   `json:"rollback"`
}

// pendingSubmitPayload 是 .pending_submit.json 的内容。
type pendingSubmitPayload struct {
	TaskID             string `json:"task_id"`
	DeliveryReportPath string `json:"delivery_report_path"`
	Summary            string `json:"summary"`
}

// Reconcile 执行启动自愈与全链路容灾对账（幂等，可反复执行）。
//
// 三件事按顺序做：
//  1. 摘除失效 PID 的僵尸观察者；
//  2. 逐仓库修复残留合并态，把仍处于 merging 的任务安全退回 pending_verify；
//  3. 扫描活跃任务目录，补交 .pending_plan.json / .pending_submit.json 并改名 .processed。
func (s *Server) Reconcile(ctx context.Context) (*ReconcileResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := &ReconcileResult{
		AbortedMerges:    []string{},
		MissingWorktrees: []string{},
		RevertedTasks:    []string{},
		PendingPlans:     []string{},
		PendingSubmits:   []string{},
		Warnings:         []string{},
	}

	detached, err := s.store.DetachDeadObservers(ctx, daemon.ProcessAlive)
	if err != nil {
		result.Warnings = append(result.Warnings, "detach observers: "+err.Error())
	} else {
		result.DetachedObservers = detached
	}

	groups, err := s.engine.ListGroups(ctx, "")
	if err != nil {
		return result, err
	}
	for _, group := range groups {
		if strings.TrimSpace(group.RepoPath) == "" {
			continue
		}
		tasks, err := s.engine.ListTasks(ctx, group.GroupID, "")
		if err != nil {
			result.Warnings = append(result.Warnings, group.GroupID+": "+err.Error())
			continue
		}
		expected := make([]string, 0, len(tasks))
		for _, task := range tasks {
			if task.Status.IsActive() && strings.TrimSpace(task.WorktreePath) != "" {
				expected = append(expected, task.WorktreePath)
			}
		}
		report, reconcileErr := s.git.ReconcileRepo(ctx, group.RepoPath, expected)
		if reconcileErr != nil {
			result.Warnings = append(result.Warnings, group.GroupID+": "+reconcileErr.Error())
		}
		if report != nil {
			result.AbortedMerges = append(result.AbortedMerges, report.AbortedMergeWorktrees...)
			result.MissingWorktrees = append(result.MissingWorktrees, report.MissingWorktrees...)
			if len(report.AbortedMergeWorktrees) > 0 {
				s.revertInterruptedMerges(ctx, tasks, result)
			}
		}
		for _, task := range tasks {
			if !recoverableStatus(task.Status) {
				continue
			}
			s.recoverPendingPlan(ctx, group, task, result)
			s.recoverPendingSubmit(ctx, group, task, result)
		}
	}
	sort.Strings(result.PendingPlans)
	sort.Strings(result.PendingSubmits)
	s.publishNewEvents(ctx)
	return result, nil
}

// revertInterruptedMerges 把仍卡在 merging 的任务退回 pending_verify。
func (s *Server) revertInterruptedMerges(ctx context.Context, tasks []model.Task, result *ReconcileResult) {
	for _, task := range tasks {
		if task.Status != model.StatusMerging {
			continue
		}
		if _, _, err := s.engine.RevertMergeToPendingVerify(ctx, task.TaskID, "startup reconcile: interrupted merge aborted"); err != nil {
			result.Warnings = append(result.Warnings, task.TaskID+": "+err.Error())
			continue
		}
		result.RevertedTasks = append(result.RevertedTasks, task.TaskID)
	}
}

// recoverableStatus 描述仍可能持有离线暂存的任务状态。
func recoverableStatus(status model.TaskStatus) bool {
	switch status {
	case model.StatusPlanning, model.StatusPendingApproval, model.StatusPlanRejected,
		model.StatusApproved, model.StatusInProgress, model.StatusRework:
		return true
	}
	return false
}

// recoverPendingPlan 补交计划草案（仅对仍处于可送审状态的任务生效）。
func (s *Server) recoverPendingPlan(ctx context.Context, group model.Group, task model.Task, result *ReconcileResult) {
	path, ok := pendingPath(group.RepoPath, task.TaskDir, pendingPlanFile)
	if !ok {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			result.Warnings = append(result.Warnings, path+": "+err.Error())
		}
		return
	}
	var payload pendingPlanPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		result.Warnings = append(result.Warnings, path+": invalid JSON: "+err.Error())
		return
	}
	if payload.TaskID != "" && payload.TaskID != task.TaskID {
		result.Warnings = append(result.Warnings, path+": task_id mismatch (want "+task.TaskID+")")
		return
	}
	plan := model.PlanSubmission{
		Files:    firstNonEmptySlice(payload.Plan.Files, payload.Files),
		Commands: firstNonEmptySlice(payload.Plan.Commands, payload.Commands),
		Summary:  firstNonEmpty(payload.Plan.Summary, payload.Summary),
		Rollback: firstNonEmpty(payload.Plan.Rollback, payload.Rollback),
	}
	if len(plan.Files) == 0 && strings.TrimSpace(plan.Summary) == "" {
		result.Warnings = append(result.Warnings, path+": empty plan payload")
		return
	}
	if _, _, err := s.engine.SubmitPlan(ctx, task.TaskID, plan); err != nil {
		result.Warnings = append(result.Warnings, path+": "+err.Error())
		return
	}
	result.PendingPlans = append(result.PendingPlans, task.TaskID)
	if err := os.Rename(path, path+processedSuffix); err != nil {
		result.Warnings = append(result.Warnings, "rename "+path+": "+err.Error())
	}
}

// recoverPendingSubmit 补交终验（仅对已获授权施工的任务生效）。
func (s *Server) recoverPendingSubmit(ctx context.Context, group model.Group, task model.Task, result *ReconcileResult) {
	path, ok := pendingPath(group.RepoPath, task.TaskDir, pendingSubmitFile)
	if !ok {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			result.Warnings = append(result.Warnings, path+": "+err.Error())
		}
		return
	}
	if task.Status != model.StatusInProgress && task.Status != model.StatusApproved {
		return
	}
	var payload pendingSubmitPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		result.Warnings = append(result.Warnings, path+": invalid JSON: "+err.Error())
		return
	}
	if payload.TaskID != "" && payload.TaskID != task.TaskID {
		result.Warnings = append(result.Warnings, path+": task_id mismatch (want "+task.TaskID+")")
		return
	}
	report := strings.TrimSpace(payload.DeliveryReportPath)
	if report == "" {
		report = filepath.ToSlash(filepath.Join(task.TaskDir, "delivery_report.md"))
	}
	if _, _, err := s.engine.SubmitVerify(ctx, task.TaskID, report, firstNonEmpty(payload.Summary, "offline buffered submit")); err != nil {
		result.Warnings = append(result.Warnings, path+": "+err.Error())
		return
	}
	result.PendingSubmits = append(result.PendingSubmits, task.TaskID)
	if err := os.Rename(path, path+processedSuffix); err != nil {
		result.Warnings = append(result.Warnings, "rename "+path+": "+err.Error())
	}
}

// pendingPath 拼出主仓任务目录下的暂存文件路径。
//
// 暂存文件必须落在主仓 .tasks/ 而不是 worktree：worktree 会在合并后被清理，
// 落在里面等于把断联期间的成果一起删掉。
func pendingPath(repoPath, taskDir, name string) (string, bool) {
	if strings.TrimSpace(repoPath) == "" || strings.TrimSpace(taskDir) == "" {
		return "", false
	}
	return filepath.Join(repoPath, taskDir, name), true
}

// firstNonEmptySlice 返回第一个非空切片。
func firstNonEmptySlice(values ...[]string) []string {
	for _, v := range values {
		if len(v) > 0 {
			return v
		}
	}
	return nil
}
