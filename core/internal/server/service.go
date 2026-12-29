package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/gitwt"
	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/notify"
)

// leaseTTL 是开窗租约的有效期：同一实例可无限续租，异实例在该窗口内只会被拒一次。
const leaseTTL = 30 * time.Minute

// 主仓任务目录下的两份真值文件：架构师与执行端必须读写同一份。
const (
	taskFileName           = "TASK.md"
	deliveryReportFileName = "delivery_report.md"
)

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

// resolveIsolationMode 解析组级隔离模式：显式请求 > 仓库 .taskhub.yml > worktree 默认。
func resolveIsolationMode(repoPath, requested string) string {
	if mode := strings.TrimSpace(requested); mode != "" {
		return mode
	}
	if strings.TrimSpace(repoPath) != "" {
		if cfg, err := gitwt.LoadRepoConfig(repoPath); err == nil && cfg != nil {
			if mode := strings.TrimSpace(cfg.IsolationMode); mode != "" {
				return mode
			}
		}
	}
	return model.IsolationWorktree
}

// groupIsolationMode 返回任务组实际生效的隔离模式（组字段优先，其次仓库配置）。
func (s *Server) groupIsolationMode(group *model.Group) string {
	if group == nil {
		return model.IsolationWorktree
	}
	return resolveIsolationMode(group.RepoPath, group.IsolationMode)
}

// ensureTaskWorktree 确保任务 worktree 存在并已登记，返回最新任务快照。
//
// 幂等：磁盘上已有合法 worktree 时直接复用，绝不重复建树或覆盖执行器成果。
func (s *Server) ensureTaskWorktree(ctx context.Context, taskID string) (*model.Task, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		return nil, err
	}
	// isolation_mode=none：不做 Git 隔离，直接以主仓目录作为工作目录。
	if s.groupIsolationMode(group) == model.IsolationNone {
		if task.WorktreePath != group.RepoPath || strings.TrimSpace(task.WorktreePath) == "" {
			if err := s.engine.SetTaskWorktreeWithBase(ctx, task.TaskID, task.BranchName, group.RepoPath, strings.TrimSpace(group.BaseCommit)); err != nil {
				return nil, err
			}
			s.publishNewEvents(ctx)
		}
		return s.engine.GetTask(ctx, taskID)
	}
	if task.WorktreePath != "" {
		if info, statErr := os.Stat(task.WorktreePath); statErr == nil && info.IsDir() {
			return task, nil
		}
	}
	wtPath := s.worktreeDir(group.RepoPath, task.TaskID)
	branch := s.taskBranch(group, task.TaskID)
	if err := s.git.CreateWorktree(ctx, group.RepoPath, group.IntegrationBranch, branch, wtPath); err != nil {
		return nil, err
	}
	// 兜底建树（执行器直接 claim 尚未派发的任务）同样要落链式基线：
	// 否则 launchPayload 与 report 只能一直回退到组 Base Commit，失去可回溯性。
	headSHA, headErr := s.git.EnsureIntegrationBranch(ctx, group.RepoPath, group.IntegrationBranch, group.BaseCommit)
	if headErr != nil {
		s.logger.Printf("resolve integration head for %s: %v", task.TaskID, headErr)
	}
	if err := s.engine.SetTaskWorktreeWithBase(ctx, task.TaskID, branch, wtPath, headSHA); err != nil {
		return nil, err
	}
	s.publishNewEvents(ctx)
	return s.engine.GetTask(ctx, taskID)
}

