package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// roleLevel 是可比较的角色等级：architect 覆盖 executor 的全部权限，反向绝不成立。
type roleLevel int

const (
	roleNone roleLevel = iota
	roleExecutor
	roleArchitect

	// roleAny 表示两种角色都可调用。
	roleAny = roleExecutor

	// uiSessionCookie 是 GET / 首页签发的进程内本地看板会话 Cookie，仅限同源回环使用。
	uiSessionCookie = "taskhub_ui"
)

// 角色名，与事件流与日志口径一致。
const (
	RoleArchitect = "architect"
	RoleExecutor  = "executor"
)

// ctxKey 避免与其它包的同名 context key 冲突。
type ctxKey string

const roleCtxKey ctxKey = "taskhub.role"

// generateUISecret 为本次守护进程生成随机 UI 会话密钥（不落盘、不与双 Token 共享）。
func generateUISecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("server: generate ui secret: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// authenticate 解析 Authorization: Bearer <token> 并判定角色。
//
// 用常数时间比较，避免按响应时间逐字节试探 Token。
func (s *Server) authenticate(r *http.Request) (roleLevel, bool) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return roleNone, false
	}
	token := strings.TrimSpace(header[len(prefix):])
	if token == "" {
		return roleNone, false
	}
	if secureEqual(token, s.opts.ArchitectToken) {
		return roleArchitect, true
	}
	if secureEqual(token, s.opts.ExecutorToken) {
		return roleExecutor, true
	}
	return roleNone, false
}

// guard 包住 Agent 协议端点：只认 Bearer Token，先鉴权再校验最低角色等级。
func (s *Server) guard(min roleLevel, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		level, ok := s.authenticate(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		if level < min {
			// 执行器触碰 Architect 专用写端点：必须严格 403，不得降级成 401。
			writeError(w, http.StatusForbidden, "forbidden", "this endpoint requires the architect token")
			return
		}
		fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, level)))
	}
}

// guardWithUICookie 用于看板读端点与人工运维操作：
//   - 若请求带了 Authorization 头，严格走 Bearer 鉴权（含 executor 越权 403）；
//   - 否则仅当携带首页签发的 SameSite=Strict 回环 UI Cookie 时放行，无 Cookie 一律 401。
func (s *Server) guardWithUICookie(min roleLevel, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			s.guard(min, fn)(w, r)
			return
		}
		if s.hasValidUICookie(r) {
			fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
			return
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
	}
}

// guardLocalUI 用于仅绑回环的本地控制台管理接口（推送配置、扫码、投递台账、看板 SSE）：
//   - 若请求带了 Authorization 头，严格走 Bearer 鉴权（executor 越权仍返回 403）；
//   - 若未带头，仅放行来自回环地址且非跨站（防 CSRF）的本地请求。
func (s *Server) guardLocalUI(min roleLevel, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			s.guard(min, fn)(w, r)
			return
		}
		if !isLoopbackRemote(r.RemoteAddr) || !isLocalOriginAllowed(r) {
			writeError(w, http.StatusForbidden, "forbidden", "cross-origin or non-loopback local UI request rejected")
			return
		}
		fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
	}
}

// hasValidUICookie 校验来自本地浏览器看板的 SameSite=Strict 会话 Cookie。
func (s *Server) hasValidUICookie(r *http.Request) bool {
	if s.uiSecret == "" || !isLoopbackRemote(r.RemoteAddr) || !isLocalOriginAllowed(r) {
		return false
	}
	cookie, err := r.Cookie(uiSessionCookie)
	if err != nil {
		return false
	}
	return secureEqual(strings.TrimSpace(cookie.Value), s.uiSecret)
}

// isLoopbackRemote 确认 TCP 对端属于本机回环地址。
func isLoopbackRemote(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isLocalOriginAllowed 拦截外部网页通过浏览器发起的跨站请求（CSRF）。
func isLocalOriginAllowed(r *http.Request) bool {
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" {
		if site != "same-origin" && site != "none" {
			return false
		}
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.Trim(parsed.Hostname(), "[]"))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// roleOf 返回当前请求的角色名，供审计事件与日志使用。
func roleOf(r *http.Request) string {
	if level, ok := r.Context().Value(roleCtxKey).(roleLevel); ok && level == roleArchitect {
		return RoleArchitect
	}
	return RoleExecutor
}

// secureEqual 是长度与内容都常数时间的字符串比较。
func secureEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
