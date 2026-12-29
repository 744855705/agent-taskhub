package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	clusterauth "github.com/744855705/agent-taskhub/core/internal/auth"
	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/mgit"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	// EnvGitRepoID 告诉 pre-receive hook 当前裸仓的 repo_id（服务端可信注入）。
	EnvGitRepoID = "TASKHUB_GIT_REPO_ID"
	// EnvMergeGrant / EnvMergeTaskID 把一次性合并授权透传给 Go hook。
	EnvMergeGrant  = "TASKHUB_GIT_MERGE_GRANT"
	EnvMergeTaskID = "TASKHUB_GIT_MERGE_TASK_ID"

	// mergeGrantHeader / mergeTaskHeader 是执行器推送 base 时携带的授权头。
	mergeGrantHeader = "X-Taskhub-Merge-Grant"
	mergeTaskHeader  = "X-Taskhub-Merge-Task-Id"
	groupIDHeader    = "X-Taskhub-Group-Id"
	taskIDHeader     = "X-Taskhub-Task-Id"
)

// mergeTaskActiveStatuses 是同一任务组内不允许再次创建合并任务的活跃状态。
func mergeTaskActive(status string) bool {
	switch status {
	case "queued", "dispatched", "pushing", "in_progress", "merging":
		return true
	}
	return false
}

// mergeTaskClosed 表示合并任务已经收口，不能再拉取或重复回报。
func mergeTaskClosed(status string) bool {
	switch status {
	case "merged", "conflict", "failed", "cancelled":
		return true
	}
	return false
}

// isTaskhubExecutable 判断当前进程是否以 taskhub 二进制身份运行。
func isTaskhubExecutable(path string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	return base == "taskhub" || base == "taskhub.exe"
}

// basicTokenFromHeader 从 HTTP Basic 凭证中提取 Node Token（兼容 git 客户端）。
func basicTokenFromHeader(header string) string {
	trimmed := strings.TrimSpace(header)
	const prefix = "Basic "
	if len(trimmed) <= len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(trimmed[len(prefix):]))
	if err != nil {
		return ""
	}
	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return ""
	}
	if strings.HasPrefix(strings.TrimSpace(parts[1]), "thn_") {
		return strings.TrimSpace(parts[1])
	}
	if strings.HasPrefix(strings.TrimSpace(parts[0]), "thn_") {
		return strings.TrimSpace(parts[0])
	}
	return ""
}

// authenticateNodeRequest 要求请求携带有效 Node Token。
func (s *Server) authenticateNodeRequest(r *http.Request) (db.NodeCredential, db.AgentNode, error) {
	token := askNodeToken(r)
	if token == "" {
		return db.NodeCredential{}, db.AgentNode{}, clusterauth.ErrTokenRevoked
	}
	return s.authSvc.AuthenticateNodeToken(r.Context(), token)
}

// gitHTTPHandler 返回挂载在 /git/ 下的 Managed Git Smart HTTP 处理器。
func (s *Server) gitHTTPHandler() http.Handler {
	return mgit.NewHTTPHandler(s.mgitStore, s.authenticateGitRequest)
}

// authenticateGitRequest 用 Node Token 鉴权 Smart HTTP，并把任务/合并授权身份透传给 hook。
func (s *Server) authenticateGitRequest(r *http.Request, repoID string) (*mgit.AuthIdentity, error) {
	token := askNodeToken(r)
	if token == "" {
		return nil, mgit.ErrUnauthorized
	}
	_, node, err := s.authSvc.AuthenticateNodeToken(r.Context(), token)
	if err != nil {
		return nil, mgit.ErrUnauthorized
	}
	groupID, taskID := s.resolveGitTaskBinding(r.Context(), node)
	if value := strings.TrimSpace(r.Header.Get(groupIDHeader)); value != "" {
		groupID = value
	}
	if value := strings.TrimSpace(r.Header.Get(taskIDHeader)); value != "" {
		taskID = value
	}
	env := map[string]string{
		"TASKHUB_HOME": s.opts.HomeDir,
		EnvGitRepoID:   repoID,
	}
	grant := strings.TrimSpace(r.Header.Get(mergeGrantHeader))
	if grant == "" {
		grant = strings.TrimSpace(r.URL.Query().Get("merge_grant"))
	}
	mergeTaskID := strings.TrimSpace(r.Header.Get(mergeTaskHeader))
	if mergeTaskID == "" {
		mergeTaskID = strings.TrimSpace(r.URL.Query().Get("merge_task_id"))
	}
	if grant != "" && mergeTaskID != "" {
		env[EnvMergeGrant] = grant
		env[EnvMergeTaskID] = mergeTaskID
	}
	return &mgit.AuthIdentity{
		NodeID:  node.NodeID,
		Role:    node.Role,
		GroupID: groupID,
		TaskID:  taskID,
		Env:     env,
	}, nil
}

