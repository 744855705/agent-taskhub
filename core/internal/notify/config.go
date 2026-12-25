package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 配置文件名与落盘权限：文件内含 Secret / WebhookURL，固定落在 dataDir 下且 0600。
const (
	configFileName = "notifiers.json"
	configFileMode = 0o600
	configDirMode  = 0o700
)

// 脱敏常量：MaskedConfig 输出 "***" + 末 4 位，过短密钥输出 "****"；
// SaveConfig 见到 "***" 前缀即视为「保持原密钥不变」。
const (
	maskedPrefix  = "***"
	maskedShort   = "****"
	maskKeepRunes = 4
	maskMinRunes  = 5
)

// 通道名，与投递台账 notification_deliveries.channel 列取值一致。
const (
	ChannelWecomWebhook = "wecom-webhook"
	ChannelWecomAIBot   = "wecom-aibot"
	ChannelSystem       = "system"
	ChannelShellHook    = "shell_hook"
)

// 事件类型，Config.Events 的键。
const (
	EventEscalated     = "escalated"
	EventMergeConflict = "merge_conflict"
	EventGroupDone     = "group_done"
	EventTaskDone      = "task_done"
	EventPendingVerify = "pending_verify"
	EventRework        = "rework"
	EventManualGate    = "manual_gate"
)

// 默认值与上限。
const (
	msgTypeMarkdown = "markdown"
	msgTypeText     = "text"

	defaultWSURL     = "wss://openws.work.weixin.qq.com"
	defaultQRBaseURL = "https://work.weixin.qq.com"

	defaultShellHookTimeoutSec = 10
	maxKnownTargets            = 64
)

// WecomWebhookConfig 是企业微信群机器人通道配置（天生纯单向：只 POST 不收）。
type WecomWebhookConfig struct {
	Enabled    bool     `json:"enabled"`
	WebhookURL string   `json:"webhook_url"`
	MsgType    string   `json:"msg_type"`
	Mentions   []string `json:"mentions"`
}

// WecomAIBotConfig 是企业微信智能机器人通道配置。
//
// Secret 只允许出现在 <dataDir>/notifiers.json 与本结构体内，MaskedConfig 与
// PollWecomQR 都不会把它回显出去。
type WecomAIBotConfig struct {
	Enabled        bool     `json:"enabled"`
	BotID          string   `json:"bot_id"`
	Secret         string   `json:"secret"`
	WSURL          string   `json:"ws_url"`
	QRBaseURL      string   `json:"qr_base_url"`
	DefaultTargets []string `json:"default_targets"`
	KnownTargets   []string `json:"known_targets"`
}

// SystemConfig 是跨三平台系统桌面通知通道配置。
type SystemConfig struct {
	Enabled bool `json:"enabled"`
}

// ShellHookConfig 是自定义本地脚本钩子；Event 为空表示对所有事件生效。
type ShellHookConfig struct {
	Event      string `json:"event"`
	Command    string `json:"command"`
	TimeoutSec int    `json:"timeout_sec"`
}

// Config 是通知引擎的完整配置快照，序列化后即 notifiers.json 的内容。
type Config struct {
	Enabled      bool               `json:"enabled"`
	Events       map[string]bool    `json:"events"`
	WecomWebhook WecomWebhookConfig `json:"wecom_webhook"`
	WecomAIBot   WecomAIBotConfig   `json:"wecom_aibot"`
	System       SystemConfig       `json:"system"`
	ShellHooks   []ShellHookConfig  `json:"shell_hooks"`
}

// DefaultConfig 返回出厂默认配置：三个高信噪比事件默认开启，其余默认关闭。
func DefaultConfig() Config {
	return Config{
		Enabled: true,
		Events: map[string]bool{
			EventEscalated:     true,
			EventMergeConflict: true,
			EventGroupDone:     true,
			EventManualGate:    true,
			EventTaskDone:      false,
			EventPendingVerify: false,
			EventRework:        false,
		},
		WecomWebhook: WecomWebhookConfig{MsgType: msgTypeMarkdown},
		WecomAIBot: WecomAIBotConfig{
			WSURL:     defaultWSURL,
			QRBaseURL: defaultQRBaseURL,
		},
		System:     SystemConfig{},
		ShellHooks: []ShellHookConfig{},
	}
}

// clone 返回深拷贝，避免调用方持有 Engine 内部状态的可变引用。
func (c Config) clone() Config {
	out := c
	out.Events = make(map[string]bool, len(c.Events))
	for k, v := range c.Events {
		out.Events[k] = v
	}
	out.WecomWebhook.Mentions = append([]string(nil), c.WecomWebhook.Mentions...)
	out.WecomAIBot.DefaultTargets = append([]string(nil), c.WecomAIBot.DefaultTargets...)
	out.WecomAIBot.KnownTargets = append([]string(nil), c.WecomAIBot.KnownTargets...)
	out.ShellHooks = append([]ShellHookConfig(nil), c.ShellHooks...)
	return out
}

