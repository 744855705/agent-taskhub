package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/gitwt"
	"github.com/744855705/agent-taskhub/core/internal/mgit"
	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/notify"
)

// leaseTTL 是开窗租约的有效期：同一实例可无限续租，异实例在该窗口内只会被拒一次。
const leaseTTL = 30 * time.Minute

// leaseEntry 是一次 launch-lease 的持有记录。
type leaseEntry struct {
	instanceID string
	acquiredAt time.Time
}

// leaseStore 是内存中的原子 CAS：防止 Web + Desktop 双端重复开窗。
type leaseStore struct {
	mu      sync.Mutex
	entries map[string]leaseEntry
}

func newLeaseStore() *leaseStore {
	return &leaseStore{entries: make(map[string]leaseEntry)}
}

// acquire 抢占任务租约：同实例幂等续租；异实例在有效期内返回冲突与当前持有者。
func (l *leaseStore) acquire(taskID, instanceID string) (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	entry, ok := l.entries[taskID]
	if ok && entry.instanceID != instanceID && now.Sub(entry.acquiredAt) < leaseTTL {
		return false, entry.instanceID
	}
	l.entries[taskID] = leaseEntry{instanceID: instanceID, acquiredAt: now}
	return true, instanceID
}

// release 主动释放任务租约（任务终态或测试清理）。
func (l *leaseStore) release(taskID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, taskID)
}

// taskBranch 返回任务分支的逻辑名 <integration>/<TaskID>。
//
// gitwt 内部会把嵌套名折叠成 taskhub/G001--G001-T01 再建 ref；建树与合并必须传同一个
// 逻辑名，映射才能落到同一条分支上。
func (s *Server) taskBranch(group *model.Group, taskID string) string {
	return strings.TrimSuffix(group.IntegrationBranch, "/") + "/" + taskID
}

// worktreeDir 返回任务 worktree 的磁盘位置：<repo>/.worktrees/<TaskID>。
func (s *Server) worktreeDir(repoPath, taskID string) string {
	return filepath.Join(repoPath, ".worktrees", taskID)
}

// resolveIsolationMode 解析组级隔离模式（纯控制面配置，绝不读取节点磁盘 .taskhub.yml）。
func resolveIsolationMode(_ string, requested string) string {
	if mode := strings.TrimSpace(requested); mode != "" {
		return mode
	}
	return model.IsolationWorktree
}

// groupIsolationMode 返回任务组实际生效的隔离模式。
func (s *Server) groupIsolationMode(group *model.Group) string {
	if group == nil {
		return model.IsolationWorktree
	}
	return resolveIsolationMode(group.RepoPath, group.IsolationMode)
}

// ensureTaskWorktree 仅在 SQLite 中登记任务的逻辑分支与工作区元数据，绝不在服务端操作节点磁盘。
// 执行器侧收到派发后自行在本地工作区通过 Managed Git 拉取并在 .worktrees/<task_id> 创建隔离工作树。
func (s *Server) ensureTaskWorktree(ctx context.Context, taskID string) (*model.Task, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		return nil, err
	}
	base := strings.TrimSpace(firstNonEmpty(task.EffectiveBaseCommit, group.BaseCommit))
	branch := firstNonEmpty(task.BranchName, s.taskBranch(group, task.TaskID))
	wtPath := firstNonEmpty(task.WorktreePath, filepath.Join(".worktrees", task.TaskID))
	if s.groupIsolationMode(group) == model.IsolationNone {
		wtPath = firstNonEmpty(group.RepoPath, ".")
	}
	if task.BranchName != branch || task.WorktreePath != wtPath || task.EffectiveBaseCommit != base {
		if err := s.engine.SetTaskWorktreeWithBase(ctx, task.TaskID, branch, wtPath, base); err != nil {
			return nil, err
		}
		s.publishNewEvents(ctx)
	}
	return s.engine.GetTask(ctx, taskID)
}

