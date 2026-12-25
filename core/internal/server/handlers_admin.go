package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/notify"
)

// handleNotifiersGet 返回脱敏后的推送配置：密钥与 Webhook 只保留末 4 位。
func (s *Server) handleNotifiersGet(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, s.notifier.MaskedConfig())
}

// handleNotifiersStatus 返回企业微信智能机器人实时长连接状态与当前生效推送目标，供控制台自动感知目标学习。
func (s *Server) handleNotifiersStatus(w http.ResponseWriter, r *http.Request) {
	_ = r
	masked := s.notifier.MaskedConfig()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"aibot_enabled":   masked.WecomAIBot.Enabled,
		"aibot_connected": s.notifier.AIBotConnected(),
		"aibot_error":     s.notifier.AIBotLastError(),
		"active_target":   s.notifier.ActiveAIBotTarget(),
		"default_targets": masked.WecomAIBot.DefaultTargets,
		"known_targets":   masked.WecomAIBot.KnownTargets,
	})
}

// handleNotifiersPut 保存推送配置；回传掩码值时保留原密钥不变。
func (s *Server) handleNotifiersPut(w http.ResponseWriter, r *http.Request) {
	var cfg notify.Config
	if !s.readBody(w, r, &cfg) {
		return
	}
	if err := s.notifier.SaveConfig(cfg); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"config_path": s.notifier.ConfigPath(),
		"config":      s.notifier.MaskedConfig(),
	})
}

// handleNotifyTest 发送一条强制测试消息（跳过事件开关，但仍走真实通道与台账）。
func (s *Server) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15e9)
	defer cancel()
	deliveries := s.notifier.Notify(ctx, notify.NotificationEvent{
		EventType: notify.EventTaskDone,
		Title:     "TaskHub 测试消息",
		Body:      "这是一条纯单向测试推送：TaskHub 只发出站消息，不接收也不响应任何回复。",
		Force:     true,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"deliveries": deliveries,
		"count":      len(deliveries),
	})
}

// handleQRStart 生成企业微信智能机器人扫码关联会话（本地渲染 QR，不请求外部服务）。
func (s *Server) handleQRStart(w http.ResponseWriter, r *http.Request) {
	session, err := s.notifier.StartWecomQR(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, session)
}

// handleQRPoll 轮询扫码结果；成功时只回传 BotID，绝不回显 Secret。
func (s *Server) handleQRPoll(w http.ResponseWriter, r *http.Request) {
	scode := strings.TrimSpace(r.URL.Query().Get("scode"))
	if scode == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "scode is required")
		return
	}
	result, err := s.notifier.PollWecomQR(r.Context(), scode)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleRecover 执行容灾对账与离线暂存补交。
func (s *Server) handleRecover(w http.ResponseWriter, r *http.Request) {
	result, err := s.Reconcile(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"report":    result,
		"recovered": len(result.PendingPlans) + len(result.PendingSubmits),
	})
}
