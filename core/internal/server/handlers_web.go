package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/gitwt"
	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/web"
)

// maxPreviewBytes 限制单次只读预览的大小，避免超大 Markdown 拖垮浏览器与响应。
const maxPreviewBytes = 256 << 10

// observerView 是看板展示所需的观察者视图（含基于 PID 的在线判定）。
type observerView struct {
	ObserverID    string `json:"observer_id"`
	TaskID        string `json:"task_id"`
	Kind          string `json:"kind"`
	PID           int    `json:"pid"`
	SessionID     string `json:"session_id"`
	Status        string `json:"status"`
	Online        bool   `json:"online"`
	ConnectedAt   string `json:"connected_at"`
	LastHeartbeat string `json:"last_heartbeat"`
}

// taskFilePreview 是任务只读 Markdown 预览的响应形态。
type taskFilePreview struct {
	Path      string `json:"path"`
	Exists    bool   `json:"exists"`
	Truncated bool   `json:"truncated"`
	Content   string `json:"content"`
	Error     string `json:"error,omitempty"`
}

// handleWebAsset 服务 //go:embed 内的 CSS/JS 静态资源。
func (s *Server) handleWebAsset(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := web.FS.ReadFile(name)
		if err != nil {
			s.logger.Printf("read embedded asset %s: %v", name, err)
			writeError(w, http.StatusNotFound, "not_found", "static asset not found")
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

// handleObservers 返回全部观察者与在线状态，供看板卡片显示监听/休眠。
func (s *Server) handleObservers(w http.ResponseWriter, r *http.Request) {
	observers, err := s.store.ListObservers(r.Context(), "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"observers": observerViews(observers),
	})
}

// observerViews 补齐在线状态：只有 active 且 PID 有效并仍存活的观察者算在线。
func observerViews(observers []model.Observer) []observerView {
	out := make([]observerView, 0, len(observers))
	for _, obs := range observers {
		out = append(out, observerView{
			ObserverID:    obs.ObserverID,
			TaskID:        obs.TaskID,
			Kind:          obs.Kind,
			PID:           obs.PID,
			SessionID:     obs.SessionID,
			Status:        obs.Status,
			Online:        obs.PID > 0 && obs.Status == model.ObserverActive && daemon.ProcessAlive(obs.PID),
			ConnectedAt:   obs.ConnectedAt,
			LastHeartbeat: obs.LastHeartbeat,
		})
	}
	return out
}

// handleTaskDetail 返回看板抽屉所需的只读详情：完整事件时间线、审批历史与文件预览。
func (s *Server) handleTaskDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	approvals, err := s.engine.ListApprovals(ctx, task.TaskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	rawEvents, err := s.engine.ListEventsSince(ctx, "", task.TaskID, 0)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	events := make([]eventData, 0, len(rawEvents))
	for _, ev := range rawEvents {
		events = append(events, s.eventRecord(ctx, ev))
	}
	patch, err := previewTaskFile(group.RepoPath, taskPreviewCandidate(task.PatchPath, task.TaskDir, "PATCH.md"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	report, err := previewTaskFile(group.RepoPath, taskPreviewCandidate(task.DeliveryReportPath, task.TaskDir, "delivery_report.md"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	// issues 与链式提交是 v1.1 抽屉首页必需的只读字段：抽屉一次取全后
	// 才能同时渲染「未处理问题登记表」与 Effective Base / Merge Commit，
	// 避免首屏再发一轮 /issues 请求造成闪烁。
	issues, err := s.engine.ListIssues(ctx, task.TaskID, "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	runtimeState, err := s.engine.GetRuntimeState(ctx, task.TaskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	questions, err := s.engine.ListQuestions(ctx, task.TaskID, "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	taskDoc, err := previewTaskFile(group.RepoPath, taskPreviewCandidate("", task.TaskDir, "TASK.md"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	allGroupTasks, err := s.engine.ListTasks(ctx, group.GroupID, "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	designDoc, err := previewTaskFile(group.RepoPath, resolveGroupDesignDocCandidate(group, allGroupTasks))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	manifest, err := previewTaskFile(group.RepoPath, resolveGroupManifestCandidate(group, allGroupTasks))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	upstream, downstream := resolveTaskRelations(task, allGroupTasks)
	overview := resolveOverview(task.Purpose, task.Goal, task.ImpactScope, taskDoc.Content, "", task.Title)
	groupOverview := resolveOverview(group.Purpose, group.Goal, group.ImpactScope, designDoc.Content, manifest.Content, group.Title)
	if groupOverview.ImpactScope == "" && len(allGroupTasks) > 0 {
		groupOverview.ImpactScope = fmt.Sprintf("涉及 %d 个子任务，开发集成枝 %s（不直接改动主分支）", len(allGroupTasks), group.IntegrationBranch)
	}
	effBase := effectiveBaseCommit(group, task)
	gitDiff := collectTaskGitDiff(ctx, group.RepoPath, task.WorktreePath, effBase, task.MergeCommit)
	usage := model.TaskUsage{
		InputTokens:       task.InputTokens,
		OutputTokens:      task.OutputTokens,
		CachedInputTokens: task.CachedInputTokens,
	}
	groupRecovery, _ := s.engine.GetGroupRecovery(ctx, group.GroupID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"task_id":               task.TaskID,
		"task":                  task,
		"group":                 group,
		"overview":              overview,
		"group_overview":        groupOverview,
		"design_doc":            designDoc,
		"manifest":              manifest,
		"task_md":               taskDoc,
		"upstream_tasks":        upstream,
		"downstream_tasks":      downstream,
		"git_diff":              gitDiff,
		"events":                events,
		"approvals":             approvals,
		"patch":                 patch,
		"delivery_report":       report,
		"issues":                issues,
		"runtime_state":         runtimeState,
		"questions":             questions,
		"effective_base_commit": effBase,
		"merge_commit":          task.MergeCommit,
		"scope_check":           parseTaskScopeCheck(task.ScopeCheckJSON),
		"usage":                 usage,
		"diagnosis":             s.buildTaskDiagnosis(ctx, task),
		"group_recovery":        groupRecovery,
	})
}

// parseTaskScopeCheck 把任务持久化的 Scope 校验 JSON 解析成对象；空值或脏值返回 nil。
func parseTaskScopeCheck(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var report gitwt.ScopeCheckReport
	if err := json.Unmarshal([]byte(trimmed), &report); err != nil {
		return nil
	}
	return report
}

// detailOverview 是任务组与子任务详情页顶部的核心要素（目的/目标/影响面/拍板与边界）。
type detailOverview struct {
	Purpose     string `json:"purpose"`
	Goal        string `json:"goal"`
	ImpactScope string `json:"impact_scope"`
	Decisions   string `json:"decisions,omitempty"`
	NonGoals    string `json:"non_goals,omitempty"`
}

// taskLinkItem 是上游前因 / 下游后果任务链条的轻量展示项。
type taskLinkItem struct {
	TaskID      string           `json:"task_id"`
	Title       string           `json:"title"`
	Status      model.TaskStatus `json:"status"`
	MergeCommit string           `json:"merge_commit"`
	UpdatedAt   string           `json:"updated_at"`
}

// taskBadgeInfo 是任务组详情子任务列表里每个任务的实时角标摘要。
type taskBadgeInfo struct {
	OpenIssues    int    `json:"open_issues"`
	OpenQuestions int    `json:"open_questions"`
	NudgeCount    int    `json:"nudge_count"`
	RuntimeStatus string `json:"runtime_status"`
}

// groupDetailStats 汇总任务组的整体推进进度与风险统计。
type groupDetailStats struct {
	TotalTasks      int `json:"total_tasks"`
	DoneTasks       int `json:"done_tasks"`
	RunningTasks    int `json:"running_tasks"`
	PendingTasks    int `json:"pending_tasks"`
	EscalatedTasks  int `json:"escalated_tasks"`
	BlockedTasks    int `json:"blocked_tasks"`
	ReadyTasks      int `json:"ready_tasks"`
	StagedTasks     int `json:"staged_tasks"`
	ManualHeldTasks int `json:"manual_held_tasks"`
	TotalRejects    int `json:"total_rejects"`
	TotalReworks    int `json:"total_reworks"`
	TotalNudges     int `json:"total_nudges"`
	OpenIssues      int `json:"open_issues"`
	OpenQuestions   int `json:"open_questions"`
}

// resolveTaskRelations 提取当前任务的前置依赖（前因）与依赖本任务的下游节点（后果）。
func resolveTaskRelations(current *model.Task, allTasks []model.Task) ([]taskLinkItem, []taskLinkItem) {
	byID := make(map[string]model.Task, len(allTasks))
	for _, t := range allTasks {
		byID[t.TaskID] = t
	}
	upstream := make([]taskLinkItem, 0, len(current.DependsOn))
	for _, depID := range current.DependsOn {
		if dep, ok := byID[depID]; ok {
			upstream = append(upstream, taskLinkItem{
				TaskID:      dep.TaskID,
				Title:       dep.Title,
				Status:      dep.Status,
				MergeCommit: dep.MergeCommit,
				UpdatedAt:   dep.UpdatedAt,
			})
		} else {
			upstream = append(upstream, taskLinkItem{TaskID: depID, Title: depID})
		}
	}
	downstream := make([]taskLinkItem, 0)
	for _, sibling := range allTasks {
		if sibling.TaskID == current.TaskID {
			continue
		}
		for _, depID := range sibling.DependsOn {
			if depID == current.TaskID {
				downstream = append(downstream, taskLinkItem{
					TaskID:      sibling.TaskID,
					Title:       sibling.Title,
					Status:      sibling.Status,
					MergeCommit: sibling.MergeCommit,
					UpdatedAt:   sibling.UpdatedAt,
				})
				break
			}
		}
	}
	return upstream, downstream
}

// handleGroupDetail 返回任务组全页详情所需的全部结构化数据：名称、备注、目的、目标、影响面、原始设计文档、交接单、Git 变更、进度统计与事件流。
func (s *Server) handleGroupDetail(w http.ResponseWriter, r *http.Request) {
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
	designDoc, err := previewTaskFile(group.RepoPath, resolveGroupDesignDocCandidate(group, tasks))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	manifest, err := previewTaskFile(group.RepoPath, resolveGroupManifestCandidate(group, tasks))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", err.Error())
		return
	}
	overview := resolveOverview(group.Purpose, group.Goal, group.ImpactScope, designDoc.Content, manifest.Content, group.Title)
	if overview.ImpactScope == "" && len(tasks) > 0 {
		overview.ImpactScope = fmt.Sprintf("涉及 %d 个子任务，开发集成枝 %s（不直接改动主分支）", len(tasks), group.IntegrationBranch)
	}

	stats := groupDetailStats{TotalTasks: len(tasks)}
	badges := make(map[string]taskBadgeInfo, len(tasks))
	diagnoses := make(map[string]*TaskDiagnosis, len(tasks))
	for _, t := range tasks {
		if t.ManualHold {
			stats.ManualHeldTasks++
		}
		stats.TotalRejects += t.RejectCount
		stats.TotalReworks += t.ReworkCount
		switch t.Status {
		case model.StatusDone:
			stats.DoneTasks++
		case model.StatusPlanning, model.StatusApproved, model.StatusInProgress, model.StatusRework, model.StatusMerging:
			stats.RunningTasks++
		case model.StatusPendingApproval, model.StatusPendingVerify, model.StatusPlanRejected:
			stats.PendingTasks++
		case model.StatusEscalated:
			stats.EscalatedTasks++
		case model.StatusBlocked:
			stats.BlockedTasks++
		case model.StatusReady:
			stats.ReadyTasks++
		case model.StatusStaged:
			stats.StagedTasks++
		}
		badge := taskBadgeInfo{}
		if issues, iErr := s.engine.ListIssues(ctx, t.TaskID, "open"); iErr == nil {
			badge.OpenIssues = len(issues)
			stats.OpenIssues += len(issues)
		}
		if qs, qErr := s.engine.ListQuestions(ctx, t.TaskID, "pending"); qErr == nil {
			badge.OpenQuestions = len(qs)
			stats.OpenQuestions += len(qs)
		}
		if rs, rErr := s.engine.GetRuntimeState(ctx, t.TaskID); rErr == nil && rs != nil {
			badge.NudgeCount = rs.NudgeCount
			badge.RuntimeStatus = rs.RuntimeStatus
			stats.TotalNudges += rs.NudgeCount
		}
		badges[t.TaskID] = badge
		diagnoses[t.TaskID] = s.buildTaskDiagnosis(ctx, &t)
	}

	rawEvents, err := s.engine.ListEventsSince(ctx, group.GroupID, "", 0)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if len(rawEvents) > 120 {
		rawEvents = rawEvents[len(rawEvents)-120:]
	}
	timeline := make([]eventData, 0, len(rawEvents))
	for _, ev := range rawEvents {
		timeline = append(timeline, s.eventRecord(ctx, ev))
	}

	gitSummary := collectGroupGitSummary(ctx, group.RepoPath, group.BaseCommit, group.IntegrationBranch)
	metrics, err := s.engine.ComputeGroupMetrics(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	recovery, _ := s.engine.GetGroupRecovery(ctx, group.GroupID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"group":       group,
		"tasks":       tasks,
		"task_badges": badges,
		"stats":       stats,
		"design_doc":  designDoc,
		"manifest":    manifest,
		"overview":    overview,
		"git_summary": gitSummary,
		"timeline":    timeline,
		"metrics":     metrics,
		"recovery":    recovery,
		"diagnoses":   diagnoses,
	})
}

// resolveGroupDir 推导任务组在主仓内的目录（优先从 manifest_path / design_doc_path，其次从首个 task_dir 上一级）。
func resolveGroupDir(group *model.Group, tasks []model.Task) string {
	if group != nil {
		for _, p := range []string{group.DesignDocPath, group.ManifestPath} {
			trimmed := strings.TrimSpace(p)
			if trimmed != "" {
				dir := filepath.Dir(trimmed)
				if dir != "" && dir != "." {
					return dir
				}
			}
		}
	}
	for _, t := range tasks {
		dir := strings.TrimRight(strings.TrimSpace(t.TaskDir), `/\`)
		if dir == "" {
			continue
		}
		parent := filepath.Dir(dir)
		if parent != "" && parent != "." {
			return parent
		}
	}
	return ""
}

// resolveGroupDesignDocCandidate 推导任务组原始总需求设计文档路径：优先显式 design_doc_path，
// 缺省在任务组目录下依次自动发现 DESIGN.md / PRD.md / SPEC.md / REQUIREMENTS.md（若都不存在仍返回默认 DESIGN.md 路径供页面提示）。
func resolveGroupDesignDocCandidate(group *model.Group, tasks []model.Task) string {
	if group != nil && strings.TrimSpace(group.DesignDocPath) != "" {
		return strings.TrimSpace(group.DesignDocPath)
	}
	groupDir := resolveGroupDir(group, tasks)
	if groupDir == "" {
		return ""
	}
	candidates := []string{"DESIGN.md", "PRD.md", "SPEC.md", "REQUIREMENTS.md"}
	if group != nil && strings.TrimSpace(group.RepoPath) != "" {
		for _, name := range candidates {
			rel := filepath.Join(groupDir, name)
			full := filepath.Join(group.RepoPath, rel)
			if info, err := os.Stat(full); err == nil && info.Mode().IsRegular() {
				return rel
			}
		}
	}
	return filepath.Join(groupDir, "DESIGN.md")
}

// resolveGroupManifestCandidate 推导任务组 MANIFEST.md 相对路径：优先显式 manifest_path，缺省从任务组目录推断。
func resolveGroupManifestCandidate(group *model.Group, tasks []model.Task) string {
	if group != nil && strings.TrimSpace(group.ManifestPath) != "" {
		return strings.TrimSpace(group.ManifestPath)
	}
	if dir := resolveGroupDir(group, tasks); dir != "" {
		return filepath.Join(dir, "MANIFEST.md")
	}
	return ""
}

// resolveOverview 优先使用数据库显式字段；未显式填时，依次从主文档（DESIGN.md / TASK.md）与次文档（MANIFEST.md）抽取目的、目标、影响面与拍板决策。
func resolveOverview(purpose, goal, impact, primaryMD, secondaryMD, fallbackTitle string) detailOverview {
	ov := detailOverview{
		Purpose:     strings.TrimSpace(purpose),
		Goal:        strings.TrimSpace(goal),
		ImpactScope: strings.TrimSpace(impact),
	}
	for _, markdown := range []string{primaryMD, secondaryMD} {
		if strings.TrimSpace(markdown) == "" {
			continue
		}
		if ov.Purpose == "" {
			ov.Purpose = firstNonEmpty(
				extractBulletValue(markdown, "具体目的（Purpose）", "具体目的", "目的", "背景"),
				extractMarkdownSection(markdown, "背景与痛点", "背景与目标", "需求背景与已定稿架构决策", "需求背景", "目的", "背景"),
				extractBulletValue(markdown, "总目标", "最终目标"),
			)
		}
		if ov.Goal == "" {
			ov.Goal = firstNonEmpty(
				extractBulletValue(markdown, "要达成的目标（Goal）", "要达成的目标", "最终目标", "总目标", "目标"),
				extractMarkdownSection(markdown, "最终要达成的目标", "验收标准与命令", "精确契约", "整组总验收与人工实测指引"),
			)
		}
		if ov.ImpactScope == "" {
			ov.ImpactScope = firstNonEmpty(
				extractBulletValue(markdown, "影响面评估（Impact Scope）", "影响面评估", "影响面有多大", "影响面", "允许修改/新建范围", "允许改动范围"),
				extractMarkdownSection(markdown, "影响面评估", "硬护栏与禁改清单", "允许改动范围", "影响面", "改动范围"),
			)
		}
		if ov.Decisions == "" {
			ov.Decisions = firstNonEmpty(
				extractBulletValue(markdown, "已拍板的关键设计决策", "关键拍板", "核心设计决策"),
				extractMarkdownSection(markdown, "核心设计方案与关键拍板", "已拍板的关键设计决策", "关键拍板", "设计决策"),
			)
		}
		if ov.NonGoals == "" {
			ov.NonGoals = firstNonEmpty(
				extractBulletValue(markdown, "明确不做 / 范围边界", "明确不做", "范围边界", "非目标"),
				extractMarkdownSection(markdown, "明确不做", "范围边界", "非目标"),
			)
		}
	}
	if ov.Purpose == "" {
		ov.Purpose = strings.TrimSpace(fallbackTitle)
	}
	if ov.Goal == "" {
		ov.Goal = strings.TrimSpace(fallbackTitle)
	}
	return ov
}

// extractBulletValue 从 Markdown 的 `- **<键>**：值` 行中提取值。
func extractBulletValue(md string, keys ...string) string {
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, key := range keys {
			for _, sep := range []string{"：", ":"} {
				needle := "**" + key + "**" + sep
				if idx := strings.Index(trimmed, needle); idx >= 0 {
					val := strings.TrimSpace(trimmed[idx+len(needle):])
					if val != "" {
						return val
					}
				}
				needle2 := "**" + key + sep + "**"
				if idx := strings.Index(trimmed, needle2); idx >= 0 {
					val := strings.TrimSpace(trimmed[idx+len(needle2):])
					if val != "" {
						return val
					}
				}
			}
		}
	}
	return ""
}

// extractMarkdownSection 抽取首个匹配标题（## / ###）下的正文摘要（最多 8 行 / 500 字符）。
func extractMarkdownSection(md string, headings ...string) string {
	lines := strings.Split(md, "\n")
	collecting := false
	buf := make([]string, 0, 8)
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "#") {
			if collecting {
				break
			}
			title := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			for _, h := range headings {
				if strings.Contains(title, h) {
					collecting = true
					break
				}
			}
			continue
		}
		if !collecting {
			continue
		}
		if trimmed == "" && len(buf) == 0 {
			continue
		}
		if trimmed != "" {
			buf = append(buf, trimmed)
			if len(buf) >= 8 {
				break
			}
		}
	}
	out := strings.TrimSpace(strings.Join(buf, "\n"))
	runes := []rune(out)
	if len(runes) > 500 {
		out = string(runes[:500]) + "…"
	}
	return out
}

// taskPreviewCandidate 选择要预览的文件：优先任务记录路径，缺省回退任务目录内约定文件。
func taskPreviewCandidate(explicit, taskDir, defaultName string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if strings.TrimSpace(taskDir) == "" {
		return ""
	}
	return filepath.Join(taskDir, defaultName)
}

// previewTaskFile 在主仓内只读单个普通文本文件，严格防止路径穿越与符号链接逃逸。
func previewTaskFile(repoPath, candidate string) (taskFilePreview, error) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return taskFilePreview{}, nil
	}
	if strings.TrimSpace(repoPath) == "" {
		return taskFilePreview{}, errors.New("preview repository path is empty")
	}
	root, err := filepath.Abs(repoPath)
	if err != nil {
		return taskFilePreview{}, fmt.Errorf("resolve repository path: %w", err)
	}
	root = filepath.Clean(root)
	target := candidate
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	target = filepath.Clean(target)
	if !pathWithin(root, target) {
		return taskFilePreview{}, errors.New("preview path escapes repository")
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return taskFilePreview{}, fmt.Errorf("resolve preview path: %w", err)
	}
	relSlash := filepath.ToSlash(rel)
	if _, err := os.Lstat(target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return taskFilePreview{Path: relSlash, Exists: false}, nil
		}
		return taskFilePreview{}, fmt.Errorf("inspect preview path: %w", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return taskFilePreview{}, fmt.Errorf("resolve repository symlinks: %w", err)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return taskFilePreview{Path: relSlash, Exists: false}, nil
		}
		return taskFilePreview{}, fmt.Errorf("resolve preview symlinks: %w", err)
	}
	if !pathWithin(resolvedRoot, resolvedTarget) {
		return taskFilePreview{}, errors.New("preview path escapes repository")
	}
	info, err := os.Stat(resolvedTarget)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return taskFilePreview{Path: relSlash, Exists: false}, nil
		}
		return taskFilePreview{}, fmt.Errorf("stat preview path: %w", err)
	}
	if !info.Mode().IsRegular() {
		return taskFilePreview{}, errors.New("preview path is not a regular file")
	}
	file, err := os.Open(resolvedTarget)
	if err != nil {
		return taskFilePreview{}, fmt.Errorf("open preview file: %w", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxPreviewBytes+1))
	if err != nil {
		return taskFilePreview{}, fmt.Errorf("read preview file: %w", err)
	}
	truncated := len(data) > maxPreviewBytes
	if truncated {
		data = data[:maxPreviewBytes]
	}
	return taskFilePreview{
		Path:      relSlash,
		Exists:    true,
		Truncated: truncated,
		Content:   string(data),
	}, nil
}

// pathWithin 判定 target 是否位于 root 目录树内（含 root 本身）。
func pathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}
