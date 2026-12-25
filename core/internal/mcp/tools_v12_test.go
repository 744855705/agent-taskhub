package mcp

import (
	"testing"
)

// TestArchitectRoleExposesV12Tools 覆盖契约：architect 必须新增 4 个 v1.2 工具。
func TestArchitectRoleExposesV12Tools(t *testing.T) {
	responses := execute(t, RoleArchitect,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}},
	)
	names := toolsOf(t, responses)
	for _, expected := range []string{"get_session_state", "nudge_task", "interrupt_task", "list_task_questions", "answer_question"} {
		if !names[expected] {
			t.Fatalf("architect role missing v1.2 tool %q: %v", expected, names)
		}
	}
}

// TestExecutorRoleV12Isolation 是角色隔离红线：executor 只新增 ask_question/list_task_questions，
// 绝不暴露 answer_question、nudge_task、get_session_state 或任何审批工具。
func TestExecutorRoleV12Isolation(t *testing.T) {
	responses := execute(t, RoleExecutor,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}},
	)
	names := toolsOf(t, responses)
	for _, expected := range []string{"ask_question", "list_task_questions"} {
		if !names[expected] {
			t.Fatalf("executor role missing v1.2 tool %q: %v", expected, names)
		}
	}
	for _, forbidden := range []string{
		"answer_question", "nudge_task", "interrupt_task", "get_session_state",
		"approve_plan", "reject_plan", "approve_delivery", "request_rework", "resolve_escalation",
	} {
		if names[forbidden] {
			t.Fatalf("executor role leaked privileged tool %q: %v", forbidden, names)
		}
	}
}

// TestExecutorCannotCallForbiddenV12Tools 校验协议层双保险：未注册工具必须报 JSON-RPC 错误。
func TestExecutorCannotCallForbiddenV12Tools(t *testing.T) {
	for _, toolName := range []string{"answer_question", "nudge_task", "interrupt_task", "get_session_state"} {
		responses := execute(t, RoleExecutor,
			map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": toolName, "arguments": map[string]any{"task_id": "G003-T01"}},
			},
		)
		if len(responses) != 1 || responses[0]["error"] == nil {
			t.Fatalf("executor calling %q must yield a JSON-RPC error: %v", toolName, responses)
		}
	}
}

// TestV12ToolArgumentValidation 校验入参缺失在发 HTTP 前即被拒绝（坏样本）。
func TestV12ToolArgumentValidation(t *testing.T) {
	cases := []struct {
		role Role
		name string
		args map[string]any
	}{
		{RoleExecutor, "ask_question", map[string]any{"task_id": "G003-T01"}},
		{RoleArchitect, "nudge_task", map[string]any{}},
		{RoleArchitect, "interrupt_task", map[string]any{}},
		{RoleArchitect, "answer_question", map[string]any{"task_id": "G003-T01"}},
		{RoleExecutor, "list_task_questions", map[string]any{}},
	}
	for _, tc := range cases {
		responses := execute(t, tc.role,
			map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tc.name, "arguments": tc.args},
			},
		)
		result, ok := responses[0]["result"].(map[string]any)
		if !ok || result["isError"] != true {
			t.Fatalf("%s with missing args must be a tool error: %v", tc.name, responses)
		}
	}
}