// ensureDispatchedWorktree 是门控派发与 auto 自动派发共用的建树路径。
//
// 顺序不可交换：先取集成枝当前 HEAD，再建树，再把该 HEAD 记为任务的
// effective_base_commit 并追加 task_dispatched 事件——执行端从哪一版开工必须可回溯。
func (s *Server) ensureDispatchedWorktree(ctx context.Context, group *model.Group, taskID string) (*model.Task, string, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return nil, "", err
	}
	// isolation_mode=none：跳过集成枝与 worktree 创建，直接登记主仓目录为基线。
	if s.groupIsolationMode(group) == model.IsolationNone {
		base := strings.TrimSpace(group.BaseCommit)
		if task.WorktreePath != group.RepoPath || strings.TrimSpace(task.WorktreePath) == "" {
			if err := s.engine.SetTaskWorktreeWithBase(ctx, taskID, task.BranchName, group.RepoPath, base); err != nil {
				return nil, "", err
			}
		}
		dispatched, _, err := s.engine.MarkTaskDispatched(ctx, taskID, base)
		if err != nil {
			return nil, "", err
		}
		s.publishNewEvents(ctx)
		return dispatched, base, nil
	}
	headSHA, err := s.git.EnsureIntegrationBranch(ctx, group.RepoPath, group.IntegrationBranch, group.BaseCommit)
	if err != nil {
		return nil, "", err
	}
	wtPath := firstNonEmpty(task.WorktreePath, s.worktreeDir(group.RepoPath, task.TaskID))
	branch := firstNonEmpty(task.BranchName, s.taskBranch(group, task.TaskID))
	if err := s.git.CreateWorktree(ctx, group.RepoPath, group.IntegrationBranch, branch, wtPath); err != nil {
		return nil, "", err
	}
	if err := s.engine.SetTaskWorktreeWithBase(ctx, taskID, branch, wtPath, headSHA); err != nil {
		return nil, "", err
	}
	dispatched, _, err := s.engine.MarkTaskDispatched(ctx, taskID, headSHA)
	if err != nil {
		return nil, "", err
	}
	s.publishNewEvents(ctx)
	return dispatched, headSHA, nil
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

// repoTaskFilePath 拼出主仓任务目录内某个真值文件的绝对路径。
//
// 路径必须落在主仓而不是 worktree：worktree 合并后会被清理，
// 真值文件若只存在那里，架构师就再也读不到执行端的报告。
func repoTaskFilePath(group *model.Group, task *model.Task, name string) string {
	if group == nil || task == nil {
		return ""
	}
	dir := strings.TrimSpace(task.TaskDir)
	if dir == "" {
		return ""
	}
	if filepath.IsAbs(dir) {
		return filepath.Join(dir, name)
	}
	if strings.TrimSpace(group.RepoPath) == "" {
		return ""
	}
	return filepath.Join(group.RepoPath, dir, name)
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

// validateGitIdentityForExecution 在启动/派发前把 Git 提交身份校验提到最前面：
//   - isolation_mode=none（非 Git 目录）直接跳过；
//   - 显式提供临时 git_user_name + git_user_email 直接放行；
//   - 若目标执行器已上报 git_identity 且明确 configured=false，立刻返回 ErrMissingGitIdentity，
//     面向未来远端执行器提前阻断无身份施工；
//   - 若目标主仓是本机真实 Git 仓库，校验当前控制面/仓库是否存在合法提交身份（或由执行器上报了合法身份）。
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
	var execReported *model.ExecutorGitIdentity
	if execID != "" && s.executors != nil {
		if rec, err := s.executors.Get(ctx, execID); err == nil && rec != nil && rec.GitIdentity != nil {
			execReported = rec.GitIdentity
			if !rec.GitIdentity.Configured {
				return gitwt.GitIdentity{}, fmt.Errorf(
					"%w: executor %q reports no git user.name/user.email configured on its host; run `git config --global user.name \"<Your Name>\" && git config --global user.email \"<you@example.com>\"` on the executor host or pass temporary --git-user-name / --git-user-email",
					gitwt.ErrMissingGitIdentity, execID,
				)
			}
		}
	}
	if strings.TrimSpace(group.RepoPath) != "" && gitwt.IsGitRepository(ctx, group.RepoPath) {
		resolved, _, err := gitwt.ResolveGitIdentity(ctx, group.RepoPath, effectiveOverride)
		if err != nil {
			if execReported != nil && execReported.Configured && strings.TrimSpace(execReported.Name) != "" && strings.TrimSpace(execReported.Email) != "" {
				return gitwt.GitIdentity{
					Name:   strings.TrimSpace(execReported.Name),
					Email:  strings.TrimSpace(execReported.Email),
					Source: "executor",
				}, nil
			}
			return gitwt.GitIdentity{}, err
		}
		return resolved, nil
	}
	if execReported != nil && execReported.Configured {
		return gitwt.GitIdentity{
			Name:   strings.TrimSpace(execReported.Name),
			Email:  strings.TrimSpace(execReported.Email),
			Source: "executor",
		}, nil
	}
	return gitwt.GitIdentity{}, nil
}

