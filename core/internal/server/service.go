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

// ensureTaskWorktree 确保任务 worktree 存在并已登记，返回最新任务快照。
//
// 幂等：磁盘上已有合法 worktree 时直接复用，绝不重复建树或覆盖执行器成果。
func (s *Server) ensureTaskWorktree(ctx context.Context, taskID string) (*model.Task, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task.WorktreePath != "" {
		if info, statErr := os.Stat(task.WorktreePath); statErr == nil && info.IsDir() {
			return task, nil
		}
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		return nil, err
	}
	wtPath := s.worktreeDir(group.RepoPath, task.TaskID)
	branch := s.taskBranch(group, task.TaskID)
	if err := s.git.CreateWorktree(ctx, group.RepoPath, group.IntegrationBranch, branch, wtPath); err != nil {
		return nil, err
	}
	if err := s.engine.SetTaskWorktree(ctx, task.TaskID, branch, wtPath); err != nil {
		return nil, err
	}
	s.publishNewEvents(ctx)
	return s.engine.GetTask(ctx, taskID)
}

// launchPayload 生成 launch_session 的 JSON 载荷（补推与实时推送共用同一份形状）。
func (s *Server) launchPayload(group *model.Group, task *model.Task) ([]byte, error) {
	return json.Marshal(map[string]any{
		"task_id":       task.TaskID,
		"group_id":      task.GroupID,
		"title":         firstNonEmpty(task.Title, task.TaskID),
		"worktree_path": task.WorktreePath,
		"branch_name":   task.BranchName,
		"seq":           task.LastSeq,
		"prompt":        s.launchPrompt(task, group),
	})
}

// launchTask 向 launcher 主题广播 launch_session，供桥接插件秒开同级对话。
func (s *Server) launchTask(ctx context.Context, group *model.Group, task *model.Task) {
	_ = ctx
	raw, err := s.launchPayload(group, task)
	if err != nil {
		s.logger.Printf("encode launch_session for %s: %v", task.TaskID, err)
		return
	}
	s.hub.publish(eventChannelLauncher, frame{name: "launch_session", data: raw})
}

// launchPrompt 是托管会话的开场指令：先认领，再只读规划送审，未获批前不得动代码。
func (s *Server) launchPrompt(task *model.Task, group *model.Group) string {
	return fmt.Sprintf("你是 TaskHub 托管的执行器会话，负责任务 %s（组 %s｜%s）。\n\n"+
		"请先加载 taskhub skill，然后依次执行：\n"+
		"1. `taskhub claim %s --executor <你的名字> --session <本会话ID>`\n"+
		"2. 只读规划：确认改动文件清单、构建/测试命令与回滚方式\n"+
		"3. `taskhub submit-plan %s --files <csv> --commands <csv> --summary <摘要> --rollback <回滚方式>`\n"+
		"4. `taskhub watch %s --since-seq <seq>` 等待 Architect 裁决\n\n"+
		"未拿到 status=approved 与一次性 approval_id 之前，绝不修改任何文件。",
		task.TaskID, group.GroupID, firstNonEmpty(group.Title, "-"), task.TaskID, task.TaskID, task.TaskID)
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
func (s *Server) mergeTask(ctx context.Context, group *model.Group, task *model.Task) (*gitwt.MergeResult, error) {
	if strings.TrimSpace(task.WorktreePath) == "" {
		return nil, fmt.Errorf("server: task %s has no worktree to merge", task.TaskID)
	}
	message := fmt.Sprintf("feat(%s): %s", task.GroupID, firstNonEmpty(task.Title, task.TaskID))
	return s.git.CommitAndMerge(ctx, group.RepoPath, group.IntegrationBranch, s.taskBranch(group, task.TaskID), task.WorktreePath, message)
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
	GroupDone     bool     `json:"group_done"`
	Warnings      []string `json:"warnings,omitempty"`
	Seq           int64    `json:"seq"`
}

// approveDelivery 编排终验通过与合并：BeginMerge → CommitAndMerge → 冲突返工 / 干净完成。
func (s *Server) approveDelivery(ctx context.Context, taskID, summary string) (*deliveryResult, error) {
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

	merge, mergeErr := s.mergeTask(ctx, group, task)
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
		launched, launchErr := s.ensureTaskWorktree(ctx, downstream.TaskID)
		if launchErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", downstream.TaskID, launchErr))
			continue
		}
		s.launchTask(ctx, group, launched)
	}
	if err := s.exportIndex(ctx, group.RepoPath); err != nil {
		result.Warnings = append(result.Warnings, ".tasks/INDEX.md: "+err.Error())
	}
	s.notifyEvent(ctx, notify.EventTaskDone, group.GroupID, taskID, "任务完成并合入集成枝", firstNonEmpty(summary, task.Title))
	if groupDone {
		s.notifyEvent(ctx, notify.EventGroupDone, group.GroupID, "", "任务组完成", "全部任务已终验并合并进 "+group.IntegrationBranch)
		result.Warnings = append(result.Warnings, groupDoneWarning(group))
	}
	return result, nil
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
