package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// wecomResponse 是企业微信开放接口的通用响应信封。
type wecomResponse struct {
	ErrCode int    `json:"errcode"`
	ErrMsg  string `json:"errmsg"`
}

// wecomMarkdownPayload 是群机器人 markdown 消息体。
type wecomMarkdownPayload struct {
	MsgType  string `json:"msgtype"`
	Markdown struct {
		Content string `json:"content"`
	} `json:"markdown"`
}

// wecomTextPayload 是群机器人 text 消息体（支持 mentioned_list）。
type wecomTextPayload struct {
	MsgType string `json:"msgtype"`
	Text    struct {
		Content       string   `json:"content"`
		MentionedList []string `json:"mentioned_list,omitempty"`
	} `json:"text"`
}

// buildWecomWebhookPayload 按 msg_type 构造请求体；markdown 正文按 rune 截断到 3800 字符。
func buildWecomWebhookPayload(cfg WecomWebhookConfig, text string) ([]byte, error) {
	if cfg.MsgType == msgTypeText {
		var payload wecomTextPayload
		payload.MsgType = msgTypeText
		payload.Text.Content = truncateRunes(text, maxMarkdownRunes)
		payload.Text.MentionedList = cfg.Mentions
		return json.Marshal(payload)
	}
	var payload wecomMarkdownPayload
	payload.MsgType = msgTypeMarkdown
	payload.Markdown.Content = truncateRunes(text, maxMarkdownRunes)
	return json.Marshal(payload)
}

// sendWecomWebhook 向企业微信群机器人 Webhook 推送一条消息。
//
// 判定成功的条件是：HTTP 2xx 且响应 JSON 的 errcode == 0；其它情况一律记为失败。
func (e *Engine) sendWecomWebhook(ctx context.Context, cfg WecomWebhookConfig, text string) model.NotificationDelivery {
	channel := ChannelWecomWebhook
	target := webhookTarget(cfg.WebhookURL)
	body, err := buildWecomWebhookPayload(cfg, text)
	if err != nil {
		return failedDelivery(channel, target, "encode_failed", err.Error())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return failedDelivery(channel, target, "request_build_failed", err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return failedDelivery(channel, target, "network_error", err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return failedDelivery(channel, target, "read_failed", err.Error())
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return failedDelivery(channel, target, fmt.Sprintf("http_%d", resp.StatusCode), truncateRunes(string(raw), 200))
	}
	var parsed wecomResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return failedDelivery(channel, target, "bad_response", truncateRunes(string(raw), 200))
	}
	if parsed.ErrCode != 0 {
		return failedDelivery(channel, target, fmt.Sprintf("errcode_%d", parsed.ErrCode), parsed.ErrMsg)
	}
	return okDelivery(channel, target)
}

// webhookTarget 从 Webhook URL 提取 host+path 作为台账目标（不含 key 查询参数，避免凭据入账）。
func webhookTarget(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return "webhook"
	}
	return parsed.Host + parsed.Path
}
