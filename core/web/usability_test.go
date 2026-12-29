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

// TestUsabilityModulesEmbeddedAndOffline 验证 4 个离线模块已内嵌、非空且无外链/console 调用。
func TestUsabilityModulesEmbeddedAndOffline(t *testing.T) {
	modules := []string{"dag_graph.js", "diff_viewer.js", "ops_panel.js", "metrics_panel.js"}
	for _, name := range modules {
		raw, err := web.FS.ReadFile("modules/" + name)
		if err != nil {
			t.Fatalf("embed modules/%s: %v", name, err)
		}
		text := string(raw)
		if len(strings.TrimSpace(text)) <= 100 {
			t.Fatalf("module %s looks empty (%d bytes)", name, len(text))
		}
		lower := strings.ToLower(text)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("module %s must not contain external HTTP reference", name)
		}
		if strings.Contains(text, "console.") {
			t.Fatalf("module %s must not contain console.*", name)
		}
	}
	html, err := web.FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := string(html)
	for _, marker := range []string{
		"/modules/dag_graph.js",
		"/modules/diff_viewer.js",
		"/modules/ops_panel.js",
		"/modules/metrics_panel.js",
		`id="group-page-dag"`,
		`id="group-page-metrics"`,
		`id="metrics-overview-card"`,
		`id="ops-config-card"`,
		`id="ops-logs-card"`,
		`id="ops-maintenance-card"`,
		`id="shell-hooks-card"`,
	} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing %s", marker)
		}
	}
}

// TestUsabilityModuleRoutes 验证 /modules/{name} 正常模块 200 + javascript，非法名与路径穿越 404。
func TestUsabilityModuleRoutes(t *testing.T) {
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
	client := ts.Client()

	for _, name := range []string{"dag_graph.js", "diff_viewer.js", "ops_panel.js", "metrics_panel.js"} {
		resp, err := client.Get(ts.URL + "/modules/" + name)
		if err != nil {
			t.Fatalf("GET /modules/%s: %v", name, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read /modules/%s: %v", name, readErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /modules/%s status = %d want 200", name, resp.StatusCode)
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
			t.Fatalf("GET /modules/%s content-type = %q want javascript", name, resp.Header.Get("Content-Type"))
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET /modules/%s cache-control = %q want no-store", name, resp.Header.Get("Cache-Control"))
		}
		embedded, err := web.FS.ReadFile("modules/" + name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if string(body) != string(embedded) {
			t.Fatalf("GET /modules/%s body does not match embedded file", name)
		}
	}

	badPaths := []string{
		"/modules/..%2F..%2Fsecret.js",
		"/modules/%2E%2E%2Fsecret.js",
		"/modules/..%5Csecret.js",
		"/modules/dag_graph.txt",
		"/modules/sub/dag_graph.js",
		"/modules/missing.js",
	}
	for _, path := range badPaths {
		resp, err := client.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d want 404 (body=%s)", path, resp.StatusCode, string(body))
		}
		if !strings.Contains(string(body), `"not_found"`) {
			t.Fatalf("GET %s body missing not_found code: %s", path, string(body))
		}
	}
}
