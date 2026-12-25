package notify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/skip2/go-qrcode"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	qrGeneratePath = "/ai/qc/generate"
	qrQueryPath    = "/ai/qc/query_result"
	qrSource       = "agent-taskhub"

	qrStatusPending = "pending"
	qrStatusSuccess = "success"
	qrStatusExpired = "expired"

	botSubCmd     = "aibot_subscribe"
	botPingCmd    = "ping"
	botSendMsgCmd = "aibot_send_msg"
	botEventCmd   = "aibot_event_callback"
	botMsgCmd     = "aibot_msg_callback"
	botDiscCmd    = "disconnected_event"

	botHeartbeatInterval = 30 * time.Second
	botHandshakeTimeout  = 10 * time.Second
	botReplyTimeout      = 5 * time.Second
	botBackoffMin        = 1 * time.Second
	botBackoffMax        = 30 * time.Second
	qrSVGSize            = 256
)

// errConnClosed 表示 WebSocket 连接在等待回执期间断开。
var errConnClosed = errors.New("notify: wecom aibot connection closed")

// QRSession 是一次扫码关联会话，QRSVG 由本地库生成，不请求任何外部服务。
type QRSession struct {
	SCode   string `json:"scode"`
	AuthURL string `json:"auth_url"`
	QRSVG   string `json:"qr_svg"`
	Status  string `json:"status"`
}

// QRPollResult 是扫码轮询结果；成功时只返回 BotID，绝不返回 Secret。
type QRPollResult struct {
	Status string `json:"status"`
	BotID  string `json:"bot_id,omitempty"`
}

// botInfo 是扫码成功后企微返回的机器人凭据，只在内存与 notifiers.json 间流转。
type botInfo struct {
	BotID   string `json:"botid"`
	Secret  string `json:"secret"`
	UserID  string `json:"userid"`
	Creator string `json:"creator"`
	ChatID  string `json:"chatid"`
}

// qrData 兼容顶层字段与 data 包裹两种响应形态。
type qrData struct {
	SCode    string  `json:"scode"`
	AuthURL  string  `json:"auth_url"`
	AuthURL2 string  `json:"authUrl"`
	Status   string  `json:"status"`
	UserID   string  `json:"userid"`
	ChatID   string  `json:"chatid"`
	BotInfo  botInfo `json:"bot_info"`
}

// qrEnvelope 是企微扫码接口的响应信封（顶层 + data 二选一）。
type qrEnvelope struct {
	qrData
	Data *qrData `json:"data"`
}

// resolve 把顶层与 data 包裹的字段合并成一份视图（顶层优先）。
func (q qrEnvelope) resolve() qrData {
	out := q.qrData
	if q.Data == nil {
		return out
	}
	nested := *q.Data
	if out.SCode == "" {
		out.SCode = nested.SCode
	}
	if out.AuthURL == "" {
		out.AuthURL = nested.AuthURL
	}
	if out.AuthURL2 == "" {
		out.AuthURL2 = nested.AuthURL2
	}
	if out.Status == "" {
		out.Status = nested.Status
	}
	if out.BotInfo.BotID == "" {
		out.BotInfo.BotID = nested.BotInfo.BotID
	}
	if out.BotInfo.Secret == "" {
		secret := nested.BotInfo.Secret
		out.BotInfo.Secret = secret
	}
	if out.UserID == "" {
		out.UserID = nested.UserID
	}
	if out.ChatID == "" {
		out.ChatID = nested.ChatID
	}
	if out.BotInfo.UserID == "" {
		out.BotInfo.UserID = nested.BotInfo.UserID
	}
	if out.BotInfo.Creator == "" {
		out.BotInfo.Creator = nested.BotInfo.Creator
	}
	if out.BotInfo.ChatID == "" {
		out.BotInfo.ChatID = nested.BotInfo.ChatID
	}
	return out
}

// authURL 返回 auth_url 或 authUrl 中先出现的那个。
func (d qrData) authURL() string {
	if strings.TrimSpace(d.AuthURL) != "" {
		return strings.TrimSpace(d.AuthURL)
	}
	return strings.TrimSpace(d.AuthURL2)
}

