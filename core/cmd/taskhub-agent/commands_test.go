package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

type cliResult struct {
	code   int
	stdout string
	stderr string
}

func runCLI(t *testing.T, args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func decodeJSONOutput(t *testing.T, raw string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode JSON output: %v\nraw: %s", err, raw)
	}
	return payload
}

func setupIsolatedState(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TASKHUB_AGENT_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("TASKHUB_AGENT_INSTALL_DIR", filepath.Join(root, "bin"))
	return root
}

func registerAgent(t *testing.T, host, role, hostConfigDir string) map[string]any {
	t.Helper()
	args := []string{"register", "--host", host, "--role", role}
	if strings.TrimSpace(hostConfigDir) != "" {
		args = append(args, "--host-config", hostConfigDir)
	}
	result := runCLI(t, args...)
	if result.code != 0 {
		t.Fatalf("register %s/%s failed: code=%d stderr=%s", host, role, result.code, result.stderr)
	}
	payload := decodeJSONOutput(t, result.stdout)
	agent, ok := payload["agent"].(map[string]any)
	if !ok {
		t.Fatalf("register output missing agent: %v", payload)
	}
	return agent
}

func TestVersionCommandReportsCapabilities(t *testing.T) {
	setupIsolatedState(t)
	for _, args := range [][]string{{"version"}, {"--version"}} {
		result := runCLI(t, args...)
		if result.code != 0 {
			t.Fatalf("%v failed: code=%d stderr=%s", args, result.code, result.stderr)
		}
		if !strings.Contains(strings.ToLower(result.stdout), "taskhub-agent") {
			t.Fatalf("%v stdout must name taskhub-agent: %s", args, result.stdout)
		}
		payload := decodeJSONOutput(t, result.stdout)
		if payload["version"] != clientVersion || payload["protocol_version"] != protocolVersion {
			t.Fatalf("unexpected version payload: %v", payload)
		}
		caps, ok := payload["capabilities"].([]any)
		if !ok || len(caps) == 0 {
			t.Fatalf("capabilities missing: %v", payload)
		}
	}
}

func TestRegisterAgentsAndHubLifecycle(t *testing.T) {
	setupIsolatedState(t)
	hostConfig := filepath.Join(t.TempDir(), "dsh-config")
	architect := registerAgent(t, "dsh", "architect", hostConfig)
	executor := registerAgent(t, "codex", "executor", "")
	architectID, _ := architect["agent_id"].(string)
	executorID, _ := executor["agent_id"].(string)
	if architectID == "" || executorID == "" || architectID == executorID {
		t.Fatalf("agent ids must be distinct and non-empty: %v %v", architect, executor)
	}
	if architect["host"] != "dsh" || architect["role"] != "architect" {
		t.Fatalf("unexpected architect identity: %v", architect)
	}

	// Host declaration must never contain a credential.
	declarationPath := filepath.Join(hostConfig, "agent.json")
	rawDeclaration, err := os.ReadFile(declarationPath)
	if err != nil {
		t.Fatalf("read host declaration: %v", err)
	}
	if !strings.Contains(string(rawDeclaration), architectID) {
		t.Fatalf("host declaration missing agent id: %s", rawDeclaration)
	}
	if strings.Contains(strings.ToLower(string(rawDeclaration)), "token") {
		t.Fatalf("host declaration must not contain token fields: %s", rawDeclaration)
	}

	// Re-registering the same host+role is idempotent.
	again := registerAgent(t, "dsh", "architect", "")
	if again["agent_id"] != architectID {
		t.Fatalf("idempotent register returned %v, want %s", again["agent_id"], architectID)
	}

	agentsResult := runCLI(t, "agents")
	if agentsResult.code != 0 {
		t.Fatalf("agents failed: %s", agentsResult.stderr)
	}
	agentsPayload := decodeJSONOutput(t, agentsResult.stdout)
	agents, _ := agentsPayload["agents"].([]any)
	if len(agents) != 2 {
		t.Fatalf("agents = %#v, want 2 identities", agentsPayload["agents"])
	}

	// Hub add / list / use / remove closed loop.
	if result := runCLI(t, "hub", "add", "http://127.0.0.1:7420", "--name", "local"); result.code != 0 {
		t.Fatalf("hub add local failed: %s", result.stderr)
	}
	if result := runCLI(t, "hub", "add", "https://hub.example.test", "--name", "cloud"); result.code != 0 {
		t.Fatalf("hub add cloud failed: %s", result.stderr)
	}
	listResult := runCLI(t, "hub", "list")
	if listResult.code != 0 {
		t.Fatalf("hub list failed: %s", listResult.stderr)
	}
	listPayload := decodeJSONOutput(t, listResult.stdout)
	hubs, _ := listPayload["hubs"].([]any)
	if len(hubs) != 2 || listPayload["default_hub"] != "local" {
		t.Fatalf("unexpected hub list: %v", listPayload)
	}
	if result := runCLI(t, "hub", "use", "cloud"); result.code != 0 {
		t.Fatalf("hub use failed: %s", result.stderr)
	}
	listPayload = decodeJSONOutput(t, runCLI(t, "hub", "list").stdout)
	if listPayload["default_hub"] != "cloud" {
		t.Fatalf("default_hub = %v, want cloud", listPayload["default_hub"])
	}
	if result := runCLI(t, "hub", "remove", "cloud"); result.code != 0 {
		t.Fatalf("hub remove failed: %s", result.stderr)
	}
	listPayload = decodeJSONOutput(t, runCLI(t, "hub", "list").stdout)
	if remaining, _ := listPayload["hubs"].([]any); len(remaining) != 1 {
		t.Fatalf("hubs after remove = %v, want 1", listPayload["hubs"])
	}

	// Bad samples must fail loudly instead of silently succeeding.
	if result := runCLI(t, "register", "--host", "dsh", "--role", "admin"); result.code == 0 {
		t.Fatalf("invalid role should fail, stdout=%s", result.stdout)
	}
	if result := runCLI(t, "hub", "add", "not-a-url"); result.code == 0 {
		t.Fatalf("invalid hub URL should fail, stdout=%s", result.stdout)
	}
	if result := runCLI(t, "agents", "extra"); result.code == 0 {
		t.Fatalf("agents with positional args should fail")
	}
}