// ensureDispatchedWorktree 在 SQLite 中登记派发基线与逻辑分支，并追加 task_dispatched 事件。
// 服务端不访问节点文件系统；隔离 .worktrees/<task_id> 由执行器智能体在节点本机创建与清理。
func (s *Server) ensureDispatchedWorktree(ctx context.Context, group *model.Group, taskID string) (*model.Task, string, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return nil, "", err
	}
	base := strings.TrimSpace(firstNonEmpty(task.EffectiveBaseCommit, group.BaseCommit))
	branch := firstNonEmpty(task.BranchName, s.taskBranch(group, task.TaskID))
	wtPath := firstNonEmpty(task.WorktreePath, filepath.Join(".worktrees", task.TaskID))
	if s.groupIsolationMode(group) == model.IsolationNone {
		wtPath = firstNonEmpty(group.RepoPath, ".")
	}
	if err := s.engine.SetTaskWorktreeWithBase(ctx, taskID, branch, wtPath, base); err != nil {
		return nil, "", err
	}
	dispatched, _, err := s.engine.MarkTaskDispatched(ctx, taskID, base)
	if err != nil {
		return nil, "", err
	}
	s.publishNewEvents(ctx)
	return dispatched, base, nil
}

// effectiveBaseCommit 返回任务实际开工的基线提交。
//
// 从 v1.0 迁移过来的历史行该列为空串，统一回退组 Base Commit，
// 保证 launchPayload / report 永远给出一个可用基线而不是空值。
func effectiveBaseCommit(group *model.Group, task *model.Task) string {
	if trimmed := strings.TrimSpace(task.EffectiveBaseCommit); trimmed != "" {
		return trimmed
	}
	if group == nil {
		return ""
	}
	return group.BaseCommit
}

// setGroupGitOverride 记录本次任务组显式传入的临时 Git 提交身份（仅内存会话级，不修改全局 git config）。
func (s *Server) setGroupGitOverride(groupID string, id gitwt.GitIdentity) {
	if strings.TrimSpace(groupID) == "" || !id.Valid() {
		return
	}
	id.Name = strings.TrimSpace(id.Name)
	id.Email = strings.TrimSpace(id.Email)
	id.Source = "override"
	s.cfgMu.Lock()
	if s.gitOverrides == nil {
		s.gitOverrides = make(map[string]gitwt.GitIdentity)
	}
	s.gitOverrides[groupID] = id
	s.cfgMu.Unlock()
}

