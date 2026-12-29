package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/gitwt"
	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/notify"
)

// createGroupRequest 是 POST /api/v1/groups 的请求体（与 .tasks 的 group.json 同构）。
type createGroupRequest struct {
	GroupID                string `json:"group_id"`
	RepoPath               string `json:"repo_path"`
	BaseCommit             string `json:"base_commit"`
	IntegrationBranch      string `json:"integration_branch"`
	Title                  string `json:"title"`
	Notes                  string `json:"notes"`
	Purpose                string `json:"purpose"`
	Goal                   string `json:"goal"`
	ImpactScope            string `json:"impact_scope"`
	DesignDocPath          string `json:"design_doc_path"`
	ManifestPath           string `json:"manifest_path"`
	OwnerArchitect         string `json:"owner_architect"`
	DefaultExecutor        string `json:"default_executor"`
	DefaultModel           string `json:"default_model"`
	DefaultModelProvider   string `json:"default_model_provider"`
	DefaultReasoningEffort string `json:"default_reasoning_effort"`
	// DispatchMode 为空时由引擎按 model.DispatchGated 建组。
	DispatchMode string `json:"dispatch_mode"`
	// IsolationMode 为空时按 worktree 处理；支持 "none" 非 Git 隔离模式。
	IsolationMode  string              `json:"isolation_mode"`
	MaxTokens      int64               `json:"max_tokens"`
	MaxDurationSec int64               `json:"max_duration_sec"`
	Tasks          []createTaskRequest `json:"tasks"`
}

// createTaskRequest 是建组时的单个任务描述。
type createTaskRequest struct {
	TaskID                string   `json:"task_id"`
	Title                 string   `json:"title"`
	Notes                 string   `json:"notes"`
	Purpose               string   `json:"purpose"`
	Goal                  string   `json:"goal"`
	ImpactScope           string   `json:"impact_scope"`
	ManualHold            bool     `json:"manual_hold"`
	ManualHoldReason      string   `json:"manual_hold_reason"`
	TaskDir               string   `json:"task_dir"`
	TargetExecutor        string   `json:"target_executor"`
	TargetModel           string   `json:"target_model"`
	TargetModelProvider   string   `json:"target_model_provider"`
	TargetReasoningEffort string   `json:"target_reasoning_effort"`
	DependsOn             []string `json:"depends_on"`
	MaxRejects            int      `json:"max_rejects"`
	MaxReworks            int      `json:"max_reworks"`
}

// decodeJSON 读取并解析请求体；空体视为零值。
func decodeJSON(r *http.Request, out any) error {
	defer func() { _ = r.Body.Close() }()
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxRequestBody))
	if err := decoder.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