// StartWecomQR 生成扫码关联会话：调用企微生成 scode/auth_url，并用本地库渲染 SVG。
func (e *Engine) StartWecomQR(ctx context.Context) (*QRSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	baseURL := strings.TrimSpace(e.LoadConfig().WecomAIBot.QRBaseURL)
	if baseURL == "" {
		baseURL = defaultQRBaseURL
	}
	endpoint := strings.TrimRight(baseURL, "/") + qrGeneratePath + "?source=" + url.QueryEscape(qrSource)
	var env qrEnvelope
	if err := e.getJSON(ctx, endpoint, &env); err != nil {
		return nil, fmt.Errorf("notify: start wecom qr: %w", err)
	}
	resolved := env.resolve()
	scode := strings.TrimSpace(resolved.SCode)
	if scode == "" {
		return nil, errors.New("notify: wecom qr response missing scode")
	}
	authURL := resolved.authURL()
	if authURL == "" {
		authURL = strings.TrimRight(baseURL, "/") + "/qr/" + scode
	}
	svg, err := renderQRSVG(authURL)
	if err != nil {
		return nil, err
	}
	return &QRSession{SCode: scode, AuthURL: authURL, QRSVG: svg, Status: qrStatusPending}, nil
}

// PollWecomQR 轮询扫码结果；成功时把 botid/secret 落盘并启用 wecom-aibot，只回传 BotID。
func (e *Engine) PollWecomQR(ctx context.Context, scode string) (*QRPollResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	scode = strings.TrimSpace(scode)
	if scode == "" {
		return nil, errors.New("notify: empty qr scode")
	}
	baseURL := strings.TrimSpace(e.LoadConfig().WecomAIBot.QRBaseURL)
	if baseURL == "" {
		baseURL = defaultQRBaseURL
	}
	endpoint := strings.TrimRight(baseURL, "/") + qrQueryPath + "?scode=" + url.QueryEscape(scode)
	var env qrEnvelope
	if err := e.getJSON(ctx, endpoint, &env); err != nil {
		return nil, fmt.Errorf("notify: poll wecom qr: %w", err)
	}
	resolved := env.resolve()
	switch strings.ToLower(strings.TrimSpace(resolved.Status)) {
	case qrStatusSuccess:
		botID := strings.TrimSpace(resolved.BotInfo.BotID)
		botCred := strings.TrimSpace(resolved.BotInfo.Secret)
		if botID == "" || botCred == "" {
			return nil, errors.New("notify: wecom qr success without bot_info")
		}
		cfg := e.LoadConfig()
		cfg.WecomAIBot.Enabled = true
		cfg.WecomAIBot.BotID = botID
		cfg.WecomAIBot.Secret = botCred
		if err := e.SaveConfig(cfg); err != nil {
			return nil, err
		}
		for _, candidate := range []string{resolved.ChatID, resolved.UserID, resolved.BotInfo.ChatID, resolved.BotInfo.UserID, resolved.BotInfo.Creator} {
			if strings.TrimSpace(candidate) != "" {
				e.addKnownTarget(candidate)
				break
			}
		}
		return &QRPollResult{Status: qrStatusSuccess, BotID: botID}, nil
	case qrStatusExpired, "invalid", "failed", "cancel":
		return &QRPollResult{Status: qrStatusExpired}, nil
	default:
		return &QRPollResult{Status: qrStatusPending}, nil
	}
}

// getJSON 发起 GET 并把 2xx 响应解析进 out。
func (e *Engine) getJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected status %d: %s", resp.StatusCode, truncateRunes(string(raw), 200))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode body: %w", err)
	}
	return nil
}

