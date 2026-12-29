package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/config"
	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/gitwt"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// ---- v2.3 统一配置快照与热更新 ----

// configSnapshot 返回当前生效的统一配置快照（读锁保护，避免与 PUT 热更新竞争）。
func (s *Server) configSnapshot() config.Config {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

// setConfigSnapshot 更新内存中的统一配置快照。
func (s *Server) setConfigSnapshot(cfg config.Config) {
	s.cfgMu.Lock()
	s.cfg = cfg
	s.cfgMu.Unlock()
}

// setWatchdogConfig 更新看门狗参数快照（与 cfg 共用 cfgMu，避免数据竞争）。
func (s *Server) setWatchdogConfig(cfg watchdogConfig) {
	s.cfgMu.Lock()
	s.watchdogCfg = cfg
	s.cfgMu.Unlock()
}

// watchdogSnapshot 返回当前看门狗参数快照。
func (s *Server) watchdogSnapshot() watchdogConfig {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.watchdogCfg
}

// scopeEnforcement 返回当前生效的 Scope 校验策略（warn|strict）。
func (s *Server) scopeEnforcement() string {
	return s.configSnapshot().ScopeEnforcement
}

// maxParallelTasks 返回当前生效的并发执行任务上限；0 表示不限制。
func (s *Server) maxParallelTasks() int {
	return s.configSnapshot().MaxParallelTasks
}

// configPath 返回统一配置的磁盘路径（<home>/config.json）。
func (s *Server) configPath() string {
	return filepath.Join(s.opts.HomeDir, config.FileName)
}

// applyConfig 应用热更新后的配置：更新内存快照并重启看门狗使新阈值即时生效。
func (s *Server) applyConfig(cfg config.Config) {
	s.setConfigSnapshot(cfg)
	s.restartWatchdog()
}

// handleGetConfig 返回当前配置与磁盘路径。
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"path":   s.configPath(),
		"config": s.configSnapshot(),
	})
}

// handlePutConfig 校验并原子写入 <home>/config.json，随后热更新内存配置与看门狗参数。
func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "read config body: "+err.Error())
		return
	}
	_ = r.Body.Close()
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "config body is required")
		return
	}
	configRaw := raw
	// 兼容直接提交 Config 或 {"config": Config} 两种包装。
	var wrapper struct {
		Config json.RawMessage `json:"config"`
	}
	if unmarshalErr := json.Unmarshal(raw, &wrapper); unmarshalErr == nil && len(wrapper.Config) > 0 {
		configRaw = wrapper.Config
	}
	var cfg config.Config
	decoder := json.NewDecoder(bytes.NewReader(configRaw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid config: "+err.Error())
		return
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if err := config.Save(s.opts.HomeDir, cfg); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	s.applyConfig(cfg)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"path":   s.configPath(),
		"config": cfg,
	})
}

// ---- v2.3 运维端点：日志 / 清理 / 备份 ----

// handleOpsLogs 读取 <home>/daemon.log 末尾 N 行（默认 200，上限 2000）。
func (s *Server) handleOpsLogs(w http.ResponseWriter, r *http.Request) {
	lines := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("lines")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "lines must be a positive integer")
			return
		}
		lines = parsed
	}
	if lines > 2000 {
		lines = 2000
	}
	path := filepath.Join(s.opts.HomeDir, daemon.LogFileName)
	out, err := daemon.TailLogLines(path, lines)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if out == nil {
		out = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path, "lines": out})
}

// handleOpsPrune 清理过期事件与 Helper 运行记录（dry_run 只统计不删除）。
func (s *Server) handleOpsPrune(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OlderThanDays float64 `json:"older_than_days"`
		DryRun        bool    `json:"dry_run"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	days := req.OlderThanDays
	if days == 0 {
		days = 30
	}
	if days < 0 || math.IsNaN(days) || math.IsInf(days, 0) {
		writeError(w, http.StatusBadRequest, "bad_request", "older_than_days must be a non-negative number")
		return
	}
	olderThan := time.Duration(days * float64(24*time.Hour))
	if olderThan <= 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "older_than_days must be positive")
		return
	}
	report, err := s.store.PruneOldData(r.Context(), db.PruneOptions{
		OlderThan: olderThan,
		DryRun:    req.DryRun,
	})
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "report": report})
}

// handleOpsBackup 执行在线热备份；dest_path 留空时默认写入 <home>/backups/taskhub-<timestamp>.db。
func (s *Server) handleOpsBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DestPath string `json:"dest_path"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	dest := strings.TrimSpace(req.DestPath)
	if dest == "" {
		stamp := time.Now().UTC().Format("20060102-150405")
		dest = filepath.Join(s.opts.HomeDir, "backups", "taskhub-"+stamp+".db")
	}
	if err := s.store.BackupTo(r.Context(), dest); err != nil {
		s.writeErr(w, err)
		return
	}
	if abs, absErr := filepath.Abs(dest); absErr == nil {
		dest = abs
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dest_path": dest})
}

// ---- v2.3 效能度量 ----

// handleMetrics 返回全局（按调用方架构师作用域过滤）的效能与成本总览。
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	metrics, err := s.engine.ComputeOverviewMetrics(r.Context(), s.callerArchitect(r))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "metrics": metrics})
}

