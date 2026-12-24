package main

import (
	"testing"
)

// TestOwnerToolsIncludeArchitectMessageStatus 覆盖契约模块 2：watch 的判定集合
// 必须包含 architect_message，否则执行端收不到架构师自由消息。
func TestTerminalStatusesIncludeArchitectMessage(t *testing.T) {
	if _, ok := terminalStatuses[statusArchitectMessage]; !ok {
		t.Fatalf("terminalStatuses must contain %q: %v", statusArchitectMessage, terminalStatuses)
	}
}

// TestEventRecordMatchesArchitectMessage 覆盖契约：事件类型 architect_message
// 必须被 watch 判定为命中，且状态保持 architect_message 不被任务状态覆盖。
func TestEventRecordMatchesArchitectMessage(t *testing.T) {
	record := eventRecord{
		EventType:  statusArchitectMessage,
		Status:     statusArchitectMessage,
		TaskStatus: "in_progress",
		Message:    "补充验证空输入场景",
		IssueIDs:   []string{"ISS-01"},
	}
	if !record.matches(terminalStatuses) {
		t.Fatal("architect_message must be a terminal watch status")
	}
	if record.effectiveStatus() != statusArchitectMessage {
		t.Fatalf("effective status must stay architect_message, got %q", record.effectiveStatus())
	}

	payload := decisionPayload(record, watchOptions{target: "G002-T02"})
	if payload["status"] != statusArchitectMessage {
		t.Fatalf("decision payload must not be overridden by task status: %v", payload)
	}
	if payload["message"] != "补充验证空输入场景" {
		t.Fatalf("decision payload must carry the message: %v", payload)
	}
	issues, _ := payload["issue_ids"].([]string)
	if len(issues) != 1 || issues[0] != "ISS-01" {
		t.Fatalf("decision payload must carry issue ids: %v", payload)
	}
}

// TestEventRecordWithoutMessageOmitsFields 覆盖：普通事件不应凭空出现消息字段。
func TestEventRecordWithoutMessageOmitsFields(t *testing.T) {
	record := eventRecord{
		EventType: "task_claimed",
		Status:    "planning",
	}
	payload := decisionPayload(record, watchOptions{target: "G002-T02"})
	if _, exists := payload["message"]; exists {
		t.Fatalf("task_claimed payload should not carry a message: %v", payload)
	}
	if _, exists := payload["issue_ids"]; exists {
		t.Fatalf("task_claimed payload should not carry issue ids: %v", payload)
	}
	if payload["status"] != "planning" {
		t.Fatalf("status should stay planning, got %v", payload["status"])
	}
}