// launchPayload 生成 launch_session 的 JSON 载荷（补推与实时推送共用同一份形状）。
//
// effective_base_commit 与两条主仓路径是 v1.1 的硬约束：执行端必须能直接读到
// 「从哪一版开工」以及主仓里那份唯一的 TASK.md / delivery_report.md 真值文件。
func (s *Server) launchPayload(group *model.Group, task *model.Task) ([]byte, error) {
	payload := map[string]any{
		"task_id":                 task.TaskID,
		"group_id":                task.GroupID,
		"title":                   firstNonEmpty(task.Title, task.TaskID),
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
		"task_md_path":            repoTaskFilePath(group, task, taskFileName),
		"delivery_report_path":    repoTaskFilePath(group, task, deliveryReportFileName),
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

// launchPrompt 是托管会话的开场指令：先认领，再只读规划送审，未获批前不得动代码。
func (s *Server) launchPrompt(task *model.Task, group *model.Group) string {
	gitHint := "Git 提交身份约定：验证通过后请在隔离 worktree 分支内使用你本机/全局配置的真实 Git 身份（`user.name` / `user.email`）提交代码，严禁使用虚构假身份；若未配置请立即通过 `taskhub ask` 向架构师说明。"
	if ov := s.groupGitOverride(group.GroupID); ov.Valid() {
		gitHint = fmt.Sprintf("Git 提交身份约定（本次临时指定）：验证通过后请在隔离 worktree 分支内使用 `git -c user.name=%q -c user.email=%q commit ...` 提交代码（不修改全局 git 配置）。", ov.Name, ov.Email)
	}
	return fmt.Sprintf("你是 TaskHub 托管的执行器会话，负责任务 %s（组 %s｜%s）。\n\n"+
		"作业面：\n"+
		"- 锚定主工作区 repo_path: %s（本会话归属主工作区以共用项目记忆，但业务代码严禁改动主仓工作树）\n"+
		"- Effective Base Commit: %s（以此为当前任务真实基线）\n"+
		"- 隔离代码目录 worktree_path: %s（所有代码改动与测试均必须在此目录内执行）\n"+
		"- 主仓 TASK.md: %s\n"+
		"- 主仓 delivery_report.md: %s\n\n"+
		"请先加载 taskhub skill，然后依次执行：\n"+
		"1. `taskhub claim %s --executor <你的名字> --session <本会话ID>`\n"+
		"2. 只读规划：确认改动文件清单、构建/测试命令与回滚方式\n"+
		"3. `taskhub submit-plan %s --files <csv> --commands <csv> --summary <摘要> --rollback <回滚方式>`\n"+
		"4. `taskhub watch %s --since-seq <seq>` 等待 Architect 裁决\n\n"+
		"未拿到 status=approved 与一次性 approval_id 之前，绝不修改任何文件。\n\n"+
		"%s\n\n"+
		"交付报告约定：完成时以及此后的每次调整，都必须就地更新主仓 %s"+
		"（不要只写 worktree 内的副本，架构师与执行端共用这一份真值文件）。",
		task.TaskID, group.GroupID, firstNonEmpty(group.Title, "-"),
		group.RepoPath,
		effectiveBaseCommit(group, task), task.WorktreePath,
		repoTaskFilePath(group, task, taskFileName),
		repoTaskFilePath(group, task, deliveryReportFileName),
		task.TaskID, task.TaskID, task.TaskID,
		gitHint,
		repoTaskFilePath(group, task, deliveryReportFileName))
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

// exportIndex 把数据库真值导出成 <repo>/.tasks/INDEX.md，原子替换避免半截账本。
func (s *Server) exportIndex(ctx context.Context, repoPath string) error {
	markdown, err := s.engine.ExportIndexMarkdown(ctx, repoPath)
	if err != nil {
		return err
	}
	dir := filepath.Join(repoPath, ".tasks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("server: create %q: %w", dir, err)
	}
	path := filepath.Join(dir, "INDEX.md")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(markdown), 0o644); err != nil {
		return fmt.Errorf("server: write %q: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("server: replace %q: %w", path, err)
	}
	return nil
}

// mergeTask 提交任务 worktree 的改动并合入集成枝。
func (s *Server) mergeTask(ctx context.Context, group *model.Group, task *model.Task, override gitwt.GitIdentity) (*gitwt.MergeResult, error) {
	if strings.TrimSpace(task.WorktreePath) == "" {
		return nil, fmt.Errorf("server: task %s has no worktree to merge", task.TaskID)
	}
	effOverride := override
	if !effOverride.Valid() {
		effOverride = s.groupGitOverride(group.GroupID)
	}
	message := fmt.Sprintf("feat(%s): %s", task.GroupID, firstNonEmpty(task.Title, task.TaskID))
	return s.git.CommitAndMergeWithIdentity(ctx, group.RepoPath, group.IntegrationBranch, s.taskBranch(group, task.TaskID), task.WorktreePath, message, effOverride)
}

// writePatchFile 为合并冲突写 PATCH.md，返回仓库相对路径供 RequestRework 记录。
func (s *Server) writePatchFile(group *model.Group, task *model.Task, conflictFiles []string, summary string) (string, error) {
	if strings.TrimSpace(task.TaskDir) == "" {
		return "", nil
	}
	dir := filepath.Join(group.RepoPath, task.TaskDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("server: create task dir %q: %w", dir, err)
	}
	var b strings.Builder
	b.WriteString("# PATCH — " + task.TaskID + "\n\n")
	b.WriteString("- Group ID: " + group.GroupID + "\n")
	b.WriteString("- Task ID: " + task.TaskID + "\n")
	b.WriteString("- Base Commit: " + group.BaseCommit + "\n")
	b.WriteString("- 集成枝: " + group.IntegrationBranch + "\n")
	b.WriteString("- 生成时间: " + model.Now() + "\n\n")
	b.WriteString("## 合并冲突\n\n")
	b.WriteString("approve-delivery 合并进集成枝时发生冲突，已自动 `git merge --abort`。" +
		"集成枝未被污染，任务 worktree 与分支完整保留。\n\n")
	b.WriteString("冲突文件：\n")
	files := append([]string{}, conflictFiles...)
	sort.Strings(files)
	for _, file := range files {
		b.WriteString("- `" + file + "`\n")
	}
	b.WriteString("\n## 审核摘要\n\n" + strings.TrimSpace(firstNonEmpty(summary, "-")) + "\n\n")
	b.WriteString("## 返工要求\n\n基于最新集成枝解决冲突后重新 `submit-verify`。\n")
	path := filepath.Join(dir, "PATCH.md")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return "", fmt.Errorf("server: write %q: %w", path, err)
	}
	return filepath.Join(task.TaskDir, "PATCH.md"), nil
}

// deliveryResult 是 approve-delivery 的响应载荷。
type deliveryResult struct {
	TaskID        string   `json:"task_id"`
	Status        string   `json:"status"`
	Commit        string   `json:"commit,omitempty"`
	Conflict      bool     `json:"conflict"`
	ConflictFiles []string `json:"conflict_files,omitempty"`
	PatchPath     string   `json:"patch_path,omitempty"`
	Unlocked      []string `json:"unlocked,omitempty"`
	// AwaitingDispatch 是 gated 模式下「已 ready 但等架构师显式派发」的下游任务，
	// 与 Unlocked 分开列出，避免调用方把「已解锁」误当「已开窗」。
	AwaitingDispatch []string `json:"awaiting_dispatch,omitempty"`
	DispatchMode     string   `json:"dispatch_mode,omitempty"`
	GroupDone        bool     `json:"group_done"`
	Warnings         []string `json:"warnings,omitempty"`
	Seq              int64    `json:"seq"`
}

// approveDelivery 编排终验通过与合并：BeginMerge → CommitAndMerge → 冲突返工 / 干净完成。
func (s *Server) approveDelivery(ctx context.Context, taskID, summary string) (*deliveryResult, error) {
	return s.approveDeliveryWithIdentity(ctx, taskID, summary, gitwt.GitIdentity{})
}

// approveDeliveryWithIdentity 支持在终验合入时传入临时 Git 提交身份（未配置全局身份时使用）。
func (s *Server) approveDeliveryWithIdentity(ctx context.Context, taskID, summary string, override gitwt.GitIdentity) (*deliveryResult, error) {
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

	merge, mergeErr := s.mergeTask(ctx, group, task, override)
	if mergeErr != nil {
		// 合并过程本身失败（非冲突）：安全退回 pending_verify，绝不把任务留在 merging 半态。
		if _, _, revertErr := s.engine.RevertMergeToPendingVerify(ctx, taskID, mergeErr.Error()); revertErr != nil {
			s.logger.Printf("revert merge for %s: %v", taskID, revertErr)
		}
		s.publishNewEvents(ctx)
		return nil, mergeErr
	}
	if merge.Conflict {
		patchPath, patchErr := s.writePatchFile(group, task, merge.ConflictFiles, summary)
		if patchErr != nil {
			s.logger.Printf("write PATCH.md for %s: %v", taskID, patchErr)
		}
		reason := "merge conflict into " + group.IntegrationBranch
		if len(merge.ConflictFiles) > 0 {
			reason += ": " + strings.Join(merge.ConflictFiles, ", ")
		}
		updated, seq, reworkErr := s.engine.RequestRework(ctx, taskID, patchPath, reason)
		if reworkErr != nil {
			return nil, reworkErr
		}
		s.publishNewEvents(ctx)
		s.notifyEvent(ctx, notify.EventMergeConflict, group.GroupID, taskID, "合并冲突退回返工", reason)
		return &deliveryResult{
			TaskID:        taskID,
			Status:        string(updated.Status),
			Conflict:      true,
			ConflictFiles: merge.ConflictFiles,
			PatchPath:     patchPath,
			Seq:           seq,
		}, nil
	}

	completed, unlocked, groupDone, seq, completeErr := s.engine.CompleteTask(ctx, taskID, merge.CommitSHA)
	if completeErr != nil {
		return nil, completeErr
	}
	s.publishNewEvents(ctx)

	result := &deliveryResult{
		TaskID:    taskID,
		Status:    string(completed.Status),
		Commit:    merge.CommitSHA,
		GroupDone: groupDone,
		Seq:       seq,
	}
	// 逐一解锁下游并动态开窗：任一子树失败只降级为 warning，不推翻已完成的合并与完成态。
	for _, downstream := range unlocked {
		result.Unlocked = append(result.Unlocked, downstream.TaskID)
	}
	// 派发模式决定下游是否自动开窗：gated（默认）只把任务留在 ready 等架构师显式
	// dispatch，绝不建 worktree、绝不广播 launch_session，否则「门控」形同虚设。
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
	if err := s.exportIndex(ctx, group.RepoPath); err != nil {
		result.Warnings = append(result.Warnings, ".tasks/INDEX.md: "+err.Error())
	}
	s.notifyManualGateReadyAfterUpstream(ctx, group, taskID)
	s.notifyEvent(ctx, notify.EventTaskDone, group.GroupID, taskID, "任务完成并合入集成枝", firstNonEmpty(summary, task.Title))
	if groupDone {
		s.notifyEvent(ctx, notify.EventGroupDone, group.GroupID, "", "任务组完成", "全部任务已终验并合并进 "+group.IntegrationBranch)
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
