// Package config 提供 TaskHub 的统一主配置：<homeDir>/config.json。
//
// 优先级固定为 Env > config.json > 内置 Default；LoadFile 只读磁盘文件，
// 供 Web/CLI 展示与保存时使用，Load 在此基础上再叠加 TASKHUB_* 环境变量。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// FileName 是主配置在 home 目录下的固定文件名。
const FileName = "config.json"

// WatchdogConfig 是看门狗运行的毫秒级阈值。
type WatchdogConfig struct {
	TickMS          int `json:"tick_ms"`
	IdleGraceMS     int `json:"idle_grace_ms"`
	NudgeCooldownMS int `json:"nudge_cooldown_ms"`
	MaxAutoNudges   int `json:"max_auto_nudges"`
	BridgeSilenceMS int `json:"bridge_silence_ms"`
	RunningStallMS  int `json:"running_stall_ms"`
}

// HelperConfig 是 Helper 调用的超时、并发与留痕保留策略。
type HelperConfig struct {
	ClaimTimeoutMS        int `json:"claim_timeout_ms"`
	MaxConcurrency        int `json:"max_concurrency"`
	ArtifactRetentionDays int `json:"artifact_retention_days"`
	ArtifactMaxKeep       int `json:"artifact_max_keep"`
}

// LogConfig 是 daemon.log 轮转参数。
type LogConfig struct {
	MaxSizeMB  int `json:"max_size_mb"`
	MaxBackups int `json:"max_backups"`
}

// RetentionConfig 是数据库中审计/运行数据的保留天数。
type RetentionConfig struct {
	EventRetentionDays int `json:"event_retention_days"`
}

// Config 是 TaskHub 的统一主配置。
type Config struct {
	Addr                      string          `json:"addr"`
	DefaultDispatchMode       string          `json:"default_dispatch_mode"`
	ScopeEnforcement          string          `json:"scope_enforcement"`
	MaxParallelTasks          int             `json:"max_parallel_tasks"`
	AutoRestartOnVersionDrift bool            `json:"auto_restart_on_version_drift"`
	Watchdog                  WatchdogConfig  `json:"watchdog"`
	Helper                    HelperConfig    `json:"helper"`
	Log                       LogConfig       `json:"log"`
	Retention                 RetentionConfig `json:"retention"`
}

// Default 返回内置默认配置。
func Default() Config {
	return Config{
		Addr:                      "127.0.0.1:7420",
		DefaultDispatchMode:       "gated",
		ScopeEnforcement:          "warn",
		MaxParallelTasks:          0,
		AutoRestartOnVersionDrift: false,
		Watchdog: WatchdogConfig{
			TickMS:          5000,
			IdleGraceMS:     25000,
			NudgeCooldownMS: 60000,
			MaxAutoNudges:   2,
			BridgeSilenceMS: 600000,
			RunningStallMS:  900000,
		},
		Helper: HelperConfig{
			ClaimTimeoutMS:        5000,
			MaxConcurrency:        3,
			ArtifactRetentionDays: 30,
			ArtifactMaxKeep:       200,
		},
		Log: LogConfig{
			MaxSizeMB:  10,
			MaxBackups: 3,
		},
		Retention: RetentionConfig{
			EventRetentionDays: 90,
		},
	}
}

