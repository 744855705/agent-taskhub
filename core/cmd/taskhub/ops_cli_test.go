package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
)

// captureCLIOutput 捕获命令写入 stdout 的文本与退出码。
func captureCLIOutput(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	old := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = writer
	code := fn()
	_ = writer.Close()
	os.Stdout = old
	raw, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil {
		t.Fatalf("read captured stdout: %v", readErr)
	}
	return code, string(raw)
}

// TestExtractFormatFlag 覆盖全局 --format 的任意位置解析与非法值拒绝。
func TestExtractFormatFlag(t *testing.T) {
	cleaned, format, err := extractFormatFlag([]string{"doctor", "--format", "table"})
	if err != nil || format != "table" || len(cleaned) != 1 || cleaned[0] != "doctor" {
		t.Fatalf("parse --format table: cleaned=%v format=%q err=%v", cleaned, format, err)
	}
	cleaned, format, err = extractFormatFlag([]string{"--format=pretty", "status"})
	if err != nil || format != "pretty" || len(cleaned) != 1 || cleaned[0] != "status" {
		t.Fatalf("parse --format=pretty: cleaned=%v format=%q err=%v", cleaned, format, err)
	}
	if _, format, err := extractFormatFlag([]string{"status"}); err != nil || format != "json" {
		t.Fatalf("default format must be json, got %q err=%v", format, err)
	}
	if _, _, err := extractFormatFlag([]string{"--format", "xml"}); err == nil {
		t.Fatal("invalid --format must be rejected")
	}
	if _, _, err := extractFormatFlag([]string{"--format"}); err == nil {
		t.Fatal("--format without value must be rejected")
	}
}

// TestRenderTableDoctorPayload 覆盖 doctor 列表渲染为对齐 ASCII 表格且非 JSON。
func TestRenderTableDoctorPayload(t *testing.T) {
	payload := map[string]any{
		"ok":      false,
		"summary": doctorSummary{Pass: 1, Warn: 1, Fail: 0},
		"checks": []doctorCheck{
			{Name: "binary_version", Status: "pass", Detail: "version 0.1.1"},
			{Name: "daemon_health", Status: "warn", Detail: "daemon version 0.0.1 differs", FixCmd: "taskhub restart"},
		},
	}
	rendered, ok := renderTable(payload)
	if !ok {
		t.Fatal("doctor payload should render as table")
	}
	if !strings.Contains(rendered, "binary_version") || !strings.Contains(rendered, "daemon_health") {
		t.Fatalf("table missing check names:\n%s", rendered)
	}
	if strings.HasPrefix(strings.TrimSpace(rendered), "{") {
		t.Fatalf("table output must not be JSON:\n%s", rendered)
	}
	if !strings.Contains(rendered, "ok: false") {
		t.Fatalf("table should keep non-list scalar prefix:\n%s", rendered)
	}
	pretty := renderPretty(payload)
	if strings.HasPrefix(strings.TrimSpace(pretty), "{") || !strings.Contains(pretty, "daemon_health") {
		t.Fatalf("pretty output unexpected:\n%s", pretty)
	}
}

