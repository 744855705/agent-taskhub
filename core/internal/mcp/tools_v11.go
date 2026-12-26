package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// v1.1 工具集：门控派发、架构师自由消息与活文档问题账本。
//
// 角色隔离是红线：add_task / dispatch_tasks / send_task_message 只在 architectTools()
// 注册，executor 侧绝不暴露；服务端还会对越权调用再返回一次 403，形成双保险。

func (s *Server) addTaskTool() tool {
	return tool{
		Name:        "add_task",
		Description: "【Architect 特权】在既有任务组下动态追加任务（不自动开窗，等 dispatch 显式派发）。",
		InputSchema: jsonObject(map[string]any{
			"group_id":    strProp("任务组 ID，例如 G002"),
			"task_id":     strProp("任务 ID，例如 G002-T03"),
			"title":       strProp("任务标题"),
			"task_dir":    strProp("主仓内的任务目录，例如 .tasks/G002-x/G002-T03"),
			"depends_on":              arrayProp("前置任务 ID 列表"),
			"target_executor":         strProp("可选：任务定向目标执行器 ID"),
			"target_model":            strProp("可选：任务定向目标模型 ID"),
			"target_model_provider":   strProp("可选：任务定向模型提供方 ID"),
			"target_reasoning_effort": strProp("可选：任务定向推理强度档位"),
			"max_rejects":             numProp("可选：计划打回上限，0 用默认值"),
			"max_reworks":             numProp("可选：返工上限，0 用默认值"),
		}, "group_id", "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID               string   `json:"group_id"`
				TaskID                string   `json:"task_id"`
				Title                 string   `json:"title"`
				TaskDir               string   `json:"task_dir"`
				TargetExecutor        string   `json:"target_executor"`
				TargetModel           string   `json:"target_model"`
				TargetModelProvider   string   `json:"target_model_provider"`
				TargetReasoningEffort string   `json:"target_reasoning_effort"`
				DependsOn             []string `json:"depends_on"`
				MaxRejects            int      `json:"max_rejects"`
				MaxReworks            int      `json:"max_reworks"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/groups/"+pathEscape(in.GroupID)+"/tasks", map[string]any{
				"task_id":                 in.TaskID,
				"title":                   in.Title,
				"task_dir":                in.TaskDir,
				"target_executor":         in.TargetExecutor,
				"target_model":            in.TargetModel,
				"target_model_provider":   in.TargetModelProvider,
				"target_reasoning_effort": in.TargetReasoningEffort,
				"depends_on":              in.DependsOn,
				"max_rejects":             in.MaxRejects,
				"max_reworks":             in.MaxReworks,
			})
		},
	}
}

func (s *Server) dispatchTasksTool() tool {
	return tool{
		Name:        "dispatch_tasks",
		Description: "【Architect 特权】门控派发：按集成枝最新 HEAD 为 ready 任务开 worktree 并推执行端（严格要求三元组 executor/model/reasoning_effort 非空）。",
		InputSchema: jsonObject(map[string]any{
			"group_id":         strProp("任务组 ID"),
			"task_ids":         arrayProp("可选：只派发这些任务；为空则派发全组 ready 且未绑定会话的任务"),
			"executor":         strProp("可选：覆盖目标执行器 ID"),
			"model":            strProp("可选：覆盖目标模型 ID"),
			"model_provider":   strProp("可选：覆盖目标模型提供方 ID"),
			"reasoning_effort": strProp("可选：覆盖目标推理强度档位"),
		}, "group_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				GroupID         string   `json:"group_id"`
				TaskIDs         []string `json:"task_ids"`
				Executor        string   `json:"executor"`
				Model           string   `json:"model"`
				ModelProvider   string   `json:"model_provider"`
				ReasoningEffort string   `json:"reasoning_effort"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("group_id", in.GroupID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/groups/"+pathEscape(in.GroupID)+"/dispatch", map[string]any{
				"task_ids":         in.TaskIDs,
				"executor":         in.Executor,
				"model":            in.Model,
				"model_provider":   in.ModelProvider,
				"reasoning_effort": in.ReasoningEffort,
			})
		},
	}
}

