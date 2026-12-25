package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/744855705/agent-taskhub/core/internal/db"
)

// testCred 是测试专用假凭据，仅存在于临时目录与内存，不涉及任何真实密钥。
const testCred = "SI_TEST_CREDENTIAL_0001"

// newTestEngine 在临时目录里建库并返回引擎；测试结束自动关闭连接池与后台协程。
func newTestEngine(t *testing.T) (*Engine, *db.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := db.Open(filepath.Join(dir, "taskhub.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	eng, err := NewEngine(dir, store)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Stop() })
	return eng, store, dir
}

// botConfig 构造一份启用 wecom-aibot 的配置。
func botConfig(botID, cred string) Config {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.WecomAIBot.Enabled = true
	cfg.WecomAIBot.BotID = botID
	cfg.WecomAIBot.Secret = cred
	return cfg
}

// TestAIBotNoTargetRecordsFailure 覆盖「无已知目标时 wecom-aibot 明确报错入账」。
func TestAIBotNoTargetRecordsFailure(t *testing.T) {
	eng, store, _ := newTestEngine(t)
	if err := eng.SaveConfig(botConfig("bot_x", testCred)); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	res := eng.Notify(context.Background(), NotificationEvent{
		EventSeq: 1, EventType: EventEscalated, GroupID: "G001", TaskID: "G001-T03", Title: "t",
	})
	if len(res) != 1 || res[0].Success || res[0].ErrorCode != "no_target" {
		t.Fatalf("expected one failed no_target delivery, got %+v", res)
	}
	rows, err := store.ListDeliveries(context.Background(), 10)
	if err != nil || len(rows) != 1 || rows[0].ErrorCode != "no_target" {
		t.Fatalf("expected ledger row with no_target, got %+v err=%v", rows, err)
	}
}

// TestSaveConfigKeepsOriginalCredentials 覆盖「保存掩码不覆盖原密钥」。
func TestSaveConfigKeepsOriginalCredentials(t *testing.T) {
	eng, _, dir := newTestEngine(t)
	wantURL := "https://example.com/hook?key=abcdefgh1234"
	cfg := botConfig("bot_1", testCred)
	cfg.WecomWebhook.Enabled = true
	cfg.WecomWebhook.WebhookURL = wantURL
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// 模拟 Web 表单把脱敏值原样回写：密钥必须保持不变。
	masked := eng.MaskedConfig()
	if err := eng.SaveConfig(masked); err != nil {
		t.Fatalf("SaveConfig masked: %v", err)
	}
	loaded := eng.LoadConfig()
	if loaded.WecomWebhook.WebhookURL != wantURL {
		t.Fatalf("webhook url overwritten by mask: %q", loaded.WecomWebhook.WebhookURL)
	}
	if loaded.WecomAIBot.Secret != testCred {
		t.Fatalf("bot credential overwritten by mask: %q", loaded.WecomAIBot.Secret)
	}

	// 落盘文件必须 0600，且内容是真实凭据（重启后仍可用）。
	path := filepath.Join(dir, "notifiers.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 config perm, got %o", perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(raw), testCred) {
		t.Fatalf("config file lost real credential")
	}

	// 重新加载同一目录，确认凭据从磁盘恢复。
	store2, err := db.Open(filepath.Join(dir, "taskhub.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store2.Close() })
	reloaded, err := NewEngine(dir, store2)
	if err != nil {
		t.Fatalf("NewEngine reload: %v", err)
	}
	if reloaded.LoadConfig().WecomAIBot.Secret != testCred {
		t.Fatalf("reloaded engine lost bot credential")
	}
}

// TestMaskedConfigHidesCredentials 覆盖「MaskedConfig 不回显原始凭据」。
func TestMaskedConfigHidesCredentials(t *testing.T) {
	eng, _, _ := newTestEngine(t)
	// 纯假串，用于断言脱敏确实抹掉了 key 查询参数。
	longURL := "https://example.com/webhook/send?key=FAKE_WEBHOOK_KEY_1234"
	cfg := botConfig("bot_2", testCred)
	cfg.WecomWebhook.WebhookURL = longURL
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	masked := eng.MaskedConfig()
	if strings.Contains(masked.WecomWebhook.WebhookURL, "FAKE_WEBHOOK_KEY") {
		t.Fatalf("webhook url not masked: %q", masked.WecomWebhook.WebhookURL)
	}
	if strings.Contains(masked.WecomAIBot.Secret, testCred) {
		t.Fatalf("bot credential not masked: %q", masked.WecomAIBot.Secret)
	}
	if masked.WecomAIBot.Secret != "***0001" {
		t.Fatalf("expected ***0001 mask, got %q", masked.WecomAIBot.Secret)
	}
}

// TestDisconnectedEventStopsReconnect 覆盖「收到 disconnected_event 后停止盲目重连」。
func TestDisconnectedEventStopsReconnect(t *testing.T) {
	eng, _, _ := newTestEngine(t)
	var connects atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		connects.Add(1)
		ctx := r.Context()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var frame map[string]any
			if err := json.Unmarshal(data, &frame); err != nil {
				continue
			}
			headers, _ := frame["headers"].(map[string]any)
			reqID, _ := headers["req_id"].(string)
			ack, _ := json.Marshal(map[string]any{"headers": map[string]any{"req_id": reqID}, "errcode": 0})
			if err := conn.Write(ctx, websocket.MessageText, ack); err != nil {
				return
			}
			if cmd, _ := frame["cmd"].(string); cmd == botSubCmd {
				disc, _ := json.Marshal(map[string]any{"cmd": botDiscCmd, "headers": map[string]any{"req_id": "disc-1"}})
				_ = conn.Write(ctx, websocket.MessageText, disc)
			}
		}
	}))
	defer srv.Close()

	cfg := botConfig("bot_disc", testCred)
	cfg.WecomAIBot.WSURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && connects.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if connects.Load() == 0 {
		t.Fatalf("background worker never connected")
	}
	// 退避下限 1s：若仍在盲目重连，这段时间内会出现第 2 次连接。
	time.Sleep(1500 * time.Millisecond)
	if got := connects.Load(); got != 1 {
		t.Fatalf("expected exactly 1 connection after disconnected_event, got %d", got)
	}
}

