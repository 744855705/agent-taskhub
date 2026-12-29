package web_test

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/server"
	"github.com/744855705/agent-taskhub/core/web"
)

// TestAuthNodesPanelEmbeddedAndOffline 验证节点授权面板模块已内嵌、无外链且页面挂载点齐全。
func TestAuthNodesPanelEmbeddedAndOffline(t *testing.T) {
	raw, err := web.FS.ReadFile("modules/auth_nodes_panel.js")
	if err != nil {
		t.Fatalf("embed modules/auth_nodes_panel.js: %v", err)
	}
	text := string(raw)
	if len(strings.TrimSpace(text)) <= 200 {
		t.Fatalf("auth_nodes_panel.js looks empty (%d bytes)", len(text))
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
		t.Fatalf("auth_nodes_panel.js must not contain external HTTP reference")
	}
	if strings.Contains(text, "console.") {
		t.Fatalf("auth_nodes_panel.js must not contain console.*")
	}
	pageRaw, err := web.FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := string(pageRaw)
	for _, marker := range []string{
		"/modules/auth_nodes_panel.js",
		`id="tab-nodes"`,
		`id="nodes-filter-status"`,
		`id="nodes-filter-role"`,
		`id="nodes-filter-online"`,
		`id="admin-login-modal"`,
		`id="admin-key-input"`,
		`id="task-page-git"`,
		`id="task-page-git-body"`,
	} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing %s", marker)
		}
	}
}

// TestAuthNodesModuleRoute 验证新模块可由内嵌静态路由正常下发。
func TestAuthNodesModuleRoute(t *testing.T) {
	srv, err := server.New(server.Options{
		HomeDir:        t.TempDir(),
		Addr:           "127.0.0.1:0",
		Version:        "test",
		ArchitectToken: "test-architect-token-not-a-secret",
		ExecutorToken:  "test-executor-token-not-a-secret",
		Logger:         log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Logf("close server: %v", err)
		}
	})
	resp, err := ts.Client().Get(ts.URL + "/modules/auth_nodes_panel.js")
	if err != nil {
		t.Fatalf("GET /modules/auth_nodes_panel.js: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read module body: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /modules/auth_nodes_panel.js status = %d want 200", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("content-type = %q want javascript", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control = %q want no-store", resp.Header.Get("Cache-Control"))
	}
	embedded, err := web.FS.ReadFile("modules/auth_nodes_panel.js")
	if err != nil {
		t.Fatalf("read embedded module: %v", err)
	}
	if string(body) != string(embedded) {
		t.Fatalf("GET /modules/auth_nodes_panel.js body does not match embedded file")
	}
}
