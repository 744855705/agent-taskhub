package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// helperToolNames 是五个架构师专属 Helper 工具名。
var helperToolNames = []string{
	"helper_inspect",
	"helper_review",
	"helper_test",
	"helper_triage",
	"helper_configure",
}

// TestHelperClientTimeoutDefaultsAndMax 覆盖默认 1800s（30 分钟）、上限 3600s（60 分钟）。
func TestHelperClientTimeoutDefaultsAndMax(t *testing.T) {
	cases := []struct {
		input int
		want  time.Duration
	}{
		{0, 1830 * time.Second},
		{1800, 1830 * time.Second},
		{3600, 3630 * time.Second},
		{3601, 3630 * time.Second},
		{600, 630 * time.Second},
	}
	for _, tc := range cases {
		if got := helperClientTimeout(tc.input); got != tc.want {
			t.Fatalf("helperClientTimeout(%d) = %s, want %s", tc.input, got, tc.want)
		}
	}
}

// TestHelperToolsRoleIsolation 覆盖：5 个 Helper 工具仅出现在 architect 工具集。
func TestHelperToolsRoleIsolation(t *testing.T) {
	architect, err := New(RoleArchitect, "http://127.0.0.1:1", "token", strings.NewReader(""), io.Discard)
	if err != nil {
		t.Fatalf("new architect server: %v", err)
	}
	executor, err := New(RoleExecutor, "http://127.0.0.1:1", "token", strings.NewReader(""), io.Discard)
	if err != nil {
		t.Fatalf("new executor server: %v", err)
	}
	archSet := map[string]bool{}
	for _, name := range architect.Tools() {
		archSet[name] = true
	}
	execSet := map[string]bool{}
	for _, name := range executor.Tools() {
		execSet[name] = true
	}
	for _, name := range helperToolNames {
		if !archSet[name] {
			t.Fatalf("architect MCP missing helper tool %q", name)
		}
		if execSet[name] {
			t.Fatalf("executor MCP must not expose helper tool %q", name)
		}
	}
}

// toolSchema 解析工具的 JSON Schema 便于断言必填与可选字段。
func toolSchema(t *testing.T, server *Server, name string) map[string]any {
	t.Helper()
	for _, tool := range server.architectTools() {
		if tool.Name != name {
			continue
		}
		var schema map[string]any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatalf("decode schema %s: %v", name, err)
		}
		return schema
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func schemaProps(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema has no properties: %v", schema)
	}
	return props
}

func schemaRequired(schema map[string]any) map[string]bool {
	out := map[string]bool{}
	raw, _ := schema["required"].([]any)
	for _, item := range raw {
		if name, ok := item.(string); ok {
			out[name] = true
		}
	}
	return out
}

// TestHelperToolsSchemaContract 覆盖五工具的必填/可选字段契约。
func TestHelperToolsSchemaContract(t *testing.T) {
	server, err := New(RoleArchitect, "http://127.0.0.1:1", "token", strings.NewReader(""), io.Discard)
	if err != nil {
		t.Fatalf("new architect server: %v", err)
	}
	cases := []struct {
		name          string
		optionalProps []string
	}{
		{"helper_inspect", []string{"worktree_path", "focus_paths", "include_git_history", "group_id", "task_id", "timeout_sec"}},
		{"helper_review", []string{"worktree_path", "base_ref", "spec_paths", "focus_paths", "group_id", "task_id", "timeout_sec"}},
		{"helper_test", []string{"worktree_path", "spec_paths", "test_commands", "focus_paths", "group_id", "task_id", "timeout_sec"}},
		{"helper_triage", []string{"worktree_path", "log_paths", "allow_repro", "focus_paths", "group_id", "task_id", "timeout_sec"}},
	}
	for _, tc := range cases {
		schema := toolSchema(t, server, tc.name)
		required := schemaRequired(schema)
		if !required["prompt"] || !required["repo_path"] {
			t.Fatalf("%s must require prompt and repo_path, got %v", tc.name, required)
		}
		props := schemaProps(t, schema)
		for _, prop := range tc.optionalProps {
			if _, ok := props[prop]; !ok {
				t.Fatalf("%s schema missing optional property %q", tc.name, prop)
			}
		}
	}
	configureSchema := toolSchema(t, server, "helper_configure")
	if len(schemaRequired(configureSchema)) != 0 {
		t.Fatalf("helper_configure must not require arguments: %v", configureSchema["required"])
	}
	props := schemaProps(t, configureSchema)
	for _, prop := range []string{"executor", "model", "model_provider", "reasoning_effort"} {
		if _, ok := props[prop]; !ok {
			t.Fatalf("helper_configure schema missing property %q", prop)
		}
	}
}

// mcpRequestCapture 记录 MCP 工具发往后端的 HTTP 请求。
type mcpRequestCapture struct {
	mu     sync.Mutex
	method string
	path   string
	body   map[string]any
}

func (c *mcpRequestCapture) snapshot() (string, string, map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.method, c.path, c.body
}

func newHelperToolServer(t *testing.T) (*Server, *mcpRequestCapture) {
	t.Helper()
	capture := &mcpRequestCapture{}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		capture.mu.Lock()
		capture.method = r.Method
		capture.path = r.URL.Path
		capture.body = body
		capture.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(fake.Close)
	server, err := New(RoleArchitect, fake.URL, "token", strings.NewReader(""), io.Discard)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return server, capture
}