type fakeHub struct {
	server    *httptest.Server
	mu        sync.Mutex
	tokens    map[string]string // token -> "role:agent_id"
	authSeen  []string
	helloSeen []map[string]any
	waitToken string
	streamTag string
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	hub := &fakeHub{tokens: make(map[string]string), waitToken: "super-secret-wait-token", streamTag: "pending-token-1"}
	hub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/nodes/hello":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			hub.mu.Lock()
			hub.helloSeen = append(hub.helloSeen, body)
			hub.mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"node_id":"node_1","pending_token":"` + hub.streamTag + `","status":"pending"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/nodes/pending/stream":
			if r.Header.Get("Authorization") != "Bearer "+hub.streamTag {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: authorization\ndata: {\"node_id\":\"node_1\",\"token\":\"" + hub.waitToken + "\"}\n\n"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/nodes/exchange":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			code, _ := body["code"].(string)
			if code == "bad-code" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid or expired pairing code"}`))
				return
			}
			role, _ := body["role"].(string)
			agentID, _ := body["agent_id"].(string)
			token := "tok-" + role + "-" + agentID
			hub.mu.Lock()
			hub.tokens[token] = role + ":" + agentID
			hub.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "token": token, "node_id": "node_" + agentID})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"0.2.0","protocol_version":"v1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/groups":
			auth := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			hub.mu.Lock()
			hub.authSeen = append(hub.authSeen, auth)
			identity, ok := hub.tokens[auth]
			hub.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"node token rejected"}`))
				return
			}
			parts := strings.SplitN(identity, ":", 2)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "role": parts[0], "agent_id": parts[1], "groups": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	t.Cleanup(hub.server.Close)
	return hub
}

func TestMultiRoleTokenIsolationAndHubPair(t *testing.T) {
	setupIsolatedState(t)
	architect := registerAgent(t, "dsh", "architect", "")
	executor := registerAgent(t, "codex", "executor", "")
	architectID, _ := architect["agent_id"].(string)
	executorID, _ := executor["agent_id"].(string)

	hub := newFakeHub(t)
	if result := runCLI(t, "hub", "add", hub.server.URL, "--name", "local"); result.code != 0 {
		t.Fatalf("hub add failed: %s", result.stderr)
	}

	for _, pair := range []struct {
		agentID string
		code    string
	}{{architectID, "code-arch"}, {executorID, "code-exec"}} {
		result := runCLI(t, "hub", "pair", "local", "--agent", pair.agentID, "--code", pair.code)
		if result.code != 0 {
			t.Fatalf("hub pair %s failed: %s", pair.agentID, result.stderr)
		}
		if strings.Contains(result.stdout, "tok-") || strings.Contains(result.stderr, "tok-") {
			t.Fatalf("pair output must never echo the node token: %s%s", result.stdout, result.stderr)
		}
	}
	badPair := runCLI(t, "hub", "pair", "local", "--agent", architectID, "--code", "bad-code")
	if badPair.code == 0 || !strings.Contains(badPair.stderr, "pairing code") {
		t.Fatalf("bad pairing code should fail with hub error, code=%d stderr=%s", badPair.code, badPair.stderr)
	}

	store, err := agentcli.NewStore("")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	hubs, err := store.ListHubs()
	if err != nil || len(hubs) != 1 {
		t.Fatalf("ListHubs = %v err=%v", hubs, err)
	}
	archCredential, err := store.LoadCredential(hubs[0].HubID, architectID)
	if err != nil {
		t.Fatalf("load architect credential: %v", err)
	}
	execCredential, err := store.LoadCredential(hubs[0].HubID, executorID)
	if err != nil {
		t.Fatalf("load executor credential: %v", err)
	}
	if archCredential.Token == execCredential.Token {
		t.Fatal("architect and executor credentials must be isolated")
	}
	if archCredential.Role != agentcli.RoleArchitect || execCredential.Role != agentcli.RoleExecutor {
		t.Fatalf("credential roles mismatch: %+v %+v", archCredential, execCredential)
	}
	archPath, _ := store.CredentialPath(hubs[0].HubID, architectID)
	execPath, _ := store.CredentialPath(hubs[0].HubID, executorID)
	if archPath == execPath {
		t.Fatal("credential files must be stored per agent")
	}
	for _, path := range []string{archPath, execPath} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("credential %q must be 0600: info=%v err=%v", path, info, err)
		}
	}

	// Each identity must send only its own token; the fake hub rejects unknown tokens.
	for _, expected := range []struct {
		agentID string
		role    string
	}{
		{architectID, "architect"},
		{executorID, "executor"},
	} {
		result := runCLI(t, "task", "list-groups", "--hub", "local", "--agent", expected.agentID)
		if result.code != 0 {
			t.Fatalf("task list-groups for %s failed: %s", expected.agentID, result.stderr)
		}
		payload := decodeJSONOutput(t, result.stdout)
		if payload["role"] != expected.role || payload["agent_id"] != expected.agentID {
			t.Fatalf("list-groups used wrong identity: %v", payload)
		}
	}
	hub.mu.Lock()
	seen := append([]string(nil), hub.authSeen...)
	hub.mu.Unlock()
	if len(seen) != 2 || seen[0] == seen[1] {
		t.Fatalf("expected two distinct Authorization tokens, saw %v", seen)
	}

	// hub test reports reachability and authorization without any secret output.
	testResult := runCLI(t, "hub", "test", "local", "--agent", architectID)
	if testResult.code != 0 {
		t.Fatalf("hub test failed: %s", testResult.stderr)
	}
	testPayload := decodeJSONOutput(t, testResult.stdout)
	if testPayload["reachable"] != true || testPayload["authorized"] != true || testPayload["hub_version"] != "0.2.0" {
		t.Fatalf("unexpected hub test payload: %v", testPayload)
	}

	// An unbound identity must not silently reuse another identity's token.
	stranger := registerAgent(t, "antigravity", "executor", "")
	strangerID, _ := stranger["agent_id"].(string)
	missingCred := runCLI(t, "task", "list-groups", "--hub", "local", "--agent", strangerID)
	if missingCred.code == 0 || !strings.Contains(missingCred.stderr, "credential not found") {
		t.Fatalf("unbound identity should fail with missing credential: code=%d stderr=%s", missingCred.code, missingCred.stderr)
	}
}

func TestHubWaitAuthStreamsTokenWithoutEcho(t *testing.T) {
	setupIsolatedState(t)
	agent := registerAgent(t, "dsh", "executor", "")
	agentID, _ := agent["agent_id"].(string)
	hub := newFakeHub(t)
	if result := runCLI(t, "hub", "add", hub.server.URL, "--name", "local"); result.code != 0 {
		t.Fatalf("hub add failed: %s", result.stderr)
	}
	result := runCLI(t, "hub", "wait-auth", "local", "--agent", agentID)
	if result.code != 0 {
		t.Fatalf("hub wait-auth failed: %s", result.stderr)
	}
	if strings.Contains(result.stdout, hub.waitToken) || strings.Contains(result.stderr, hub.waitToken) {
		t.Fatal("wait-auth output must never echo the node token")
	}
	payload := decodeJSONOutput(t, result.stdout)
	if payload["authorized"] != true || payload["node_id"] != "node_1" {
		t.Fatalf("unexpected wait-auth payload: %v", payload)
	}
	hub.mu.Lock()
	hellos := append([]map[string]any(nil), hub.helloSeen...)
	hub.mu.Unlock()
	if len(hellos) != 1 || hellos[0]["agent_id"] != agentID || hellos[0]["protocol_version"] != protocolVersion {
		t.Fatalf("unexpected node hello payloads: %v", hellos)
	}
	store, err := agentcli.NewStore("")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	hubs, err := store.ListHubs()
	if err != nil || len(hubs) != 1 {
		t.Fatalf("ListHubs: %v err=%v", hubs, err)
	}
	credential, err := store.LoadCredential(hubs[0].HubID, agentID)
	if err != nil {
		t.Fatalf("LoadCredential: %v", err)
	}
	if credential.Token != hub.waitToken {
		t.Fatalf("saved token does not match streamed token")
	}
}

func TestWorkspaceInspectEmptyAndMissingFolders(t *testing.T) {
	setupIsolatedState(t)
	emptyFolder := filepath.Join(t.TempDir(), "empty-project")
	if err := os.MkdirAll(emptyFolder, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	result := runCLI(t, "workspace", "inspect", "--dir", emptyFolder)
	if result.code != 0 {
		t.Fatalf("inspect empty folder failed: %s", result.stderr)
	}
	payload := decodeJSONOutput(t, result.stdout)
	workspace, _ := payload["workspace"].(map[string]any)
	if workspace["exists"] != true || workspace["folder_name"] != "empty-project" || workspace["is_git_repo"] != false {
		t.Fatalf("unexpected empty workspace snapshot: %v", workspace)
	}

	missing := filepath.Join(t.TempDir(), "does-not-exist")
	result = runCLI(t, "workspace", "inspect", "--dir", missing)
	if result.code == 0 {
		t.Fatalf("inspect missing folder should fail, stdout=%s", result.stdout)
	}
	if !strings.Contains(result.stderr, "does not exist") {
		t.Fatalf("missing folder error not reported: %s", result.stderr)
	}
	if errorPayload := decodeJSONOutput(t, strings.TrimSpace(result.stderr)); errorPayload["ok"] != false {
		t.Fatalf("missing folder error payload malformed: %v", errorPayload)
	}

	plainFile := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(plainFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	result = runCLI(t, "workspace", "inspect", "--dir", plainFile)
	if result.code == 0 || !strings.Contains(result.stderr, "not a directory") {
		t.Fatalf("inspect plain file should fail with not-a-directory: code=%d stderr=%s", result.code, result.stderr)
	}
}

func TestInstallPluginAndUninstallHost(t *testing.T) {
	root := setupIsolatedState(t)
	pluginDir := filepath.Join(root, "plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin: %v", err)
	}
	manifest := `{
  "package_type": "plugin",
  "version": "0.2.0",
  "host": "dsh",
  "default_role": "executor",
  "files": ["plugin.js"],
  "mcp_config": {"server_name": "taskhub", "entry": {"command": "taskhub-agent", "args": ["mcp"]}}
}`
	if err := os.WriteFile(filepath.Join(pluginDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.js"), []byte("export default {};\n"), 0o644); err != nil {
		t.Fatalf("write plugin file: %v", err)
	}
	installResult := runCLI(t, "install", "--plugin", pluginDir, "--role", "executor")
	if installResult.code != 0 {
		t.Fatalf("install failed: %s", installResult.stderr)
	}
	payload := decodeJSONOutput(t, installResult.stdout)
	binary, _ := payload["binary"].(map[string]any)
	if binary["action"] != "installed" {
		t.Fatalf("unexpected binary install result: %v", binary)
	}
	agent, _ := payload["agent"].(map[string]any)
	if agent["host"] != "dsh" || agent["role"] != "executor" {
		t.Fatalf("unexpected installed agent: %v", agent)
	}
	agentID, _ := agent["agent_id"].(string)
	targetBinary := filepath.Join(root, "bin", "taskhub-agent")
	hostDir := filepath.Join(root, "home", ".dsh", "taskhub")
	if _, err := os.Stat(targetBinary); err != nil {
		t.Fatalf("installed binary missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "plugin.js")); err != nil {
		t.Fatalf("plugin file was not installed: %v", err)
	}
	mcpRaw, err := os.ReadFile(filepath.Join(hostDir, "mcp.json"))
	if err != nil {
		t.Fatalf("mcp.json missing: %v", err)
	}
	var mcpDoc map[string]any
	if err := json.Unmarshal(mcpRaw, &mcpDoc); err != nil {
		t.Fatalf("parse mcp.json: %v", err)
	}
	servers, _ := mcpDoc["mcpServers"].(map[string]any)
	entry, _ := servers["taskhub"].(map[string]any)
	if entry["command"] != targetBinary {
		t.Fatalf("mcp entry must point at installed binary %q: %v", targetBinary, entry)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "taskhub-agent-install.json")); err != nil {
		t.Fatalf("install marker missing: %v", err)
	}

	uninstallResult := runCLI(t, "uninstall", "--host", "dsh")
	if uninstallResult.code != 0 {
		t.Fatalf("uninstall failed: %s", uninstallResult.stderr)
	}
	uninstallPayload := decodeJSONOutput(t, uninstallResult.stdout)
	removed, _ := uninstallPayload["agents_removed"].([]any)
	if len(removed) != 1 || removed[0] != agentID {
		t.Fatalf("agents_removed = %v, want [%s]", uninstallPayload["agents_removed"], agentID)
	}
	if uninstallPayload["binary_removed"] != true {
		t.Fatalf("binary_removed = %v, want true when no agents remain", uninstallPayload["binary_removed"])
	}
	if _, err := os.Stat(targetBinary); !os.IsNotExist(err) {
		t.Fatalf("binary should be removed after last host uninstall: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "plugin.js")); !os.IsNotExist(err) {
		t.Fatalf("plugin file should be removed on uninstall: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "mcp.json")); !os.IsNotExist(err) {
		t.Fatalf("exclusive mcp.json should be removed when our entry was the only one: err=%v", err)
	}
}

func TestConnectLoopEmitsStructuredEvents(t *testing.T) {
	var mu sync.Mutex
	hellos := 0
	authHeader := ""
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes/hello" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		hellos++
		authHeader = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"node_id":"node_9","status":"authorized"}`))
	}))
	defer hub.Close()
	var stdout, stderr bytes.Buffer
	e := newEnv(&stdout, &stderr)
	target := &hubTarget{
		Hub:        &agentcli.HubProfile{Alias: "local", URL: hub.URL, HubID: "hub_1"},
		Agent:      &agentcli.AgentIdentity{AgentID: "agent_1", Role: agentcli.RoleExecutor},
		Credential: &agentcli.NodeCredential{Token: "token-connect-1"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := e.connectLoop(ctx, target, target.Credential, 10*time.Millisecond); err != nil {
		t.Fatalf("connectLoop: %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, `"event":"connected"`) || !strings.Contains(output, `"event":"heartbeat"`) {
		t.Fatalf("connect output missing structured events: %s", output)
	}
	mu.Lock()
	defer mu.Unlock()
	if hellos == 0 || authHeader != "Bearer token-connect-1" {
		t.Fatalf("heartbeat did not authenticate with the agent token: hellos=%d header=%q", hellos, authHeader)
	}
}

func TestSourceHasNoLegacyBinaryName(t *testing.T) {
	forbidden := "taskhub-" + "node"
	files := []string{
		"main.go",
		"commands.go",
		"client.go",
		filepath.Join("..", "..", "internal", "agentui", "server.go"),
		filepath.Join("..", "..", "internal", "agentui", "static", "index.html"),
	}
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %q: %v", name, err)
		}
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("%s must not mention the legacy binary name", name)
		}
	}
}