// readBody 解析请求体，失败时直接写 400 并返回 false。
func (s *Server) readBody(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := decodeJSON(r, out); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// handleCreateGroup 注册 staged 任务组，并同步建立集成枝（主分支全程零改动）。
func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	var req createGroupRequest
	if !s.readBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.RepoPath) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "repo_path is required")
		return
	}
	if len(req.Tasks) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "tasks must not be empty")
		return
	}
	ctx := r.Context()
	groupID := strings.TrimSpace(req.GroupID)
	caller := s.callerArchitect(r)
	ownerArchitect := s.authorizer.NormalizeID(req.OwnerArchitect)
	if caller != "" {
		if ownerArchitect != "" && ownerArchitect != caller {
			writeFlatError(w, http.StatusBadRequest, "bad_request", "owner_architect must match X-Taskhub-Architect")
			return
		}
		ownerArchitect = caller
	}
	branch := strings.TrimSpace(req.IntegrationBranch)
	if branch == "" && groupID != "" {
		branch = "taskhub/" + groupID
	}
	isolationMode := strings.TrimSpace(req.IsolationMode)
	effectiveIsolation := resolveIsolationMode(req.RepoPath, isolationMode)
	if !model.IsValidIsolationMode(effectiveIsolation) {
		writeFlatError(w, http.StatusBadRequest, "bad_request", "invalid isolation_mode "+isolationMode+" (want worktree or none)")
		return
	}
	integrationHead := ""
	// isolation_mode=none 不要求 Git 仓库，也不创建集成枝与 worktree。
	if branch != "" && effectiveIsolation != model.IsolationNone {
		sha, err := s.git.EnsureIntegrationBranch(ctx, req.RepoPath, branch, req.BaseCommit)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		integrationHead = sha
	}
	input := dag.CreateGroupInput{
		GroupID:                groupID,
		RepoPath:               req.RepoPath,
		BaseCommit:             req.BaseCommit,
		IntegrationBranch:      branch,
		Title:                  req.Title,
		Notes:                  req.Notes,
		Purpose:                req.Purpose,
		Goal:                   req.Goal,
		ImpactScope:            req.ImpactScope,
		DesignDocPath:          strings.TrimSpace(req.DesignDocPath),
		ManifestPath:           strings.TrimSpace(req.ManifestPath),
		OwnerArchitect:         ownerArchitect,
		DefaultExecutor:        strings.TrimSpace(req.DefaultExecutor),
		DefaultModel:           strings.TrimSpace(req.DefaultModel),
		DefaultModelProvider:   strings.TrimSpace(req.DefaultModelProvider),
		DefaultReasoningEffort: strings.TrimSpace(req.DefaultReasoningEffort),
		DispatchMode:           strings.TrimSpace(req.DispatchMode),
		IsolationMode:          isolationMode,
		MaxTokens:              req.MaxTokens,
		MaxDurationSec:         req.MaxDurationSec,
		Tasks:                  make([]dag.CreateTaskInput, 0, len(req.Tasks)),
	}
	for _, task := range req.Tasks {
		input.Tasks = append(input.Tasks, dag.CreateTaskInput{
			TaskID:                strings.TrimSpace(task.TaskID),
			Title:                 task.Title,
			Notes:                 task.Notes,
			Purpose:               task.Purpose,
			Goal:                  task.Goal,
			ImpactScope:           task.ImpactScope,
			ManualHold:            task.ManualHold,
			ManualHoldReason:      task.ManualHoldReason,
			TaskDir:               task.TaskDir,
			TargetExecutor:        task.TargetExecutor,
			TargetModel:           task.TargetModel,
			TargetModelProvider:   task.TargetModelProvider,
			TargetReasoningEffort: task.TargetReasoningEffort,
			DependsOn:             task.DependsOn,
			MaxRejects:            task.MaxRejects,
			MaxReworks:            task.MaxReworks,
		})
	}
	group, tasks, err := s.engine.CreateGroup(ctx, input)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	var heldTasks []model.Task
	for _, t := range tasks {
		if t.ManualHold {
			heldTasks = append(heldTasks, t)
		}
	}
	if len(heldTasks) > 0 {
		s.notifyManualGateCreated(ctx, group.GroupID, heldTasks)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":                 true,
		"group":              group,
		"tasks":              tasks,
		"integration_branch": group.IntegrationBranch,
		"integration_head":   integrationHead,
	})
}

// handleListGroups 列出任务组；支持 ?repo= / ?repo_path= / ?status= / ?architect= / ?executor= 过滤。
func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo := strings.TrimSpace(q.Get("repo"))
	if repo == "" {
		repo = strings.TrimSpace(q.Get("repo_path"))
	}
	statusFilter := strings.TrimSpace(q.Get("status"))
	groups, err := s.engine.ListGroups(r.Context(), repo)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	caller := s.callerArchitect(r)
	architectFilter := strings.TrimSpace(q.Get("architect"))
	if caller != "" {
		// 携带 X-Taskhub-Architect 时强制锁定自身，绝不能靠 ?architect=other 越权看别人的组。
		architectFilter = caller
		groups = s.authorizer.FilterGroups(caller, groups)
	}
	if caller == "" && architectFilter != "" {
		normalized := s.authorizer.NormalizeID(architectFilter)
		filtered := make([]model.Group, 0, len(groups))
		for _, g := range groups {
			if strings.EqualFold(strings.TrimSpace(g.OwnerArchitect), normalized) {
				filtered = append(filtered, g)
			}
		}
		groups = filtered
	}
	if executorFilter := strings.TrimSpace(q.Get("executor")); executorFilter != "" {
		filtered := make([]model.Group, 0, len(groups))
		for _, g := range groups {
			match := strings.TrimSpace(g.DefaultExecutor) == executorFilter
			if !match {
				tasks, tErr := s.engine.ListTasks(r.Context(), g.GroupID, "")
				if tErr != nil {
					s.writeErr(w, tErr)
					return
				}
				for _, task := range tasks {
					if strings.TrimSpace(task.TargetExecutor) == executorFilter {
						match = true
						break
					}
				}
			}
			if match {
				filtered = append(filtered, g)
			}
		}
		groups = filtered
	}
	if statusFilter != "" {
		filtered := make([]model.Group, 0, len(groups))
		for _, g := range groups {
			if groupMatchesStatusFilter(g.Status, statusFilter) {
				filtered = append(filtered, g)
			}
		}
		groups = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"groups":     groups,
		"recoveries": s.groupRecoveryMap(r.Context()),
	})
}