// TestDisconnectedEventCallbackStopsReconnect 覆盖企微真实线协议（aibot_event_callback + body.event.eventtype）。
func TestDisconnectedEventCallbackStopsReconnect(t *testing.T) {
	eng, _, _ := newTestEngine(t)
	var connects atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		connects.Add(1)
		ctx := r.Context()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var frame map[string]any
			if err := json.Unmarshal(data, &frame); err != nil {
				continue
			}
			headers, _ := frame["headers"].(map[string]any)
			reqID, _ := headers["req_id"].(string)
			ack, _ := json.Marshal(map[string]any{"headers": map[string]any{"req_id": reqID}, "errcode": 0})
			if err := conn.Write(ctx, websocket.MessageText, ack); err != nil {
				return
			}
			if cmd, _ := frame["cmd"].(string); cmd == botSubCmd {
				disc, _ := json.Marshal(map[string]any{
					"cmd":     botEventCmd,
					"headers": map[string]any{"req_id": "disc-ev-1"},
					"body": map[string]any{
						"event": map[string]any{"eventtype": botDiscCmd},
					},
				})
				_ = conn.Write(ctx, websocket.MessageText, disc)
			}
		}
	}))
	defer srv.Close()

	cfg := botConfig("bot_disc_cb", testCred)
	cfg.WecomAIBot.WSURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && connects.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if connects.Load() == 0 {
		t.Fatalf("background worker never connected")
	}
	time.Sleep(1500 * time.Millisecond)
	if got := connects.Load(); got != 1 {
		t.Fatalf("expected exactly 1 connection after event_callback disconnected_event, got %d", got)
	}
}

// TestShellHookTimeoutKillsChild 覆盖「shell_hook 超时终止」。
func TestShellHookTimeoutKillsChild(t *testing.T) {
	eng, store, _ := newTestEngine(t)
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.ShellHooks = []ShellHookConfig{{Event: EventEscalated, Command: "sleep 5", TimeoutSec: 1}}
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	start := time.Now()
	res := eng.Notify(context.Background(), NotificationEvent{EventSeq: 3, EventType: EventEscalated, GroupID: "G001"})
	elapsed := time.Since(start)
	if len(res) != 1 || res[0].Success || res[0].ErrorCode != "timeout" {
		t.Fatalf("expected timeout failure, got %+v", res)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("shell hook was not killed on timeout, elapsed=%s", elapsed)
	}
	rows, err := store.ListDeliveries(context.Background(), 10)
	if err != nil || len(rows) != 1 || rows[0].ErrorCode != "timeout" {
		t.Fatalf("expected ledger timeout row, got %+v err=%v", rows, err)
	}
}

// TestShellHookInjectsEnv 覆盖「环境变量注入」：钩子脚本把三个变量写入临时文件。
func TestShellHookInjectsEnv(t *testing.T) {
	eng, _, dir := newTestEngine(t)
	out := filepath.Join(dir, "hook-env.txt")
	script := "printf '%s|%s|%s' \"$TASKHUB_EVENT\" \"$TASKHUB_GROUP_ID\" \"$TASKHUB_TASK_ID\" > " + out
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.ShellHooks = []ShellHookConfig{{Event: EventGroupDone, Command: script, TimeoutSec: 5}}
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	res := eng.Notify(context.Background(), NotificationEvent{
		EventSeq: 4, EventType: EventGroupDone, GroupID: "G001", TaskID: "G001-T03",
	})
	if len(res) != 1 || !res[0].Success {
		t.Fatalf("expected successful shell hook, got %+v", res)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read hook output: %v", err)
	}
	if string(raw) != "group_done|G001|G001-T03" {
		t.Fatalf("unexpected env injection: %q", string(raw))
	}
}

