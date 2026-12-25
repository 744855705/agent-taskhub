package server

import (
	"net/http"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// architectHeader 是架构师身份声明头；未携带时保持 v1.x 全局兼容视角。
const architectHeader = "X-Taskhub-Architect"

// ArchitectAuthorizer 统一封装架构师身份归一化与任务组归属判定。
type ArchitectAuthorizer interface {
	NormalizeID(raw string) string
	CanAccessGroup(callerArchitect string, group *model.Group) bool
	FilterGroups(callerArchitect string, groups []model.Group) []model.Group
}

// StrictOwnerAuthorizer 是默认的严格归属隔离实现：
//   - caller 为空（Web 看板旧客户端 / 未声明身份）保持全局兼容；
//   - caller 非空时必须与 group.OwnerArchitect 匹配，绝不跨架构师接盘。
type StrictOwnerAuthorizer struct{}

// NormalizeID 统一去除空白并转小写，避免同一身份因大小写或空白出现不一致。
func (StrictOwnerAuthorizer) NormalizeID(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// CanAccessGroup 判断 caller 是否可访问指定任务组。
func (a StrictOwnerAuthorizer) CanAccessGroup(callerArchitect string, group *model.Group) bool {
	caller := a.NormalizeID(callerArchitect)
	if caller == "" {
		return true
	}
	if group == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(group.OwnerArchitect), caller)
}

// FilterGroups 仅保留 caller 可访问的任务组；caller 为空时原样返回全部组。
func (a StrictOwnerAuthorizer) FilterGroups(callerArchitect string, groups []model.Group) []model.Group {
	caller := a.NormalizeID(callerArchitect)
	if caller == "" {
		return groups
	}
	out := make([]model.Group, 0, len(groups))
	for i := range groups {
		if a.CanAccessGroup(caller, &groups[i]) {
			out = append(out, groups[i])
		}
	}
	return out
}

// architectIDFromRequest 读取请求头声明的架构师身份（空白视为未声明）。
func architectIDFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get(architectHeader))
}

// callerArchitect 返回归一化后的调用方架构师身份；空串表示全局兼容视角。
func (s *Server) callerArchitect(r *http.Request) string {
	return s.authorizer.NormalizeID(architectIDFromRequest(r))
}

// writeArchitectMismatch 输出跨架构师访问的 403 拓扑错误（顶层 error 为契约字符串）。
func writeArchitectMismatch(w http.ResponseWriter, groupID string) {
	writeJSON(w, http.StatusForbidden, map[string]any{
		"ok":       false,
		"error":    "architect_mismatch",
		"code":     "architect_mismatch",
		"group_id": groupID,
		"message":  "group belongs to another architect",
	})
}

// writeExecutorMismatch 输出执行器不匹配的 403 拓扑错误。
func writeExecutorMismatch(w http.ResponseWriter, taskID string) {
	writeJSON(w, http.StatusForbidden, map[string]any{
		"ok":      false,
		"error":   "executor_mismatch",
		"code":    "executor_mismatch",
		"task_id": taskID,
		"message": "executor_id does not match task target_executor",
	})
}

// writeFlatError 输出顶层 error 为字符串的 400/403 错误信封。
func writeFlatError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"ok":      false,
		"error":   code,
		"code":    code,
		"message": message,
	})
}

// checkGroupAccess 校验调用方对任务组的访问权；caller 为空时直接放行。
func (s *Server) checkGroupAccess(w http.ResponseWriter, r *http.Request, groupID string) bool {
	caller := s.callerArchitect(r)
	if caller == "" {
		return true
	}
	group, err := s.engine.GetGroup(r.Context(), strings.TrimSpace(groupID))
	if err != nil {
		s.writeErr(w, err)
		return false
	}
	if !s.authorizer.CanAccessGroup(caller, group) {
		writeArchitectMismatch(w, group.GroupID)
		return false
	}
	return true
}

// checkTaskAccess 校验调用方对任务所属任务组的访问权；caller 为空时直接放行。
func (s *Server) checkTaskAccess(w http.ResponseWriter, r *http.Request, taskID string) bool {
	caller := s.callerArchitect(r)
	if caller == "" {
		return true
	}
	task, err := s.engine.GetTask(r.Context(), strings.TrimSpace(taskID))
	if err != nil {
		s.writeErr(w, err)
		return false
	}
	group, err := s.engine.GetGroup(r.Context(), task.GroupID)
	if err != nil {
		s.writeErr(w, err)
		return false
	}
	if !s.authorizer.CanAccessGroup(caller, group) {
		writeArchitectMismatch(w, group.GroupID)
		return false
	}
	return true
}

// requireGroupArchitect 是组级路由的归属校验包装：按路径 id 或查询 group_id 定位任务组。
func (s *Server) requireGroupArchitect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.callerArchitect(r) == "" {
			next(w, r)
			return
		}
		groupID := strings.TrimSpace(r.PathValue("id"))
		if groupID == "" {
			groupID = strings.TrimSpace(r.URL.Query().Get("group_id"))
		}
		if groupID == "" {
			next(w, r)
			return
		}
		if !s.checkGroupAccess(w, r, groupID) {
			return
		}
		next(w, r)
	}
}

// requireTaskArchitect 是任务级路由的归属校验包装：按路径 id 或查询 task_id 定位任务。
func (s *Server) requireTaskArchitect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.callerArchitect(r) == "" {
			next(w, r)
			return
		}
		taskID := strings.TrimSpace(r.PathValue("id"))
		if taskID == "" {
			taskID = strings.TrimSpace(r.URL.Query().Get("task_id"))
		}
		if taskID == "" {
			next(w, r)
			return
		}
		if !s.checkTaskAccess(w, r, taskID) {
			return
		}
		next(w, r)
	}
}
