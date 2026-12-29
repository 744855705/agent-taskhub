package agentcli_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

func TestSafeMergeJSONMCPConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host", "mcp.json")
	existing := `{
  "theme": "dark",
  "mcpServers": {
    "other": {"command": "other-mcp", "args": ["--flag"], "env": {"A": "1"}}
  },
  "nested": {"count": 2}
}`
	writeTestFile(t, path, existing, 0o640)
	entry := map[string]any{"command": "taskhub-agent", "args": []string{"mcp"}}

	if err := agentcli.SafeMergeJSONMCPConfig(path, "taskhub", entry); err != nil {
		t.Fatalf("SafeMergeJSONMCPConfig: %v", err)
	}
	var document map[string]any
	if err := unmarshalJSON(readTestFile(t, path), &document); err != nil {
		t.Fatalf("parse merged config: %v", err)
	}
	if document["theme"] != "dark" {
		t.Fatalf("theme key lost: %v", document["theme"])
	}
	nested, ok := document["nested"].(map[string]any)
	if !ok || nested["count"] != float64(2) {
		t.Fatalf("nested key changed: %#v", document["nested"])
	}
	servers, ok := document["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("mcpServers missing or not an object: %#v", document["mcpServers"])
	}
	other, ok := servers["other"].(map[string]any)
	if !ok || other["command"] != "other-mcp" {
		t.Fatalf("unrelated mcpServers entry changed: %#v", servers["other"])
	}
	otherArgs, ok := other["args"].([]any)
	if !ok || len(otherArgs) != 1 || otherArgs[0] != "--flag" {
		t.Fatalf("unrelated args changed: %#v", other["args"])
	}
	otherEnv, ok := other["env"].(map[string]any)
	if !ok || otherEnv["A"] != "1" {
		t.Fatalf("unrelated env changed: %#v", other["env"])
	}
	taskhub, ok := servers["taskhub"].(map[string]any)
	if !ok {
		t.Fatalf("taskhub entry missing: %#v", servers["taskhub"])
	}
	if taskhub["command"] != "taskhub-agent" {
		t.Fatalf("taskhub command = %v", taskhub["command"])
	}
	taskhubArgs, ok := taskhub["args"].([]any)
	if !ok || len(taskhubArgs) != 1 || taskhubArgs[0] != "mcp" {
		t.Fatalf("taskhub args = %#v", taskhub["args"])
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("existing config permissions not preserved: %+v err=%v", info, err)
	}

	firstBytes := readTestFile(t, path)
	if err := agentcli.SafeMergeJSONMCPConfig(path, "taskhub", entry); err != nil {
		t.Fatalf("second SafeMergeJSONMCPConfig: %v", err)
	}
	if got := readTestFile(t, path); got != firstBytes {
		t.Fatalf("merge is not idempotent:\n%s\n---\n%s", firstBytes, got)
	}

	if err := agentcli.SafeMergeJSONMCPConfig(path, "taskhub", map[string]any{
		"command": "taskhub-agent",
		"args":    []string{"mcp", "--hub", "local"},
	}); err != nil {
		t.Fatalf("update taskhub entry: %v", err)
	}
	if err := unmarshalJSON(readTestFile(t, path), &document); err != nil {
		t.Fatalf("parse updated config: %v", err)
	}
	servers = document["mcpServers"].(map[string]any)
	if otherAfter := servers["other"].(map[string]any); otherAfter["command"] != "other-mcp" {
		t.Fatalf("unrelated entry changed after update: %#v", otherAfter)
	}
	updatedArgs := servers["taskhub"].(map[string]any)["args"].([]any)
	if len(updatedArgs) != 3 || updatedArgs[1] != "--hub" || updatedArgs[2] != "local" {
		t.Fatalf("taskhub entry not updated: %#v", updatedArgs)
	}
	if document["theme"] != "dark" {
		t.Fatalf("theme key lost after update: %v", document["theme"])
	}

	// Missing config file is created with restrictive permissions.
	newPath := filepath.Join(t.TempDir(), "new", "mcp.json")
	if err := agentcli.SafeMergeJSONMCPConfig(newPath, "taskhub", entry); err != nil {
		t.Fatalf("create new config: %v", err)
	}
	if info, err := os.Stat(newPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("new config permissions = %+v err=%v, want 0600", info, err)
	}
	var created map[string]any
	if err := unmarshalJSON(readTestFile(t, newPath), &created); err != nil {
		t.Fatalf("parse created config: %v", err)
	}
	if _, ok := created["mcpServers"].(map[string]any)["taskhub"]; !ok {
		t.Fatalf("created config missing taskhub entry: %#v", created)
	}

	// mcpServers: null is tolerated and replaced by an object.
	nullPath := filepath.Join(t.TempDir(), "null-servers.json")
	writeTestFile(t, nullPath, `{"mcpServers": null, "keep": true}`, 0o644)
	if err := agentcli.SafeMergeJSONMCPConfig(nullPath, "taskhub", entry); err != nil {
		t.Fatalf("merge with null mcpServers: %v", err)
	}
	var nullDoc map[string]any
	if err := unmarshalJSON(readTestFile(t, nullPath), &nullDoc); err != nil {
		t.Fatalf("parse null-servers config: %v", err)
	}
	if nullDoc["keep"] != true {
		t.Fatalf("keep key lost: %#v", nullDoc)
	}
	if _, ok := nullDoc["mcpServers"].(map[string]any)["taskhub"]; !ok {
		t.Fatalf("taskhub entry missing after null merge: %#v", nullDoc)
	}

	// Bad samples: malformed/unsupported configs must fail without rewriting.
	badCases := []struct {
		name    string
		content string
	}{
		{"malformed json", `{"mcpServers": `},
		{"mcpServers not object", `{"mcpServers": []}`},
		{"trailing data", `{"a": 1} {"b": 2}`},
		{"null document", `null`},
	}
	for _, tc := range badCases {
		badPath := filepath.Join(t.TempDir(), "bad.json")
		writeTestFile(t, badPath, tc.content, 0o644)
		err := agentcli.SafeMergeJSONMCPConfig(badPath, "taskhub", entry)
		if !errors.Is(err, agentcli.ErrInvalidMCPConfig) {
			t.Errorf("%s: error = %v, want ErrInvalidMCPConfig", tc.name, err)
			continue
		}
		if got := readTestFile(t, badPath); got != tc.content {
			t.Errorf("%s: config was modified despite error: %q", tc.name, got)
		}
	}
	if err := agentcli.SafeMergeJSONMCPConfig("", "taskhub", entry); !errors.Is(err, agentcli.ErrInvalidMCPConfig) {
		t.Fatalf("empty config path = %v, want ErrInvalidMCPConfig", err)
	}
	if err := agentcli.SafeMergeJSONMCPConfig(path, "  ", entry); !errors.Is(err, agentcli.ErrInvalidMCPConfig) {
		t.Fatalf("empty server name = %v, want ErrInvalidMCPConfig", err)
	}
	if err := agentcli.SafeMergeJSONMCPConfig(path, "taskhub", nil); !errors.Is(err, agentcli.ErrInvalidMCPConfig) {
		t.Fatalf("nil entry = %v, want ErrInvalidMCPConfig", err)
	}
}
