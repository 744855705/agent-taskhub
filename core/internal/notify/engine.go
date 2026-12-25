// Package notify 实现完全独立的纯单向任务推送引擎。
//
// 设计红线（硬编码，不提供任何开关）：
//   - 只发不收：企业微信智能机器人通道收到任何入站回调只记录会话目标，
//     绝不回复 aibot_respond_msg / aibot_respond_update_msg，绝不解析或执行入站文本；
//   - 凭据只在 <dataDir>/notifiers.json（0600）与本进程内存中出现，
//     MaskedConfig / PollWecomQR / 台账均不回显原始 Secret 与完整 WebhookURL；
//   - 每次出站尝试（成功或失败）都写入 SQLite 投递台账，便于 Web 看板审计。
package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	httpTimeout         = 10 * time.Second
	maxMarkdownRunes    = 3800
	stopWait            = 3 * time.Second
	maxMessageBodyRunes = 6000
)

// NotificationEvent 是一次待推送的任务事件快照。
//
// Force 为 true 时跳过 Config.Enabled 与 Config.Events 开关过滤，专供「发送测试消息」。
type NotificationEvent struct {
	EventSeq  int64  `json:"event_seq"`
	EventType string `json:"event_type"`
	GroupID   string `json:"group_id"`
	TaskID    string `json:"task_id"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Force     bool   `json:"force"`
}

// aibotWorker 是一次 wecom-aibot WebSocket 连接的生命周期句柄。
type aibotWorker struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Engine 是通知引擎：持有配置快照、HTTP 客户端、企业微信智能机器人后台连接与投递台账写入器。
type Engine struct {
	dataDir    string
	configPath string
	store      *db.Store
	httpClient *http.Client

	mu      sync.RWMutex
	cfg     Config
	bot     *aibotWorker
	started bool
	baseCtx context.Context

	saveMu        sync.Mutex
	botMu         sync.Mutex
	liveConnValue *botConn
	botLastError  string
	authOK        atomic.Bool
}

// NewEngine 创建通知引擎并加载 <dataDir>/notifiers.json（不存在则用 DefaultConfig）。
func NewEngine(dataDir string, store *db.Store) (*Engine, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("notify: empty data dir")
	}
	if store == nil {
		return nil, errors.New("notify: nil delivery store")
	}
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("notify: resolve data dir %q: %w", dataDir, err)
	}
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return nil, fmt.Errorf("notify: create data dir %q: %w", dir, err)
	}
	path := filepath.Join(dir, configFileName)
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, err
	}
	return &Engine{
		dataDir:    dir,
		configPath: path,
		store:      store,
		httpClient: &http.Client{Timeout: httpTimeout},
		cfg:        cfg,
		baseCtx:    context.Background(),
	}, nil
}

// ConfigPath 返回配置文件绝对路径（Web 控制台展示用，不含凭据）。
func (e *Engine) ConfigPath() string { return e.configPath }

// LoadConfig 返回当前配置的深拷贝。
func (e *Engine) LoadConfig() Config {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cfg.clone()
}

// MaskedConfig 返回脱敏副本：WebhookURL 与 Secret 只保留末 4 位。
func (e *Engine) MaskedConfig() Config {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := e.cfg.clone()
	out.WecomWebhook.WebhookURL = maskSecret(out.WecomWebhook.WebhookURL)
	out.WecomAIBot.Secret = maskSecret(out.WecomAIBot.Secret)
	return out
}

// SaveConfig 落盘配置并热更新运行时状态。
//
// 前端回传的脱敏值（"***" 前缀）与空值一律视为「保持原密钥不变」，
// 避免掩码回写把真密钥覆盖成星号。
func (e *Engine) SaveConfig(cfg Config) error {
	cfg.normalize()
	e.mu.Lock()
	prev := e.cfg.clone()
	next := cfg.clone()
	keptWebhookURL := keepIfMasked(next.WecomWebhook.WebhookURL, prev.WecomWebhook.WebhookURL)
	keptBotSecret := keepIfMasked(next.WecomAIBot.Secret, prev.WecomAIBot.Secret)
	next.WecomWebhook.WebhookURL = keptWebhookURL
	next.WecomAIBot.Secret = keptBotSecret
	next.normalize()
	e.cfg = next
	needReconnect := configNeedsReconnect(prev, next)
	started := e.started
	e.mu.Unlock()

	if err := e.persistConfig(); err != nil {
		return err
	}
	if started && needReconnect {
		e.mu.Lock()
		e.restartAIBotLocked()
		e.mu.Unlock()
	}
	return nil
}

// persistConfig 串行化磁盘写入，总是写当前内存快照，避免并发保存互相覆盖。
func (e *Engine) persistConfig() error {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	e.mu.RLock()
	cfg := e.cfg.clone()
	path := e.configPath
	e.mu.RUnlock()
	return saveConfig(path, cfg)
}

// Start 启动 wecom-aibot 后台连接（未启用或未配置时为空操作）。
func (e *Engine) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started {
		return nil
	}
	e.baseCtx = ctx
	e.started = true
	e.restartAIBotLocked()
	return nil
}

// Stop 停止后台连接并释放空闲连接；可重复调用。
func (e *Engine) Stop() error {
	e.mu.Lock()
	e.started = false
	worker := e.bot
	e.bot = nil
	e.mu.Unlock()

	if worker != nil {
		worker.cancel()
		select {
		case <-worker.done:
		case <-time.After(stopWait):
		}
	}
	e.httpClient.CloseIdleConnections()
	return nil
}

// restartAIBotLocked 依据当前配置启停后台连接；调用方必须持有 e.mu。
func (e *Engine) restartAIBotLocked() {
	cfg := e.cfg
	ready := cfg.WecomAIBot.Enabled && cfg.WecomAIBot.BotID != "" && cfg.WecomAIBot.Secret != ""
	if !ready {
		if e.bot != nil {
			worker := e.bot
			e.bot = nil
			worker.cancel()
		}
		return
	}
	if e.bot != nil {
		old := e.bot
		e.bot = nil
		old.cancel()
	}
	ctx, cancel := context.WithCancel(e.baseCtx)
	worker := &aibotWorker{cancel: cancel, done: make(chan struct{})}
	e.bot = worker
	go e.runAIBot(ctx, worker)
}

// Notify 按配置把事件投递到所有已启用的通道，并把每次结果写入投递台账。
func (e *Engine) Notify(ctx context.Context, ev NotificationEvent) []model.NotificationDelivery {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.RLock()
	cfg := e.cfg.clone()
	e.mu.RUnlock()

	if !cfg.Enabled && !ev.Force {
		return []model.NotificationDelivery{}
	}
	if !ev.Force && !cfg.Events[ev.EventType] {
		return []model.NotificationDelivery{}
	}

	text := formatMessage(ev)
	results := make([]model.NotificationDelivery, 0, 4)
	results = e.deliver(ctx, cfg, ev, text, results)
	return results
}

// deliver 依次投递各通道；每个通道的结果都会入账，单通道失败不影响其它通道。
func (e *Engine) deliver(ctx context.Context, cfg Config, ev NotificationEvent, text string, out []model.NotificationDelivery) []model.NotificationDelivery {
	if cfg.WecomWebhook.Enabled && cfg.WecomWebhook.WebhookURL != "" {
		out = append(out, e.record(ctx, ev, e.sendWecomWebhook(ctx, cfg.WecomWebhook, text)))
	}
	if cfg.WecomAIBot.Enabled {
		out = append(out, e.record(ctx, ev, e.sendWecomAIBot(ctx, text)))
	}
	if cfg.System.Enabled {
		out = append(out, e.record(ctx, ev, e.sendSystem(ctx, ev)))
	}
	for _, hook := range cfg.ShellHooks {
		if hook.Command == "" {
			continue
		}
		if hook.Event != "" && hook.Event != ev.EventType && !ev.Force {
			continue
		}
		out = append(out, e.record(ctx, ev, e.runShellHook(ctx, hook, ev)))
	}
	return out
}

// record 把一次通道投递结果写入 SQLite 台账并原样返回。
//
// 台账写入失败不改变通道本身的成功/失败判定，只补写 ErrorMsg 供排障。
func (e *Engine) record(ctx context.Context, ev NotificationEvent, d model.NotificationDelivery) model.NotificationDelivery {
	d.EventSeq = ev.EventSeq
	d.EventType = ev.EventType
	if e.store == nil {
		return d
	}
	if _, err := e.store.RecordDelivery(ctx, d); err != nil {
		if d.ErrorMsg == "" {
			d.ErrorMsg = fmt.Sprintf("ledger: %v", err)
		}
	}
	return d
}

// eventLabel 把事件类型映射成人读标签。
func eventLabel(eventType string) string {
	switch eventType {
	case EventEscalated:
		return "🔴 需人工处理"
	case EventMergeConflict:
		return "🟠 合并冲突"
	case EventGroupDone:
		return "🟢 任务组完成"
	case EventTaskDone:
		return "✅ 任务完成"
	case EventPendingVerify:
		return "⏳ 待验收"
	case EventRework:
		return "🔁 返工"
	case EventManualGate:
		return "✋ 人工前置放行提醒"
	}
	return "ℹ️ 任务通知"
}

// formatMessage 生成 markdown 正文：标题 + 事件标签 + 任务定位 + 正文。
func formatMessage(ev NotificationEvent) string {
	title := strings.TrimSpace(ev.Title)
	if title == "" {
		title = eventLabel(ev.EventType)
	}
	var b strings.Builder
	b.WriteString("## ")
	b.WriteString(title)
	b.WriteString("\n\n")
	b.WriteString("> ")
	b.WriteString(eventLabel(ev.EventType))
	b.WriteString("\n\n")
	if groupID := strings.TrimSpace(ev.GroupID); groupID != "" {
		b.WriteString("- 任务组：")
		b.WriteString(groupID)
		b.WriteString("\n")
	}
	if taskID := strings.TrimSpace(ev.TaskID); taskID != "" {
		b.WriteString("- 任务：")
		b.WriteString(taskID)
		b.WriteString("\n")
	}
	if ev.EventSeq > 0 {
		b.WriteString("- 事件序号：")
		b.WriteString(fmt.Sprintf("%d", ev.EventSeq))
		b.WriteString("\n")
	}
	if body := strings.TrimSpace(ev.Body); body != "" {
		b.WriteString("\n")
		b.WriteString(truncateRunes(body, maxMessageBodyRunes))
		b.WriteString("\n")
	}
	b.WriteString("\n<font color=\"comment\">纯单向推送 · 不接收也不响应任何回复</font>")
	return b.String()
}

// truncateRunes 按字符（rune）截断，避免截断多字节字符产生乱码。
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

// isMaskedValue 判断字符串是否为脱敏占位（"***" 前缀）。
// containsString 判断切片是否包含指定元素。
func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

// addKnownTarget 记录一个可推送的会话目标并持久化到 notifiers.json。
//
// 只保存目标 ID（chatid / userid），绝不保存入站消息正文；上限 maxKnownTargets 条，
// 超出时丢弃最旧的记录。
func (e *Engine) addKnownTarget(target string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	e.mu.Lock()
	if containsString(e.cfg.WecomAIBot.KnownTargets, target) {
		e.mu.Unlock()
		return
	}
	cfg := e.cfg.clone()
	cfg.WecomAIBot.KnownTargets = append(cfg.WecomAIBot.KnownTargets, target)
	if len(cfg.WecomAIBot.KnownTargets) > maxKnownTargets {
		cfg.WecomAIBot.KnownTargets = cfg.WecomAIBot.KnownTargets[len(cfg.WecomAIBot.KnownTargets)-maxKnownTargets:]
	}
	e.cfg = cfg
	e.mu.Unlock()

	// 持久化失败只影响下次启动的已知目标，不影响本次进程内推送能力。
	_ = e.persistConfig()
}

// AIBotConnected 返回企业微信智能机器人后台长连接当前是否已认证在线。
func (e *Engine) AIBotConnected() bool {
	return e.liveConn() != nil
}

// AIBotLastError 返回后台长连接最近一次连接/认证失败摘要（不含任何凭据）。
func (e *Engine) AIBotLastError() string {
	e.botMu.Lock()
	defer e.botMu.Unlock()
	return e.botLastError
}

// setBotError 记录最近一次连接/认证错误（成功认证时清空）。
func (e *Engine) setBotError(msg string) {
	e.botMu.Lock()
	e.botLastError = strings.TrimSpace(msg)
	e.botMu.Unlock()
}

// ActiveAIBotTarget 返回当前生效的推送目标（优先 DefaultTargets，否则自动学习的 KnownTargets）。
func (e *Engine) ActiveAIBotTarget() string {
	return pickTarget(e.LoadConfig().WecomAIBot)
}

// liveConn 返回当前已认证的后台连接（未连接时返回 nil）。
func (e *Engine) liveConn() *botConn {
	e.botMu.Lock()
	defer e.botMu.Unlock()
	return e.liveConnValue
}

// setLiveConn 登记已认证的后台连接。
func (e *Engine) setLiveConn(conn *botConn) {
	e.botMu.Lock()
	e.liveConnValue = conn
	e.botLastError = ""
	e.botMu.Unlock()
	e.authOK.Store(true)
}

// lastAuthOK 报告后台连接是否曾认证成功（用于重置重连退避）。
func (e *Engine) lastAuthOK() bool { return e.authOK.Load() }

// clearLiveConn 只在当前登记的就是该连接时才清空，避免误清新连接。
func (e *Engine) clearLiveConn(conn *botConn) {
	e.botMu.Lock()
	if e.liveConnValue == conn {
		e.liveConnValue = nil
	}
	e.botMu.Unlock()
}

// knownTargets 返回当前已知目标快照。
func (e *Engine) knownTargets() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return append([]string(nil), e.cfg.WecomAIBot.KnownTargets...)
}

// pickTarget 选择推送目标：优先 DefaultTargets，其次最近记录到的 KnownTargets。
func pickTarget(cfg WecomAIBotConfig) string {
	for _, target := range cfg.DefaultTargets {
		if trimmed := strings.TrimSpace(target); trimmed != "" {
			return trimmed
		}
	}
	// 契约：DefaultTargets 为空时取 KnownTargets[0]（已知目标按首次登记顺序保存）。
	for _, target := range cfg.KnownTargets {
		if trimmed := strings.TrimSpace(target); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// failedDelivery 构造一条失败投递记录。
func failedDelivery(channel, target, code, msg string) model.NotificationDelivery {
	return model.NotificationDelivery{
		Channel:   channel,
		Target:    target,
		Success:   false,
		ErrorCode: code,
		ErrorMsg:  msg,
	}
}

// okDelivery 构造一条成功投递记录。
func okDelivery(channel, target string) model.NotificationDelivery {
	return model.NotificationDelivery{Channel: channel, Target: target, Success: true}
}
