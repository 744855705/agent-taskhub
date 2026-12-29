package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// TestNormalizeAddrValidatesListenAddress 覆盖 2.0 监听地址校验：允许 0.0.0.0 / 局域网 IP / 回环，拒绝缺端口或非法地址。
func TestNormalizeAddrRejectsNonLoopback(t *testing.T) {
	for _, raw := range []string{":7420", "127.0.0.1", "", "bad host:7420"} {
		if _, err := NormalizeAddr(raw); err == nil {
			t.Fatalf("addr %q must be rejected", raw)
		}
	}
	for _, raw := range []string{"0.0.0.0:7420", "192.168.1.5:7420", "127.0.0.1:7420", "localhost:7420", "127.0.0.1:0"} {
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

// TestVersionDrifted 覆盖版本漂移判定：空版本与同版本不漂移，不同版本漂移。
func TestVersionDrifted(t *testing.T) {
	if Version != "2.0.0" {
		t.Fatalf("binary Version = %q, want 2.0.0", Version)
	}
	if Commit == "" {
		t.Fatal("Commit must have a default value")
	}
	if VersionDrifted("") {
		t.Fatal("empty running version must not be treated as drift")
	}
	if VersionDrifted(Version) {
		t.Fatal("same version must not drift")
	}
	if !VersionDrifted("0.0.9") {
		t.Fatal("different running version must be detected as drift")
	}
}

// TestProbeHealthInfoParsesDetails 覆盖健康详情解析与不可达/非 200 降级。
func TestProbeHealthInfoParsesDetails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":         true,
			"pid":        4321,
			"uptime_sec": 17,
			"version":    "2.0.0",
			"commit":     "abc1234",
			"addr":       "127.0.0.1:7420",
		})
	}))
	defer server.Close()

	info, ok := ProbeHealthInfo(context.Background(), server.URL)
	if !ok || info == nil {
		t.Fatal("ProbeHealthInfo should succeed for healthy server")
	}
	if info.PID != 4321 || info.UptimeSec != 17 || info.Version != "2.0.0" ||
		info.Commit != "abc1234" || info.Addr != "127.0.0.1:7420" {
		t.Fatalf("unexpected health info: %+v", info)
	}
	if !ProbeHealth(context.Background(), server.URL) {
		t.Fatal("ProbeHealth should succeed for healthy server")
	}
	if _, ok := ProbeHealthInfo(context.Background(), "http://127.0.0.1:1"); ok {
		t.Fatal("unreachable endpoint must not report healthy")
	}
}

// TestProbeHealthInfoRejectsNotOK 覆盖 ok=false 或非 200 均视为不健康。
func TestProbeHealthInfoRejectsNotOK(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "version": "2.0.0"})
	}))
	defer server.Close()
	if _, ok := ProbeHealthInfo(context.Background(), server.URL); ok {
		t.Fatal("ok=false payload must not be healthy")
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	if _, ok := ProbeHealthInfo(context.Background(), bad.URL); ok {
		t.Fatal("500 response must not be healthy")
	}
}