// Load 读取主配置：文件缺失时用 Default，存在时解析并 Normalize，
// 随后叠加 TASKHUB_* 环境变量，最后做合法性校验。
func Load(homeDir string) (Config, error) {
	cfg, err := LoadFile(homeDir)
	if err != nil {
		return Config{}, err
	}
	if err := applyEnv(&cfg); err != nil {
		return Config{}, err
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadFile 仅读取并解析磁盘上的 config.json（不叠加环境变量）。
func LoadFile(homeDir string) (Config, error) {
	path := filepath.Join(strings.TrimSpace(homeDir), FileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Default(), nil
		}
		return Config{}, fmt.Errorf("config: read %s: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("config: decode %s: %w", path, err)
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Save 校验并规范化配置后原子写入 <homeDir>/config.json（权限 0600）。
func Save(homeDir string, cfg Config) error {
	if strings.TrimSpace(homeDir) == "" {
		return errors.New("config: empty home dir")
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return fmt.Errorf("config: create home %q: %w", homeDir, err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("config: encode: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(homeDir, FileName+".*")
	if err != nil {
		return fmt.Errorf("config: create temp config: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: write temp config: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: chmod temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close temp config: %w", err)
	}
	if err := os.Rename(tmpName, filepath.Join(homeDir, FileName)); err != nil {
		return fmt.Errorf("config: replace %s: %w", FileName, err)
	}
	return nil
}

// Normalize 把空串与零值补成默认值；负数等非法值留给 Validate 报错。
func (c *Config) Normalize() {
	if c == nil {
		return
	}
	d := Default()
	c.Addr = strings.TrimSpace(c.Addr)
	if c.Addr == "" {
		c.Addr = d.Addr
	}
	c.DefaultDispatchMode = strings.ToLower(strings.TrimSpace(c.DefaultDispatchMode))
	if c.DefaultDispatchMode == "" {
		c.DefaultDispatchMode = d.DefaultDispatchMode
	}
	c.ScopeEnforcement = strings.ToLower(strings.TrimSpace(c.ScopeEnforcement))
	if c.ScopeEnforcement == "" {
		c.ScopeEnforcement = d.ScopeEnforcement
	}
	if c.Watchdog.TickMS == 0 {
		c.Watchdog.TickMS = d.Watchdog.TickMS
	}
	if c.Watchdog.IdleGraceMS == 0 {
		c.Watchdog.IdleGraceMS = d.Watchdog.IdleGraceMS
	}
	if c.Watchdog.NudgeCooldownMS == 0 {
		c.Watchdog.NudgeCooldownMS = d.Watchdog.NudgeCooldownMS
	}
	if c.Watchdog.MaxAutoNudges == 0 {
		c.Watchdog.MaxAutoNudges = d.Watchdog.MaxAutoNudges
	}
	if c.Watchdog.BridgeSilenceMS == 0 {
		c.Watchdog.BridgeSilenceMS = d.Watchdog.BridgeSilenceMS
	}
	if c.Watchdog.RunningStallMS == 0 {
		c.Watchdog.RunningStallMS = d.Watchdog.RunningStallMS
	}
	if c.Helper.ClaimTimeoutMS == 0 {
		c.Helper.ClaimTimeoutMS = d.Helper.ClaimTimeoutMS
	}
	if c.Helper.MaxConcurrency == 0 {
		c.Helper.MaxConcurrency = d.Helper.MaxConcurrency
	}
	if c.Helper.ArtifactRetentionDays == 0 {
		c.Helper.ArtifactRetentionDays = d.Helper.ArtifactRetentionDays
	}
	if c.Helper.ArtifactMaxKeep == 0 {
		c.Helper.ArtifactMaxKeep = d.Helper.ArtifactMaxKeep
	}
	if c.Log.MaxSizeMB == 0 {
		c.Log.MaxSizeMB = d.Log.MaxSizeMB
	}
	if c.Log.MaxBackups == 0 {
		c.Log.MaxBackups = d.Log.MaxBackups
	}
	if c.Retention.EventRetentionDays == 0 {
		c.Retention.EventRetentionDays = d.Retention.EventRetentionDays
	}
}

// Validate 校验配置的取值范围与枚举值。
func (c Config) Validate() error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(c.Addr))
	if err != nil {
		return fmt.Errorf("config: invalid addr %q: %w", c.Addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("config: addr %q has no port", c.Addr)
	}
	switch strings.Trim(strings.ToLower(host), "[]") {
	case "127.0.0.1", "localhost", "::1":
	default:
		return fmt.Errorf("config: addr %q must bind loopback only", c.Addr)
	}
	switch c.DefaultDispatchMode {
	case "gated", "auto":
	default:
		return fmt.Errorf("config: invalid default_dispatch_mode %q (want gated|auto)", c.DefaultDispatchMode)
	}
	switch c.ScopeEnforcement {
	case "warn", "strict":
	default:
		return fmt.Errorf("config: invalid scope_enforcement %q (want warn|strict)", c.ScopeEnforcement)
	}
	if c.MaxParallelTasks < 0 {
		return fmt.Errorf("config: max_parallel_tasks must be >= 0, got %d", c.MaxParallelTasks)
	}
	if c.Watchdog.TickMS <= 0 || c.Watchdog.IdleGraceMS <= 0 || c.Watchdog.NudgeCooldownMS <= 0 ||
		c.Watchdog.MaxAutoNudges <= 0 || c.Watchdog.BridgeSilenceMS <= 0 || c.Watchdog.RunningStallMS <= 0 {
		return errors.New("config: watchdog fields must be positive")
	}
	if c.Helper.ClaimTimeoutMS <= 0 || c.Helper.MaxConcurrency <= 0 {
		return errors.New("config: helper claim_timeout_ms and max_concurrency must be positive")
	}
	if c.Helper.ArtifactRetentionDays < 0 || c.Helper.ArtifactMaxKeep < 0 {
		return errors.New("config: helper artifact retention values must be >= 0")
	}
	if c.Log.MaxSizeMB <= 0 || c.Log.MaxBackups <= 0 {
		return errors.New("config: log max_size_mb and max_backups must be positive")
	}
	if c.Retention.EventRetentionDays <= 0 {
		return errors.New("config: retention event_retention_days must be positive")
	}
	return nil
}

// SetByKey 按点分键设置单个配置值并做类型/枚举校验。
func SetByKey(cfg *Config, key, rawValue string) error {
	if cfg == nil {
		return errors.New("config: nil config")
	}
	k := strings.ToLower(strings.TrimSpace(key))
	v := strings.TrimSpace(rawValue)
	switch k {
	case "addr":
		cfg.Addr = v
	case "default_dispatch_mode":
		mode := strings.ToLower(v)
		if mode != "gated" && mode != "auto" {
			return fmt.Errorf("config: invalid default_dispatch_mode %q (want gated|auto)", rawValue)
		}
		cfg.DefaultDispatchMode = mode
	case "scope_enforcement":
		scope := strings.ToLower(v)
		if scope != "warn" && scope != "strict" {
			return fmt.Errorf("config: invalid scope_enforcement %q (want warn|strict)", rawValue)
		}
		cfg.ScopeEnforcement = scope
	case "max_parallel_tasks":
		n, err := parseInt(v)
		if err != nil {
			return fmt.Errorf("config: invalid max_parallel_tasks %q: %w", rawValue, err)
		}
		if n < 0 {
			return fmt.Errorf("config: max_parallel_tasks must be >= 0, got %d", n)
		}
		cfg.MaxParallelTasks = n
	case "auto_restart_on_version_drift":
		b, err := parseBool(v)
		if err != nil {
			return fmt.Errorf("config: invalid auto_restart_on_version_drift %q: %w", rawValue, err)
		}
		cfg.AutoRestartOnVersionDrift = b
	case "watchdog.tick_ms":
		return setInt(&cfg.Watchdog.TickMS, "watchdog.tick_ms", v)
	case "watchdog.idle_grace_ms":
		return setInt(&cfg.Watchdog.IdleGraceMS, "watchdog.idle_grace_ms", v)
	case "watchdog.nudge_cooldown_ms":
		return setInt(&cfg.Watchdog.NudgeCooldownMS, "watchdog.nudge_cooldown_ms", v)
	case "watchdog.max_auto_nudges":
		return setInt(&cfg.Watchdog.MaxAutoNudges, "watchdog.max_auto_nudges", v)
	case "watchdog.bridge_silence_ms":
		return setInt(&cfg.Watchdog.BridgeSilenceMS, "watchdog.bridge_silence_ms", v)
	case "watchdog.running_stall_ms":
		return setInt(&cfg.Watchdog.RunningStallMS, "watchdog.running_stall_ms", v)
	case "helper.claim_timeout_ms":
		return setInt(&cfg.Helper.ClaimTimeoutMS, "helper.claim_timeout_ms", v)
	case "helper.max_concurrency":
		return setInt(&cfg.Helper.MaxConcurrency, "helper.max_concurrency", v)
	case "helper.artifact_retention_days":
		return setInt(&cfg.Helper.ArtifactRetentionDays, "helper.artifact_retention_days", v)
	case "helper.artifact_max_keep":
		return setInt(&cfg.Helper.ArtifactMaxKeep, "helper.artifact_max_keep", v)
	case "log.max_size_mb":
		return setInt(&cfg.Log.MaxSizeMB, "log.max_size_mb", v)
	case "log.max_backups":
		return setInt(&cfg.Log.MaxBackups, "log.max_backups", v)
	case "retention.event_retention_days":
		return setInt(&cfg.Retention.EventRetentionDays, "retention.event_retention_days", v)
	default:
		return fmt.Errorf("config: unknown key %q", key)
	}
	return nil
}

func setInt(dst *int, key, raw string) error {
	n, err := parseInt(raw)
	if err != nil {
		return fmt.Errorf("config: invalid %s %q: %w", key, raw, err)
	}
	*dst = n
	return nil
}

func parseInt(raw string) (int, error) {
	if raw == "" {
		return 0, errors.New("empty value")
	}
	return strconv.Atoi(raw)
}

func parseBool(raw string) (bool, error) {
	if raw == "" {
		return false, errors.New("empty value")
	}
	return strconv.ParseBool(raw)
}

// applyEnv 把 TASKHUB_* 环境变量叠加到 cfg（Env > config.json > Default）。
func applyEnv(cfg *Config) error {
	if v, ok := lookupEnv("TASKHUB_ADDR"); ok {
		cfg.Addr = v
	}
	if v, ok := lookupEnv("TASKHUB_DEFAULT_DISPATCH_MODE"); ok {
		cfg.DefaultDispatchMode = v
	}
	if v, ok := lookupEnv("TASKHUB_SCOPE_ENFORCEMENT"); ok {
		cfg.ScopeEnforcement = v
	}
	if err := envInt("TASKHUB_MAX_PARALLEL_TASKS", &cfg.MaxParallelTasks); err != nil {
		return err
	}
	if v, ok := lookupEnv("TASKHUB_AUTO_RESTART_ON_VERSION_DRIFT"); ok {
		b, err := parseBool(v)
		if err != nil {
			return fmt.Errorf("config: invalid TASKHUB_AUTO_RESTART_ON_VERSION_DRIFT %q: %w", v, err)
		}
		cfg.AutoRestartOnVersionDrift = b
	}
	if err := envInt("TASKHUB_WATCHDOG_TICK_MS", &cfg.Watchdog.TickMS); err != nil {
		return err
	}
	if err := envInt("TASKHUB_IDLE_GRACE_MS", &cfg.Watchdog.IdleGraceMS); err != nil {
		return err
	}
	if err := envInt("TASKHUB_NUDGE_COOLDOWN_MS", &cfg.Watchdog.NudgeCooldownMS); err != nil {
		return err
	}
	if err := envInt("TASKHUB_MAX_AUTO_NUDGES", &cfg.Watchdog.MaxAutoNudges); err != nil {
		return err
	}
	if err := envInt("TASKHUB_BRIDGE_SILENCE_MS", &cfg.Watchdog.BridgeSilenceMS); err != nil {
		return err
	}
	if err := envInt("TASKHUB_RUNNING_STALL_MS", &cfg.Watchdog.RunningStallMS); err != nil {
		return err
	}
	if err := envInt("TASKHUB_HELPER_CLAIM_TIMEOUT_MS", &cfg.Helper.ClaimTimeoutMS); err != nil {
		return err
	}
	if err := envInt("TASKHUB_HELPER_MAX_CONCURRENCY", &cfg.Helper.MaxConcurrency); err != nil {
		return err
	}
	if err := envInt("TASKHUB_HELPER_ARTIFACT_RETENTION_DAYS", &cfg.Helper.ArtifactRetentionDays); err != nil {
		return err
	}
	if err := envInt("TASKHUB_HELPER_ARTIFACT_MAX_KEEP", &cfg.Helper.ArtifactMaxKeep); err != nil {
		return err
	}
	if err := envInt("TASKHUB_LOG_MAX_SIZE_MB", &cfg.Log.MaxSizeMB); err != nil {
		return err
	}
	if err := envInt("TASKHUB_LOG_MAX_BACKUPS", &cfg.Log.MaxBackups); err != nil {
		return err
	}
	if err := envInt("TASKHUB_EVENT_RETENTION_DAYS", &cfg.Retention.EventRetentionDays); err != nil {
		return err
	}
	return nil
}

// lookupEnv 只接受非空环境变量，空串视为未设置。
func lookupEnv(name string) (string, bool) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false
	}
	return v, true
}

func envInt(name string, dst *int) error {
	v, ok := lookupEnv(name)
	if !ok {
		return nil
	}
	n, err := parseInt(v)
	if err != nil {
		return fmt.Errorf("config: invalid %s %q: %w", name, v, err)
	}
	*dst = n
	return nil
}
