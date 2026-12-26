package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// architectTools 是 Architect 专属工具集（含全部特权审批动作）。
func (s *Server) architectTools() []tool {
	return []tool{
		s.createGroupTool(),
		s.startGroupTool(),
		s.listGroupsTool(),
		s.groupInfoTool(),
		s.updateGroupNotesTool(),
		s.deleteStagedGroupTool(),
		s.listTasksTool(),
		s.getTaskTool(),
		s.approvePlanTool(),
		s.rejectPlanTool(),
		s.requestReworkTool(),
		s.approveDeliveryTool(),
		s.resolveEscalationTool(),
		s.recoverTool(),
		s.addTaskTool(),
		s.dispatchTasksTool(),
		s.sendTaskMessageTool(),
		s.getTaskReportTool(),
		s.addTaskIssueTool(),
		s.updateTaskIssueTool(),
		s.listTaskIssuesTool(),
		s.getSessionStateTool(),
		s.nudgeTaskTool(),
		s.interruptTaskTool(),
		s.listTaskQuestionsTool(),
		s.answerQuestionTool(),
		s.listExecutorsTool(),
		s.pendingActionsTool(),
		s.helperInspectTool(),
		s.helperReviewTool(),
		s.helperTestTool(),
		s.helperTriageTool(),
		s.helperConfigureTool(),
	}
}

// executorTools 是执行器工具集：
//
// 严禁出现 approve_plan / reject_plan / approve_delivery / request_rework / resolve_escalation，
// 协议层不给执行器任何自批入口。
func (s *Server) executorTools() []tool {
	return []tool{
		s.startGroupTool(),
		s.listTasksTool(),
		s.getTaskTool(),
		s.claimTaskTool(),
		s.submitPlanTool(),
		s.startExecutionTool(),
		s.submitVerifyTool(),
		s.getTaskReportTool(),
		s.addTaskIssueTool(),
		s.updateTaskIssueTool(),
		s.listTaskIssuesTool(),
		s.askQuestionTool(),
		s.listTaskQuestionsTool(),
		s.listExecutorsTool(),
	}
}

// ---- 通用工具 ----

