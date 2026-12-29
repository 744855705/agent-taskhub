package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/db"
)

// captureStdout 捕获 run() 打印到 stdout 的 JSON 输出。
func captureStdout(t *testing.T, fn func() int) (string, int) {
	t.Helper()
	old := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("create stdout pipe: %v", err)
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
	return string(raw), code
}

func decodeJSONOutput(t *testing.T, raw string) map[string]any {
	t.Helper()
	parsed := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("decode JSON output %q: %v", raw, err)
	}
	return parsed
}

// TestInstallUninstallIdempotentRoundTrip 覆盖原生 install/uninstall：
// 新目录安装、目标已为更高版本时不降级覆盖、卸载后文件移除且数据目录保留。
func TestInstallUninstallIdempotentRoundTrip(t *testing.T) {
	installDir := t.TempDir()
	raw, code := captureStdout(t, func() int {
		return run([]string{"install", "--dir", installDir})
	})
	if code != exitOK {
		t.Fatalf("install failed: code=%d output=%s", code, raw)
	}
	payload := decodeJSONOutput(t, raw)
	if payload["ok"] != true {
		t.Fatalf("install payload not ok: %v", payload)
	}
	target := filepath.Join(installDir, installedTaskhubName())
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		t.Fatalf("installed binary missing: %v", err)
	}
	src, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	srcBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read source binary: %v", err)
	}
	targetBytes, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read installed binary: %v", err)
	}
	if string(srcBytes) != string(targetBytes) {
		t.Fatalf("installed binary differs from source binary")
	}

	// 目标已报告更高版本时必须跳过，绝不降级覆盖。
	newer := []byte("#!/bin/sh\necho 9.9.9\n")
	if err := os.WriteFile(target, newer, 0o755); err != nil {
		t.Fatalf("write newer stub: %v", err)
	}
	raw, code = captureStdout(t, func() int {
		return run([]string{"install", "--dir", installDir})
	})
	if code != exitOK {
		t.Fatalf("repeat install failed: code=%d output=%s", code, raw)
	}
	payload = decodeJSONOutput(t, raw)
	if payload["action"] != "skipped" {
		t.Fatalf("repeat install should skip newer target, got %v", payload["action"])
	}
	stillStub, err := os.ReadFile(target)
	if err != nil || string(stillStub) != string(newer) {
		t.Fatalf("newer target was overwritten: %v", err)
	}

	raw, code = captureStdout(t, func() int {
		return run([]string{"uninstall", "--dir", installDir})
	})
	if code != exitOK {
		t.Fatalf("uninstall failed: code=%d output=%s", code, raw)
	}
	payload = decodeJSONOutput(t, raw)
	if payload["removed"] != true {
		t.Fatalf("uninstall did not remove target: %v", payload)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("target still exists after uninstall: %v", err)
	}
}

// TestVersionCommand 覆盖服务端 version 子命令输出稳定 JSON。
func TestVersionCommand(t *testing.T) {
	raw, code := captureStdout(t, func() int {
		return run([]string{"version"})
	})
	if code != exitOK {
		t.Fatalf("version failed: code=%d output=%s", code, raw)
	}
	payload := decodeJSONOutput(t, raw)
	if payload["ok"] != true || payload["version"] == "" {
		t.Fatalf("unexpected version payload: %v", payload)
	}
}

