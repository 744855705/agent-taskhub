package web

import (
	"bytes"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestEmbeddedStaticAssets 验证 //go:embed 的核心静态文件齐全、非空且不含外链。
func TestEmbeddedStaticAssets(t *testing.T) {
	required := []string{"index.html", "app.css", "app.js"}
	for _, name := range required {
		data, err := FS.ReadFile(name)
		if err != nil {
			t.Fatalf("embedded %s missing: %v", name, err)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
	}
	externalRef := regexp.MustCompile(`(?i)(?:src|href)\s*=\s*["']\s*(?:https?:)?//`)
	err := fs.WalkDir(FS, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		data, readErr := FS.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if len(bytes.TrimSpace(data)) == 0 {
			t.Errorf("embedded %s is empty", path)
		}
		lower := bytes.ToLower(data)
		if bytes.Contains(lower, []byte("http://")) || bytes.Contains(lower, []byte("https://")) {
			t.Errorf("embedded %s contains external HTTP reference", path)
		}
		if externalRef.Match(data) {
			t.Errorf("embedded %s references an external src/href", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded assets: %v", err)
	}
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	lowerHTML := strings.ToLower(string(html))
	for _, keyword := range []string{"wecom", "escalated"} {
		if !strings.Contains(lowerHTML, keyword) {
			t.Fatalf("index.html missing keyword %q", keyword)
		}
	}
	page := string(html)
	for _, ref := range []string{`href="/app.css"`, `src="/app.js"`} {
		if !strings.Contains(page, ref) {
			t.Fatalf("index.html missing local asset reference %s", ref)
		}
	}
}

// TestBinaryServesEmbeddedConsoleFromOutsideRepo 从临时目录启动真实二进制，验证资源不依赖工作目录。
func TestBinaryServesEmbeddedConsoleFromOutsideRepo(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	coreDir := filepath.Dir(filepath.Dir(sourceFile))
	workDir := t.TempDir()
	binary := filepath.Join(workDir, "taskhub-test")
	build := exec.Command("go", "build", "-o", binary, "./cmd/taskhub")
	build.Dir = coreDir
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build taskhub binary: %v\n%s", err, output)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release reserved port: %v", err)
	}
	runDir := t.TempDir()
	homeDir := t.TempDir()
	serverCmd := exec.Command(binary, "serve", "--addr", addr)
	serverCmd.Dir = runDir
	serverCmd.Env = append(os.Environ(), "TASKHUB_HOME="+homeDir)
	var output bytes.Buffer
	serverCmd.Stdout = &output
	serverCmd.Stderr = &output
	if err := serverCmd.Start(); err != nil {
		t.Fatalf("start taskhub binary: %v", err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- serverCmd.Wait() }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		if serverCmd.Process != nil {
			_ = serverCmd.Process.Kill()
		}
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
		}
	}
	defer stop()

	baseURL := "http://" + addr
	client := &http.Client{Timeout: 2 * time.Second}
	ready := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, reqErr := client.Get(baseURL + "/api/v1/health")
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		stop()
		t.Fatalf("server did not become healthy from non-repo cwd; output=%s", output.String())
	}

	indexResp, err := client.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET / from built binary: %v", err)
	}
	indexBody, err := io.ReadAll(indexResp.Body)
	_ = indexResp.Body.Close()
	if err != nil {
		t.Fatalf("read index response: %v", err)
	}
	if indexResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d want 200", indexResp.StatusCode)
	}
	if !strings.Contains(indexResp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / content-type = %q want text/html", indexResp.Header.Get("Content-Type"))
	}
	var uiCookie *http.Cookie
	for _, cookie := range indexResp.Cookies() {
		if cookie.Name == "taskhub_ui" {
			uiCookie = cookie
		}
	}
	if uiCookie == nil || !uiCookie.HttpOnly || uiCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("GET / must issue HttpOnly SameSite=Strict taskhub_ui cookie, got %#v", uiCookie)
	}
	html := string(indexBody)
	for _, marker := range []string{"TaskHub 本地控制台", "/app.css", "/app.js"} {
		if !strings.Contains(html, marker) {
			t.Fatalf("index response missing %q", marker)
		}
	}

	assetPattern := regexp.MustCompile(`(?:src|href)\s*=\s*["'](/[^"']+)["']`)
	seen := map[string]bool{}
	for _, match := range assetPattern.FindAllStringSubmatch(html, -1) {
		asset := match[1]
		if seen[asset] {
			continue
		}
		seen[asset] = true
		assetResp, reqErr := client.Get(baseURL + asset)
		if reqErr != nil {
			t.Fatalf("GET %s: %v", asset, reqErr)
		}
		assetBody, readErr := io.ReadAll(assetResp.Body)
		_ = assetResp.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", asset, readErr)
		}
		if assetResp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d want 200", asset, assetResp.StatusCode)
		}
		if len(bytes.TrimSpace(assetBody)) == 0 {
			t.Fatalf("GET %s returned empty body", asset)
		}
		contentType := assetResp.Header.Get("Content-Type")
		if strings.HasSuffix(asset, ".css") && !strings.Contains(contentType, "text/css") {
			t.Fatalf("GET %s content-type = %q want text/css", asset, contentType)
		}
		if strings.HasSuffix(asset, ".js") && !strings.Contains(contentType, "javascript") {
			t.Fatalf("GET %s content-type = %q want javascript", asset, contentType)
		}
	}
	for _, asset := range []string{"/app.css", "/app.js"} {
		if !seen[asset] {
			t.Fatalf("index page did not reference local asset %s", asset)
		}
	}

	apiResp, err := client.Get(baseURL + "/api/v1/does-not-exist")
	if err != nil {
		t.Fatalf("GET unknown API: %v", err)
	}
	apiBody, err := io.ReadAll(apiResp.Body)
	_ = apiResp.Body.Close()
	if err != nil {
		t.Fatalf("read unknown API response: %v", err)
	}
	if apiResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown API status = %d want 404", apiResp.StatusCode)
	}
	if !strings.Contains(apiResp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("unknown API content-type = %q want JSON", apiResp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(apiBody), `"code":"not_found"`) {
		t.Fatalf("unknown API body missing not_found code: %s", apiBody)
	}
	stop()
}