// renderQRSVG 用 go-qrcode 本地渲染标准 SVG，不请求任何外部二维码服务。
func renderQRSVG(content string) (string, error) {
	qr, err := qrcode.New(content, qrcode.Medium)
	if err != nil {
		return "", fmt.Errorf("notify: render qr: %w", err)
	}
	bitmap := qr.Bitmap()
	dim := len(bitmap)
	if dim == 0 {
		return "", errors.New("notify: render qr: empty bitmap")
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" shape-rendering="crispEdges">`, qrSVGSize, qrSVGSize, dim, dim))
	b.WriteString(`<rect width="100%" height="100%" fill="#ffffff"/>`)
	b.WriteString(`<path fill="#000000" d="`)
	for y, row := range bitmap {
		for x, filled := range row {
			if !filled {
				continue
			}
			b.WriteString(fmt.Sprintf("M%d %dh1v1h-1z", x, y))
		}
	}
	b.WriteString(`"/>`)
	b.WriteString(`</svg>`)
	return b.String(), nil
}

// botFrame 是企业微信智能机器人 WebSocket 的通用帧。
type botFrame struct {
	Cmd     string          `json:"cmd,omitempty"`
	Headers map[string]any  `json:"headers,omitempty"`
	Body    json.RawMessage `json:"body,omitempty"`
	ErrCode int             `json:"errcode"`
	ErrMsg  string          `json:"errmsg,omitempty"`
}

// botEventBody 只解析会话目标与事件类型字段；入站文本一律不解析、不执行。
type botEventBody struct {
	ChatID string `json:"chatid"`
	From   struct {
		UserID string `json:"userid"`
	} `json:"from"`
	Event struct {
		EventType string `json:"eventtype"`
	} `json:"event"`
}

// isDisconnectedFrame 兼容直接 cmd 与企微真实线协议（aibot_event_callback 内嵌 event.eventtype）。
func isDisconnectedFrame(frame botFrame) bool {
	if frame.Cmd == botDiscCmd {
		return true
	}
	if frame.Cmd != botEventCmd || len(frame.Body) == 0 {
		return false
	}
	var body botEventBody
	if err := json.Unmarshal(frame.Body, &body); err != nil {
		return false
	}
	return strings.TrimSpace(body.Event.EventType) == botDiscCmd
}

// botSubscribeBody 是订阅认证消息体。
type botSubscribeBody struct {
	BotID  string `json:"bot_id"`
	Secret string `json:"secret"`
}

// botSendBody 是主动推送消息体。
type botSendBody struct {
	ChatID   string `json:"chatid"`
	MsgType  string `json:"msgtype"`
	Markdown struct {
		Content string `json:"content"`
	} `json:"markdown"`
}

// newReqID 生成 "<prefix>_<unixnano>_<rand>" 形式的请求 ID。
func newReqID(prefix string) string {
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixNano(), hex.EncodeToString(suffix))
}

// botConn 封装一次 WebSocket 连接：串行写 + req_id 回执配对。
type botConn struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	waitMu  sync.Mutex
	waiters map[string]chan botFrame
	done    chan struct{}
	once    sync.Once
}

// wecomWSRoundTripper 修正企业微信 openws.work.weixin.qq.com（Wwebsvr）对
// WebSocket 握手头大小写敏感的怪癖：Go net/http 的 Header.Set 会把
// "Sec-WebSocket-Key" / "Sec-WebSocket-Version" 规范化成小写 "s"（Sec-Websocket-*），
// 导致企微服务端直接回 404；这里在写出前把 map 键恢复成 RFC 6455 驼峰拼写。
type wecomWSRoundTripper struct {
	base http.RoundTripper
}

func (rt wecomWSRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	for canonical, camel := range map[string]string{
		"Sec-Websocket-Key":        "Sec-WebSocket-Key",
		"Sec-Websocket-Version":    "Sec-WebSocket-Version",
		"Sec-Websocket-Protocol":   "Sec-WebSocket-Protocol",
		"Sec-Websocket-Extensions": "Sec-WebSocket-Extensions",
	} {
		if vals, ok := cloned.Header[canonical]; ok {
			delete(cloned.Header, canonical)
			cloned.Header[camel] = vals
		}
	}
	return rt.base.RoundTrip(cloned)
}

// newBotConn 建立并接管一条 WebSocket 连接。
func newBotConn(ctx context.Context, wsURL string) (*botConn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, botHandshakeTimeout)
	defer cancel()
	base := http.DefaultTransport
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		base = tr.Clone()
	}
	client := &http.Client{Transport: wecomWSRoundTripper{base: base}}
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: client,
	})
	if err != nil {
		return nil, fmt.Errorf("notify: dial wecom aibot: %w", err)
	}
	return &botConn{conn: conn, waiters: make(map[string]chan botFrame), done: make(chan struct{})}, nil
}