// groupMatchesStatusFilter 统一 ?status= 口径：active 表示所有非终态组
// （不含 done 与 abandoned），其余取值按组状态精确匹配以保持既有兼容。
func groupMatchesStatusFilter(status model.GroupStatus, filter string) bool {
	if filter == "active" {
		return status != model.GroupDone && status != model.GroupAbandoned
	}
	return string(status) == filter
}

// handleGetGroup 返回单个任务组的完整自包含详情（含 notes、manifest_path 与全量任务列表）。
func (s *Server) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	tasks, err := s.engine.ListTasks(ctx, groupID, "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	groupRecovery, _ := s.engine.GetGroupRecovery(r.Context(), group.GroupID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"group":    group,
		"tasks":    tasks,
		"recovery": groupRecovery,
	})
}

// handleUpdateGroupNotes 仅允许修改任务组的人类备注（notes）；严禁修改标题（title）。
func (s *Server) handleUpdateGroupNotes(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if !s.readBody(w, r, &raw) {
		return
	}
	if _, hasTitle := raw["title"]; hasTitle {
		writeError(w, http.StatusBadRequest, "bad_request", "group title is immutable; only notes can be updated")
		return
	}
	if _, hasOwner := raw["owner_architect"]; hasOwner {
		writeError(w, http.StatusBadRequest, "bad_request", "owner_architect is immutable; only notes can be updated")
		return
	}
	notes := ""
	if rawNotes, ok := raw["notes"]; ok {
		if err := json.Unmarshal(rawNotes, &notes); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "notes must be a string")
			return
		}
	}
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	updated, err := s.engine.UpdateGroupNotes(ctx, groupID, notes)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"group": updated,
	})
}

// handleUpdateTaskNotes 仅允许修改子任务的人类备注（notes）；严禁修改标题（title）。
func (s *Server) handleUpdateTaskNotes(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if !s.readBody(w, r, &raw) {
		return
	}
	if _, hasTitle := raw["title"]; hasTitle {
		writeError(w, http.StatusBadRequest, "bad_request", "task title is immutable; only notes can be updated")
		return
	}
	notes := ""
	if rawNotes, ok := raw["notes"]; ok {
		if err := json.Unmarshal(rawNotes, &notes); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "notes must be a string")
			return
		}
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	updated, err := s.engine.UpdateTaskNotes(ctx, taskID, notes)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"task": updated,
	})
}

// handleHoldTask 手动 Block（锁住）任务：设置人工前置闸门；若任务为 ready 则安全撤回 blocked。
func (s *Server) handleHoldTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, seq, err := s.engine.HoldTask(ctx, taskID, req.Reason)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"task": task,
		"seq":  seq,
	})
}

