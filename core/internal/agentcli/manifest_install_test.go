package agentcli_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

func TestParseManifest(t *testing.T) {
	serverJSON := `{
  "package_type": "server",
  "version": "1.2.3",
  "files": ["taskhub", {"source": "web", "target": "web", "host": "dsh"}]
}`
	serverManifest, err := agentcli.ParseManifest([]byte(serverJSON))
	if err != nil {
		t.Fatalf("ParseManifest server: %v", err)
	}
	if serverManifest.PackageType != "server" || serverManifest.Version != "1.2.3" || serverManifest.Host != "" {
		t.Fatalf("unexpected server manifest %+v", serverManifest)
	}
	if len(serverManifest.Files) != 2 {
		t.Fatalf("unexpected files %+v", serverManifest.Files)
	}
	if serverManifest.Files[0].Source != "taskhub" || serverManifest.Files[0].Target != "taskhub" {
		t.Fatalf("string manifest file = %+v", serverManifest.Files[0])
	}
	if serverManifest.Files[1].Source != "web" || serverManifest.Files[1].Target != "web" || serverManifest.Files[1].Host != "dsh" {
		t.Fatalf("object manifest file = %+v", serverManifest.Files[1])
	}

	pluginJSON := `{
  "package_type": "plugin",
  "version": "v2.0.0",
  "host": "DSH",
  "default_role": "executor",
  "files": ["plugin"],
  "mcp_config": {
    "server_name": "taskhub",
    "entry": {"command": "taskhub-agent", "args": ["mcp"]}
  }
}`
	pluginManifest, err := agentcli.ParseManifest([]byte(pluginJSON))
	if err != nil {
		t.Fatalf("ParseManifest plugin: %v", err)
	}
	if pluginManifest.PackageType != "plugin" || pluginManifest.Host != "dsh" || pluginManifest.DefaultRole != "executor" {
		t.Fatalf("unexpected plugin manifest %+v", pluginManifest)
	}
	if pluginManifest.MCPConfig == nil || pluginManifest.MCPConfig.ServerName != "taskhub" {
		t.Fatalf("unexpected mcp_config %+v", pluginManifest.MCPConfig)
	}
	if got, _ := pluginManifest.MCPConfig.Entry["command"].(string); got != "taskhub-agent" {
		t.Fatalf("mcp entry command = %v", pluginManifest.MCPConfig.Entry["command"])
	}
	args, ok := pluginManifest.MCPConfig.Entry["args"].([]any)
	if !ok || len(args) != 1 || args[0] != "mcp" {
		t.Fatalf("mcp entry args = %#v", pluginManifest.MCPConfig.Entry["args"])
	}

	bareMCPJSON := `{
  "package_type": "plugin",
  "version": "1.0.0",
  "host": "dsh",
  "mcp_config": {"command": "taskhub-agent", "args": ["mcp"]}
}`
	bareManifest, err := agentcli.ParseManifest([]byte(bareMCPJSON))
	if err != nil {
		t.Fatalf("ParseManifest bare mcp_config: %v", err)
	}
	if bareManifest.MCPConfig == nil || bareManifest.MCPConfig.ServerName != "taskhub" || bareManifest.MCPConfig.Entry["command"] != "taskhub-agent" {
		t.Fatalf("bare mcp_config = %+v", bareManifest.MCPConfig)
	}

	path := filepath.Join(t.TempDir(), "manifest.json")
	writeTestFile(t, path, pluginJSON, 0o644)
	loaded, err := agentcli.LoadManifest(path)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if loaded.Version != pluginManifest.Version || loaded.Host != pluginManifest.Host {
		t.Fatalf("LoadManifest mismatch: %+v", loaded)
	}
	if _, err := agentcli.LoadManifest(filepath.Join(t.TempDir(), "missing.json")); !errors.Is(err, agentcli.ErrInvalidManifest) {
		t.Fatalf("LoadManifest missing = %v, want ErrInvalidManifest", err)
	}

	badManifests := []struct {
		name string
		body string
	}{
		{"invalid json", `{"package_type":`},
		{"unknown package type", `{"package_type":"bundle","version":"1.0.0"}`},
		{"plugin without host", `{"package_type":"plugin","version":"1.0.0"}`},
		{"invalid host", `{"package_type":"plugin","version":"1.0.0","host":"../evil"}`},
		{"invalid default role", `{"package_type":"plugin","version":"1.0.0","host":"dsh","default_role":"admin"}`},
		{"invalid version", `{"package_type":"server","version":"abc"}`},
		{"traversal file", `{"package_type":"plugin","version":"1.0.0","host":"dsh","files":["../escape.sh"]}`},
		{"absolute file", `{"package_type":"plugin","version":"1.0.0","host":"dsh","files":["/etc/passwd"]}`},
		{"windows absolute file", `{"package_type":"plugin","version":"1.0.0","host":"dsh","files":["C:/evil.exe"]}`},
		{"empty file entry", `{"package_type":"plugin","version":"1.0.0","host":"dsh","files":[{}]}`},
		{"empty mcp config", `{"package_type":"plugin","version":"1.0.0","host":"dsh","mcp_config":{}}`},
	}
	for _, tc := range badManifests {
		if _, err := agentcli.ParseManifest([]byte(tc.body)); !errors.Is(err, agentcli.ErrInvalidManifest) {
			t.Errorf("%s: ParseManifest = %v, want ErrInvalidManifest", tc.name, err)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b    string
		want    int
		wantErr bool
	}{
		{"1.0.0", "1.0.0", 0, false},
		{"1.2.0", "1.10.0", -1, false},
		{"v2.0.0", "1.9.9", 1, false},
		{"1.0.0-beta", "1.0.0", -1, false},
		{"1.0.0-beta.2", "1.0.0-beta.10", -1, false},
		{"1.0.0+build5", "1.0.0", 0, false},
		{"1.0", "1.0.0", 0, false},
		{"1.0.0-alpha", "1.0.0-beta", -1, false},
		{"2", "1.9.9", 1, false},
		{"abc", "1.0.0", 0, true},
		{"1.0.0", "1.0.0-", 0, true},
	}
	for _, tc := range cases {
		got, err := agentcli.CompareVersions(tc.a, tc.b)
		if tc.wantErr {
			if err == nil {
				t.Errorf("CompareVersions(%q, %q) expected error, got %d", tc.a, tc.b, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("CompareVersions(%q, %q) error: %v", tc.a, tc.b, err)
			continue
		}
		if got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestInstallBinaryIdempotent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake POSIX shell binaries are not executable on Windows")
	}
	store := newTestStore(t)
	hub, err := store.AddHub("http://127.0.0.1:7420", "local")
	if err != nil {
		t.Fatalf("AddHub: %v", err)
	}
	agent, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "dsh", Role: "executor"})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hub.HubID, AgentID: agent.AgentID, Role: "executor", Token: "thn_exec-token",
	}); err != nil {
		t.Fatalf("SaveCredential: %v", err)
	}
	stateBefore := snapshotDir(t, store.StateDir())

	srcDir := t.TempDir()
	src2 := filepath.Join(srcDir, "taskhub-agent-2.0.0")
	writeFakeBinary(t, src2, "2.0.0")
	src3 := filepath.Join(srcDir, "taskhub-agent-3.0.0")
	writeFakeBinary(t, src3, "3.0.0")
	target := filepath.Join(t.TempDir(), "bin", "taskhub-agent")

	// 1. Not installed -> install.
	result, err := agentcli.InstallBinaryIdempotent(src2, target, "2.0.0")
	if err != nil {
		t.Fatalf("fresh install: %v", err)
	}
	if result.Action != agentcli.InstallActionInstalled || result.InstalledVersion != "2.0.0" || result.TargetPath != target {
		t.Fatalf("unexpected fresh install result %+v", result)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("installed binary missing or not executable: %+v err=%v", info, err)
	}
	if got := runBinary(t, target, "version"); !strings.Contains(got, "2.0.0") {
		t.Fatalf("installed binary version output = %q", got)
	}
	assertSnapshotsEqual(t, "state after fresh install", stateBefore, snapshotDir(t, store.StateDir()))

	// 2. Same version -> skip.
	result, err = agentcli.InstallBinaryIdempotent(src2, target, "2.0.0")
	if err != nil {
		t.Fatalf("same version install: %v", err)
	}
	if result.Action != agentcli.InstallActionSkipped || result.InstalledVersion != "2.0.0" || result.PreviousVersion != "2.0.0" {
		t.Fatalf("unexpected same-version result %+v", result)
	}

	// 3. Older installed -> atomic upgrade preserving config/credentials.
	writeFakeBinary(t, target, "1.0.0")
	result, err = agentcli.InstallBinaryIdempotent(src3, target, "3.0.0")
	if err != nil {
		t.Fatalf("upgrade install: %v", err)
	}
	if result.Action != agentcli.InstallActionUpgraded || result.PreviousVersion != "1.0.0" || result.InstalledVersion != "3.0.0" {
		t.Fatalf("unexpected upgrade result %+v", result)
	}
	if got := runBinary(t, target, "version"); !strings.Contains(got, "3.0.0") {
		t.Fatalf("upgraded binary version output = %q", got)
	}
	assertSnapshotsEqual(t, "state after upgrade", stateBefore, snapshotDir(t, store.StateDir()))

	// 4. Newer installed -> never downgrade.
	targetDirBefore := snapshotDir(t, filepath.Dir(target))
	result, err = agentcli.InstallBinaryIdempotent(src2, target, "2.0.0")
	if err != nil {
		t.Fatalf("downgrade attempt: %v", err)
	}
	if result.Action != agentcli.InstallActionSkipped || result.InstalledVersion != "3.0.0" || result.PreviousVersion != "3.0.0" {
		t.Fatalf("unexpected downgrade result %+v", result)
	}
	assertSnapshotsEqual(t, "target dir after refused downgrade", targetDirBefore, snapshotDir(t, filepath.Dir(target)))
	if got := runBinary(t, target, "version"); !strings.Contains(got, "3.0.0") {
		t.Fatalf("installed binary was downgraded: %q", got)
	}

	// Bad samples: unknown installed version with different content, invalid
	// version, missing source, source == target.
	writeTestFile(t, target, "not an executable binary", 0o644)
	if _, err := agentcli.InstallBinaryIdempotent(src2, target, "2.5.0"); !errors.Is(err, agentcli.ErrInstalledVersionUnknown) {
		t.Fatalf("unknown installed version = %v, want ErrInstalledVersionUnknown", err)
	}
	if _, err := agentcli.InstallBinaryIdempotent(src2, filepath.Join(t.TempDir(), "x"), "not-a-version"); !errors.Is(err, agentcli.ErrInvalidVersion) {
		t.Fatalf("invalid new version = %v, want ErrInvalidVersion", err)
	}
	if _, err := agentcli.InstallBinaryIdempotent(filepath.Join(srcDir, "missing"), target, "2.0.0"); !errors.Is(err, agentcli.ErrInvalidBinary) {
		t.Fatalf("missing source = %v, want ErrInvalidBinary", err)
	}
	if _, err := agentcli.InstallBinaryIdempotent(src2, src2, "2.0.0"); !errors.Is(err, agentcli.ErrInvalidBinary) {
		t.Fatalf("same source and target = %v, want ErrInvalidBinary", err)
	}

	// 5. Uninstall is idempotent and keeps configuration/credentials.
	removed, err := agentcli.UninstallBinaryIdempotent(target)
	if err != nil || !removed {
		t.Fatalf("first uninstall = %v, %v; want true,nil", removed, err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("binary should be removed, stat err=%v", err)
	}
	removed, err = agentcli.UninstallBinaryIdempotent(target)
	if err != nil || removed {
		t.Fatalf("second uninstall = %v, %v; want false,nil", removed, err)
	}
	if _, err := agentcli.UninstallBinaryIdempotent(filepath.Dir(target)); !errors.Is(err, agentcli.ErrInvalidBinary) {
		t.Fatalf("uninstall directory = %v, want ErrInvalidBinary", err)
	}
	assertSnapshotsEqual(t, "state after uninstall", stateBefore, snapshotDir(t, store.StateDir()))
	if _, err := store.LoadCredential(hub.HubID, agent.AgentID); err != nil {
		t.Fatalf("credentials must survive upgrades and uninstall: %v", err)
	}
}