// TestParseHumanDuration 覆盖 prune 的天/小时时长解析。
func TestParseHumanDuration(t *testing.T) {
	cases := []struct {
		input string
		want  time.Duration
	}{
		{"30d", 30 * 24 * time.Hour},
		{"720h", 30 * 24 * time.Hour},
		{"1.5d", 36 * time.Hour},
		{"90m", 90 * time.Minute},
	}
	for _, tc := range cases {
		got, err := parseHumanDuration(tc.input)
		if err != nil || got != tc.want {
			t.Fatalf("parseHumanDuration(%q) = %s, %v; want %s", tc.input, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "0d", "abc", "-5h"} {
		if _, err := parseHumanDuration(bad); err == nil {
			t.Fatalf("parseHumanDuration(%q) should fail", bad)
		}
	}
}

// TestDoctorVersionDriftDetection 覆盖 doctor 对运行中版本漂移的 warn + restart 修复提示。
func TestDoctorVersionDriftDetection(t *testing.T) {
	var (
		mu      sync.Mutex
		version = "0.0.1"
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		current := version
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"pid":4242,"version":%q,"addr":"127.0.0.1:1"}`, current)
	}))
	defer ts.Close()
	t.Setenv("TASKHUB_URL", ts.URL)
	t.Setenv("TASKHUB_HOME", t.TempDir())

	check, online := checkDaemonHealth()
	if !online {
		t.Fatalf("daemon should be online: %+v", check)
	}
	if check.Status != "warn" || check.FixCmd != "taskhub restart" {
		t.Fatalf("drift should warn with restart hint: %+v", check)
	}
	if !strings.Contains(check.Detail, "0.0.1") || !strings.Contains(check.Detail, daemon.Version) {
		t.Fatalf("drift detail should mention both versions: %q", check.Detail)
	}

	mu.Lock()
	version = daemon.Version
	mu.Unlock()
	check, online = checkDaemonHealth()
	if !online || check.Status != "pass" {
		t.Fatalf("matching version should pass: %+v", check)
	}
}

// TestDoctorFormatTableOutput 覆盖 taskhub doctor --format table 输出可读表格且不是 JSON。
func TestDoctorFormatTableOutput(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			fmt.Fprintf(w, `{"ok":true,"pid":1,"version":%q,"addr":"127.0.0.1:1"}`, daemon.Version)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()
	t.Setenv("TASKHUB_URL", ts.URL)
	t.Setenv("TASKHUB_HOME", t.TempDir())
	t.Setenv("TASKHUB_NO_AUTOSTART", "1")

	code, out := captureCLIOutput(t, func() int {
		return run([]string{"doctor", "--format", "table"})
	})
	if code != exitOK {
		t.Fatalf("doctor --format table exit=%d out=%s", code, out)
	}
	if !strings.Contains(out, "binary_version") || !strings.Contains(out, "daemon_health") {
		t.Fatalf("doctor table missing expected checks:\n%s", out)
	}
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("doctor --format table must not emit raw JSON:\n%s", out)
	}
}

// TestOpsCommandsSendExpectedRequests 覆盖 prune/logs/backup/config 在线段与 finish-group 的请求映射。
func TestOpsCommandsSendExpectedRequests(t *testing.T) {
	type capturedCall struct {
		method string
		uri    string
		body   string
	}
	var (
		mu    sync.Mutex
		calls []capturedCall
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, capturedCall{method: r.Method, uri: r.URL.RequestURI(), body: string(raw)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			fmt.Fprintf(w, `{"ok":true,"pid":7,"version":%q,"addr":"127.0.0.1:1"}`, daemon.Version)
		case "/api/v1/ops/logs":
			fmt.Fprint(w, `{"ok":true,"path":"x","lines":["line-a"]}`)
		case "/api/v1/ops/prune":
			fmt.Fprint(w, `{"ok":true,"report":{"DryRun":true}}`)
		case "/api/v1/ops/backup":
			fmt.Fprint(w, `{"ok":true,"dest_path":"/tmp/out.db"}`)
		case "/api/v1/config":
			fmt.Fprint(w, `{"ok":true,"path":"p","config":{"scope_enforcement":"strict"}}`)
		case "/api/v1/groups/G1/finish":
			fmt.Fprint(w, `{"ok":true,"result":{"target_branch":"main","strategy":"squash"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	t.Setenv("TASKHUB_HOME", t.TempDir())
	t.Setenv("TASKHUB_URL", ts.URL)
	t.Setenv("TASKHUB_NO_AUTOSTART", "1")

	lastCall := func(path string) (capturedCall, bool) {
		mu.Lock()
		defer mu.Unlock()
		for i := len(calls) - 1; i >= 0; i-- {
			if calls[i].method == http.MethodPost || calls[i].method == http.MethodPut || calls[i].method == http.MethodGet {
				if strings.HasPrefix(calls[i].uri, path) {
					return calls[i], true
				}
			}
		}
		return capturedCall{}, false
	}

	code, out := captureCLIOutput(t, func() int {
		return cmdPrune([]string{"--older-than", "720h", "--dry-run"})
	})
	if code != exitOK || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("prune exit=%d out=%s", code, out)
	}
	call, ok := lastCall("/api/v1/ops/prune")
	if !ok {
		t.Fatal("prune did not call /api/v1/ops/prune")
	}
	var pruneBody map[string]any
	if err := json.Unmarshal([]byte(call.body), &pruneBody); err != nil {
		t.Fatalf("decode prune body: %v (%s)", err, call.body)
	}
	if pruneBody["older_than_days"] != float64(30) || pruneBody["dry_run"] != true {
		t.Fatalf("unexpected prune body: %v", pruneBody)
	}

	code, out = captureCLIOutput(t, func() int {
		return cmdLogs([]string{"-n", "5"})
	})
	if code != exitOK || !strings.Contains(out, "line-a") {
		t.Fatalf("logs exit=%d out=%s", code, out)
	}
	if call, ok := lastCall("/api/v1/ops/logs"); !ok || !strings.Contains(call.uri, "lines=5") {
		t.Fatalf("logs did not call ops/logs?lines=5: %+v", call)
	}

	code, out = captureCLIOutput(t, func() int {
		return cmdBackup([]string{"--out", "/tmp/out.db"})
	})
	if code != exitOK || !strings.Contains(out, "/tmp/out.db") {
		t.Fatalf("backup exit=%d out=%s", code, out)
	}
	if call, ok := lastCall("/api/v1/ops/backup"); !ok || !strings.Contains(call.body, "/tmp/out.db") {
		t.Fatalf("backup request unexpected: %+v", call)
	}

	code, out = captureCLIOutput(t, func() int {
		return cmdConfig([]string{"set", "scope_enforcement", "strict"})
	})
	if code != exitOK || !strings.Contains(out, "strict") {
		t.Fatalf("config set exit=%d out=%s", code, out)
	}
	if call, ok := lastCall("/api/v1/config"); !ok || call.method != http.MethodPut || !strings.Contains(call.body, `"scope_enforcement":"strict"`) {
		t.Fatalf("config set did not PUT config: %+v", call)
	}

	code, out = captureCLIOutput(t, func() int {
		return cmdFinishGroup([]string{"G1", "--strategy", "squash", "--delete-branch"})
	})
	if code != exitOK || !strings.Contains(out, "squash") {
		t.Fatalf("finish-group exit=%d out=%s", code, out)
	}
	if call, ok := lastCall("/api/v1/groups/G1/finish"); !ok || !strings.Contains(call.body, `"delete_branch":true`) {
		t.Fatalf("finish-group request unexpected: %+v", call)
	}
}

// TestConfigOfflineRoundTrip 覆盖离线 config set/show 写盘与读取回环，以及非法键拒绝。
func TestConfigOfflineRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TASKHUB_HOME", home)
	t.Setenv("TASKHUB_URL", "http://127.0.0.1:1")
	t.Setenv("TASKHUB_ADDR", "127.0.0.1:1")
	t.Setenv("TASKHUB_NO_AUTOSTART", "1")

	code, out := captureCLIOutput(t, func() int {
		return cmdConfig([]string{"set", "scope_enforcement", "strict"})
	})
	if code != exitOK {
		t.Fatalf("offline config set exit=%d out=%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(home, "config.json")); err != nil {
		t.Fatalf("config.json not written: %v", err)
	}
	code, out = captureCLIOutput(t, func() int {
		return cmdConfig([]string{"show"})
	})
	if code != exitOK {
		t.Fatalf("config show exit=%d out=%s", code, out)
	}
	var payload struct {
		Config struct {
			ScopeEnforcement string `json:"scope_enforcement"`
		} `json:"config"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("decode config show output: %v (%s)", err, out)
	}
	if payload.Config.ScopeEnforcement != "strict" {
		t.Fatalf("scope_enforcement = %q want strict", payload.Config.ScopeEnforcement)
	}
	if code, _ := captureCLIOutput(t, func() int {
		return cmdConfig([]string{"set", "bogus_key", "x"})
	}); code == exitOK {
		t.Fatal("unknown config key must fail")
	}
}

// TestLogsLocalFallback 覆盖服务不可达或 --local 时直接读取本地 daemon.log。
func TestLogsLocalFallback(t *testing.T) {
	home := t.TempDir()
	logPath := filepath.Join(home, daemon.LogFileName)
	if err := os.WriteFile(logPath, []byte("line-1\nline-2\nline-3\n"), 0o600); err != nil {
		t.Fatalf("write daemon.log: %v", err)
	}
	t.Setenv("TASKHUB_HOME", home)
	t.Setenv("TASKHUB_URL", "http://127.0.0.1:1")
	t.Setenv("TASKHUB_ADDR", "127.0.0.1:1")
	t.Setenv("TASKHUB_NO_AUTOSTART", "1")

	code, out := captureCLIOutput(t, func() int {
		return cmdLogs([]string{"--local", "-n", "2"})
	})
	if code != exitOK {
		t.Fatalf("logs --local exit=%d out=%s", code, out)
	}
	var payload struct {
		OK    bool     `json:"ok"`
		Lines []string `json:"lines"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("decode logs output: %v (%s)", err, out)
	}
	if !payload.OK || len(payload.Lines) != 2 || payload.Lines[0] != "line-2" || payload.Lines[1] != "line-3" {
		t.Fatalf("unexpected local log lines: %v", payload)
	}
	// 服务不可达且未指定 --local 时必须自动回退本地读取。
	code, out = captureCLIOutput(t, func() int {
		return cmdLogs([]string{"-n", "1"})
	})
	if code != exitOK || !strings.Contains(out, "line-3") {
		t.Fatalf("logs fallback exit=%d out=%s", code, out)
	}
}
