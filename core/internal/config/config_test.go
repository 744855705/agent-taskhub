package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// clearConfigEnv 清空所有会被 Load 读取的 TASKHUB_* 变量，避免宿主机环境污染测试。
func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"TASKHUB_ADDR",
		"TASKHUB_DEFAULT_DISPATCH_MODE",
		"TASKHUB_SCOPE_ENFORCEMENT",
		"TASKHUB_MAX_PARALLEL_TASKS",
		"TASKHUB_AUTO_RESTART_ON_VERSION_DRIFT",
		"TASKHUB_WATCHDOG_TICK_MS",
		"TASKHUB_IDLE_GRACE_MS",
		"TASKHUB_NUDGE_COOLDOWN_MS",
		"TASKHUB_MAX_AUTO_NUDGES",
		"TASKHUB_BRIDGE_SILENCE_MS",
		"TASKHUB_RUNNING_STALL_MS",
		"TASKHUB_HELPER_CLAIM_TIMEOUT_MS",
		"TASKHUB_HELPER_MAX_CONCURRENCY",
		"TASKHUB_HELPER_ARTIFACT_RETENTION_DAYS",
		"TASKHUB_HELPER_ARTIFACT_MAX_KEEP",
		"TASKHUB_LOG_MAX_SIZE_MB",
		"TASKHUB_LOG_MAX_BACKUPS",
		"TASKHUB_EVENT_RETENTION_DAYS",
	} {
		t.Setenv(name, "")
	}
}

func TestDefaultMatchesContract(t *testing.T) {
	cfg := Default()
	if cfg.Addr != "127.0.0.1:7420" {
		t.Fatalf("default addr = %q", cfg.Addr)
	}
	if cfg.DefaultDispatchMode != "gated" || cfg.ScopeEnforcement != "warn" {
		t.Fatalf("unexpected default modes: %+v", cfg)
	}
	if cfg.MaxParallelTasks != 0 || cfg.AutoRestartOnVersionDrift {
		t.Fatalf("unexpected default task flags: %+v", cfg)
	}
	if cfg.Watchdog.TickMS != 5000 || cfg.Watchdog.IdleGraceMS != 25000 ||
		cfg.Watchdog.NudgeCooldownMS != 60000 || cfg.Watchdog.MaxAutoNudges != 2 ||
		cfg.Watchdog.BridgeSilenceMS != 600000 || cfg.Watchdog.RunningStallMS != 900000 {
		t.Fatalf("unexpected default watchdog: %+v", cfg.Watchdog)
	}
	if cfg.Helper.ClaimTimeoutMS != 5000 || cfg.Helper.MaxConcurrency != 3 ||
		cfg.Helper.ArtifactRetentionDays != 30 || cfg.Helper.ArtifactMaxKeep != 200 {
		t.Fatalf("unexpected default helper: %+v", cfg.Helper)
	}
	if cfg.Log.MaxSizeMB != 10 || cfg.Log.MaxBackups != 3 {
		t.Fatalf("unexpected default log: %+v", cfg.Log)
	}
	if cfg.Retention.EventRetentionDays != 90 {
		t.Fatalf("unexpected default retention: %+v", cfg.Retention)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}
}

func TestLoadMissingFileUsesDefaultAndEnvOverrides(t *testing.T) {
	clearConfigEnv(t)
	home := t.TempDir()
	cfg, err := Load(home)
	if err != nil {
		t.Fatalf("Load missing config: %v", err)
	}
	if cfg != Default() {
		t.Fatalf("missing file should equal Default: %+v", cfg)
	}

	t.Setenv("TASKHUB_ADDR", "127.0.0.1:7500")
	t.Setenv("TASKHUB_SCOPE_ENFORCEMENT", "strict")
	t.Setenv("TASKHUB_MAX_PARALLEL_TASKS", "4")
	t.Setenv("TASKHUB_AUTO_RESTART_ON_VERSION_DRIFT", "true")
	t.Setenv("TASKHUB_HELPER_MAX_CONCURRENCY", "6")
	t.Setenv("TASKHUB_LOG_MAX_SIZE_MB", "25")
	t.Setenv("TASKHUB_EVENT_RETENTION_DAYS", "7")
	cfg, err = Load(home)
	if err != nil {
		t.Fatalf("Load with env: %v", err)
	}
	if cfg.Addr != "127.0.0.1:7500" || cfg.ScopeEnforcement != "strict" ||
		cfg.MaxParallelTasks != 4 || !cfg.AutoRestartOnVersionDrift ||
		cfg.Helper.MaxConcurrency != 6 || cfg.Log.MaxSizeMB != 25 ||
		cfg.Retention.EventRetentionDays != 7 {
		t.Fatalf("env overrides not applied: %+v", cfg)
	}
}

func TestLoadEnvInvalidReturnsError(t *testing.T) {
	clearConfigEnv(t)
	home := t.TempDir()
	t.Setenv("TASKHUB_HELPER_MAX_CONCURRENCY", "not-a-number")
	if _, err := Load(home); err == nil {
		t.Fatal("Load must reject non-numeric TASKHUB_HELPER_MAX_CONCURRENCY")
	}
}

