package mcp

import (
	"testing"
)

// TestArchitectRoleExposesV11Tools 覆盖契约模块 4：architect 必须新增 v1.1 全套工具。
func TestArchitectRoleExposesV11Tools(t *testing.T) {
	responses := execute(t, RoleArchitect,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}},
	)
	names := toolsOf(t, responses)
	expected := []string{
		"add_task", "dispatch_tasks", "send_task_message",
		"get_task_report", "add_task_issue", "update_task_issue", "list_task_issues",
	}
	for _, name := range expected {
		if !names[name] {
			t.Fatalf("architect role missing v1.1 tool %q: %v", name, names)
		}
	}
}

// TestExecutorRoleNeverExposesDispatchAndMessageTools 是 v1.1 反作弊红线：
// 执行器既看不到 add_task / dispatch_tasks / send_task_message，也看不到任何审批工具。
func TestExecutorRoleNeverExposesDispatchAndMessageTools(t *testing.T) {
	responses := execute(t, RoleExecutor,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}},
	)
	names := toolsOf(t, responses)
	for _, forbidden := range []string{"add_task", "dispatch_tasks", "send_task_message"} {
		if names[forbidden] {
			t.Fatalf("executor role leaked privileged v1.1 tool %q: %v", forbidden, names)
		}
	}
	for _, forbidden := range []string{"approve_plan", "reject_plan", "approve_delivery", "request_rework", "resolve_escalation"} {
		if names[forbidden] {
			t.Fatalf("executor role leaked approval tool %q: %v", forbidden, names)
		}
	}
	for _, expected := range []string{"get_task_report", "add_task_issue", "update_task_issue", "list_task_issues"} {
		if !names[expected] {
			t.Fatalf("executor role missing v1.1 tool %q: %v", expected, names)
		}
	}
}

// TestExecutorCannotCallDispatchTool 覆盖协议层双保险：未知工具必须报错而不是静默成功。
func TestExecutorCannotCallDispatchTool(t *testing.T) {
	responses := execute(t, RoleExecutor,
		map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "dispatch_tasks", "arguments": map[string]any{"group_id": "G002"}},
		},
	)
	if len(responses) != 1 || responses[0]["error"] == nil {
		t.Fatalf("calling a role-forbidden tool must yield a JSON-RPC error: %v", responses)
	}
}

// TestTaskIssueSchemaRequiresArguments 覆盖入参校验：缺 task_id / summary 必须报错。
func TestTaskIssueSchemaRequiresArguments(t *testing.T) {
	responses := execute(t, RoleExecutor,
		map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "add_task_issue", "arguments": map[string]any{"task_id": "G002-T02"}},
		},
	)
	result, ok := responses[0]["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected a tool result: %v", responses)
	}
	if result["isError"] != true {
		t.Fatalf("missing summary must be reported as a tool error: %v", result)
	}
}