func (s *Server) sendTaskMessageTool() tool {
	return tool{
		Name:        "send_task_message",
		Description: "【Architect 特权】给执行端自由发消息（不改任务状态）；默认普通插话（steer，等当前步骤自然收尾切入），设置 interrupt=true 时先强制中止执行端当前阻塞/死锁回合再立即注入本消息。",
		InputSchema: jsonObject(map[string]any{
			"task_id":   strProp("任务 ID"),
			"message":   strProp("消息正文（会附带当前授权边界提醒）"),
			"mode":      strProp("可选：auto（默认）| session | watch"),
			"issue_ids": arrayProp("可选：关联问题 ID，例如 [\"ISS-01\"]"),
			"interrupt": map[string]any{
				"type":        "boolean",
				"description": "可选：默认 false（普通插话，不中断当前工具调用）；仅当判断执行端已死锁/无限等待/走偏必须立刻强停时设为 true，先取消当前回合再发送。",
			},
		}, "task_id", "message"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string   `json:"task_id"`
				Message   string   `json:"message"`
				Mode      string   `json:"mode"`
				IssueIDs  []string `json:"issue_ids"`
				Interrupt bool     `json:"interrupt"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.Message) == "" {
				return nil, fmt.Errorf("missing required argument \"message\"")
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/message", map[string]any{
				"message":   in.Message,
				"mode":      in.Mode,
				"issue_ids": in.IssueIDs,
				"interrupt": in.Interrupt,
			})
		},
	}
}

func (s *Server) getTaskReportTool() tool {
	return tool{
		Name:        "get_task_report",
		Description: "读取主仓 delivery_report.md 预览、报告版本与问题账本（架构师与执行端共用同一份真值）。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			taskID, err := taskIDArg(args)
			if err != nil {
				return nil, err
			}
			return s.call(ctx, "GET", "/api/v1/tasks/"+pathEscape(taskID)+"/report", nil)
		},
	}
}

func (s *Server) addTaskIssueTool() tool {
	return tool{
		Name:        "add_task_issue",
		Description: "登记一条问题并自动同步进主仓 delivery_report.md（source 按调用角色判定）。",
		InputSchema: jsonObject(map[string]any{
			"task_id":  strProp("任务 ID"),
			"severity": strProp("级别 blocker|suggestion|deferred，默认 suggestion"),
			"location": strProp("问题位置，例如 core/x.go:12"),
			"summary":  strProp("问题描述"),
		}, "task_id", "summary"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID   string `json:"task_id"`
				Severity string `json:"severity"`
				Location string `json:"location"`
				Summary  string `json:"summary"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("summary", in.Summary); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/issues", map[string]any{
				"severity": in.Severity,
				"location": in.Location,
				"summary":  in.Summary,
			})
		},
	}
}

func (s *Server) updateTaskIssueTool() tool {
	return tool{
		Name:        "update_task_issue",
		Description: "更新问题状态与处理说明，并同步回主仓 delivery_report.md 的登记表。",
		InputSchema: jsonObject(map[string]any{
			"task_id":    strProp("任务 ID"),
			"issue_id":   strProp("问题 ID，例如 ISS-01"),
			"status":     strProp("目标状态 open|resolved|wontfix"),
			"resolution": strProp("处理说明"),
		}, "task_id", "issue_id", "status"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID     string `json:"task_id"`
				IssueID    string `json:"issue_id"`
				Status     string `json:"status"`
				Resolution string `json:"resolution"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("issue_id", in.IssueID); err != nil {
				return nil, err
			}
			if err := s.requiredString("status", in.Status); err != nil {
				return nil, err
			}
			return s.call(ctx, "PATCH", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/issues/"+pathEscape(in.IssueID), map[string]any{
				"status":     in.Status,
				"resolution": in.Resolution,
			})
		},
	}
}

func (s *Server) listTaskIssuesTool() tool {
	return tool{
		Name:        "list_task_issues",
		Description: "列出任务的问题账本，可按状态过滤。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"status":  strProp("可选：open|resolved|wontfix"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID string `json:"task_id"`
				Status string `json:"status"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			path := "/api/v1/tasks/" + pathEscape(in.TaskID) + "/issues"
			if trimmed := strings.TrimSpace(in.Status); trimmed != "" {
				path += "?status=" + pathEscape(trimmed)
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

// taskIDArg 解出只含 task_id 的工具参数（report/issues 系列共用）。
func taskIDArg(args json.RawMessage) (string, error) {
	var in struct {
		TaskID string `json:"task_id"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", err
	}
	if strings.TrimSpace(in.TaskID) == "" {
		return "", fmt.Errorf("missing required argument \"task_id\"")
	}
	return strings.TrimSpace(in.TaskID), nil
}