// writeFrame 串行化写操作（coder/websocket 不允许并发写）。
func (c *botConn) writeFrame(ctx context.Context, frame any) error {
	payload, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	writeCtx, cancel := context.WithTimeout(ctx, botHandshakeTimeout)
	defer cancel()
	return c.conn.Write(writeCtx, websocket.MessageText, payload)
}

// expect 注册一个等待指定 req_id 回执的通道。
func (c *botConn) expect(reqID string) chan botFrame {
	ch := make(chan botFrame, 1)
	c.waitMu.Lock()
	c.waiters[reqID] = ch
	c.waitMu.Unlock()
	return ch
}

// forget 清理未命中的等待通道，避免 map 泄漏。
func (c *botConn) forget(reqID string) {
	c.waitMu.Lock()
	delete(c.waiters, reqID)
	c.waitMu.Unlock()
}

// dispatch 把回执帧投递给对应等待者；返回 true 表示已被认领。
func (c *botConn) dispatch(frame botFrame) bool {
	reqID := botReqID(frame)
	if reqID == "" {
		return false
	}
	c.waitMu.Lock()
	ch, ok := c.waiters[reqID]
	delete(c.waiters, reqID)
	c.waitMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- frame:
	default:
	}
	return true
}

// botReqID 从帧头提取 req_id。
func botReqID(frame botFrame) string {
	if frame.Headers == nil {
		return ""
	}
	reqID, _ := frame.Headers["req_id"].(string)
	return reqID
}

// wait 等待指定 req_id 的回执，超时返回错误。
func (c *botConn) wait(ctx context.Context, reqID string, ch chan botFrame, timeout time.Duration) (botFrame, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case frame := <-ch:
		return frame, nil
	case <-ctx.Done():
		c.forget(reqID)
		return botFrame{}, ctx.Err()
	case <-c.done:
		c.forget(reqID)
		return botFrame{}, errConnClosed
	case <-timer.C:
		c.forget(reqID)
		return botFrame{}, fmt.Errorf("notify: wecom aibot timeout waiting %s", reqID)
	}
}

// close 优雅关闭连接。
func (c *botConn) close() {
	_ = c.conn.Close(websocket.StatusNormalClosure, "")
}

// markClosed 关闭 done 通道，唤醒所有等待回执的调用方（幂等）。
func (c *botConn) markClosed() {
	c.once.Do(func() { close(c.done) })
}

// abort 立即断开连接，用于打断阻塞读。
func (c *botConn) abort() {
	_ = c.conn.CloseNow()
}

// sendMarkdown 在已认证连接上推送一条 markdown 消息并等待同 req_id 回执。
//
// 返回的投递记录在失败时携带错误码与信息，成功时 Success 为 true。
func (c *botConn) sendMarkdown(ctx context.Context, chatID, text string) (model.NotificationDelivery, error) {
	var body botSendBody
	body.ChatID = chatID
	body.MsgType = msgTypeMarkdown
	body.Markdown.Content = truncateRunes(text, maxMarkdownRunes)
	sendID := newReqID(botSendMsgCmd)
	sendCh := c.expect(sendID)
	send := map[string]any{
		"cmd":     botSendMsgCmd,
		"headers": map[string]any{"req_id": sendID},
		"body":    body,
	}
	if err := c.writeFrame(ctx, send); err != nil {
		c.forget(sendID)
		return failedDelivery(ChannelWecomAIBot, chatID, "send_failed", err.Error()), err
	}
	receipt, err := c.wait(ctx, sendID, sendCh, botReplyTimeout)
	if err != nil {
		return failedDelivery(ChannelWecomAIBot, chatID, "send_timeout", err.Error()), err
	}
	if receipt.ErrCode != 0 {
		code := fmt.Sprintf("errcode_%d", receipt.ErrCode)
		return failedDelivery(ChannelWecomAIBot, chatID, code, receipt.ErrMsg), errors.New(receipt.ErrMsg)
	}
	return okDelivery(ChannelWecomAIBot, chatID), nil
}