// handleReleaseTask 手动放行任务的人工前置闸门；若所属组已启动且上游依赖已全部完成，自动解锁为 ready。
func (s *Server) handleReleaseTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, unlocked, seq, err := s.engine.ReleaseTask(ctx, taskID, req.Reason)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	warnings := make([]string, 0)
	if unlocked {
		if group, gErr := s.engine.GetGroup(ctx, task.GroupID); gErr == nil && group.DispatchMode == model.DispatchAuto {
			if rec := s.groupRecoveryBlocked(ctx, group.GroupID); rec != nil {
				warnings = append(warnings, task.TaskID+": 任务组级恢复器处于 "+rec.State+" 状态，已阻塞自动派发")
			} else {
				launched, _, dispatchErr := s.ensureDispatchedWorktree(ctx, group, task.TaskID)
				if dispatchErr != nil {
					warnings = append(warnings, task.TaskID+": "+dispatchErr.Error())
				} else {
					task = launched
					s.launchTask(ctx, group, launched)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"task":     task,
		"unlocked": unlocked,
		"warnings": warnings,
		"seq":      seq,
	})
}

// handleDeleteGroup 删除尚未启动的 staged 暂存组（running/done 一律 409 拒绝）。
func (s *Server) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if err := s.engine.DeleteStagedGroup(ctx, groupID); err != nil {
		s.writeErr(w, err)
		return
	}
	// 顺手清理未曾使用过的暂存集成枝（失败只记日志，不阻塞删组）。
	if group.RepoPath != "" && group.IntegrationBranch != "" {
		if delErr := s.git.DeleteUnusedBranch(ctx, group.RepoPath, group.IntegrationBranch, group.BaseCommit); delErr != nil {
			s.logger.Printf("delete unused staged branch %s: %v", group.IntegrationBranch, delErr)
		}
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"group_id": groupID,
		"deleted":  true,
	})
}

