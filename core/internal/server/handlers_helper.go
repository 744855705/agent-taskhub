package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/helper"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// maxHelperResultBody 是 /runs/{run_id}/result 回调的请求体上限（全量留痕与转录可能较大）。
const maxHelperResultBody = 16 << 20

// writeHelperErr 输出 Helper 结构化错误信封；非 Helper 错误交回统一错误映射。
func (s *Server) writeHelperErr(w http.ResponseWriter, err error) {
	var helperErr *helper.Error
	if errors.As(err, &helperErr) {
		payload := map[string]any{
			"ok": false,
			"error": map[string]string{
				"code":    helperErr.Code,
				"message": helperErr.Message,
			},
			"error_code": helperErr.Code,
		}
		if len(helperErr.Candidates) > 0 {
			payload["candidates"] = helperErr.Candidates
		}
		writeJSON(w, helperErr.HTTPStatus(), payload)
		return
	}
	s.writeErr(w, err)
}

// handleHelperGetRoute 查询当前架构师的 Helper 路由；未配置返回 route=null。
// 本地 Web UI（无 X-Taskhub-Architect 头）支持 ?architect_id=<id> 与 ?all=true。
func (s *Server) handleHelperGetRoute(w http.ResponseWriter, r *http.Request) {
	caller := s.callerArchitect(r)
	if caller == "" && strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("all")), "true") {
		routes, err := s.store.ListHelperRoutes(r.Context())
		if err != nil {
			s.writeHelperErr(w, err)
			return
		}
		if routes == nil {
			routes = []model.HelperRoute{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "routes": routes})
		return
	}
	targetArch := caller
	if targetArch == "" {
		if qArch := strings.TrimSpace(r.URL.Query().Get("architect_id")); qArch != "" {
			targetArch = qArch
		}
	}
	route, err := s.helper.GetRoute(r.Context(), targetArch)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":           true,
				"architect_id": helper.NormalizeArchitectID(targetArch),
				"route":        nil,
			})
			return
		}
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"architect_id": route.ArchitectID,
		"route":        route,
	})
}

// handleHelperPutRoute 校验并保存当前架构师的 Helper 路由。
func (s *Server) handleHelperPutRoute(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ArchitectID     string `json:"architect_id"`
		ExecutorID      string `json:"executor_id"`
		ModelID         string `json:"model_id"`
		Provider        string `json:"provider"`
		ReasoningEffort string `json:"reasoning_effort"`
	}
	if !s.readBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.ExecutorID) == "" || strings.TrimSpace(in.ModelID) == "" || strings.TrimSpace(in.ReasoningEffort) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "executor_id, model_id and reasoning_effort are required")
		return
	}
	targetArch := s.callerArchitect(r)
	if targetArch == "" && strings.TrimSpace(in.ArchitectID) != "" {
		targetArch = strings.TrimSpace(in.ArchitectID)
	}
	route, err := s.helper.ConfigureRoute(r.Context(), targetArch, model.HelperRoute{
		ExecutorID:      in.ExecutorID,
		ModelID:         in.ModelID,
		Provider:        in.Provider,
		ReasoningEffort: in.ReasoningEffort,
	})
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "route": route})
}

// handleHelperCreateRun 同步执行一次 Helper 调用并返回紧凑结果。
func (s *Server) handleHelperCreateRun(w http.ResponseWriter, r *http.Request) {
	var req model.HelperRunRequest
	if !s.readBody(w, r, &req) {
		return
	}
	resp, err := s.helper.Run(r.Context(), s.callerArchitect(r), req)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleHelperListRuns 按仓库/类型/任务组/任务与状态过滤运行记录。
func (s *Server) handleHelperListRuns(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	repo := strings.TrimSpace(query.Get("repo"))
	if repo == "" {
		repo = strings.TrimSpace(query.Get("repo_path"))
	}
	groupID := strings.TrimSpace(query.Get("group"))
	if groupID == "" {
		groupID = strings.TrimSpace(query.Get("group_id"))
	}
	taskID := strings.TrimSpace(query.Get("task"))
	if taskID == "" {
		taskID = strings.TrimSpace(query.Get("task_id"))
	}
	filter := model.HelperRunFilter{
		RepoPath: repo,
		Kind:     strings.TrimSpace(query.Get("kind")),
		GroupID:  groupID,
		TaskID:   taskID,
		Status:   strings.TrimSpace(query.Get("status")),
		Limit:    20,
	}
	if filter.Kind != "" && !model.IsValidHelperKind(filter.Kind) {
		writeError(w, http.StatusBadRequest, "bad_request", "kind must be inspect, review, test or triage")
		return
	}
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "limit must be a positive integer")
			return
		}
		filter.Limit = parsed
	}
	runs, err := s.helper.ListRuns(r.Context(), filter)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	if runs == nil {
		runs = []model.HelperRunRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runs": runs})
}

// handleHelperGetRun 读取单条 Helper 运行记录。
func (s *Server) handleHelperGetRun(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "run_id is required")
		return
	}
	rec, err := s.helper.GetRun(r.Context(), runID)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": rec})
}

// handleHelperArtifact 读取留痕文件（?path=...），拒绝任何路径穿越。
func (s *Server) handleHelperArtifact(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "run_id is required")
		return
	}
	rec, err := s.helper.GetRun(r.Context(), runID)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	if strings.TrimSpace(rec.ArtifactRelDir) == "" {
		writeError(w, http.StatusNotFound, "not_found", "helper run has no artifacts")
		return
	}
	relPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if relPath == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "path query parameter is required")
		return
	}
	data, err := s.helper.ReadArtifact(rec.RepoPath, rec.ArtifactRelDir, relPath)
	if err != nil {
		switch {
		case errors.Is(err, helper.ErrArtifactPathInvalid):
			writeError(w, http.StatusBadRequest, model.HelperErrInvalidPath, "artifact path is outside the run directory")
		case errors.Is(err, helper.ErrArtifactNotFound):
			writeError(w, http.StatusNotFound, "not_found", "artifact not found")
		default:
			s.writeErr(w, err)
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", helperArtifactContentType(relPath))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// helperArtifactContentType 按扩展名给出留痕文件的内容类型。
func helperArtifactContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		return "application/json; charset=utf-8"
	case ".jsonl", ".md", ".txt", ".log":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// handleHelperClaim 处理执行器认领；非目标执行器或重复认领返回 409。
func (s *Server) handleHelperClaim(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "run_id is required")
		return
	}
	var in struct {
		InstanceID string `json:"instance_id"`
		ExecutorID string `json:"executor_id"`
	}
	if !s.readBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.InstanceID) == "" || strings.TrimSpace(in.ExecutorID) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "instance_id and executor_id are required")
		return
	}
	rec, err := s.helper.Claim(r.Context(), runID, in.InstanceID, in.ExecutorID)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": rec})
}

// handleHelperResult 接收执行器回传结果（最大 16MB），交由 Broker 做后处理。
func (s *Server) handleHelperResult(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "run_id is required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxHelperResultBody)
	defer func() { _ = r.Body.Close() }()
	decoder := json.NewDecoder(r.Body)
	var payload model.HelperCallbackPayload
	if err := decoder.Decode(&payload); err != nil {
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "bad_request", "request body is required")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return
	}
	rec, err := s.helper.Complete(r.Context(), runID, payload)
	if err != nil {
		s.writeHelperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": strings.ToLower(strings.TrimSpace(payload.Status)),
		"run":    rec,
	})
}