// groupGitOverride 读取任务组已记录的临时 Git 提交身份覆盖。
func (s *Server) groupGitOverride(groupID string) gitwt.GitIdentity {
	if strings.TrimSpace(groupID) == "" {
		return gitwt.GitIdentity{}
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.gitOverrides == nil {
		return gitwt.GitIdentity{}
	}
	return s.gitOverrides[groupID]
}

// validateGitIdentityForExecution 仅依据显式覆盖或执行器节点上报的身份进行预检，绝不访问本机磁盘仓库。
func (s *Server) validateGitIdentityForExecution(ctx context.Context, group *model.Group, executorID string, override gitwt.GitIdentity) (gitwt.GitIdentity, error) {
	if group == nil || s.groupIsolationMode(group) == model.IsolationNone {
		return gitwt.GitIdentity{}, nil
	}
	effectiveOverride := override
	if !effectiveOverride.Valid() {
		effectiveOverride = s.groupGitOverride(group.GroupID)
	}
	if effectiveOverride.Valid() {
		return effectiveOverride, nil
	}
	execID := strings.TrimSpace(executorID)
	if execID != "" && s.executors != nil {
		if rec, err := s.executors.Get(ctx, execID); err == nil && rec != nil && rec.GitIdentity != nil {
			if !rec.GitIdentity.Configured {
				return gitwt.GitIdentity{}, fmt.Errorf(
					"%w: executor %q reports no git user.name/user.email configured on its host; run `git config --global user.name \"<Your Name>\" && git config --global user.email \"<you@example.com>\"` on the executor host or pass temporary --git-user-name / --git-user-email",
					gitwt.ErrMissingGitIdentity, execID,
				)
			}
			return gitwt.GitIdentity{
				Name:   strings.TrimSpace(rec.GitIdentity.Name),
				Email:  strings.TrimSpace(rec.GitIdentity.Email),
				Source: "executor",
			}, nil
		}
	}
	return gitwt.GitIdentity{}, nil
}

// launchPayload 生成 launch_session 的纯 API 载荷（不依赖共享 .tasks/ 文件路径）。
func (s *Server) launchPayload(group *model.Group, task *model.Task) ([]byte, error) {
	repoName := ""
	if strings.TrimSpace(group.RepoPath) != "" {
		repoName = filepath.Base(strings.TrimRight(group.RepoPath, "/\\"))
	}
	payload := map[string]any{
		"task_id":                 task.TaskID,
		"group_id":                task.GroupID,
		"title":                   firstNonEmpty(task.Title, task.TaskID),
		"repo_name":               repoName,
		"repo_path":               group.RepoPath,
		"worktree_path":           task.WorktreePath,
		"branch_name":             task.BranchName,
		"owner_architect":         group.OwnerArchitect,
		"target_executor":         task.TargetExecutor,
		"target_model":            task.TargetModel,
		"target_model_provider":   task.TargetModelProvider,
		"target_reasoning_effort": task.TargetReasoningEffort,
		"seq":                     task.LastSeq,
		"effective_base_commit":   effectiveBaseCommit(group, task),
		"prompt":                  s.launchPrompt(task, group),
	}
	if ov := s.groupGitOverride(group.GroupID); ov.Valid() {
		payload["git_user_name"] = ov.Name
		payload["git_user_email"] = ov.Email
	}
	return json.Marshal(payload)
}

// launchTask 向 launcher 主题广播 launch_session，供桥接插件秒开同级对话。
func (s *Server) launchTask(ctx context.Context, group *model.Group, task *model.Task) {
	raw, err := s.launchPayload(group, task)
	if err != nil {
		s.logger.Printf("encode launch_session for %s: %v", task.TaskID, err)
		return
	}
	s.launcher.RouteLaunch(ctx, task, raw)
}

// launchPrompt 是托管会话的纯 API + Managed Git 开场指令（彻底移除旧版 .tasks/ 文件交互）。
func (s *Server) launchPrompt(task *model.Task, group *model.Group) string {
	repoName := filepath.Base(strings.TrimRight(strings.TrimSpace(group.RepoPath), "/\\"))
	if repoName == "" || repoName == "." {
		repoName = group.GroupID
	}
	gitHint := "Git 提交身份约定：请在隔离 worktree（`.worktrees/" + task.TaskID + "`）中使用你本机真实 Git 身份（`user.name` / `user.email`）提交代码，严禁使用虚构假身份；若未配置请立即通过 `taskhub-agent ask` 向架构师说明。"
	if ov := s.groupGitOverride(group.GroupID); ov.Valid() {
		gitHint = fmt.Sprintf("Git 提交身份约定（本次临时指定）：请在隔离 worktree 中使用 `git -c user.name=%q -c user.email=%q commit ...` 提交代码（不修改全局 git 配置）。", ov.Name, ov.Email)
	}
	return fmt.Sprintf("你是 TaskHub 2.0 托管的执行器会话，负责任务 %s（组 %s｜%s）。\n\n"+
		"任务上下文（纯 API + Managed Git，无共享 .tasks/ 文件）：\n"+
		"- 匹配项目目录名 repo_name: %s\n"+
		"- 目标逻辑分支 branch_name: %s\n"+
		"- Effective Base Commit: %s\n"+
		"- 推荐本地隔离目录: .worktrees/%s（完成后随合并销毁，严禁直接污染主分支）\n\n"+
		"请先加载 taskhub skill，然后通过 `taskhub-agent` 依次执行：\n"+
		"1. `taskhub-agent status %s` 读取完整任务目标、目的与影响面\n"+
		"2. `taskhub-agent claim %s --executor <你的名字> --session <本会话ID>`\n"+
		"3. 只读规划：确认改动文件清单、构建/测试命令与回滚方式\n"+
		"4. `taskhub-agent submit-plan %s --files <csv> --commands <csv> --summary <摘要> --rollback <回滚方式>`\n"+
		"5. `taskhub-agent watch %s --since-seq <seq>` 等待 Architect 裁决\n\n"+
		"未拿到 status=approved 与一次性 approval_id 之前，绝不修改任何代码。\n"+
		"施工完成后，将变更提交并推送到 TaskHub Managed Git（`%s`），然后调用 `taskhub-agent submit-verify %s --summary <交付摘要>` 上报终验。\n\n"+
		"%s",
		task.TaskID, group.GroupID, firstNonEmpty(group.Title, "-"),
		repoName,
		firstNonEmpty(task.BranchName, mgit.TaskBranchRef(group.GroupID, task.TaskID)),
		effectiveBaseCommit(group, task),
		task.TaskID,
		task.TaskID, task.TaskID, task.TaskID, task.TaskID,
		mgit.TaskBranchRef(group.GroupID, task.TaskID),
		task.TaskID,
		gitHint)
}

// notifyEvent 触发一次单向推送；推送失败只记日志，绝不回滚已提交的状态跃迁。
func (s *Server) notifyEvent(ctx context.Context, eventType, groupID, taskID, title, body string) {
	pushCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Printf("notify %s panicked: %v", eventType, recovered)
		}
	}()
	_ = ctx
	s.notifier.Notify(pushCtx, notify.NotificationEvent{
		EventType: eventType,
		GroupID:   groupID,
		TaskID:    taskID,
		Title:     title,
		Body:      body,
	})
}

