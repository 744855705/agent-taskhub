package server

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// handleRegisterExecutor 注册或更新执行器元数据（含可用模型目录）并置为 online。
func (s *Server) handleRegisterExecutor(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ExecutorID   string                     `json:"executor_id"`
		DisplayName  string                     `json:"display_name"`
		Kind         string                     `json:"kind"`
		Profile      string                     `json:"profile"`
		Capabilities model.ExecutorCapabilities `json:"capabilities"`
		Models       []model.ExecutorModelInfo  `json:"models"`
		GitIdentity  *model.ExecutorGitIdentity `json:"git_identity"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	executorID := strings.TrimSpace(req.ExecutorID)
	if executorID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "executor_id is required")
		return
	}
	models := make([]model.ExecutorModelInfo, 0, len(req.Models))
	for _, m := range req.Models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		efforts := make([]string, 0, len(m.ReasoningEfforts))
		for _, eff := range m.ReasoningEfforts {
			if trimmed := strings.TrimSpace(eff); trimmed != "" {
				efforts = append(efforts, trimmed)
			}
		}
		models = append(models, model.ExecutorModelInfo{
			ID:               id,
			Provider:         strings.TrimSpace(m.Provider),
			DisplayName:      strings.TrimSpace(m.DisplayName),
			ReasoningEfforts: efforts,
			DefaultEffort:    strings.TrimSpace(m.DefaultEffort),
			IsDefault:        m.IsDefault,
		})
	}
	record, err := s.executors.Register(r.Context(), model.ExecutorRecord{
		ExecutorID:   executorID,
		DisplayName:  strings.TrimSpace(req.DisplayName),
		Kind:         strings.TrimSpace(req.Kind),
		Profile:      strings.TrimSpace(req.Profile),
		Capabilities: req.Capabilities,
		Models:       models,
		GitIdentity:  req.GitIdentity,
	})
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "executor": record})
}

// handleExecutorHeartbeat 续活执行器；不存在返回 404。
func (s *Server) handleExecutorHeartbeat(w http.ResponseWriter, r *http.Request) {
	executorID := strings.TrimSpace(r.PathValue("id"))
	if executorID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "executor_id is required")
		return
	}
	record, err := s.executors.Heartbeat(r.Context(), executorID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "executor": record})
}

// handleListExecutors 列出执行器，支持 ?online=true 过滤。
// 同时融合 agent_nodes 中 role=executor 的鉴权状态（含 pending/revoked 未授权执行器），
// 供看板卡片直接展示「未授权」并提供一键授权；?online=true 仅返回已授权且在线的执行器。
func (s *Server) handleListExecutors(w http.ResponseWriter, r *http.Request) {
	onlineOnly := false
	if raw := strings.TrimSpace(r.URL.Query().Get("online")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "online must be true or false")
			return
		}
		onlineOnly = parsed
	}
	records, err := s.executors.List(r.Context(), onlineOnly)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if records == nil {
		records = []model.ExecutorRecord{}
	}
	nodes, nodeErr := s.store.ListAgentNodes(r.Context(), db.NodeFilter{Role: "executor"})
	if nodeErr == nil && len(nodes) > 0 {
		nodeByKey := make(map[string]db.AgentNode, len(nodes)*2)
		for _, n := range nodes {
			if id := strings.TrimSpace(n.AgentID); id != "" {
				nodeByKey[id] = n
			}
			if id := strings.TrimSpace(n.NodeID); id != "" {
				nodeByKey[id] = n
			}
		}
		seenNode := make(map[string]bool, len(records))
		filtered := make([]model.ExecutorRecord, 0, len(records)+len(nodes))
		for _, rec := range records {
			if n, ok := nodeByKey[rec.ExecutorID]; ok {
				rec.NodeID = n.NodeID
				rec.AuthStatus = n.Status
				if rec.Hostname == "" {
					rec.Hostname = n.Hostname
				}
				seenNode[n.NodeID] = true
			} else {
				// 2.0 严格鉴权：未在 agent_nodes 中通过授权的执行器记录绝不得默认视为已授权。
				rec.AuthStatus = "pending"
				rec.Status = model.ExecutorStatusOffline
			}
			if onlineOnly && rec.AuthStatus != "authorized" {
				continue
			}
			filtered = append(filtered, rec)
		}
		if !onlineOnly {
			for _, n := range nodes {
				if seenNode[n.NodeID] {
					continue
				}
				execID := strings.TrimSpace(n.AgentID)
				if execID == "" {
					execID = n.NodeID
				}
				display := strings.TrimSpace(n.HostApp)
				if display == "" {
					display = execID
				}
				if h := strings.TrimSpace(n.Hostname); h != "" {
					display = display + " (" + h + ")"
				}
				st := model.ExecutorStatusOffline
				if n.Online {
					st = model.ExecutorStatusOnline
				}
				filtered = append(filtered, model.ExecutorRecord{
					ExecutorID:  execID,
					DisplayName: display,
					Kind:        n.HostApp,
					Status:      st,
					AuthStatus:  n.Status,
					NodeID:      n.NodeID,
					Hostname:    n.Hostname,
					LastSeenAt:  n.LastSeenAt,
					CreatedAt:   n.CreatedAt,
					UpdatedAt:   n.LastSeenAt,
				})
			}
		}
		records = filtered
	} else {
		// agent_nodes 中尚无任何已授权执行器节点：历史残留的 executors 记录一律标为未授权且离线。
		filtered := make([]model.ExecutorRecord, 0, len(records))
		for _, rec := range records {
			rec.AuthStatus = "pending"
			rec.Status = model.ExecutorStatusOffline
			if onlineOnly {
				continue
			}
			filtered = append(filtered, rec)
		}
		records = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "executors": records})
}

// pendingAction 是架构师待办列表中的一项。
type pendingAction struct {
	Action      string   `json:"action"`
	Kind        string   `json:"kind"`
	TaskID      string   `json:"task_id"`
	GroupID     string   `json:"group_id"`
	Title       string   `json:"title,omitempty"`
	Status      string   `json:"status,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	QuestionIDs []string `json:"question_ids,omitempty"`
}