// handleStartGroup 启动任务组：支持可选 base_commit 与执行器/模型/推理强度覆盖，
// 并严格校验每项任务的三元组（target_executor / target_model / target_reasoning_effort）均已选定，无静默回退。
func (s *Server) handleStartGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BaseCommit             string `json:"base_commit"`
		Executor               string `json:"executor"`
		DefaultExecutor        string `json:"default_executor"`
		Model                  string `json:"model"`
		DefaultModel           string `json:"default_model"`
		ModelProvider          string `json:"model_provider"`
		DefaultModelProvider   string `json:"default_model_provider"`
		ReasoningEffort        string `json:"reasoning_effort"`
		DefaultReasoningEffort string `json:"default_reasoning_effort"`
		GitUserName            string `json:"git_user_name"`
		GitUserEmail           string `json:"git_user_email"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	pre, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if pre.Status != model.GroupStaged {
		s.writeErr(w, model.ErrInvalidTransition)
		return
	}
	startExecutor := firstNonEmpty(strings.TrimSpace(req.Executor), strings.TrimSpace(req.DefaultExecutor), strings.TrimSpace(pre.DefaultExecutor))
	startModel := firstNonEmpty(strings.TrimSpace(req.Model), strings.TrimSpace(req.DefaultModel), strings.TrimSpace(pre.DefaultModel))
	startProvider := firstNonEmpty(strings.TrimSpace(req.ModelProvider), strings.TrimSpace(req.DefaultModelProvider), strings.TrimSpace(pre.DefaultModelProvider))
	startEffort := firstNonEmpty(strings.TrimSpace(req.ReasoningEffort), strings.TrimSpace(req.DefaultReasoningEffort), strings.TrimSpace(pre.DefaultReasoningEffort))

	stagedTasks, listErr := s.engine.ListTasks(ctx, groupID, "")
	if listErr != nil {
		s.writeErr(w, listErr)
		return
	}
	gitOverride := gitwt.GitIdentity{
		Name:  strings.TrimSpace(req.GitUserName),
		Email: strings.TrimSpace(req.GitUserEmail),
	}
	for _, t := range stagedTasks {
		effExec := firstNonEmpty(strings.TrimSpace(t.TargetExecutor), startExecutor)
		effModel := firstNonEmpty(strings.TrimSpace(t.TargetModel), startModel)
		effEffort := firstNonEmpty(strings.TrimSpace(t.TargetReasoningEffort), startEffort)
		if code, msg := validateExecutionTriple(t.TaskID, effExec, effModel, effEffort); code != "" {
			writeError(w, http.StatusBadRequest, code, msg)
			return
		}
		if _, idErr := s.validateGitIdentityForExecution(ctx, pre, effExec, gitOverride); idErr != nil {
			s.writeErr(w, idErr)
			return
		}
	}
	if gitOverride.Valid() {
		s.setGroupGitOverride(groupID, gitOverride)
	}

	baseOverride := strings.TrimSpace(req.BaseCommit)
	if baseOverride != "" {
		if pre.RepoPath != "" && pre.IntegrationBranch != "" {
			resolved, resetErr := s.git.ResetIntegrationBranch(ctx, pre.RepoPath, pre.IntegrationBranch, baseOverride)
			if resetErr != nil {
				s.writeErr(w, resetErr)
				return
			}
			baseOverride = resolved
		}
	}
	ready, err := s.engine.StartGroupWithOptions(ctx, groupID, dag.StartGroupOptions{
		BaseCommit:             baseOverride,
		DefaultExecutor:        startExecutor,
		DefaultModel:           startModel,
		DefaultModelProvider:   startProvider,
		DefaultReasoningEffort: startEffort,
	})
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	launched := make([]string, 0, len(ready))
	warnings := make([]string, 0)
	for _, task := range ready {
		// start-group 只为首批无前置的 ready 任务开门，同样走带链式基线的派发路径：
		// effective_base_commit 记录的是本次开门时刻集成枝的真实 HEAD。
		window, _, launchErr := s.ensureDispatchedWorktree(ctx, group, task.TaskID)
		if launchErr != nil {
			warnings = append(warnings, task.TaskID+": "+launchErr.Error())
			continue
		}
		s.launchTask(ctx, group, window)
		launched = append(launched, task.TaskID)
	}
	// 若暂存组创建已超过 5 分钟再启动，且存在无前置依赖但仍被人工闸门卡住的任务，则补充提醒一次（避免刚建组就启动时重复连发两条）。
	if createdAt, parseErr := time.Parse(time.RFC3339, group.CreatedAt); parseErr == nil && time.Since(createdAt) > 5*time.Minute {
		if allTasks, listErr := s.engine.ListTasks(ctx, groupID, ""); listErr == nil {
			var waitingZeroDep []model.Task
			for _, t := range allTasks {
				if t.ManualHold && len(t.DependsOn) == 0 && t.Status == model.StatusBlocked {
					waitingZeroDep = append(waitingZeroDep, t)
				}
			}
			if len(waitingZeroDep) > 0 {
				s.notifyManualGateCreated(ctx, groupID, waitingZeroDep)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"group_id":    groupID,
		"base_commit": group.BaseCommit,
		"ready":       ready,
		"launched":    launched,
		"warnings":    warnings,
	})
}

// handleListTasks 列出任务：可按 group_id / status 过滤。
func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groupID := strings.TrimSpace(r.URL.Query().Get("group_id"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	caller := s.callerArchitect(r)
	groups := []string{groupID}
	if groupID == "" {
		list, err := s.engine.ListGroups(ctx, strings.TrimSpace(r.URL.Query().Get("repo")))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if caller != "" {
			list = s.authorizer.FilterGroups(caller, list)
		}
		groups = groups[:0]
		for _, g := range list {
			groups = append(groups, g.GroupID)
		}
	} else if caller != "" {
		group, gErr := s.engine.GetGroup(ctx, groupID)
		if gErr != nil {
			s.writeErr(w, gErr)
			return
		}
		if !s.authorizer.CanAccessGroup(caller, group) {
			writeArchitectMismatch(w, group.GroupID)
			return
		}
	}
	tasks := make([]model.Task, 0)
	for _, id := range groups {
		list, err := s.engine.ListTasks(ctx, id, status)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		tasks = append(tasks, list...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tasks": tasks})
}

// handleGetTask 返回单个任务的全量快照（顶层字段，供 CLI 与桥接插件直读）。
func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	task, err := s.engine.GetTask(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// handleLaunchLease 原子抢占开窗租约：Web 与 Desktop 同时收到 launch_session 时只开一个窗。
func (s *Server) handleLaunchLease(w http.ResponseWriter, r *http.Request) {
	var req struct {
		InstanceID string `json:"instance_id"`
		ExecutorID string `json:"executor_id"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	taskID := strings.TrimSpace(r.PathValue("id"))
	instanceID := strings.TrimSpace(req.InstanceID)
	if instanceID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "instance_id is required")
		return
	}
	task, err := s.engine.GetTask(r.Context(), taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	requestExecutor := strings.TrimSpace(req.ExecutorID)
	targetExecutor := strings.TrimSpace(task.TargetExecutor)
	if requestExecutor != "" && targetExecutor != "" && requestExecutor != targetExecutor {
		writeExecutorMismatch(w, taskID)
		return
	}
	acquired, holder := s.leases.acquire(taskID, instanceID)
	if !acquired {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":          false,
			"task_id":     taskID,
			"holder":      holder,
			"error":       map[string]string{"code": "lease_conflict", "message": "launch lease already held by " + holder},
			"acquired":    false,
			"instance_id": instanceID,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"task_id":     taskID,
		"instance_id": instanceID,
		"acquired":    true,
	})
}

