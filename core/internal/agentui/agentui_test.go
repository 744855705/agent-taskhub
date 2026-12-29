package agentui_test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
	"github.com/744855705/agent-taskhub/core/internal/agentui"
)

func newTestUI(t *testing.T) (*agentcli.Store, string) {
	t.Helper()
	store, err := agentcli.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "dsh", Role: agentcli.RoleExecutor}); err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	ui, err := agentui.New(store)
	if err != nil {
		t.Fatalf("agentui.New: %v", err)
	}
	ui.SetVersion("0.2.0-test")
	testServer := httptest.NewServer(ui.Handler())
	t.Cleanup(testServer.Close)
	return store, testServer.URL
}

func apiCall(t *testing.T, method, endpoint string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, endpoint, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	return resp.StatusCode, payload
}

func TestSettingsPageHasNoExternalReferences(t *testing.T) {
	_, baseURL := newTestUI(t)
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	html := string(raw)
	for _, forbidden := range []string{"http://", "https://", "//cdn", "<script src=", "<link ", "@import"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("settings page must not reference external assets, found %q", forbidden)
		}
	}
	for _, required := range []string{"Hub 绑定", "本机身份", "等待一键授权", "粘贴配对码", "测试连接", "解绑"} {
		if !strings.Contains(html, required) {
			t.Fatalf("settings page missing required control text %q", required)
		}
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("CSP header missing loopback-only default-src: %q", csp)
	}
}

func TestSettingsListenerBindsLoopbackOnly(t *testing.T) {
	store, err := agentcli.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ui, err := agentui.New(store)
	if err != nil {
		t.Fatalf("agentui.New: %v", err)
	}
	listener, baseURL, err := ui.Listen(0)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer listener.Close()
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.Equal(net.ParseIP(agentui.LoopbackHost)) {
		t.Fatalf("listener bound to %v, want %s", listener.Addr(), agentui.LoopbackHost)
	}
	if !strings.HasPrefix(baseURL, "http://127.0.0.1:") {
		t.Fatalf("baseURL = %q, want loopback address", baseURL)
	}
}

func TestHubCRUDAndTestConnectionAPI(t *testing.T) {
	store, baseURL := newTestUI(t)

	// The fake Hub serves health and pairing-code exchange.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"0.2.0","protocol_version":"v1"}`))
		case "/api/v1/nodes/exchange":
			_, _ = w.Write([]byte(`{"ok":true,"token":"node-token-pair-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	// Add two Hubs.
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": hub.URL, "alias": "primary"}); code != http.StatusCreated {
		t.Fatalf("add hub status = %d payload=%v", code, payload)
	}
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": "http://127.0.0.1:65530", "alias": "backup"}); code != http.StatusCreated {
		t.Fatalf("add second hub status = %d payload=%v", code, payload)
	}
	code, payload := apiCall(t, http.MethodGet, baseURL+"/api/v1/hubs", nil)
	if code != http.StatusOK {
		t.Fatalf("list hubs status = %d payload=%v", code, payload)
	}
	hubs, _ := payload["hubs"].([]any)
	if len(hubs) != 2 {
		t.Fatalf("hubs = %#v, want 2 entries", payload["hubs"])
	}
	if payload["default_hub"] != "primary" {
		t.Fatalf("default_hub = %v, want primary", payload["default_hub"])
	}

	// Set default and verify persistence.
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs/backup/default", nil); code != http.StatusOK || payload["default_hub"] != "backup" {
		t.Fatalf("set default status = %d payload=%v", code, payload)
	}
	if def, err := store.DefaultHub(); err != nil || def.Alias != "backup" {
		t.Fatalf("store default hub = %+v err=%v, want backup", def, err)
	}

	agents, err := store.ListAgents()
	if err != nil || len(agents) != 1 {
		t.Fatalf("ListAgents = %+v err=%v, want 1", agents, err)
	}
	agentID := agents[0].AgentID

	// Test connection succeeds against a healthy Hub even before authorization.
	code, payload = apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/"+agentID+"/hubs/primary/test", nil)
	if code != http.StatusOK {
		t.Fatalf("test connection status = %d payload=%v", code, payload)
	}
	if payload["reachable"] != true || payload["authorized"] != false || payload["hub_version"] != "0.2.0" {
		t.Fatalf("unexpected test result: %v", payload)
	}

	// Pairing code exchange saves an isolated credential, then test reports authorized.
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/"+agentID+"/hubs/primary/pair", map[string]any{"code": "pair-code-1"}); code != http.StatusOK {
		t.Fatalf("pair status = %d payload=%v", code, payload)
	}
	hubProfiles, err := store.ListHubs()
	if err != nil {
		t.Fatalf("ListHubs: %v", err)
	}
	var primaryID string
	for _, profile := range hubProfiles {
		if profile.Alias == "primary" {
			primaryID = profile.HubID
		}
	}
	if primaryID == "" {
		t.Fatal("primary hub id not found")
	}
	credential, err := store.LoadCredential(primaryID, agentID)
	if err != nil {
		t.Fatalf("LoadCredential: %v", err)
	}
	if credential.Token != "node-token-pair-1" || credential.Role != agentcli.RoleExecutor {
		t.Fatalf("unexpected credential %+v", credential)
	}
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/"+agentID+"/hubs/primary/test", nil); code != http.StatusOK || payload["authorized"] != true {
		t.Fatalf("test connection after pair status = %d payload=%v", code, payload)
	}

	// Unbind only removes that credential.
	if code, payload := apiCall(t, http.MethodDelete, baseURL+"/api/v1/agents/"+agentID+"/hubs/primary/credential", nil); code != http.StatusOK || payload["unbound"] != true {
		t.Fatalf("unbind status = %d payload=%v", code, payload)
	}
	if _, err := store.LoadCredential(primaryID, agentID); err == nil {
		t.Fatal("credential should be deleted after unbind")
	}

	// Remove Hub and confirm it is gone; removing an unknown alias yields 404.
	if code, payload := apiCall(t, http.MethodDelete, baseURL+"/api/v1/hubs/primary", nil); code != http.StatusOK {
		t.Fatalf("remove hub status = %d payload=%v", code, payload)
	}
	if code, _ := apiCall(t, http.MethodDelete, baseURL+"/api/v1/hubs/primary", nil); code != http.StatusNotFound {
		t.Fatalf("remove missing hub status = %d, want 404", code)
	}
	if code, _ := apiCall(t, http.MethodPost, baseURL+"/api/v1/hubs", map[string]any{"url": "not a url"}); code != http.StatusBadRequest {
		t.Fatalf("add invalid hub status = %d, want 400", code)
	}

	// Unreachable Hub reports ok=false without crashing the UI server.
	if code, payload := apiCall(t, http.MethodPost, baseURL+"/api/v1/agents/"+agentID+"/hubs/backup/test", nil); code != http.StatusOK || payload["ok"] != false {
		t.Fatalf("test unreachable hub status = %d payload=%v", code, payload)
	}
}