func callArchitectTool(t *testing.T, server *Server, name string, args any) (any, error) {
	t.Helper()
	var raw json.RawMessage
	if args != nil {
		encoded, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("encode args: %v", err)
		}
		raw = encoded
	}
	for _, tool := range server.architectTools() {
		if tool.Name == name {
			return tool.handler(context.Background(), raw)
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil, nil
}

// TestHelperToolsCallMapping 覆盖 MCP 工具到 /api/v1/helper/* 的请求映射。
func TestHelperToolsCallMapping(t *testing.T) {
	server, capture := newHelperToolServer(t)

	cases := []struct {
		name     string
		args     map[string]any
		wantKind string
		wantBody map[string]any
	}{
		{
			name: "helper_inspect",
			args: map[string]any{
				"prompt": "find main", "repo_path": "/tmp/repo", "focus_paths": []string{"main.go"},
				"include_git_history": true, "group_id": "G1", "task_id": "G1-T01", "timeout_sec": 15,
				"worktree_path": "/tmp/repo/.worktrees/G1-T01",
			},
			wantKind: "inspect",
			wantBody: map[string]any{"focus_paths": []any{"main.go"}, "include_git_history": true, "group_id": "G1", "task_id": "G1-T01", "timeout_sec": float64(15), "worktree_path": "/tmp/repo/.worktrees/G1-T01"},
		},
		{
			name:     "helper_review",
			args:     map[string]any{"prompt": "review change", "repo_path": "/tmp/repo", "base_ref": "main", "spec_paths": []string{"SPEC.md"}},
			wantKind: "review",
			wantBody: map[string]any{"base_ref": "main", "spec_paths": []any{"SPEC.md"}},
		},
		{
			name:     "helper_test",
			args:     map[string]any{"prompt": "run tests", "repo_path": "/tmp/repo", "test_commands": []string{"go test ./..."}, "spec_paths": []string{"SPEC.md"}},
			wantKind: "test",
			wantBody: map[string]any{"test_commands": []any{"go test ./..."}, "spec_paths": []any{"SPEC.md"}},
		},
		{
			name:     "helper_triage",
			args:     map[string]any{"prompt": "triage failure", "repo_path": "/tmp/repo", "log_paths": []string{"test.log"}, "allow_repro": false},
			wantKind: "triage",
			wantBody: map[string]any{"log_paths": []any{"test.log"}, "allow_repro": false},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := callArchitectTool(t, server, tc.name, tc.args); err != nil {
				t.Fatalf("call %s: %v", tc.name, err)
			}
			method, path, body := capture.snapshot()
			if method != http.MethodPost || path != "/api/v1/helper/runs" {
				t.Fatalf("unexpected request %s %s", method, path)
			}
			if body["kind"] != tc.wantKind || body["prompt"] != tc.args["prompt"] || body["repo_path"] != tc.args["repo_path"] {
				t.Fatalf("unexpected base body: %v", body)
			}
			for key, want := range tc.wantBody {
				if !reflectEqualJSON(body[key], want) {
					t.Fatalf("body[%q] = %v, want %v", key, body[key], want)
				}
			}
		})
	}

	// triage 未传 allow_repro 时不得凭空写入该字段。
	t.Run("helper_triage omits allow_repro when unset", func(t *testing.T) {
		if _, err := callArchitectTool(t, server, "helper_triage", map[string]any{"prompt": "p", "repo_path": "/tmp/repo"}); err != nil {
			t.Fatalf("call triage: %v", err)
		}
		_, _, body := capture.snapshot()
		if _, exists := body["allow_repro"]; exists {
			t.Fatalf("allow_repro should be omitted: %v", body)
		}
	})

	// helper_configure 无参查询、传参更新、缺参报错。
	t.Run("helper_configure query", func(t *testing.T) {
		if _, err := callArchitectTool(t, server, "helper_configure", map[string]any{}); err != nil {
			t.Fatalf("query route: %v", err)
		}
		method, path, _ := capture.snapshot()
		if method != http.MethodGet || path != "/api/v1/helper/route" {
			t.Fatalf("unexpected query request %s %s", method, path)
		}
	})
	t.Run("helper_configure update", func(t *testing.T) {
		if _, err := callArchitectTool(t, server, "helper_configure", map[string]any{
			"executor": "dsh", "model": "flash", "model_provider": "google", "reasoning_effort": "low",
		}); err != nil {
			t.Fatalf("configure: %v", err)
		}
		method, path, body := capture.snapshot()
		if method != http.MethodPut || path != "/api/v1/helper/route" {
			t.Fatalf("unexpected configure request %s %s", method, path)
		}
		if body["executor_id"] != "dsh" || body["model_id"] != "flash" || body["provider"] != "google" || body["reasoning_effort"] != "low" {
			t.Fatalf("unexpected configure body: %v", body)
		}
	})
	t.Run("helper_configure partial args rejected", func(t *testing.T) {
		if _, err := callArchitectTool(t, server, "helper_configure", map[string]any{"executor": "dsh"}); err == nil {
			t.Fatal("partial configure args must be rejected")
		}
	})
	t.Run("missing required prompt rejected", func(t *testing.T) {
		if _, err := callArchitectTool(t, server, "helper_inspect", map[string]any{"repo_path": "/tmp/repo"}); err == nil {
			t.Fatal("missing prompt must be rejected")
		}
	})
}

// reflectEqualJSON 比较请求体中的 JSON 兼容值（数组/布尔/数字）。
func reflectEqualJSON(got, want any) bool {
	gotRaw, err := json.Marshal(got)
	if err != nil {
		return false
	}
	wantRaw, err := json.Marshal(want)
	if err != nil {
		return false
	}
	return string(gotRaw) == string(wantRaw)
}