// handleSessionBound 记录桥接插件创建并绑定的同级会话 ID。
func (s *Server) handleSessionBound(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID  string `json:"session_id"`
		InstanceID string `json:"instance_id"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	if err := s.engine.BindSession(ctx, taskID, strings.TrimSpace(req.SessionID)); err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"task_id":    taskID,
		"session_id": strings.TrimSpace(req.SessionID),
	})
}

// handleClaim 认领任务并确保 worktree 已就绪（ready → planning）。
func (s *Server) handleClaim(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Executor  string `json:"executor"`
		SessionID string `json:"session_id"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	current, curErr := s.engine.GetTask(ctx, taskID)
	if curErr != nil {
		s.writeErr(w, curErr)
		return
	}
	if current.Status == model.StatusReady {
		if rec := s.groupRecoveryBlocked(ctx, current.GroupID); rec != nil {
			writeError(w, http.StatusConflict, "group_recovery_active",
				"任务组 "+current.GroupID+" 正处于组级恢复状态（"+rec.State+"），尚未开启的任务暂不可认领")
			return
		}
	}
	claimed, seq, err := s.engine.ClaimTask(ctx, taskID, strings.TrimSpace(req.Executor), strings.TrimSpace(req.SessionID))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	task, err := s.ensureTaskWorktree(ctx, claimed.TaskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"task":          task,
		"task_id":       task.TaskID,
		"status":        string(task.Status),
		"worktree_path": task.WorktreePath,
		"branch_name":   task.BranchName,
		"seq":           seq,
	})
}

// handleSubmitPlan 提交施工计划（第一道闸门）。
func (s *Server) handleSubmitPlan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Files    []string `json:"files"`
		Commands []string `json:"commands"`
		Summary  string   `json:"summary"`
		Rollback string   `json:"rollback"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	plan := model.PlanSubmission{
		Files:    req.Files,
		Commands: req.Commands,
		Summary:  req.Summary,
		Rollback: req.Rollback,
	}
	approval, seq, err := s.engine.SubmitPlan(ctx, taskID, plan)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"task_id":     taskID,
		"approval_id": approval.ApprovalID,
		"plan_rev":    approval.PlanRev,
		"plan":        plan,
		"status":      string(model.StatusPendingApproval),
		"seq":         seq,
	})
}

// handleTaskProgress 记录执行端在长任务中的阶段性进度汇报（不改状态，写入时间线并重置防停摆计数）。
func (s *Server) handleTaskProgress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message string `json:"message"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "message is required")
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	actor := roleOf(r)
	seq, err := s.engine.RecordProgress(ctx, taskID, msg, actor)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"task_id": taskID,
		"message": msg,
		"seq":     seq,
	})
}

// handleApprovePlan 签发一次性授权（第二道闸门的签发侧）。
func (s *Server) handleApprovePlan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	approval, seq, err := s.engine.ApprovePlan(ctx, taskID, req.Reason)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"task_id":     taskID,
		"approval_id": approval.ApprovalID,
		"plan_rev":    approval.PlanRev,
		"status":      string(model.StatusApproved),
		"reason":      approval.Reason,
		"seq":         seq,
	})
}

// handleRejectPlan 驳回计划；超过阈值自动熔断转 escalated 并推送告警。
func (s *Server) handleRejectPlan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, seq, err := s.engine.RejectPlan(ctx, taskID, req.Reason)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	if task.Status == model.StatusEscalated {
		s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, taskID, "计划打回超限，需人工介入", task.EscalationReason)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"task_id":      taskID,
		"status":       string(task.Status),
		"reject_count": task.RejectCount,
		"reason":       req.Reason,
		"seq":          seq,
	})
}