// runAIBot 是 wecom-aibot 后台连接主循环：认证 + 心跳 + 指数退避重连。
func (e *Engine) runAIBot(ctx context.Context, worker *aibotWorker) {
	defer close(worker.done)
	backoff := botBackoffMin
	for {
		if ctx.Err() != nil {
			return
		}
		fatal := e.runAIBotSession(ctx)
		if ctx.Err() != nil || fatal {
			return
		}
		// 认证成功过就重置退避：长连接偶发抖动不应把下次重连固定拖到 30s。
		if e.lastAuthOK() {
			backoff = botBackoffMin
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > botBackoffMax {
			backoff = botBackoffMax
		}
	}
}

// runAIBotSession 跑一轮连接；返回 true 表示服务端明确下发 disconnected_event（停止盲目重连）。
func (e *Engine) runAIBotSession(ctx context.Context) bool {
	cfg := e.LoadConfig().WecomAIBot
	if cfg.BotID == "" || cfg.Secret == "" {
		return true
	}
	conn, err := newBotConn(ctx, cfg.WSURL)
	if err != nil {
		e.setBotError("长连接握手失败: " + err.Error())
		return false
	}
	defer conn.close()

	// 读协程必须先于订阅启动：否则订阅回执无人消费，入站回调也不会被记录。
	readCtx, cancelRead := context.WithCancel(ctx)
	drop := make(chan struct{}, 1)
	fatal := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		e.readAIBotLoop(readCtx, conn, drop, fatal)
	}()
	go func() {
		defer wg.Done()
		e.heartbeatAIBotLoop(readCtx, conn)
	}()
	defer func() {
		cancelRead()
		conn.abort()
		wg.Wait()
	}()

	reqID := newReqID(botSubCmd)
	authCh := conn.expect(reqID)
	cred := cfg.Secret
	subscribe := map[string]any{
		"cmd":     botSubCmd,
		"headers": map[string]any{"req_id": reqID},
		"body":    botSubscribeBody{BotID: cfg.BotID, Secret: cred},
	}
	if err := conn.writeFrame(ctx, subscribe); err != nil {
		conn.forget(reqID)
		e.setBotError("发送认证帧失败: " + err.Error())
		return false
	}
	ack, err := conn.wait(ctx, reqID, authCh, botHandshakeTimeout)
	if err != nil {
		e.setBotError("等待认证回执失败: " + err.Error())
		return false
	}
	if ack.ErrCode != 0 {
		e.setBotError(fmt.Sprintf("企微认证拒绝 (errcode=%d): %s", ack.ErrCode, ack.ErrMsg))
		return false
	}

	// 只有认证成功后才对外暴露：并发 Notify 不会复用到未认证连接。
	e.setLiveConn(conn)
	defer e.clearLiveConn(conn)

	fatalStop := false
	select {
	case <-ctx.Done():
	case <-drop:
		e.setBotError("长连接中断，正在重连…")
	case <-fatal:
		e.setBotError("收到 disconnected_event（可能有其他客户端使用同一 BotID 顶掉了连接）")
		fatalStop = true
	}
	return fatalStop
}

// readAIBotLoop 读取并处理入站帧；严格单向：只记录会话目标，绝不回复。
func (e *Engine) readAIBotLoop(ctx context.Context, conn *botConn, drop, fatal chan<- struct{}) {
	defer conn.markClosed()
	for {
		if ctx.Err() != nil {
			return
		}
		_, data, err := conn.conn.Read(ctx)
		if err != nil {
			signal(drop)
			return
		}
		var frame botFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		if isDisconnectedFrame(frame) {
			signal(fatal)
			return
		}
		if conn.dispatch(frame) {
			continue
		}
		e.observeInbound(frame)
	}
}