// normalize 补齐空默认值并去重裁剪，保证内存与磁盘上的配置始终是规范形态。
func (c *Config) normalize() {
	if c.Events == nil {
		c.Events = DefaultConfig().Events
	} else if _, exists := c.Events[EventManualGate]; !exists {
		c.Events[EventManualGate] = true
	}
	msgType := strings.ToLower(strings.TrimSpace(c.WecomWebhook.MsgType))
	if msgType != msgTypeText {
		msgType = msgTypeMarkdown
	}
	c.WecomWebhook.MsgType = msgType
	c.WecomWebhook.WebhookURL = strings.TrimSpace(c.WecomWebhook.WebhookURL)
	c.WecomWebhook.Mentions = dedupeStrings(c.WecomWebhook.Mentions)

	c.WecomAIBot.BotID = strings.TrimSpace(c.WecomAIBot.BotID)
	c.WecomAIBot.WSURL = strings.TrimSpace(c.WecomAIBot.WSURL)
	if c.WecomAIBot.WSURL == "" {
		c.WecomAIBot.WSURL = defaultWSURL
	}
	c.WecomAIBot.QRBaseURL = strings.TrimSpace(c.WecomAIBot.QRBaseURL)
	if c.WecomAIBot.QRBaseURL == "" {
		c.WecomAIBot.QRBaseURL = defaultQRBaseURL
	}
	c.WecomAIBot.DefaultTargets = dedupeStrings(c.WecomAIBot.DefaultTargets)
	c.WecomAIBot.KnownTargets = dedupeStrings(c.WecomAIBot.KnownTargets)
	if len(c.WecomAIBot.KnownTargets) > maxKnownTargets {
		c.WecomAIBot.KnownTargets = c.WecomAIBot.KnownTargets[:maxKnownTargets]
	}

	for i := range c.ShellHooks {
		c.ShellHooks[i].Event = strings.TrimSpace(c.ShellHooks[i].Event)
		c.ShellHooks[i].Command = strings.TrimSpace(c.ShellHooks[i].Command)
		if c.ShellHooks[i].TimeoutSec <= 0 {
			c.ShellHooks[i].TimeoutSec = defaultShellHookTimeoutSec
		}
	}
}

// maskSecret 把密钥脱敏成 "***" + 末 4 位；短于 5 个字符一律 "****"。
func maskSecret(s string) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) == 0 {
		return ""
	}
	if len(runes) < maskMinRunes {
		return maskedShort
	}
	return maskedPrefix + string(runes[len(runes)-maskKeepRunes:])
}

// dedupeStrings 去空白、去空项并按首次出现顺序去重。
// keepIfMasked 判断前端回传值是否应被丢弃：空串或脱敏占位（"***" 前缀）时保留旧值，
// 避免 Web 表单回写把真密钥覆盖成星号。
func keepIfMasked(incoming, existing string) string {
	trimmed := strings.TrimSpace(incoming)
	if trimmed == "" || strings.HasPrefix(trimmed, maskedPrefix) {
		return existing
	}
	return trimmed
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, item := range in {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// loadConfig 读取配置文件；文件不存在时回退到 DefaultConfig()。
func loadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		cfg := DefaultConfig()
		cfg.normalize()
		return cfg, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("notify: read config %q: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("notify: parse config %q: %w", path, err)
	}
	cfg.normalize()
	return cfg, nil
}

// saveConfig 原子写入配置文件（同目录临时文件 + rename），权限固定 0600。
func saveConfig(path string, cfg Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return fmt.Errorf("notify: create data dir %q: %w", dir, err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("notify: encode config: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, configFileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("notify: create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(configFileMode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("notify: chmod temp config: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("notify: write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("notify: sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("notify: close temp config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("notify: rename temp config: %w", err)
	}
	if err := os.Chmod(path, configFileMode); err != nil {
		return fmt.Errorf("notify: chmod config: %w", err)
	}
	return nil
}

// configNeedsReconnect 只比较影响 WebSocket 连接本身的字段：
// KnownTargets / 默认目标 / 事件开关变化不应触发断线重连。
func configNeedsReconnect(old, next Config) bool {
	return old.WecomAIBot.Enabled != next.WecomAIBot.Enabled ||
		old.WecomAIBot.BotID != next.WecomAIBot.BotID ||
		old.WecomAIBot.Secret != next.WecomAIBot.Secret ||
		old.WecomAIBot.WSURL != next.WecomAIBot.WSURL
}