// handleStartExecution 核销授权单，进入施工态。
func (s *Server) handleStartExecution(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ApprovalID string `json:"approval_id"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, seq, err := s.engine.StartExecution(ctx, taskID, strings.TrimSpace(req.ApprovalID))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"task_id":     taskID,
		"status":      string(task.Status),
		"approval_id": task.ApprovalID,
		"seq":         seq,
	})
}

// handleSubmitVerify 提交终验（第二道闸门）。
func (s *Server) handleSubmitVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeliveryReportPath string `json:"delivery_report_path"`
		Summary            string `json:"summary"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	scopeReport, scopeErr := s.submitVerifyScopeCheck(ctx, taskID)
	if scopeErr != nil {
		// 确定性预检为辅助能力：git/文件系统不可用时只记日志，不阻断终验提交。
		s.logger.Printf("submit-verify scope precheck for %s: %v", taskID, scopeErr)
		scopeReport = nil
	}
	if scopeReport != nil && s.scopeEnforcement() == "strict" && !scopeReport.Passed {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":          false,
			"code":        "scope_violation",
			"error":       map[string]string{"code": "scope_violation", "message": "approved scope or guardrail check failed"},
			"scope_check": scopeReport,
		})
		return
	}
	task, seq, err := s.engine.SubmitVerify(ctx, taskID, strings.TrimSpace(req.DeliveryReportPath), req.Summary)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	s.notifyEvent(ctx, notify.EventPendingVerify, task.GroupID, taskID, "任务待终验", req.Summary)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"task_id":     taskID,
		"status":      string(task.Status),
		"summary":     req.Summary,
		"seq":         seq,
		"scope_check": scopeReport,
	})
}

// submitVerifyScopeCheck 对任务做确定性 Scope/Guardrail 预检并持久化结果。
//
// 仅当任务关联了存在的 worktree、有非空有效基线，且存在已批准文件清单或
// .taskhub.yml guardrails.protected_paths 时才执行；不满足条件返回 (nil, nil)。
func (s *Server) submitVerifyScopeCheck(ctx context.Context, taskID string) (*gitwt.ScopeCheckReport, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		return nil, err
	}
	wtPath := strings.TrimSpace(task.WorktreePath)
	if wtPath == "" {
		return nil, nil
	}
	if info, statErr := os.Stat(wtPath); statErr != nil || !info.IsDir() {
		return nil, nil
	}
	base := strings.TrimSpace(effectiveBaseCommit(group, task))
	if base == "" {
		return nil, nil
	}
	approved := approvedScopeFiles(task.ApprovedScopeJSON)
	var protected []string
	if repoCfg, cfgErr := gitwt.LoadRepoConfig(group.RepoPath); cfgErr == nil && repoCfg != nil {
		protected = repoCfg.Guardrails.ProtectedPaths
	}
	if len(approved) == 0 && len(protected) == 0 {
		return nil, nil
	}
	report, err := gitwt.InspectScopeAndGuardrails(ctx, wtPath, base, approved, nil)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	if err := s.engine.SaveTaskScopeCheck(ctx, taskID, string(raw)); err != nil {
		return nil, err
	}
	return report, nil
}

// handleRequestRework 终验驳回：写 PATCH 路径并计数，超阈值熔断。
func (s *Server) handleRequestRework(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PatchPath string `json:"patch_path"`
		Reason    string `json:"reason"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, seq, err := s.engine.RequestRework(ctx, taskID, strings.TrimSpace(req.PatchPath), req.Reason)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	if task.Status == model.StatusEscalated {
		s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, taskID, "返工超限，需人工介入", task.EscalationReason)
	} else {
		s.notifyEvent(ctx, notify.EventRework, task.GroupID, taskID, "终验驳回，请返工", req.Reason)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"task_id":      taskID,
		"status":       string(task.Status),
		"patch_path":   task.PatchPath,
		"rework_count": task.ReworkCount,
		"reason":       req.Reason,
		"seq":          seq,
	})
}

// handleApproveDelivery 终验通过并自动合并进集成枝。
func (s *Server) handleApproveDelivery(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Summary      string `json:"summary"`
		GitUserName  string `json:"git_user_name"`
		GitUserEmail string `json:"git_user_email"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	taskID := strings.TrimSpace(r.PathValue("id"))
	override := gitwt.GitIdentity{
		Name:  strings.TrimSpace(req.GitUserName),
		Email: strings.TrimSpace(req.GitUserEmail),
	}
	result, err := s.approveDeliveryWithIdentity(r.Context(), taskID, req.Summary, override)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if result.Status == string(model.StatusDone) {
		s.leases.release(taskID)
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		*deliveryResult
	}{OK: true, deliveryResult: result})
}

