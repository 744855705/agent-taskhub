package model_test

import (
	"encoding/json"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// TestV11LiteralValues v1.1 常量字面量必须与 TASK.md 契约逐字一致（DB 列值直接复用）。
func TestV11LiteralValues(t *testing.T) {
	cases := map[string]string{
		model.DispatchGated:        "gated",
		model.DispatchAuto:         "auto",
		model.IssueOpen:            "open",
		model.IssueResolved:        "resolved",
		model.IssueWontfix:         "wontfix",
		model.IssueSourceArchitect: "architect",
		model.IssueSourceExecutor:  "executor",
		model.SeverityBlocker:      "blocker",
		model.SeveritySuggestion:   "suggestion",
		model.SeverityDeferred:     "deferred",
	}
	for got, want := range cases {
		if got != want {
			t.Fatalf("literal mismatch: got %q want %q", got, want)
		}
	}
}

// TestV11Validators 取值校验必须严格白名单，空串与未知值一律拒绝。
func TestV11Validators(t *testing.T) {
	if !model.IsValidDispatchMode(model.DispatchGated) || !model.IsValidDispatchMode(model.DispatchAuto) {
		t.Fatal("gated/auto must be valid dispatch modes")
	}
	for _, bad := range []string{"", "bogus", "GATED", "gated "} {
		if model.IsValidDispatchMode(bad) {
			t.Fatalf("dispatch mode %q must be rejected", bad)
		}
	}
	for _, bad := range []string{"", "closed", "OPEN"} {
		if model.IsValidIssueStatus(bad) {
			t.Fatalf("issue status %q must be rejected", bad)
		}
	}
	for _, bad := range []string{"", "human", "system"} {
		if model.IsValidIssueSource(bad) {
			t.Fatalf("issue source %q must be rejected", bad)
		}
	}
	for _, bad := range []string{"", "critical", "minor"} {
		if model.IsValidSeverity(bad) {
			t.Fatalf("severity %q must be rejected", bad)
		}
	}
}

// TestTaskIssueJSONTags TaskIssue 的 JSON tag 必须全部 snake_case 且字段齐全。
func TestTaskIssueJSONTags(t *testing.T) {
	raw, err := json.Marshal(model.TaskIssue{})
	if err != nil {
		t.Fatalf("marshal TaskIssue: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal TaskIssue: %v", err)
	}
	want := []string{
		"issue_id", "task_id", "group_id", "source", "severity",
		"location", "summary", "status", "resolution", "created_at", "updated_at",
	}
	if len(decoded) != len(want) {
		t.Fatalf("expected %d json fields, got %d: %s", len(want), len(decoded), raw)
	}
	for _, key := range want {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("missing json field %q in %s", key, raw)
		}
	}
}

// TestGroupTaskV11FieldsSerialized 新字段必须以契约要求的 snake_case tag 出现在 JSON 中。
func TestGroupTaskV11FieldsSerialized(t *testing.T) {
	groupRaw, err := json.Marshal(model.Group{})
	if err != nil {
		t.Fatalf("marshal Group: %v", err)
	}
	var group map[string]any
	if err := json.Unmarshal(groupRaw, &group); err != nil {
		t.Fatalf("unmarshal Group: %v", err)
	}
	if _, ok := group["dispatch_mode"]; !ok {
		t.Fatalf("Group missing dispatch_mode: %s", groupRaw)
	}

	taskRaw, err := json.Marshal(model.Task{})
	if err != nil {
		t.Fatalf("marshal Task: %v", err)
	}
	var task map[string]any
	if err := json.Unmarshal(taskRaw, &task); err != nil {
		t.Fatalf("unmarshal Task: %v", err)
	}
	for _, key := range []string{"effective_base_commit", "merge_commit", "report_rev"} {
		if _, ok := task[key]; !ok {
			t.Fatalf("Task missing %q: %s", key, taskRaw)
		}
	}
}