// resolveGitTaskBinding 按节点身份推断当前活跃任务绑定（任务分支推送归属校验用）。
func (s *Server) resolveGitTaskBinding(ctx context.Context, node db.AgentNode) (string, string) {
	identifiers := make([]string, 0, 2)
	if id := strings.TrimSpace(node.AgentID); id != "" {
		identifiers = append(identifiers, id)
	}
	if id := strings.TrimSpace(node.NodeID); id != "" {
		identifiers = append(identifiers, id)
	}
	if len(identifiers) == 0 {
		return "", ""
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(identifiers)), ",")
	query := `SELECT group_id, task_id FROM tasks
		WHERE (executor IN (` + placeholders + `) OR target_executor IN (` + placeholders + `))
		  AND status IN ('approved','in_progress','pending_verify','merging','rework')
		ORDER BY updated_at DESC LIMIT 1`
	args := make([]any, 0, len(identifiers)*2)
	for _, id := range identifiers {
		args = append(args, id)
	}
	for _, id := range identifiers {
		args = append(args, id)
	}
	var groupID, taskID string
	if err := s.store.DB().QueryRowContext(ctx, query, args...).Scan(&groupID, &taskID); err != nil {
		return "", ""
	}
	return groupID, taskID
}

// groupMergeLock 返回同组互斥锁。
func (s *Server) groupMergeLock(groupID string) *sync.Mutex {
	s.mergeLocksMu.Lock()
	defer s.mergeLocksMu.Unlock()
	lock, ok := s.mergeLocks[groupID]
	if !ok {
		lock = &sync.Mutex{}
		s.mergeLocks[groupID] = lock
	}
	return lock
}

// managedRepoID 统一项目仓库标识：优先 project_id，缺省回退 group_id。
func managedRepoID(projectID, groupID string) string {
	if trimmed := strings.TrimSpace(projectID); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(groupID)
}

// normalizeBranchRef 把短分支名规范化为完整 refs/heads/... ref。
func normalizeBranchRef(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "refs/") {
		return trimmed
	}
	return "refs/heads/" + strings.TrimLeft(trimmed, "/")
}

