package daemon

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestEnsureTokensCreatesDistinctHexTokens 覆盖双 Token 契约：
// 32 字节随机 hex、0600、互不相等、重复调用幂等。
func TestEnsureTokensCreatesDistinctHexTokens(t *testing.T) {
	home := t.TempDir()
	architect, executor, err := EnsureTokens(home)
	if err != nil {
		t.Fatalf("ensure tokens: %v", err)
	}
	for name, token := range map[string]string{"architect": architect, "executor": executor} {
		if len(token) != tokenBytes*2 {
			t.Fatalf("%s token should be %d hex chars, got %d", name, tokenBytes*2, len(token))
		}
		if _, err := hex.DecodeString(token); err != nil {
			t.Fatalf("%s token is not hex: %v", name, err)
		}
	}
	if architect == executor {
		t.Fatal("architect and executor tokens must differ")
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{ArchitectTokenFile, ExecutorTokenFile} {
			info, err := os.Stat(filepath.Join(home, name))
			if err != nil {
				t.Fatalf("stat %s: %v", name, err)
			}
			if mode := info.Mode().Perm(); mode != 0o600 {
				t.Fatalf("%s should be 0600, got %o", name, mode)
			}
		}
	}

	againArchitect, againExecutor, err := EnsureTokens(home)
	if err != nil {
		t.Fatalf("ensure tokens twice: %v", err)
	}
	if againArchitect != architect || againExecutor != executor {
		t.Fatal("EnsureTokens must be idempotent and reuse existing tokens")
	}
}

// TestNormalizeAddrRejectsNonLoopback 覆盖「只监听 127.0.0.1」的安全红线。
func TestNormalizeAddrRejectsNonLoopback(t *testing.T) {
	for _, raw := range []string{"0.0.0.0:7420", "192.168.1.5:7420", ":7420", "127.0.0.1", ""} {
		if _, err := NormalizeAddr(raw); err == nil {
			t.Fatalf("addr %q must be rejected", raw)
		}
	}
	for _, raw := range []string{"127.0.0.1:7420", "localhost:7420", "127.0.0.1:0"} {
		if _, err := NormalizeAddr(raw); err != nil {
			t.Fatalf("addr %q should be accepted: %v", raw, err)
		}
	}
}

// TestEnsureDaemonRespectsAutostartSwitch 覆盖「禁用自拉起时绝不偷偷起进程」。
func TestEnsureDaemonRespectsAutostartSwitch(t *testing.T) {
	t.Setenv(noAutoStartEnv, "1")
	if err := EnsureDaemon(context.Background(), t.TempDir(), "127.0.0.1:0"); err == nil {
		t.Fatal("EnsureDaemon must refuse when autostart is disabled")
	}
}

// TestWaitHealthyTimesOut 覆盖探活超时路径（绝不对不可达服务无限等待）。
func TestWaitHealthyTimesOut(t *testing.T) {
	start := time.Now()
	if err := WaitHealthy(context.Background(), "http://127.0.0.1:1", 300*time.Millisecond); err == nil {
		t.Fatal("WaitHealthy should fail for an unreachable endpoint")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("WaitHealthy took too long: %s", elapsed)
	}
}

// TestExpandHomeAndHomeDir 覆盖 TASKHUB_HOME 解析口径。
func TestExpandHomeAndHomeDir(t *testing.T) {
	t.Setenv("TASKHUB_HOME", "~/custom-taskhub-home")
	home := HomeDir()
	if filepath.Base(home) != "custom-taskhub-home" {
		t.Fatalf("unexpected home dir resolution: %s", home)
	}
	if !filepath.IsAbs(home) {
		t.Fatalf("home dir should be absolute: %s", home)
	}
	t.Setenv("TASKHUB_ADDR", "127.0.0.1:7500")
	if got := Addr(); got != "127.0.0.1:7500" {
		t.Fatalf("Addr should honour TASKHUB_ADDR, got %s", got)
	}
	t.Setenv("TASKHUB_URL", "http://127.0.0.1:7500/")
	if got := BaseURL(); got != "http://127.0.0.1:7500" {
		t.Fatalf("BaseURL should trim the trailing slash, got %s", got)
	}
}