// handleResolveEscalation 人工处置升级单：retry 回 ready，cancel 终止。
func (s *Server) handleResolveEscalation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, seq, err := s.engine.ResolveEscalation(ctx, taskID, strings.TrimSpace(req.Action), req.Reason)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	if task.Status == model.StatusCancelled {
		s.publishCancelSession(task, seq, req.Reason, true)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"task_id": taskID,
		"status":  string(task.Status),
		"action":  req.Action,
		"seq":     seq,
	})
}

// handleCancel 终止任务；下游 blocked 任务保持 blocked，并同步强停已绑定的执行端会话防资源泄漏。
func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, seq, err := s.engine.CancelTask(ctx, taskID, req.Reason)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	s.publishCancelSession(task, seq, req.Reason, true)
	s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, taskID, "任务已人工终止", req.Reason)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"task_id": taskID,
		"status":  string(task.Status),
		"seq":     seq,
	})
}

// handleWake 主动向 launcher 广播 wake_session（看板「重新唤醒休眠会话」按钮）。
func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(r.Context(), taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if strings.TrimSpace(task.SessionID) == "" {
		writeError(w, http.StatusConflict, "no_session", "task "+taskID+" has no bound session to wake")
		return
	}
	s.publishWake(task, string(task.Status), task.LastSeq)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"task_id":    taskID,
		"session_id": task.SessionID,
		"status":     string(task.Status),
		"seq":        task.LastSeq,
	})
}

// handleSandboxApproval 是可选受限沙箱的审批转发端点：只有已获施工授权的任务放行一次。
func (s *Server) handleSandboxApproval(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
		ToolName  string `json:"tool_name"`
		Reason    string `json:"reason"`
		CallID    string `json:"call_id"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(r.Context(), taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	decision := "rejected"
	allowed := task.Status == model.StatusApproved || task.Status == model.StatusInProgress
	// 绑定过会话的任务只认原会话，防止别的窗口借用审批通道。
	if allowed && task.SessionID != "" && strings.TrimSpace(req.SessionID) != "" && task.SessionID != strings.TrimSpace(req.SessionID) {
		allowed = false
	}
	if allowed {
		decision = "allowed-once"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"task_id":   taskID,
		"decision":  decision,
		"tool_name": req.ToolName,
		"call_id":   req.CallID,
		"reason":    req.Reason,
		"status":    string(task.Status),
	})
}

// handleTaskFiles 返回任务 worktree 的文件清单与已批准的范围清单。
func (s *Server) handleTaskFiles(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(r.Context(), taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	scope := []string{}
	if strings.TrimSpace(task.ApprovedScopeJSON) != "" {
		var plan model.PlanSubmission
		if err := json.Unmarshal([]byte(task.ApprovedScopeJSON), &plan); err == nil && plan.Files != nil {
			scope = plan.Files
		}
	}
	files := []string{}
	if strings.TrimSpace(task.WorktreePath) != "" {
		listed, err := listWorktreeFiles(task.WorktreePath)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		files = listed
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"task_id":       taskID,
		"worktree_path": task.WorktreePath,
		"files":         files,
		"scope":         scope,
	})
}

// maxListedFiles 限制单次目录遍历返回的文件数，避免看板被超大仓库拖死。
const maxListedFiles = 2000

// listWorktreeFiles 遍历 worktree 的受版本控制文件路径（跳过 .git / .worktrees）。
func listWorktreeFiles(root string) ([]string, error) {
	files := make([]string, 0, 64)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		name := entry.Name()
		if entry.IsDir() {
			if name == ".git" || name == ".worktrees" {
				return filepath.SkipDir
			}
			return nil
		}
		if name == ".git" {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		if len(files) >= maxListedFiles {
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}