// deliveryResult 是 approve-delivery 的响应载荷。
type deliveryResult struct {
	TaskID           string   `json:"task_id"`
	Status           string   `json:"status"`
	Commit           string   `json:"commit,omitempty"`
	Conflict         bool     `json:"conflict"`
	ConflictFiles    []string `json:"conflict_files,omitempty"`
	PatchPath        string   `json:"patch_path,omitempty"`
	Unlocked         []string `json:"unlocked,omitempty"`
	AwaitingDispatch []string `json:"awaiting_dispatch,omitempty"`
	DispatchMode     string   `json:"dispatch_mode,omitempty"`
	GroupDone        bool     `json:"group_done"`
	Warnings         []string `json:"warnings,omitempty"`
	Seq              int64    `json:"seq"`
}

// approveDelivery 编排终验通过：纯控制面状态推进，绝不直接操作节点磁盘 Git（合入目标分支由 POST /api/v1/groups/{id}/git/merge 下发给执行器智能体完成）。
func (s *Server) approveDelivery(ctx context.Context, taskID, summary string) (*deliveryResult, error) {
	return s.approveDeliveryWithIdentity(ctx, taskID, summary, gitwt.GitIdentity{})
}

// approveDeliveryWithIdentity 在控制面完成终验并推进任务至 done，同时按需解锁下游任务。
func (s *Server) approveDeliveryWithIdentity(ctx context.Context, taskID, summary string, _ gitwt.GitIdentity) (*deliveryResult, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		return nil, err
	}
	if _, _, err := s.engine.BeginMerge(ctx, taskID); err != nil {
		return nil, err
	}
	s.publishNewEvents(ctx)

	commitSHA := strings.TrimSpace(firstNonEmpty(task.MergeCommit, effectiveBaseCommit(group, task)))
	if s.mgitStore != nil {
		if sha, revErr := s.mgitStore.ResolveRef(ctx, group.GroupID, mgit.TaskBranchRef(group.GroupID, taskID)); revErr == nil && strings.TrimSpace(sha) != "" {
			commitSHA = strings.TrimSpace(sha)
		}
	}

	completed, unlocked, groupDone, seq, completeErr := s.engine.CompleteTask(ctx, taskID, commitSHA)
	if completeErr != nil {
		return nil, completeErr
	}
	s.publishNewEvents(ctx)

	result := &deliveryResult{
		TaskID:    taskID,
		Status:    string(completed.Status),
		Commit:    commitSHA,
		GroupDone: groupDone,
		Seq:       seq,
	}
	for _, downstream := range unlocked {
		result.Unlocked = append(result.Unlocked, downstream.TaskID)
	}
	if group.DispatchMode == model.DispatchAuto {
		result.DispatchMode = model.DispatchAuto
		for _, downstream := range unlocked {
			if rec := s.groupRecoveryBlocked(ctx, group.GroupID); rec != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s: 任务组级恢复器处于 %s 状态，已阻塞自动派发", downstream.TaskID, rec.State))
				continue
			}
			launched, _, dispatchErr := s.ensureDispatchedWorktree(ctx, group, downstream.TaskID)
			if dispatchErr != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", downstream.TaskID, dispatchErr))
				continue
			}
			s.launchTask(ctx, group, launched)
		}
	} else {
		result.DispatchMode = model.DispatchGated
		result.AwaitingDispatch = append(result.AwaitingDispatch, result.Unlocked...)
	}
	s.notifyManualGateReadyAfterUpstream(ctx, group, taskID)
	s.notifyEvent(ctx, notify.EventTaskDone, group.GroupID, taskID, "任务终验通过", firstNonEmpty(summary, task.Title))
	if groupDone {
		s.notifyEvent(ctx, notify.EventGroupDone, group.GroupID, "", "任务组完成", "全部任务已终验通过，可通过 Managed Git 下发合并任务合入目标分支")
		result.Warnings = append(result.Warnings, groupDoneWarning(group))
	}
	return result, nil
}