// handleGroupMetrics 返回单个任务组的效能与成本聚合。
func (s *Server) handleGroupMetrics(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.PathValue("id"))
	metrics, err := s.engine.ComputeGroupMetrics(r.Context(), groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "metrics": metrics})
}

// ---- v2.3 Patch Diff 与交付收口 ----

// handleGroupDiff 返回组集成枝相对 Base Commit 的完整 Patch Diff。
func (s *Server) handleGroupDiff(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	report, err := gitwt.CollectPatchDiff(ctx, group.RepoPath, group.BaseCommit, group.IntegrationBranch, 0)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "diff": report})
}

// handleTaskDiff 返回单任务的 Patch Diff：已合入看 effectiveBase..mergeCommit，进行中看 worktree 相对 effectiveBase。
func (s *Server) handleTaskDiff(w http.ResponseWriter, r *http.Request) {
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
	base := strings.TrimSpace(effectiveBaseCommit(group, task))
	var report *gitwt.PatchDiffReport
	if mergeCommit := strings.TrimSpace(task.MergeCommit); mergeCommit != "" {
		if base != "" {
			report, err = gitwt.CollectPatchDiff(ctx, group.RepoPath, base, mergeCommit, 0)
		}
		if base == "" || err != nil {
			report, err = gitwt.CollectPatchDiff(ctx, group.RepoPath, mergeCommit+"^", mergeCommit, 0)
		}
	} else {
		dir := strings.TrimSpace(task.WorktreePath)
		if dir == "" {
			dir = group.RepoPath
		} else if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
			dir = group.RepoPath
		}
		report, err = gitwt.CollectPatchDiff(ctx, dir, base, "", 0)
	}
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "diff": report})
}

// handleFinishGroup 对已 done 的任务组收口集成枝：合入目标分支并返回结果。
func (s *Server) handleFinishGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetBranch  string `json:"target_branch"`
		Strategy      string `json:"strategy"`
		DeleteBranch  bool   `json:"delete_branch"`
		CommitMessage string `json:"commit_message"`
		GitUserName   string `json:"git_user_name"`
		GitUserEmail  string `json:"git_user_email"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if group.Status != model.GroupDone {
		writeError(w, http.StatusConflict, "invalid_transition",
			"finish requires group status done, group "+groupID+" is "+string(group.Status))
		return
	}
	strategy := strings.ToLower(strings.TrimSpace(req.Strategy))
	switch strategy {
	case "", "merge", "squash", "ff-only":
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "strategy must be merge, squash or ff-only")
		return
	}
	gitOverride := gitwt.GitIdentity{
		Name:  strings.TrimSpace(req.GitUserName),
		Email: strings.TrimSpace(req.GitUserEmail),
	}
	if !gitOverride.Valid() {
		gitOverride = s.groupGitOverride(groupID)
	}
	result, err := s.git.FinishIntegrationBranch(ctx, group.RepoPath, group.IntegrationBranch, gitwt.FinishOptions{
		TargetBranch: strings.TrimSpace(req.TargetBranch),
		Strategy:     strategy,
		CommitMsg:    strings.TrimSpace(req.CommitMessage),
		DeleteBranch: req.DeleteBranch,
		GitIdentity:  gitOverride,
	})
	if err != nil {
		if errors.Is(err, gitwt.ErrMissingGitIdentity) {
			s.writeErr(w, err)
			return
		}
		if errors.Is(err, gitwt.ErrInvalidRepository) {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		s.writeErr(w, err)
		return
	}
	if result.Conflict {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":             false,
			"code":           "merge_conflict",
			"error":          map[string]string{"code": "merge_conflict", "message": "merge conflict while finishing integration branch"},
			"conflict_files": result.ConflictFiles,
			"result":         result,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}
