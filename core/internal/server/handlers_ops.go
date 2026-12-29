package server

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/config"
	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/db"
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

// handleGroupDiff 仅从 TaskHub Managed Git 返回任务组的变更摘要，绝不访问节点文件系统。
func (s *Server) handleGroupDiff(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groupID := strings.TrimSpace(r.PathValue("id"))
	group, err := s.engine.GetGroup(ctx, groupID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	summary := s.collectGroupGitSummary(ctx, group.GroupID, group.BaseCommit, group.IntegrationBranch)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"diff": map[string]any{
			"available":     summary.Available,
			"base_commit":   summary.BaseCommit,
			"target_ref":    summary.TargetRef,
			"files_changed": summary.FilesChanged,
			"diff_stat":     summary.DiffStat,
		},
	})
}

// handleTaskDiff 仅从 TaskHub Managed Git 返回单任务代码改动摘要，绝不访问节点工作树。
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
	diff := s.collectTaskGitDiff(ctx, group.GroupID, task.TaskID, base, task.MergeCommit)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"diff": map[string]any{
			"available":     diff.Available,
			"ref_label":     diff.RefLabel,
			"files_changed": diff.FilesChanged,
			"diff_stat":     diff.DiffStat,
		},
	})
}

// handleFinishGroup 在 2.0 分布式架构下不再由服务端直接操作本机 Git 仓库；
// 所有合入目标分支动作统一通过 POST /api/v1/groups/{id}/git/merge 下发给执行器智能体执行。
func (s *Server) handleFinishGroup(w http.ResponseWriter, r *http.Request) {
	groupID := strings.TrimSpace(r.PathValue("id"))
	writeError(w, http.StatusGone, "use_managed_git_merge",
		"server-side local git finish has been removed in TaskHub 2.0; dispatch a merge task via POST /api/v1/groups/"+groupID+"/git/merge instead")
}