// handleArchitectPendingActions 按当前架构师作用域聚合所有未闭环待办。
func (s *Server) handleArchitectPendingActions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caller := s.callerArchitect(r)
	groups, err := s.engine.ListGroups(ctx, "")
	if err != nil {
		s.writeErr(w, err)
		return
	}
	scoped := s.authorizer.FilterGroups(caller, groups)
	actions := make([]pendingAction, 0)
	for _, group := range scoped {
		tasks, listErr := s.engine.ListTasks(ctx, group.GroupID, "")
		if listErr != nil {
			s.writeErr(w, listErr)
			return
		}
		statuses := make(map[string]model.TaskStatus, len(tasks))
		for _, task := range tasks {
			statuses[task.TaskID] = task.Status
		}
		for _, task := range tasks {
			if task.Status == model.StatusDone || task.Status == model.StatusCancelled {
				continue
			}
			switch task.Status {
			case model.StatusPendingApproval:
				actions = append(actions, newPendingAction("approve_plan", "pending_approval", &task, ""))
			case model.StatusPendingVerify:
				actions = append(actions, newPendingAction("approve_delivery", "pending_verify", &task, ""))
			case model.StatusEscalated:
				actions = append(actions, newPendingAction("resolve_escalation", "escalated", &task, task.EscalationReason))
			}
			pendingQuestions, qErr := s.engine.ListQuestions(ctx, task.TaskID, model.QuestionPending)
			if qErr != nil {
				s.writeErr(w, qErr)
				return
			}
			if len(pendingQuestions) > 0 {
				ids := make([]string, 0, len(pendingQuestions))
				for _, q := range pendingQuestions {
					ids = append(ids, q.QuestionID)
				}
				action := newPendingAction("answer_question", "executor_question", &task, "")
				action.QuestionIDs = ids
				actions = append(actions, action)
			}
			if state, rErr := s.engine.GetRuntimeState(ctx, task.TaskID); rErr == nil && state != nil && state.StalledEmitted {
				actions = append(actions, newPendingAction("nudge_or_interrupt", "stalled_emitted", &task, state.LastAssistantExcerpt))
			}
			if task.ManualHold && task.Status == model.StatusBlocked {
				upstreamReady := true
				for _, dep := range task.DependsOn {
					if statuses[dep] != model.StatusDone {
						upstreamReady = false
						break
					}
				}
				if upstreamReady {
					actions = append(actions, newPendingAction("release_manual_hold", "manual_hold", &task, task.ManualHoldReason))
				}
			}
		}
	}
	sort.SliceStable(actions, func(i, j int) bool {
		if actions[i].GroupID != actions[j].GroupID {
			return actions[i].GroupID < actions[j].GroupID
		}
		if actions[i].TaskID != actions[j].TaskID {
			return actions[i].TaskID < actions[j].TaskID
		}
		return actions[i].Kind < actions[j].Kind
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"architect_id": caller,
		"actions":      actions,
	})
}

func newPendingAction(action, kind string, task *model.Task, reason string) pendingAction {
	return pendingAction{
		Action:  action,
		Kind:    kind,
		TaskID:  task.TaskID,
		GroupID: task.GroupID,
		Title:   task.Title,
		Status:  string(task.Status),
		Reason:  strings.TrimSpace(reason),
	}
}