// TestWebhookTruncatesLongMarkdown 覆盖「markdown 正文截断不超过 3800 字符」。
func TestWebhookTruncatesLongMarkdown(t *testing.T) {
	eng, _, _ := newTestEngine(t)
	var gotLen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Markdown struct {
				Content string `json:"content"`
			} `json:"markdown"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotLen.Store(int64(len([]rune(body.Markdown.Content))))
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.WecomWebhook.Enabled = true
	cfg.WecomWebhook.WebhookURL = srv.URL
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	res := eng.Notify(context.Background(), NotificationEvent{
		EventType: EventEscalated, Title: "长正文", Body: strings.Repeat("返", 5000),
	})
	if len(res) != 1 || !res[0].Success {
		t.Fatalf("expected successful webhook delivery, got %+v", res)
	}
	if n := gotLen.Load(); n == 0 || n > maxMarkdownRunes {
		t.Fatalf("markdown content not truncated, rune len=%d", n)
	}
}

// TestWebhookNonZeroErrcodeFails 覆盖「errcode != 0 判失败并带上错误码」。
func TestWebhookNonZeroErrcodeFails(t *testing.T) {
	eng, store, _ := newTestEngine(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":93000,"errmsg":"invalid webhook url"}`))
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.WecomWebhook.Enabled = true
	cfg.WecomWebhook.WebhookURL = srv.URL
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	res := eng.Notify(context.Background(), NotificationEvent{EventSeq: 9, EventType: EventEscalated})
	if len(res) != 1 || res[0].Success || res[0].ErrorCode != "errcode_93000" {
		t.Fatalf("expected errcode_93000 failure, got %+v", res)
	}
	rows, err := store.ListDeliveries(context.Background(), 10)
	if err != nil || len(rows) != 1 || rows[0].Success {
		t.Fatalf("expected failed ledger row, got %+v err=%v", rows, err)
	}
}

// TestNotifyForceBypassesSwitches 覆盖「Force 跳过总开关与事件开关」。
func TestNotifyForceBypassesSwitches(t *testing.T) {
	eng, _, _ := newTestEngine(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Enabled = false
	cfg.WecomWebhook.Enabled = true
	cfg.WecomWebhook.WebhookURL = srv.URL
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if res := eng.Notify(context.Background(), NotificationEvent{EventType: EventTaskDone}); len(res) != 0 {
		t.Fatalf("disabled engine must skip delivery, got %+v", res)
	}
	res := eng.Notify(context.Background(), NotificationEvent{EventType: EventTaskDone, Force: true, Title: "测试"})
	if len(res) != 1 || !res[0].Success || hits.Load() != 1 {
		t.Fatalf("Force must bypass switches, got %+v hits=%d", res, hits.Load())
	}
}

// TestRenderQRSVG 覆盖「本地渲染标准 SVG」。
func TestRenderQRSVG(t *testing.T) {
	svg, err := renderQRSVG("https://work.weixin.qq.com/qr/sc-1")
	if err != nil {
		t.Fatalf("renderQRSVG: %v", err)
	}
	if !strings.HasPrefix(svg, "<svg") || !strings.HasSuffix(svg, "</svg>") {
		t.Fatalf("expected standard svg document, got prefix %q", svg[:min(24, len(svg))])
	}
}

// TestWecomWSRoundTripperPreservesCamelCaseHeaders 防止回归：企业微信 Wwebsvr 大小写敏感，
// 必须把 Go 规范化的 Sec-Websocket-* 恢复为 RFC 6455 驼峰拼写 Sec-WebSocket-*。
func TestWecomWSRoundTripperPreservesCamelCaseHeaders(t *testing.T) {
	var captured http.Header
	rt := wecomWSRoundTripper{base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		captured = r.Header
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	req, err := http.NewRequest(http.MethodGet, "https://openws.work.weixin.qq.com/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Sec-WebSocket-Version", "13")
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if _, ok := captured["Sec-WebSocket-Key"]; !ok {
		t.Fatalf("expected camel-case Sec-WebSocket-Key key, got %v", captured)
	}
	if _, ok := captured["Sec-WebSocket-Version"]; !ok {
		t.Fatalf("expected camel-case Sec-WebSocket-Version key, got %v", captured)
	}
	if _, bad := captured["Sec-Websocket-Key"]; bad {
		t.Fatalf("canonical lowercase Sec-Websocket-Key must be removed, got %v", captured)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
