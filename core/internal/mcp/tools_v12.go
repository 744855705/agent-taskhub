package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// v1.2 工具集：托管会话运行态查询、手动抽动与问答闭环。
//
// 角色隔离是红线：get_session_state / nudge_task / answer_question 只在 architectTools()
// 注册；executor 仅新增 ask_question 与 list_task_questions，协议层绝不暴露答复或抽动入口。

func (s *Server) getSessionStateTool() tool {
	return tool{
		Name:        "get_session_state",
		Description: "读取任务实时运行态（runtime_status、末条回复摘要、错误、抽动计数；未上报返回 unknown）。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			taskID, err := taskIDArg(args)
			if err != nil {
				return nil, err
			}
			return s.call(ctx, "GET", "/api/v1/tasks/"+pathEscape(taskID)+"/session-state", nil)
		},
	}
}

func (s *Server) nudgeTaskTool() tool {
	return tool{
		Name:        "nudge_task",
		Description: "【Architect 特权】手动抽一下任务会话；message 留空时按任务状态生成精准催动语；interrupt=true 时先强制中止死锁/卡死回合再发送。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"message": strProp("可选：自定义催动语"),
			"interrupt": map[string]any{
				"type":        "boolean",
				"description": "可选：默认 false（普通抽动）；当执行端在工具调用中死锁/无限等待时设为 true，先取消当前回合再发送。",
			},
		}, "task_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				Message   string `json:"message"`
				Interrupt bool   `json:"interrupt"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/nudge", map[string]any{
				"message":   strings.TrimSpace(in.Message),
				"interrupt": in.Interrupt,
			})
		},
	}
}

func (s *Server) interruptTaskTool() tool {
	return tool{
		Name:        "interrupt_task",
		Description: "【Architect 特权】纯强制急停：立即中止执行端当前卡死/死锁回合，不发新消息也不取消任务。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"reason":  strProp("可选：急停原因（记入审计事件）"),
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
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/interrupt", map[string]any{
				"reason": strings.TrimSpace(in.Reason),
			})
		},
	}
}

func (s *Server) askQuestionTool() tool {
	return tool{
		Name:        "ask_question",
		Description: "执行端向架构师发起托管提问（自动写入 delivery_report.md 并唤醒架构师 watch-group）。",
		InputSchema: jsonObject(map[string]any{
			"task_id":  strProp("任务 ID"),
			"question": strProp("问题正文"),
			"options":  arrayProp("可选：可选项标签列表"),
		}, "task_id", "question"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID   string   `json:"task_id"`
				Question string   `json:"question"`
				Options  []string `json:"options"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("question", in.Question); err != nil {
				return nil, err
			}
			return s.call(ctx, "POST", "/api/v1/tasks/"+pathEscape(in.TaskID)+"/questions", map[string]any{
				"source":   "cli_ask",
				"question": strings.TrimSpace(in.Question),
				"options":  in.Options,
			})
		},
	}
}

func (s *Server) listTaskQuestionsTool() tool {
	return tool{
		Name:        "list_task_questions",
		Description: "列出任务托管提问与答复状态，可按状态过滤（pending/answered/cancelled/escalated）。",
		InputSchema: jsonObject(map[string]any{
			"task_id": strProp("任务 ID"),
			"status":  strProp("可选：pending|answered|cancelled|escalated"),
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
			path := "/api/v1/tasks/" + pathEscape(in.TaskID) + "/questions"
			if trimmed := strings.TrimSpace(in.Status); trimmed != "" {
				path += "?status=" + pathEscape(trimmed)
			}
			return s.call(ctx, "GET", path, nil)
		},
	}
}

func (s *Server) answerQuestionTool() tool {
	return tool{
		Name:        "answer_question",
		Description: "【Architect 特权】答复托管提问（--answer 简写或 answers_json 结构化），同步写回 delivery_report.md。",
		InputSchema: jsonObject(map[string]any{
			"task_id":      strProp("任务 ID"),
			"question_id":  strProp("问题 ID，例如 Q-01"),
			"answer":       strProp("答复正文"),
			"answers_json": strProp("可选：结构化答复 JSON 数组字符串"),
			"selected":     arrayProp("可选：选中选项标签"),
		}, "task_id", "question_id"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				TaskID      string   `json:"task_id"`
				QuestionID  string   `json:"question_id"`
				Answer      string   `json:"answer"`
				AnswersJSON string   `json:"answers_json"`
				Selected    []string `json:"selected"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := s.requiredString("task_id", in.TaskID); err != nil {
				return nil, err
			}
			if err := s.requiredString("question_id", in.QuestionID); err != nil {
				return nil, err
			}
			body := map[string]any{}
			if trimmed := strings.TrimSpace(in.AnswersJSON); trimmed != "" {
				var parsed json.RawMessage
				if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
					return nil, fmt.Errorf("answers_json must be valid JSON: %w", err)
				}
				body["answers"] = parsed
			}
			if trimmed := strings.TrimSpace(in.Answer); trimmed != "" {
				body["answer"] = trimmed
			}
			if len(in.Selected) > 0 {
				body["selected"] = in.Selected
			}
			if len(body) == 0 {
				return nil, fmt.Errorf("answer, answers_json or selected must not all be empty")
			}
			return s.call(ctx, "POST",
				"/api/v1/tasks/"+pathEscape(in.TaskID)+"/questions/"+pathEscape(in.QuestionID)+"/answer", body)
		},
	}
}