// consoleURL 返回本地 Web 控制台根地址（便于推送消息附带直达详情页链接）。
func (s *Server) consoleURL() string {
	addr := strings.TrimSpace(s.opts.Addr)
	if addr == "" {
		addr = "127.0.0.1:7420"
	}
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	return "http://" + addr
}

// notifyManualGateCreated 在创建含人工前置闸门的任务/任务组时发送提醒推送（时机 1）。
func (s *Server) notifyManualGateCreated(ctx context.Context, groupID string, held []model.Task) {
	if len(held) == 0 {
		return
	}
	var lines []string
	for _, t := range held {
		line := fmt.Sprintf("- %s：%s", t.TaskID, firstNonEmpty(t.Title, t.TaskID))
		if strings.TrimSpace(t.ManualHoldReason) != "" {
			line += "（原因：" + strings.TrimSpace(t.ManualHoldReason) + "）"
		}
		lines = append(lines, line)
	}
	taskID := ""
	link := s.consoleURL() + "/#/group/" + groupID
	title := fmt.Sprintf("✋ 任务组 %s 含 %d 项人工放行任务", groupID, len(held))
	if len(held) == 1 {
		taskID = held[0].TaskID
		link = s.consoleURL() + "/#/task/" + taskID
		title = fmt.Sprintf("✋ 任务 %s 需要您手动放行", taskID)
	}
	body := "以下任务已设置人工前置闸门，未手动放行前不会自动进入执行：\n" +
		strings.Join(lines, "\n") +
		"\n请在准备好前置条件后前往控制台点击「手动放行」：" + link
	s.notifyEvent(ctx, notify.EventManualGate, groupID, taskID, title, body)
}

// notifyManualGateReadyAfterUpstream 在上游任务完成后，提醒那些「前置已全完成、只差人工放行」的下游任务（时机 2）。
func (s *Server) notifyManualGateReadyAfterUpstream(ctx context.Context, group *model.Group, completedTaskID string) {
	if group == nil {
		return
	}
	tasks, err := s.engine.ListTasks(ctx, group.GroupID, "")
	if err != nil {
		return
	}
	statuses := make(map[string]model.TaskStatus, len(tasks))
	for _, t := range tasks {
		statuses[t.TaskID] = t.Status
	}
	for _, t := range tasks {
		if t.Status != model.StatusBlocked || !t.ManualHold || len(t.DependsOn) == 0 {
			continue
		}
		dependsOnCompleted := false
		allDone := true
		for _, dep := range t.DependsOn {
			if dep == completedTaskID {
				dependsOnCompleted = true
			}
			if statuses[dep] != model.StatusDone {
				allDone = false
			}
		}
		if !dependsOnCompleted || !allDone {
			continue
		}
		reason := firstNonEmpty(strings.TrimSpace(t.ManualHoldReason), "需人工确认后放行")
		body := fmt.Sprintf("任务 %s（%s）的全部前置依赖（%s）已完成，目前仅等待您手动放行。\n卡住原因：%s\n直达详情页：%s/#/task/%s",
			t.TaskID, firstNonEmpty(t.Title, t.TaskID), strings.Join(t.DependsOn, ", "),
			reason, s.consoleURL(), t.TaskID)
		s.notifyEvent(ctx, notify.EventManualGate, group.GroupID, t.TaskID,
			"⏳ 前置已就绪，等待您手动放行", body)
	}
}

// groupDoneWarning 是组完成时给运维的收尾提示（不构成错误，故走 warnings）。
func groupDoneWarning(group *model.Group) string {
	return "group done: 请在主分支执行 `git merge --no-ff " + group.IntegrationBranch + "` 完成人工合入"
}

// firstNonEmpty 返回第一个非空字符串，避免调用处散落 if/else。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