// appendClusterEvent 追加服务端合并/分支事件到全局事件流，供 SSE 与断线续传消费。
func (s *Server) appendClusterEvent(ctx context.Context, groupID, taskID, eventType string, payload map[string]any, actor string) error {
	raw := "{}"
	if len(payload) > 0 {
		if encoded, err := json.Marshal(payload); err == nil {
			raw = string(encoded)
		}
	}
	_, err := s.store.DB().ExecContext(ctx,
		`INSERT INTO events (group_id, task_id, event_type, payload_json, actor_role, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		groupID, taskID, eventType, raw, actor, model.Now())
	return err
}

// updateMergeTaskStatus 仅更新状态与错误信息，不清空授权/结果字段。
func (s *Server) updateMergeTaskStatus(ctx context.Context, mergeTaskID, status, errMsg string) error {
	_, err := s.store.DB().ExecContext(ctx,
		`UPDATE merge_tasks SET status = ?, error = ?, updated_at = ? WHERE merge_task_id = ?`,
		status, errMsg, model.Now(), mergeTaskID)
	return err
}

// workspacePreflightRequest 是跨机工作区预检的请求体（K1 事实 + 可选 K3 血缘/范围事实）。
type workspacePreflightRequest struct {
	WorkspaceID     string `json:"workspace_id"`
	FolderName      string `json:"folder_name"`
	WorkspacePath   string `json:"workspace_path"`
	ProjectID       string `json:"project_id"`
	RepoFingerprint string `json:"repo_fingerprint"`
	IsGitRepo       bool   `json:"is_git_repo"`
	CurrentBranch   string `json:"current_branch"`
	HeadCommit      string `json:"head_commit"`
	IsDirty         bool   `json:"is_dirty"`
	GitIdentity     string `json:"git_identity"`
	FolderExists    *bool  `json:"folder_exists"`

	AgentCLIVersion string   `json:"agent_cli_version"`
	GitVersion      string   `json:"git_version"`
	Capabilities    []string `json:"capabilities"`

	ExpectedFolder       string   `json:"expected_folder"`
	ExpectedFingerprint  string   `json:"expected_fingerprint"`
	MinAgentCLIVersion   string   `json:"min_agent_cli_version"`
	MinGitVersion        string   `json:"min_git_version"`
	RequiredCapabilities []string `json:"required_capabilities"`

	Phase                         string   `json:"phase"`
	RepoID                        string   `json:"repo_id"`
	GroupID                       string   `json:"group_id"`
	TaskID                        string   `json:"task_id"`
	TaskBaseCommit                string   `json:"task_base_commit"`
	CurrentGroupBaseTip           string   `json:"current_group_base_tip"`
	TaskBaseIsAncestorOfHead      *bool    `json:"task_base_is_ancestor_of_head"`
	TaskBaseIsAncestorOfGroupBase *bool    `json:"task_base_is_ancestor_of_group_base"`
	ChangedFiles                  []string `json:"changed_files"`
	AllowedPaths                  []string `json:"allowed_paths"`
	ForbiddenPaths                []string `json:"forbidden_paths"`
	ExpectedNodeID                string   `json:"expected_node_id"`
	ExpectedWorkspaceID           string   `json:"expected_workspace_id"`
	ExpectedTaskID                string   `json:"expected_task_id"`
	ExpectedGroupID               string   `json:"expected_group_id"`
}

// handleWorkspacePreflight 记录工作区快照并返回 K1（及按需 K3）预检结果。
func (s *Server) handleWorkspacePreflight(w http.ResponseWriter, r *http.Request) {
	_, node, err := s.authenticateNodeRequest(r)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	var req workspacePreflightRequest
	if !s.readBody(w, r, &req) {
		return
	}
	folderName := strings.TrimSpace(req.FolderName)
	if folderName == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "folder_name is required")
		return
	}
	ctx := r.Context()
	workspaceID := strings.TrimSpace(req.WorkspaceID)
	if workspaceID == "" {
		workspaceID = "ws_" + node.NodeID + "_" + folderName
	}
	workspace := db.NodeWorkspace{
		WorkspaceID:     workspaceID,
		NodeID:          node.NodeID,
		FolderName:      folderName,
		WorkspacePath:   strings.TrimSpace(req.WorkspacePath),
		ProjectID:       strings.TrimSpace(req.ProjectID),
		RepoFingerprint: strings.TrimSpace(req.RepoFingerprint),
		IsGitRepo:       req.IsGitRepo,
		CurrentBranch:   strings.TrimSpace(req.CurrentBranch),
		HeadCommit:      strings.TrimSpace(req.HeadCommit),
		IsDirty:         req.IsDirty,
		GitIdentity:     strings.TrimSpace(req.GitIdentity),
		UpdatedAt:       model.Now(),
	}
	if err := s.store.UpsertNodeWorkspace(ctx, workspace); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	folderExists := true
	if req.FolderExists != nil {
		folderExists = *req.FolderExists
	}
	agentVersion := strings.TrimSpace(req.AgentCLIVersion)
	if agentVersion == "" {
		agentVersion = node.AgentCLIVersion
	}
	gitVersion := strings.TrimSpace(req.GitVersion)
	if gitVersion == "" {
		gitVersion = node.GitVersion
	}
	capabilities := req.Capabilities
	if len(capabilities) == 0 {
		capabilities = decodeCapabilities(node.CapabilitiesJSON)
	}
	k1Result := mgit.EvaluateK1(mgit.K1Request{
		FolderExists:         folderExists,
		FolderName:           folderName,
		IsGitRepo:            req.IsGitRepo,
		RepoFingerprint:      workspace.RepoFingerprint,
		ExpectedFolder:       strings.TrimSpace(req.ExpectedFolder),
		ExpectedFingerprint:  strings.TrimSpace(req.ExpectedFingerprint),
		AgentCLIVersion:      agentVersion,
		MinAgentCLIVersion:   strings.TrimSpace(req.MinAgentCLIVersion),
		GitVersion:           gitVersion,
		MinGitVersion:        strings.TrimSpace(req.MinGitVersion),
		Capabilities:         capabilities,
		RequiredCapabilities: req.RequiredCapabilities,
	})

	phase := strings.ToLower(strings.TrimSpace(req.Phase))
	evaluateK3 := false
	switch phase {
	case "k1":
		evaluateK3 = false
	case "k3":
		evaluateK3 = true
	default:
		evaluateK3 = strings.TrimSpace(req.GroupID) != "" || strings.TrimSpace(req.TaskID) != "" ||
			strings.TrimSpace(req.TaskBaseCommit) != "" || req.TaskBaseIsAncestorOfHead != nil ||
			req.TaskBaseIsAncestorOfGroupBase != nil || len(req.ChangedFiles) > 0
	}

	response := map[string]any{
		"ok":           k1Result.OK,
		"preflight":    k1Result,
		"k1":           k1Result,
		"workspace":    workspace,
		"workspace_id": workspace.WorkspaceID,
		"node_id":      node.NodeID,
	}
	if evaluateK3 {
		baseIsAncestorOfHead := false
		if req.TaskBaseIsAncestorOfHead != nil {
			baseIsAncestorOfHead = *req.TaskBaseIsAncestorOfHead
		} else if repoID := managedRepoID(req.RepoID, req.GroupID); repoID != "" && req.TaskBaseCommit != "" && req.HeadCommit != "" {
			if ok, err := s.mgitStore.IsAncestor(ctx, repoID, strings.TrimSpace(req.TaskBaseCommit), strings.TrimSpace(req.HeadCommit)); err == nil {
				baseIsAncestorOfHead = ok
			}
		}
		baseIsAncestorOfGroupBase := false
		if req.TaskBaseIsAncestorOfGroupBase != nil {
			baseIsAncestorOfGroupBase = *req.TaskBaseIsAncestorOfGroupBase
		} else if repoID := managedRepoID(req.RepoID, req.GroupID); repoID != "" && req.TaskBaseCommit != "" && req.CurrentGroupBaseTip != "" {
			if ok, err := s.mgitStore.IsAncestor(ctx, repoID, strings.TrimSpace(req.TaskBaseCommit), strings.TrimSpace(req.CurrentGroupBaseTip)); err == nil {
				baseIsAncestorOfGroupBase = ok
			}
		}
		k3Result := mgit.EvaluateK3(mgit.K3Request{
			NodeID:                        node.NodeID,
			WorkspaceID:                   workspace.WorkspaceID,
			TaskID:                        strings.TrimSpace(req.TaskID),
			GroupID:                       strings.TrimSpace(req.GroupID),
			ExpectedNodeID:                strings.TrimSpace(req.ExpectedNodeID),
			ExpectedWorkspaceID:           strings.TrimSpace(req.ExpectedWorkspaceID),
			ExpectedTaskID:                strings.TrimSpace(req.ExpectedTaskID),
			ExpectedGroupID:               strings.TrimSpace(req.ExpectedGroupID),
			TaskBaseCommit:                strings.TrimSpace(req.TaskBaseCommit),
			HeadCommit:                    strings.TrimSpace(req.HeadCommit),
			CurrentGroupBaseTip:           strings.TrimSpace(req.CurrentGroupBaseTip),
			TaskBaseIsAncestorOfHead:      baseIsAncestorOfHead,
			TaskBaseIsAncestorOfGroupBase: baseIsAncestorOfGroupBase,
			ChangedFiles:                  req.ChangedFiles,
			AllowedPaths:                  req.AllowedPaths,
			ForbiddenPaths:                req.ForbiddenPaths,
		})
		response["k3"] = k3Result
		response["ok"] = k1Result.OK && k3Result.OK
	}
	writeJSON(w, http.StatusOK, response)
}

// decodeCapabilities 解析节点登记时保存的 JSON capabilities 数组。
func decodeCapabilities(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

// groupMergeRequest 是创建合并任务的请求体。
type groupMergeRequest struct {
	TaskID             string `json:"task_id"`
	SourceTaskID       string `json:"source_task_id"`
	ProjectID          string `json:"project_id"`
	FolderName         string `json:"folder_name"`
	WorkspaceID        string `json:"workspace_id"`
	BaseBranch         string `json:"base_branch"`
	RequirementSummary string `json:"requirement_summary"`
	ChangeSummary      string `json:"change_summary"`
	ExecutorID         string `json:"executor_id"`
	ExpectedBaseTip    string `json:"expected_base_tip"`
}

// handleGroupGitMerge 创建合并任务、签发一次性 merge_grant 并通知执行器（202）。
func (s *Server) handleGroupGitMerge(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.PathValue("id"))
	var req groupMergeRequest
	if !s.readBody(w, r, &req) {
		return
	}
	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(req.SourceTaskID)
	}
	if taskID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "task_id is required")
		return
	}
	ctx := r.Context()
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if task.GroupID != groupID {
		writeError(w, http.StatusNotFound, "not_found", "task does not belong to this group")
		return
	}
	lock := s.groupMergeLock(groupID)
	lock.Lock()
	defer lock.Unlock()
	existing, err := s.store.ListMergeTasksByGroup(ctx, groupID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	for i := range existing {
		if mergeTaskActive(existing[i].Status) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":            false,
				"error":         map[string]string{"code": "merge_in_progress", "message": "group already has an active merge task"},
				"merge_task_id": existing[i].MergeTaskID,
				"status":        existing[i].Status,
			})
			return
		}
	}
	repoID := managedRepoID(req.ProjectID, groupID)
	taskBranchRef := normalizeBranchRef(mgit.TaskBranchRef(groupID, taskID))
	baseBranchRef := normalizeBranchRef(req.BaseBranch)
	if baseBranchRef == "" {
		baseBranchRef = normalizeBranchRef(mgit.GroupBaseRef(groupID))
	}
	taskBaseCommit := strings.TrimSpace(task.EffectiveBaseCommit)
	if taskBaseCommit == "" {
		taskBaseCommit = strings.TrimSpace(group.BaseCommit)
	}
	headCommit := ""
	if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, taskBranchRef); tipErr == nil {
		headCommit = tip
	}
	if headCommit == "" {
		headCommit = strings.TrimSpace(task.MergeCommit)
	}
	if headCommit == "" {
		headCommit = taskBaseCommit
	}
	expectedBaseTip := strings.TrimSpace(req.ExpectedBaseTip)
	if expectedBaseTip == "" {
		if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, baseBranchRef); tipErr == nil {
			expectedBaseTip = tip
		}
	}
	if expectedBaseTip == "" {
		expectedBaseTip = taskBaseCommit
	}
	requirementSummary := strings.TrimSpace(req.RequirementSummary)
	if requirementSummary == "" {
		parts := make([]string, 0, 6)
		for _, part := range []string{group.Title, group.Purpose, group.Goal, task.Title, task.Purpose, task.Goal, task.Notes} {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		requirementSummary = strings.Join(parts, "\n")
	}
	changeSummary := strings.TrimSpace(req.ChangeSummary)
	if changeSummary == "" {
		if stat, statErr := s.mgitStore.DiffStat(ctx, repoID, baseBranchRef, taskBranchRef); statErr == nil && strings.TrimSpace(stat) != "" {
			changeSummary = stat
		}
	}
	if changeSummary == "" {
		changeSummary = strings.TrimSpace(task.Notes)
	}
	executorID := strings.TrimSpace(req.ExecutorID)
	if executorID == "" {
		executorID = strings.TrimSpace(task.TargetExecutor)
	}
	if executorID == "" {
		executorID = strings.TrimSpace(task.Executor)
	}
	folderName := strings.TrimSpace(req.FolderName)
	if folderName == "" {
		folderName = filepath.Base(strings.TrimSpace(group.RepoPath))
	}
	mergeTaskID, err := randomID("mt_")
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	now := model.Now()
	mergeTask := db.MergeTask{
		MergeTaskID:        mergeTaskID,
		SourceTaskID:       taskID,
		GroupID:            groupID,
		ProjectID:          repoID,
		FolderName:         folderName,
		WorkspaceID:        strings.TrimSpace(req.WorkspaceID),
		SourceTaskBranch:   taskBranchRef,
		TargetBaseBranch:   baseBranchRef,
		TaskBaseCommit:     taskBaseCommit,
		ExpectedBaseTip:    expectedBaseTip,
		HeadCommit:         headCommit,
		RequirementSummary: requirementSummary,
		ChangeSummary:      changeSummary,
		ExecutorID:         executorID,
		Status:             "queued",
		ConflictFilesJSON:  "[]",
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := s.store.CreateMergeTask(ctx, mergeTask); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	grant, err := s.authSvc.IssueMergeGrant(ctx, mergeTaskID)
	if err != nil {
		_ = s.updateMergeTaskStatus(ctx, mergeTaskID, "failed", "issue merge grant: "+err.Error())
		s.writeClusterErr(w, err)
		return
	}
	_ = s.appendClusterEvent(ctx, groupID, taskID, "merge_task_created", map[string]any{
		"merge_task_id":      mergeTaskID,
		"source_task_id":     taskID,
		"source_task_branch": taskBranchRef,
		"target_base_branch": baseBranchRef,
		"executor_id":        executorID,
	}, "architect")
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":             true,
		"accepted":       true,
		"merge_task_id":  mergeTaskID,
		"group_id":       groupID,
		"source_task_id": taskID,
		"status":         "queued",
		"merge_task":     mergeTask,
		"merge_grant":    grant,
		"expires_hint":   "merge_grant is one-time scoped; re-fetch context to refresh before pushing",
	})
}

// handleMergeTaskContext 返回执行器智能体所需的完整合并上下文与一次性 merge_grant。
func (s *Server) handleMergeTaskContext(w http.ResponseWriter, r *http.Request) {
	_, node, err := s.authenticateNodeRequest(r)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if node.Role != RoleExecutor {
		writeError(w, http.StatusForbidden, "forbidden", "merge context is only available to executor identities")
		return
	}
	mergeTaskID := strings.TrimSpace(r.PathValue("mergeTaskID"))
	ctx := r.Context()
	mergeTask, err := s.store.GetMergeTask(ctx, mergeTaskID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if mergeTaskClosed(mergeTask.Status) {
		writeError(w, http.StatusConflict, "merge_task_closed", "merge task is already "+mergeTask.Status)
		return
	}
	repoID := managedRepoID(mergeTask.ProjectID, mergeTask.GroupID)
	currentBaseTip := strings.TrimSpace(mergeTask.ExpectedBaseTip)
	if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, mergeTask.TargetBaseBranch); tipErr == nil {
		currentBaseTip = tip
	}
	currentHeadTip := strings.TrimSpace(mergeTask.HeadCommit)
	if tip, tipErr := s.mgitStore.BranchTip(ctx, repoID, mergeTask.SourceTaskBranch); tipErr == nil {
		currentHeadTip = tip
	}
	grant, err := s.authSvc.IssueMergeGrant(ctx, mergeTaskID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	previousStatus := mergeTask.Status
	if previousStatus == "queued" {
		_ = s.updateMergeTaskStatus(ctx, mergeTaskID, "dispatched", "")
		_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_dispatched", map[string]any{
			"merge_task_id": mergeTaskID,
			"status":        "dispatched",
		}, "executor")
		s.publishNewEvents(ctx)
	}
	gitURLPath := "/git/" + repoID + ".git"
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"merge_task":          mergeTask,
		"merge_task_id":       mergeTaskID,
		"group_id":            mergeTask.GroupID,
		"source_task_id":      mergeTask.SourceTaskID,
		"repo_id":             repoID,
		"folder_name":         mergeTask.FolderName,
		"workspace_id":        mergeTask.WorkspaceID,
		"project_id":          mergeTask.ProjectID,
		"source_task_branch":  mergeTask.SourceTaskBranch,
		"target_base_branch":  mergeTask.TargetBaseBranch,
		"task_base_commit":    mergeTask.TaskBaseCommit,
		"expected_base_tip":   mergeTask.ExpectedBaseTip,
		"current_base_tip":    currentBaseTip,
		"head_commit":         mergeTask.HeadCommit,
		"current_head_tip":    currentHeadTip,
		"requirement_summary": mergeTask.RequirementSummary,
		"change_summary":      mergeTask.ChangeSummary,
		"executor_id":         mergeTask.ExecutorID,
		"merge_grant":         grant,
		"git_url_path":        gitURLPath,
		"push_headers": map[string]string{
			mergeGrantHeader: grant,
			mergeTaskHeader:  mergeTaskID,
		},
		"status": "dispatched",
	})
}

// mergeReportRequest 是执行器回报合并结果的请求体。
type mergeReportRequest struct {
	Status        string   `json:"status"`
	MergeCommit   string   `json:"merge_commit"`
	Commit        string   `json:"commit"`
	MergeGrant    string   `json:"merge_grant"`
	ConflictFiles []string `json:"conflict_files"`
	Error         string   `json:"error"`
	Message       string   `json:"message"`
}

// handleMergeTaskReport 消费 merge_grant、校验合并血缘并推进任务/合并任务状态。
func (s *Server) handleMergeTaskReport(w http.ResponseWriter, r *http.Request) {
	_, node, err := s.authenticateNodeRequest(r)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if node.Role != RoleExecutor {
		writeError(w, http.StatusForbidden, "forbidden", "merge report is only available to executor identities")
		return
	}
	mergeTaskID := strings.TrimSpace(r.PathValue("mergeTaskID"))
	var req mergeReportRequest
	if !s.readBody(w, r, &req) {
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	switch status {
	case "merged", "conflict", "failed":
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "status must be merged, conflict or failed")
		return
	}
	mergeCommit := strings.TrimSpace(req.MergeCommit)
	if mergeCommit == "" {
		mergeCommit = strings.TrimSpace(req.Commit)
	}
	if status == "merged" && mergeCommit == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "merge_commit is required when status=merged")
		return
	}
	ctx := r.Context()
	mergeTask, err := s.store.GetMergeTask(ctx, mergeTaskID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if mergeTaskClosed(mergeTask.Status) {
		writeError(w, http.StatusConflict, "merge_task_closed", "merge task is already "+mergeTask.Status)
		return
	}
	grant := strings.TrimSpace(req.MergeGrant)
	if grant == "" {
		grant = strings.TrimSpace(r.Header.Get(mergeGrantHeader))
	}
	if grant == "" {
		grant = strings.TrimSpace(r.URL.Query().Get("merge_grant"))
	}
	consumed, err := s.authSvc.ConsumeMergeGrant(ctx, mergeTaskID, grant)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if !consumed {
		// 合并推送路径上的 Go hook 已按任务契约消费过同一授权时，允许完成回报；
		// 其余情况一律视为无效或重放。
		hookConsumed := mergeTask.MergeGrantHash == "" && mergeTask.Status == "pushing"
		if !hookConsumed {
			writeError(w, http.StatusConflict, "invalid_merge_grant", "merge grant is missing, invalid or already consumed")
			return
		}
	}
	switch status {
	case "merged":
		repoID := managedRepoID(mergeTask.ProjectID, mergeTask.GroupID)
		reason := s.validateMergeLineage(ctx, repoID, mergeTask, mergeCommit)
		if reason != "" {
			_ = s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "failed", "", "[]", reason)
			_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_failed", map[string]any{
				"merge_task_id": mergeTaskID,
				"error":         reason,
			}, "executor")
			s.publishNewEvents(ctx)
			writeError(w, http.StatusConflict, "merge_lineage_invalid", reason)
			return
		}
		task, taskErr := s.engine.GetTask(ctx, mergeTask.SourceTaskID)
		if taskErr != nil {
			s.writeErr(w, taskErr)
			return
		}
		taskStatus := string(task.Status)
		if task.Status == model.StatusDone {
			if strings.TrimSpace(task.MergeCommit) != mergeCommit {
				writeError(w, http.StatusConflict, "task_already_done", "source task is already done with a different merge commit")
				return
			}
		} else {
			completed, _, _, _, completeErr := s.engine.CompleteTask(ctx, task.TaskID, mergeCommit)
			if completeErr != nil {
				_ = s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "failed", "", "[]", completeErr.Error())
				_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_failed", map[string]any{
					"merge_task_id": mergeTaskID,
					"error":         completeErr.Error(),
				}, "executor")
				s.publishNewEvents(ctx)
				s.writeErr(w, completeErr)
				return
			}
			taskStatus = string(completed.Status)
		}
		if err := s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "merged", mergeCommit, "[]", ""); err != nil {
			s.writeClusterErr(w, err)
			return
		}
		_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_merged", map[string]any{
			"merge_task_id": mergeTaskID,
			"merge_commit":  mergeCommit,
			"status":        "merged",
		}, "executor")
		s.publishNewEvents(ctx)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"merge_task_id":  mergeTaskID,
			"source_task_id": mergeTask.SourceTaskID,
			"status":         "merged",
			"merge_commit":   mergeCommit,
			"task_status":    taskStatus,
		})
	case "conflict":
		files := req.ConflictFiles
		if files == nil {
			files = []string{}
		}
		raw, err := json.Marshal(files)
		if err != nil {
			s.writeClusterErr(w, err)
			return
		}
		message := strings.TrimSpace(req.Error)
		if message == "" {
			message = strings.TrimSpace(req.Message)
		}
		if message == "" {
			message = "merge conflict reported"
		}
		if err := s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "conflict", "", string(raw), message); err != nil {
			s.writeClusterErr(w, err)
			return
		}
		_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_conflict", map[string]any{
			"merge_task_id":  mergeTaskID,
			"conflict_files": files,
			"error":          message,
		}, "executor")
		s.publishNewEvents(ctx)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"merge_task_id":  mergeTaskID,
			"source_task_id": mergeTask.SourceTaskID,
			"status":         "conflict",
			"conflict_files": files,
		})
	case "failed":
		message := strings.TrimSpace(req.Error)
		if message == "" {
			message = strings.TrimSpace(req.Message)
		}
		if message == "" {
			message = "merge failed"
		}
		if err := s.store.UpdateMergeTaskResult(ctx, mergeTaskID, "failed", "", "[]", message); err != nil {
			s.writeClusterErr(w, err)
			return
		}
		_ = s.appendClusterEvent(ctx, mergeTask.GroupID, mergeTask.SourceTaskID, "merge_task_failed", map[string]any{
			"merge_task_id": mergeTaskID,
			"error":         message,
		}, "executor")
		s.publishNewEvents(ctx)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"merge_task_id":  mergeTaskID,
			"source_task_id": mergeTask.SourceTaskID,
			"status":         "failed",
			"error":          message,
		})
	}
}

// validateMergeLineage 校验合并提交存在且同时包含任务启动基线与任务头提交。
func (s *Server) validateMergeLineage(ctx context.Context, repoID string, mergeTask db.MergeTask, mergeCommit string) string {
	if repoID == "" {
		return "merge task has no managed repository id"
	}
	exists, err := s.mgitStore.CommitExists(ctx, repoID, mergeCommit)
	if err != nil {
		return "check merge commit: " + err.Error()
	}
	if !exists {
		return "merge commit " + mergeCommit + " does not exist in managed repository " + repoID
	}
	baseTip := strings.TrimSpace(mergeTask.ExpectedBaseTip)
	if baseTip == "" {
		baseTip = strings.TrimSpace(mergeTask.TaskBaseCommit)
	}
	headTip := strings.TrimSpace(mergeTask.HeadCommit)
	if headTip == "" {
		if tip, err := s.mgitStore.BranchTip(ctx, repoID, mergeTask.SourceTaskBranch); err == nil {
			headTip = tip
		}
	}
	if baseTip == "" || headTip == "" {
		return "merge task is missing base or head lineage"
	}
	baseOK, err := s.mgitStore.IsAncestor(ctx, repoID, baseTip, mergeCommit)
	if err != nil {
		return "check base lineage: " + err.Error()
	}
	if !baseOK {
		return "merge commit " + mergeCommit + " does not descend from base tip " + baseTip
	}
	headOK, err := s.mgitStore.IsAncestor(ctx, repoID, headTip, mergeCommit)
	if err != nil {
		return "check head lineage: " + err.Error()
	}
	if !headOK {
		return "merge commit " + mergeCommit + " does not contain task head " + headTip
	}
	return ""
}

// handleDeleteTaskBranch 删除 Managed Git 中已留档的任务分支 ref。
func (s *Server) handleDeleteTaskBranch(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.PathValue("id"))
	taskID := strings.TrimSpace(r.PathValue("taskID"))
	if groupID == "" || taskID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "group_id and task_id are required")
		return
	}
	ctx := r.Context()
	if _, err := s.engine.GetGroup(ctx, groupID); err != nil {
		s.writeErr(w, err)
		return
	}
	query := r.URL.Query()
	repoID := managedRepoID(query.Get("project_id"), groupID)
	if raw := strings.TrimSpace(query.Get("repo_id")); raw != "" {
		repoID = raw
	}
	ref := mgit.TaskBranchRef(groupID, taskID)
	if err := s.mgitStore.DeleteBranchRef(ctx, repoID, ref); err != nil {
		switch {
		case errors.Is(err, mgit.ErrRepoNotFound):
			writeError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, mgit.ErrRefNotAllowed), errors.Is(err, mgit.ErrInvalidRef), errors.Is(err, mgit.ErrInvalidRepoID):
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		default:
			s.logger.Printf("delete managed branch %s/%s: %v", repoID, ref, err)
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		}
		return
	}
	_ = s.appendClusterEvent(ctx, groupID, taskID, "task_branch_deleted", map[string]any{
		"repo_id":  repoID,
		"task_id":  taskID,
		"ref":      ref,
		"archived": true,
	}, "architect")
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"group_id": groupID,
		"task_id":  taskID,
		"repo_id":  repoID,
		"ref":      ref,
		"deleted":  true,
	})
}