func TestEnvOverridesFile(t *testing.T) {
	clearConfigEnv(t)
	home := t.TempDir()
	cfg := Default()
	cfg.ScopeEnforcement = "strict"
	cfg.Helper.MaxConcurrency = 5
	if err := Save(home, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	t.Setenv("TASKHUB_SCOPE_ENFORCEMENT", "warn")
	loaded, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.ScopeEnforcement != "warn" {
		t.Fatalf("env should override file, got %q", loaded.ScopeEnforcement)
	}
	if loaded.Helper.MaxConcurrency != 5 {
		t.Fatalf("file value should survive when env absent, got %d", loaded.Helper.MaxConcurrency)
	}
	fileCfg, err := LoadFile(home)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if fileCfg.ScopeEnforcement != "strict" {
		t.Fatalf("LoadFile must ignore env, got %q", fileCfg.ScopeEnforcement)
	}
}

func TestSaveAtomicPermissionsAndRoundTrip(t *testing.T) {
	home := t.TempDir()
	cfg := Default()
	cfg.Addr = "127.0.0.1:7555"
	cfg.DefaultDispatchMode = "auto"
	cfg.MaxParallelTasks = 2
	cfg.AutoRestartOnVersionDrift = true
	cfg.Watchdog.IdleGraceMS = 1234
	cfg.Helper.ArtifactRetentionDays = 9
	cfg.Helper.ArtifactMaxKeep = 15
	cfg.Log.MaxSizeMB = 4
	cfg.Log.MaxBackups = 2
	cfg.Retention.EventRetentionDays = 8
	if err := Save(home, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	path := filepath.Join(home, FileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("config.json mode = %o, want 0600", mode)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != FileName {
		t.Fatalf("Save must not leave temp files: %v", entries)
	}
	loaded, err := LoadFile(home)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if loaded != cfg {
		t.Fatalf("roundtrip mismatch:\n got=%+v\nwant=%+v", loaded, cfg)
	}
}

func TestSaveRejectsInvalidConfig(t *testing.T) {
	home := t.TempDir()
	cfg := Default()
	cfg.ScopeEnforcement = "bogus"
	if err := Save(home, cfg); err == nil {
		t.Fatal("Save must reject invalid scope_enforcement")
	}
	if _, err := os.Stat(filepath.Join(home, FileName)); !os.IsNotExist(err) {
		t.Fatalf("invalid config must not be written: %v", err)
	}
	cfg = Default()
	cfg.Watchdog.TickMS = -1
	if err := Save(home, cfg); err == nil {
		t.Fatal("Save must reject negative watchdog tick")
	}
	cfg = Default()
	cfg.MaxParallelTasks = -2
	if err := Save(home, cfg); err == nil {
		t.Fatal("Save must reject negative max_parallel_tasks")
	}
	cfg = Default()
	cfg.Addr = "0.0.0.0:7420"
	if err := Save(home, cfg); err == nil {
		t.Fatal("Save must reject non-loopback addr")
	}
}

func TestLoadFileMalformedOrInvalid(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, FileName), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write malformed: %v", err)
	}
	if _, err := LoadFile(home); err == nil {
		t.Fatal("LoadFile must reject malformed JSON")
	}

	raw, err := json.Marshal(map[string]any{"default_dispatch_mode": "weird"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, FileName), raw, 0o600); err != nil {
		t.Fatalf("write invalid: %v", err)
	}
	if _, err := LoadFile(home); err == nil {
		t.Fatal("LoadFile must reject invalid enum value")
	}
}

func TestNormalizeFillsZeroValues(t *testing.T) {
	var cfg Config
	cfg.Normalize()
	if cfg != Default() {
		t.Fatalf("Normalize zero config should equal Default:\n got=%+v\nwant=%+v", cfg, Default())
	}
	partial := Config{Addr: "  ", DefaultDispatchMode: "AUTO", ScopeEnforcement: "STRICT"}
	partial.Normalize()
	if partial.Addr != "127.0.0.1:7420" || partial.DefaultDispatchMode != "auto" ||
		partial.ScopeEnforcement != "strict" {
		t.Fatalf("Normalize should trim/fill values: %+v", partial)
	}
}

func TestSetByKeySupportedKeys(t *testing.T) {
	cfg := Default()
	cases := map[string]string{
		"scope_enforcement":              "strict",
		"default_dispatch_mode":          "auto",
		"max_parallel_tasks":             "5",
		"auto_restart_on_version_drift":  "true",
		"watchdog.idle_grace_ms":         "1111",
		"helper.max_concurrency":         "7",
		"helper.artifact_retention_days": "12",
		"helper.artifact_max_keep":       "50",
		"log.max_size_mb":                "20",
		"log.max_backups":                "9",
	}
	for key, value := range cases {
		if err := SetByKey(&cfg, key, value); err != nil {
			t.Fatalf("SetByKey(%q, %q): %v", key, value, err)
		}
	}
	if cfg.ScopeEnforcement != "strict" || cfg.DefaultDispatchMode != "auto" ||
		cfg.MaxParallelTasks != 5 || !cfg.AutoRestartOnVersionDrift ||
		cfg.Watchdog.IdleGraceMS != 1111 || cfg.Helper.MaxConcurrency != 7 ||
		cfg.Helper.ArtifactRetentionDays != 12 || cfg.Helper.ArtifactMaxKeep != 50 ||
		cfg.Log.MaxSizeMB != 20 || cfg.Log.MaxBackups != 9 {
		t.Fatalf("SetByKey did not apply values: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("SetByKey result must validate: %v", err)
	}
	if err := SetByKey(&cfg, "unknown.key", "x"); err == nil {
		t.Fatal("SetByKey must reject unknown keys")
	}
	if err := SetByKey(&cfg, "scope_enforcement", "loose"); err == nil {
		t.Fatal("SetByKey must reject invalid enum")
	}
	if err := SetByKey(&cfg, "max_parallel_tasks", "-1"); err == nil {
		t.Fatal("SetByKey must reject negative int")
	}
	if err := SetByKey(&cfg, "auto_restart_on_version_drift", "maybe"); err == nil {
		t.Fatal("SetByKey must reject invalid bool")
	}
}