// TestConsoleV20ExecutorPanelMarkers 验证 v2.0 执行器在线面板、归属筛选与归属展示入口已内嵌。
func TestConsoleV20ExecutorPanelMarkers(t *testing.T) {
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	js, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	page := string(html)
	for _, marker := range []string{`id="executor-strip"`, `id="filter-architect"`, `id="filter-executor"`, `id="filters-reset"`} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing %s", marker)
		}
	}
	script := string(js)
	for _, marker := range []string{"/api/v1/executors", "owner_architect", "target_executor", "default_executor", "已轻推", "detail-message-interrupt", "/interrupt"} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing %s", marker)
		}
	}
	lower := strings.ToLower(script)
	if strings.Contains(lower, "takeover") || strings.Contains(script, "转移归属") || strings.Contains(script, "接盘") {
		t.Fatalf("app.js must not expose ownership transfer UI")
	}
}

// TestConsoleAbandonedTerminalMarkers 验证 v3 终态「已终止」标签、计数与筛选入口已内嵌。
func TestConsoleAbandonedTerminalMarkers(t *testing.T) {
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	js, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	page := string(html)
	for _, marker := range []string{`data-group-status="abandoned"`, `id="gcount-abandoned"`, `已终止`} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing %s", marker)
		}
	}
	script := string(js)
	for _, marker := range []string{"group_abandoned", "abandoned: \"⛔ 已终止\"", "isTerminalGroupStatus", "groupStatusBadgeClass"} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing %s", marker)
		}
	}
}

// TestConsoleHelperTabMarkers 验证 v2.2 Helper 助手独立页签、helper 能力徽标与全量留痕复核入口已内嵌。
func TestConsoleHelperTabMarkers(t *testing.T) {
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	js, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	page := string(html)
	for _, marker := range []string{
		`data-tab="helper"`,
		`id="tab-helper"`,
		`id="helper-kind-filter"`,
		`id="helper-status-filter"`,
		`id="helper-runs-list"`,
		`id="helper-run-detail"`,
		`data-helper-detail-tab="result"`,
		`data-helper-detail-tab="files"`,
		`data-helper-detail-tab="commands"`,
		`data-helper-detail-tab="transcript"`,
	} {
		if !strings.Contains(page, marker) {
			t.Fatalf("index.html missing %s", marker)
		}
	}
	if strings.Contains(page, `id="helper-route-card"`) || strings.Contains(page, `id="helper-route-save"`) {
		t.Fatalf("index.html must not contain default helper route config form")
	}
	script := string(js)
	for _, marker := range []string{
		`{ key: "helper", label: "Helper" }`,
		"/api/v1/helper/runs",
		"/api/v1/executors",
		"/artifact",
		"result.md",
		"accessed_files.json",
		"commands.json",
		"transcript.jsonl",
		"workspace_mutated",
		"data-helper-detail-tab",
	} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing %s", marker)
		}
	}
	if strings.Contains(script, "/api/v1/helper/route") {
		t.Fatalf("app.js must not call removed /api/v1/helper/route endpoint")
	}
	if strings.Contains(script, "console.") {
		t.Fatalf("app.js must not contain console.*")
	}
	for name, content := range map[string]string{"index.html": page, "app.js": script} {
		lower := strings.ToLower(content)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("%s must not contain external HTTP reference", name)
		}
	}
}