// TestAuthInitAndOfflineNodeCommands 覆盖 auth init（含 --force 重置）与离线
// auth node list/approve/pairing-code/rotate/revoke 直连本机数据库的闭环。
func TestAuthInitAndOfflineNodeCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TASKHUB_HOME", home)
	t.Setenv("TASKHUB_NO_AUTOSTART", "1")
	t.Setenv("TASKHUB_ADDR", "127.0.0.1:1")
	t.Setenv("TASKHUB_URL", "http://127.0.0.1:1")

	raw, code := captureStdout(t, func() int {
		return run([]string{"auth", "init"})
	})
	if code != exitOK {
		t.Fatalf("auth init failed: code=%d output=%s", code, raw)
	}
	initPayload := decodeJSONOutput(t, raw)
	adminKey, _ := initPayload["admin_key"].(string)
	if !strings.HasPrefix(adminKey, "tha_") || len(adminKey) < 24 {
		t.Fatalf("auth init did not return a generated admin key: %v", initPayload)
	}
	if _, code := captureStdout(t, func() int { return run([]string{"auth", "init"}) }); code == exitOK {
		t.Fatalf("second auth init without --force should fail")
	}
	if _, code := captureStdout(t, func() int { return run([]string{"auth", "init", "--force"}) }); code != exitOK {
		t.Fatalf("auth init --force should succeed")
	}

	store, err := db.Open(filepath.Join(home, "taskhub.db"))
	if err != nil {
		t.Fatalf("open taskhub db: %v", err)
	}
	if err := store.UpsertAgentNode(context.Background(), db.AgentNode{
		NodeID: "node-cli", Role: "executor", HostApp: "dsh", AgentID: "agent-cli", Hostname: "cli-host",
	}); err != nil {
		_ = store.Close()
		t.Fatalf("seed agent node: %v", err)
	}
	_ = store.Close()

	raw, code = captureStdout(t, func() int { return run([]string{"auth", "node", "list"}) })
	if code != exitOK || !strings.Contains(raw, "node-cli") {
		t.Fatalf("auth node list offline failed: code=%d output=%s", code, raw)
	}
	raw, code = captureStdout(t, func() int { return run([]string{"auth", "node", "approve", "node-cli"}) })
	if code != exitOK {
		t.Fatalf("auth node approve offline failed: code=%d output=%s", code, raw)
	}
	approved := decodeJSONOutput(t, raw)
	token, _ := approved["node_token"].(string)
	if !strings.HasPrefix(token, "thn_") {
		t.Fatalf("offline approve returned invalid token: %v", approved)
	}
	raw, code = captureStdout(t, func() int { return run([]string{"auth", "node", "pairing-code", "node-cli"}) })
	if code != exitOK {
		t.Fatalf("auth node pairing-code offline failed: code=%d output=%s", code, raw)
	}
	pairing := decodeJSONOutput(t, raw)
	if codeValue, _ := pairing["pairing_code"].(string); !strings.HasPrefix(codeValue, "thp_") {
		t.Fatalf("offline pairing-code returned invalid code: %v", pairing)
	}
	raw, code = captureStdout(t, func() int { return run([]string{"auth", "node", "rotate", "node-cli"}) })
	if code != exitOK {
		t.Fatalf("auth node rotate offline failed: code=%d output=%s", code, raw)
	}
	rotated := decodeJSONOutput(t, raw)
	if rotated["node_token"] == token {
		t.Fatalf("rotate must issue a new token")
	}
	raw, code = captureStdout(t, func() int { return run([]string{"auth", "node", "revoke", "node-cli"}) })
	if code != exitOK || !strings.Contains(raw, "revoked") {
		t.Fatalf("auth node revoke offline failed: code=%d output=%s", code, raw)
	}
	raw, code = captureStdout(t, func() int { return run([]string{"auth", "session", "list"}) })
	if code != exitOK || !strings.Contains(raw, "sessions") {
		t.Fatalf("auth session list offline failed: code=%d output=%s", code, raw)
	}
}

// TestGitCommandRejectsBadUsage 覆盖 git 子命令对非法调用的用法错误。
func TestGitCommandRejectsBadUsage(t *testing.T) {
	if code := run([]string{"git", "hook"}); code != exitError {
		t.Fatalf("git hook without pre-receive should fail with %d, got %d", exitError, code)
	}
	if code := run([]string{"auth", "unknown"}); code != exitError {
		t.Fatalf("unknown auth subcommand should fail with %d, got %d", exitError, code)
	}
}