func (s *Server) startGroupTool() tool {
	return tool{
		Name:        "start_group",
		Description: "启动一个 staged 任务组：执行前必须确保每项任务均已选定执行器、模型与推理强度（无静默默认值），支持通过参数一次落定。",
		InputSchema: jsonObject(map[string]any{
			"group_id":         strProp("任务组 ID，例如 G261225-001"),
			"base_commit":      strProp("可选：启动时刷新暂存组的基线提交 SHA"),
			"executor":         strProp("必选（若建组未填）：目标执行器 ID（来自 list_executors）"),
			"model":            strProp("必选（若建组未填）：目标模型 ID（来自所选执行器的 models 列表）"),
			"model_provider":   strProp("可选：目标模型提供方 ID（DSH 多 provider 场景）"),
			"reasoning_effort": strProp("必选（若建组未填）：目标推理强度档位（如 low/medium/high/xhigh/max/ultra 或 default）"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID         string `json:"group_id"`
				BaseCommit      string `json:"base_commit"`
				Executor        string `json:"executor"`
				Model           string `json:"model"`
				ModelProvider   string `json:"model_provider"`
				ReasoningEffort string `json:"reasoning_effort"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			body := map[string]any{}
			if trimmed := strings.TrimSpace(in.BaseCommit); trimmed != "" {
				body["base_commit"] = trimmed
			}
			if trimmed := strings.TrimSpace(in.Executor); trimmed != "" {
				body["executor"] = trimmed
			}
			if trimmed := strings.TrimSpace(in.Model); trimmed != "" {
				body["model"] = trimmed
			}
			if trimmed := strings.TrimSpace(in.ModelProvider); trimmed != "" {
				body["model_provider"] = trimmed
			}
			if trimmed := strings.TrimSpace(in.ReasoningEffort); trimmed != "" {
				body["reasoning_effort"] = trimmed
			}
			var payload any
			if len(body) > 0 {
				payload = body
			}
			return s.call(ctx, "POST", "/api/v1/groups/"+pathEscape(in.GroupID)+"/start", payload)
		},
	}
}

func (s *Server) listGroupsTool() tool {
	return tool{
		Name:        "list_groups",
		Description: "列出任务组，可按仓库路径与状态（staged/running/done）过滤。",
		InputSchema: jsonObject(map[string]any{
			"repo":   strProp("可选：仓库绝对路径"),
			"status": strProp("可选：staged|running|done"),
		}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				Repo   string `json:"repo"`
				Status string `json:"status"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			parts := []string{}
			if strings.TrimSpace(in.Repo) != "" {
				parts = append(parts, "repo="+pathEscape(strings.TrimSpace(in.Repo)))
			}
			if strings.TrimSpace(in.Status) != "" {
				parts = append(parts, "status="+pathEscape(strings.TrimSpace(in.Status)))
			}
			path := "/api/v1/groups"
			if len(parts) > 0 {
				path += "?" + strings.Join(parts, "&")
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

func (s *Server) groupInfoTool() tool {
	return tool{
		Name:        "group_info",
		Description: "【Architect 特权】获取任务组完整自包含信息（含 notes、manifest_path 与全量任务列表）。",
		InputSchema: jsonObject(map[string]any{
			"group_id": strProp("任务组 ID"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID string `json:"group_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			return s.call(ctx, "GET", "/api/v1/groups/"+pathEscape(in.GroupID), nil)
		},
	}
}

func (s *Server) updateGroupNotesTool() tool {
	return tool{
		Name:        "update_group_notes",
		Description: "【Architect 特权】修改任务组人类备注（title 锁定不可改）。",
		InputSchema: jsonObject(map[string]any{
			"group_id": strProp("任务组 ID"),
			"notes":    strProp("备注正文（留空可清空备注）"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID string `json:"group_id"`
				Notes   string `json:"notes"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			return s.call(ctx, "PATCH", "/api/v1/groups/"+pathEscape(in.GroupID)+"/notes", map[string]any{
				"notes": in.Notes,
			})
		},
	}
}

func (s *Server) deleteStagedGroupTool() tool {
	return tool{
		Name:        "delete_staged_group",
		Description: "【Architect 特权】删除尚未启动的 staged 暂存组（running/done 一律拒绝）。",
		InputSchema: jsonObject(map[string]any{
			"group_id": strProp("任务组 ID"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID string `json:"group_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			return s.call(ctx, "DELETE", "/api/v1/groups/"+pathEscape(in.GroupID), nil)
		},
	}
}

func (s *Server) listTasksTool() tool {
	return tool{
		Name:        "list_tasks",
		Description: "按任务组列出任务，可按状态精确过滤。",
		InputSchema: jsonObject(map[string]any{
			"group_id": strProp("任务组 ID"),
			"status":   strProp("可选：任务状态，如 ready / pending_approval / pending_verify"),
		}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID string `json:"group_id"`
				Status  string `json:"status"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			query := make([]string, 0, 2)
			if strings.TrimSpace(in.GroupID) != "" {
				query = append(query, "group_id="+pathEscape(in.GroupID))
			}
			if strings.TrimSpace(in.Status) != "" {
				query = append(query, "status="+pathEscape(in.Status))
			}
			path := "/api/v1/tasks"
			if len(query) > 0 {
				path += "?" + strings.Join(query, "&")
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

func (s *Server) getTaskTool() tool {
	return tool{
		Name:        "get_task",
		Description: "读取单个任务的全量快照（状态、worktree、审批号、返工计数等）。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID，例如 G001-T01"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID string `json:"task_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "GET", "/api/v1/tasks/"+pathEscape(in.TaskID), nil)
		},
	}
}

// ---- Architect 专属工具 ----

func (s *Server) createGroupTool() tool {
	return tool{
		Name:        "create_group",
		Description: "注册一个 staged 任务组并建立集成枝 taskhub/<GroupID>（主分支零改动）。",
		InputSchema: jsonObject(map[string]any{
			"group_id":           strProp("任务组 ID，例如 G001"),
			"repo_path":          strProp("仓库绝对路径"),
			"base_commit":        strProp("基准提交（短哈希或分支名）"),
			"title":              strProp("任务组标题"),
			"integration_branch":       strProp("可选：集成枝名，默认 taskhub/<GroupID>"),
			"default_executor":         strProp("可选：组级默认目标执行器 ID（仅暂存时留空）"),
			"default_model":            strProp("可选：组级默认目标模型 ID（仅暂存时留空）"),
			"default_model_provider":   strProp("可选：组级默认模型提供方 ID"),
			"default_reasoning_effort": strProp("可选：组级默认推理强度档位（仅暂存时留空）"),
			"tasks": map[string]any{
				"type":        "array",
				"description": "任务数组，每项含 task_id / title / task_dir / depends_on",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"task_id":                 strProp("任务 ID"),
						"title":                   strProp("任务标题"),
						"task_dir":                strProp("主仓内的任务目录，例如 .tasks/G001-x/G001-T01"),
						"target_executor":         strProp("可选：任务定向目标执行器 ID"),
						"target_model":            strProp("可选：任务定向目标模型 ID"),
						"target_model_provider":   strProp("可选：任务定向模型提供方 ID"),
						"target_reasoning_effort": strProp("可选：任务定向推理强度档位"),
						"depends_on":              arrayProp("前置任务 ID 列表"),
					},
					"required": []string{"task_id"},
				},
			},
		}, "repo_path", "tasks"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID                string `json:"group_id"`
				RepoPath               string `json:"repo_path"`
				BaseCommit             string `json:"base_commit"`
				Title                  string `json:"title"`
				IntegrationBranch      string `json:"integration_branch"`
				DefaultExecutor        string `json:"default_executor"`
				DefaultModel           string `json:"default_model"`
				DefaultModelProvider   string `json:"default_model_provider"`
				DefaultReasoningEffort string `json:"default_reasoning_effort"`
				Tasks                  []struct {
					TaskID                string   `json:"task_id"`
					Title                 string   `json:"title"`
					TaskDir               string   `json:"task_dir"`
					TargetExecutor        string   `json:"target_executor"`
					TargetModel           string   `json:"target_model"`
					TargetModelProvider   string   `json:"target_model_provider"`
					TargetReasoningEffort string   `json:"target_reasoning_effort"`
					DependsOn             []string `json:"depends_on"`
				} `json:"tasks"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("repo_path", in.RepoPath); err != nil {
				return nil, err
			}
			if len(in.Tasks) == 0 {
				return nil, fmt.Errorf("tasks must not be empty")
			}
			return s.call(ctx, "POST", "/api/v1/groups", in)
		},
	}
}

func (s *Server) approvePlanTool() tool {
	return tool{
		Name:        "approve_plan",
		Description: "【Architect 特权】签发一次性 approval_id，锁定执行器的授权范围。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"reason":  strProp("批准理由"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID string `json:"task_id"`
				Reason string `json:"reason"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/approve-plan", map[string]any{"reason": in.Reason})
		},
	}
}

func (s *Server) rejectPlanTool() tool {
	return tool{
		Name:        "reject_plan",
		Description: "【Architect 特权】驳回计划；连续打回超阈值自动熔断转 escalated 并推送告警。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"reason":  strProp("驳回理由"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID string `json:"task_id"`
				Reason string `json:"reason"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/reject-plan", map[string]any{"reason": in.Reason})
		},
	}
}

func (s *Server) requestReworkTool() tool {
	return tool{
		Name:        "request_rework",
		Description: "【Architect 特权】终验驳回并写 PATCH 路径；超阈值自动熔断转 escalated。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"patch_path": strProp("PATCH.md 路径（仓库相对）"),
			"reason":     strProp("返工原因"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				PatchPath string `json:"patch_path"`
				Reason    string `json:"reason"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/request-rework", map[string]any{
				"patch_path": in.PatchPath,
				"reason":     in.Reason,
			})
		},
	}
}

func (s *Server) approveDeliveryTool() tool {
	return tool{
		Name:        "approve_delivery",
		Description: "【Architect 特权】终验通过并自动提交合并进集成枝，解锁下游任务。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"summary": strProp("验收摘要"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID  string `json:"task_id"`
				Summary string `json:"summary"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/approve-delivery", map[string]any{"summary": in.Summary})
		},
	}
}

func (s *Server) resolveEscalationTool() tool {
	return tool{
		Name:        "resolve_escalation",
		Description: "【Architect 特权】人工处置升级单：retry 回 ready，cancel 终止任务。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"action":  strProp("retry 或 cancel"),
			"reason":  strProp("处置理由"),
		}, "task_id", "action"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID string `json:"task_id"`
				Action string `json:"action"`
				Reason string `json:"reason"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			switch in.Action {
			case "retry", "cancel":
			default:
				return nil, fmt.Errorf("action must be retry or cancel")
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/resolve-escalation", map[string]any{
				"action": in.Action,
				"reason": in.Reason,
			})
		},
	}
}

func (s *Server) recoverTool() tool {
	return tool{
		Name:        "recover",
		Description: "执行容灾对账：清理僵尸观察者、修复残留合并态、补交离线暂存成果。",
		InputSchema: jsonObject(map[string]any{}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			if err := decodeArgs(args, nil); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/recover", nil)
		},
	}
}

// ---- Executor 工具 ----

func (s *Server) claimTaskTool() tool {
	return tool{
		Name:        "claim_task",
		Description: "认领任务（ready → planning）并确保 worktree 就绪。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"executor":   strProp("执行器名称"),
			"session_id": strProp("当前会话 ID"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				Executor  string `json:"executor"`
				SessionID string `json:"session_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/claim", map[string]any{
				"executor":   in.Executor,
				"session_id": in.SessionID,
			})
		},
	}
}

func (s *Server) submitPlanTool() tool {
	return tool{
		Name:        "submit_plan",
		Description: "提交施工计划（第一道闸门），返回 plan_rev 与事件 seq。",
		InputSchema: jsonObject(map[string]any{
			"task_id":  strProp("任务 ID"),
			"files":    arrayProp("计划改动的文件清单"),
			"commands": arrayProp("计划执行的构建/测试命令"),
			"summary":  strProp("计划摘要"),
			"rollback": strProp("回滚方式"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID   string   `json:"task_id"`
				Files    []string `json:"files"`
				Commands []string `json:"commands"`
				Summary  string   `json:"summary"`
				Rollback string   `json:"rollback"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/submit-plan", map[string]any{
				"files":    in.Files,
				"commands": in.Commands,
				"summary":  in.Summary,
				"rollback": in.Rollback,
			})
		},
	}
}

func (s *Server) startExecutionTool() tool {
	return tool{
		Name:        "start_execution",
		Description: "核销一次性 approval_id，进入 in_progress 施工态。",
		InputSchema: jsonObject(map[string]any{
			"task_id":     strProp("任务 ID"),
			"approval_id": strProp("由 approve_plan 签发的一次性授权号"),
		}, "task_id", "approval_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID     string `json:"task_id"`
				ApprovalID string `json:"approval_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("approval_id", in.ApprovalID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/start-execution", map[string]any{
				"approval_id": in.ApprovalID,
			})
		},
	}
}

func (s *Server) submitVerifyTool() tool {
	return tool{
		Name:        "submit_verify",
		Description: "提交终验（第二道闸门），附交付报告路径与验证摘要。",
		InputSchema: jsonObject(map[string]any{
			"task_id":              strProp("任务 ID"),
			"delivery_report_path": strProp("交付报告路径"),
			"summary":              strProp("验证与改动摘要"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID             string `json:"task_id"`
				DeliveryReportPath string `json:"delivery_report_path"`
				Summary            string `json:"summary"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/submit-verify", map[string]any{
				"delivery_report_path": in.DeliveryReportPath,
				"summary":              in.Summary,
			})
		},
	}
}

// call 统一发起 HTTP 调用并把响应体解成通用 JSON，交给 MCP 文本内容封装。
func (s *Server) call(ctx context.Context, method, path string, body any) (any, error) {
	var out any
	if err := s.client.Call(ctx, method, path, body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// callWithTimeout 使用自定义超时克隆客户端发起长阻塞调用（如 Helper 同步运行）。
func (s *Server) callWithTimeout(ctx context.Context, method, path string, body any, timeout time.Duration) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var out any
	if err := s.client.WithTimeout(timeout).Call(ctx, method, path, body, &out); err != nil {
		return nil, err
	}
	return out, nil
}
