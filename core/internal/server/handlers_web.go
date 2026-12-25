package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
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
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"task_id":               task.TaskID,
		"events":                events,
		"approvals":             approvals,
		"patch":                 patch,
		"delivery_report":       report,
		"issues":                issues,
		"runtime_state":         runtimeState,
		"questions":             questions,
		"effective_base_commit": effectiveBaseCommit(group, task),
		"merge_commit":          task.MergeCommit,
	})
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