// signal 非阻塞地通知一个容量为 1 的信号通道。
func signal(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// observeInbound 从入站回调中提取会话目标并持久化；绝不回复、绝不解析或执行文本。
func (e *Engine) observeInbound(frame botFrame) {
	switch frame.Cmd {
	case botEventCmd, botMsgCmd:
	default:
		return
	}
	var body botEventBody
	if len(frame.Body) == 0 {
		return
	}
	if err := json.Unmarshal(frame.Body, &body); err != nil {
		return
	}
	target := strings.TrimSpace(body.ChatID)
	if target == "" {
		target = strings.TrimSpace(body.From.UserID)
	}
	e.addKnownTarget(target)
}

// heartbeatAIBotLoop 每 30s 发送一次 ping 保活。
func (e *Engine) heartbeatAIBotLoop(ctx context.Context, conn *botConn) {
	ticker := time.NewTicker(botHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			frame := map[string]any{
				"cmd":     botPingCmd,
				"headers": map[string]any{"req_id": newReqID(botPingCmd)},
			}
			if err := conn.writeFrame(ctx, frame); err != nil {
				return
			}
		}
	}
}

// sendWecomAIBot 主动推送一条 markdown 消息；无可用目标时明确记为失败并写入台账。
func (e *Engine) sendWecomAIBot(ctx context.Context, text string) model.NotificationDelivery {
	channel := ChannelWecomAIBot
	cfg := e.LoadConfig().WecomAIBot
	target := pickTarget(cfg)
	if target == "" {
		return failedDelivery(channel, "", "no_target",
			"wecom-aibot 尚未学习到默认会话：企微扫码接口仅返回机器人凭据、不返回您的账号 ID；请在企业微信打开该机器人窗口随便发一句（如 hi），TaskHub 会自动记住您的默认推送会话（无需手填 default_targets，且不会回复任何消息）")
	}
	if cfg.BotID == "" || cfg.Secret == "" {
		return failedDelivery(channel, target, "not_configured", "wecom-aibot 未配置 bot_id 或 secret")
	}
	// 优先复用后台已认证的长连接：扫码目标往往只存在于那条连接的入站回调里。
	if live := e.liveConn(); live != nil {
		if receipt, err := live.sendMarkdown(ctx, target, text); err != nil {
			return failedDelivery(channel, target, receipt.ErrorCode, receipt.ErrorMsg)
		}
		return okDelivery(channel, target)
	}
	conn, err := newBotConn(ctx, cfg.WSURL)
	if err != nil {
		return failedDelivery(channel, target, "connect_failed", err.Error())
	}
	defer conn.abort()

	// 读协程必须先于订阅启动，否则订阅回执无人消费。
	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	go e.readAIBotLoop(readCtx, conn, make(chan struct{}, 1), make(chan struct{}, 1))

	subscribeID := newReqID(botSubCmd)
	subscribeCh := conn.expect(subscribeID)
	cred := cfg.Secret
	subscribe := map[string]any{
		"cmd":     botSubCmd,
		"headers": map[string]any{"req_id": subscribeID},
		"body":    botSubscribeBody{BotID: cfg.BotID, Secret: cred},
	}
	if err := conn.writeFrame(ctx, subscribe); err != nil {
		conn.forget(subscribeID)
		return failedDelivery(channel, target, "subscribe_failed", err.Error())
	}
	ack, err := conn.wait(ctx, subscribeID, subscribeCh, botHandshakeTimeout)
	if err != nil {
		return failedDelivery(channel, target, "subscribe_timeout", err.Error())
	}
	if ack.ErrCode != 0 {
		return failedDelivery(channel, target, fmt.Sprintf("errcode_%d", ack.ErrCode), ack.ErrMsg)
	}

	sendID := newReqID(botSendMsgCmd)
	sendCh := conn.expect(sendID)
	var body botSendBody
	body.ChatID = target
	body.MsgType = msgTypeMarkdown
	body.Markdown.Content = truncateRunes(text, maxMarkdownRunes)
	send := map[string]any{
		"cmd":     botSendMsgCmd,
		"headers": map[string]any{"req_id": sendID},
		"body":    body,
	}
	if err := conn.writeFrame(ctx, send); err != nil {
		conn.forget(sendID)
		return failedDelivery(channel, target, "send_failed", err.Error())
	}
	receipt, err := conn.wait(ctx, sendID, sendCh, botReplyTimeout)
	if err != nil {
		return failedDelivery(channel, target, "send_timeout", err.Error())
	}
	if receipt.ErrCode != 0 {
		return failedDelivery(channel, target, fmt.Sprintf("errcode_%d", receipt.ErrCode), receipt.ErrMsg)
	}
	return okDelivery(channel, target)
}
