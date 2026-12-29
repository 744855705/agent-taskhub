package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	clusterauth "github.com/744855705/agent-taskhub/core/internal/auth"
	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	// adminSessionCookie 是 Admin Session 的 HttpOnly 会话 Cookie。
	adminSessionCookie = "taskhub_admin_session"
	// csrfHeader 是 Admin Session 写操作必须携带的 CSRF 头。
	csrfHeader = "X-CSRF-Token"
	// pendingTokenTTL 是通道 A 等待一键授权推送的短时效窗口。
	pendingTokenTTL = 10 * time.Minute
)

// pendingNodeEntry 是内存中待授权节点的短期登记。
type pendingNodeEntry struct {
	nodeID  string
	role    string
	expires time.Time
}

// pendingNodePush 是通道 A 推送给节点的授权结果（唯一一次出现明文 Node Token）。
type pendingNodePush struct {
	NodeID       string `json:"node_id"`
	NodeToken    string `json:"node_token"`
	CredentialID string `json:"credential_id"`
	Fingerprint  string `json:"fingerprint"`
	Role         string `json:"role"`
	ExpiresAt    string `json:"expires_at,omitempty"`
}

// pendingNodeRegistry 保存 pending_token → 节点登记以及节点 → SSE 等待者。
type pendingNodeRegistry struct {
	mu      sync.Mutex
	entries map[string]pendingNodeEntry
	waiters map[string]map[chan pendingNodePush]struct{}
}

func newPendingNodeRegistry() *pendingNodeRegistry {
	return &pendingNodeRegistry{
		entries: make(map[string]pendingNodeEntry),
		waiters: make(map[string]map[chan pendingNodePush]struct{}),
	}
}

func (p *pendingNodeRegistry) register(token, nodeID, role string, ttl time.Duration) {
	if ttl <= 0 {
		ttl = pendingTokenTTL
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.entries[token] = pendingNodeEntry{nodeID: nodeID, role: role, expires: time.Now().Add(ttl)}
}

func (p *pendingNodeRegistry) lookup(token string) (pendingNodeEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.entries[token]
	if !ok {
		return pendingNodeEntry{}, false
	}
	if time.Now().After(entry.expires) {
		delete(p.entries, token)
		return pendingNodeEntry{}, false
	}
	return entry, true
}

func (p *pendingNodeRegistry) forget(token string) {
	p.mu.Lock()
	delete(p.entries, token)
	p.mu.Unlock()
}

func (p *pendingNodeRegistry) subscribe(nodeID string) (chan pendingNodePush, func()) {
	ch := make(chan pendingNodePush, 1)
	p.mu.Lock()
	set, ok := p.waiters[nodeID]
	if !ok {
		set = make(map[chan pendingNodePush]struct{})
		p.waiters[nodeID] = set
	}
	set[ch] = struct{}{}
	p.mu.Unlock()
	return ch, func() {
		p.mu.Lock()
		if set, ok := p.waiters[nodeID]; ok {
			delete(set, ch)
			if len(set) == 0 {
				delete(p.waiters, nodeID)
			}
		}
		p.mu.Unlock()
	}
}

// notify 将授权结果推给等待该节点的所有通道 A 订阅者，返回是否至少投递成功一次。
func (p *pendingNodeRegistry) notify(nodeID string, push pendingNodePush) bool {
	p.mu.Lock()
	set := p.waiters[nodeID]
	waiters := make([]chan pendingNodePush, 0, len(set))
	for ch := range set {
		waiters = append(waiters, ch)
	}
	p.mu.Unlock()
	delivered := false
	for _, ch := range waiters {
		select {
		case ch <- push:
			delivered = true
		default:
		}
	}
	return delivered
}

// adminSession 解析并校验管理会话 Cookie。
func (s *Server) adminSession(r *http.Request) (db.AuthSession, bool) {
	cookie, err := r.Cookie(adminSessionCookie)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return db.AuthSession{}, false
	}
	sess, err := s.authSvc.ValidateSession(r.Context(), strings.TrimSpace(cookie.Value))
	if err != nil {
		return db.AuthSession{}, false
	}
	return sess, true
}

// guardAdmin 保护管理员端点：
//   - 携带 Bearer 时接受本地静态 ArchitectToken（CLI 兼容）或 architect 角色 Node Token，执行器一律 403；
//   - 否则要求 Admin Session Cookie，涉及写入的端点在 requireCSRF 时必须带 X-CSRF-Token。
func (s *Server) guardAdmin(requireCSRF bool, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			if level, ok := s.authenticate(r); ok {
				if level < roleArchitect {
					writeError(w, http.StatusForbidden, "forbidden", "this endpoint requires the architect token")
					return
				}
				fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
				return
			}
			if token := bearerTokenFromHeader(r.Header.Get("Authorization")); token != "" {
				if _, node, err := s.authSvc.AuthenticateNodeToken(r.Context(), token); err == nil {
					if node.Role != RoleArchitect {
						writeError(w, http.StatusForbidden, "forbidden", "this endpoint requires an architect identity")
						return
					}
					fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
					return
				}
			}
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		sess, ok := s.adminSession(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid admin session")
			return
		}
		if requireCSRF && !s.authSvc.VerifyCSRF(sess, strings.TrimSpace(r.Header.Get(csrfHeader))) {
			writeError(w, http.StatusForbidden, "csrf_invalid", "missing or invalid CSRF token")
			return
		}
		fn(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey, roleArchitect)))
	}
}

// clientIP 取 TCP 对端地址作为限流键，避免信任可伪造的转发头。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

// writeClusterErr 把集群领域错误映射为稳定的 HTTP 状态码。
func (s *Server) writeClusterErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, clusterauth.ErrInvalidRole):
		writeError(w, http.StatusBadRequest, "invalid_role", err.Error())
	case errors.Is(err, clusterauth.ErrInvalidCredentials):
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "用户名或密码错误")
	case errors.Is(err, clusterauth.ErrAdminNotInitialized):
		writeError(w, http.StatusConflict, "admin_not_initialized", "管理员密码尚未初始化，请先在首页设置 admin 密码")
	case errors.Is(err, clusterauth.ErrSessionExpired):
		writeError(w, http.StatusUnauthorized, "session_expired", err.Error())
	case errors.Is(err, clusterauth.ErrTokenRevoked):
		writeError(w, http.StatusUnauthorized, "token_revoked", err.Error())
	case errors.Is(err, clusterauth.ErrPairingCodeInvalid):
		writeError(w, http.StatusUnauthorized, "invalid_pairing_code", err.Error())
	default:
		s.logger.Printf("cluster request failed: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
	}
}

// bearerTokenFromHeader 提取 Authorization: Bearer <token> 的 token 部分。
func bearerTokenFromHeader(header string) string {
	trimmed := strings.TrimSpace(header)
	const prefix = "Bearer "
	if len(trimmed) <= len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(trimmed[len(prefix):])
}

// handleAuthStatus 返回单管理员（admin）是否已设置密码以及当前浏览器是否已登录（公开只读，不泄露密钥）。
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	initialized, err := s.authSvc.IsAdminInitialized(r.Context())
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	resp := map[string]any{
		"ok":            true,
		"initialized":   initialized,
		"authenticated": false,
		"username":      clusterauth.DefaultAdminID,
	}
	if sess, ok := s.adminSession(r); ok {
		resp["authenticated"] = true
		resp["admin_id"] = sess.AdminID
		resp["csrf_token"] = sess.CSRFToken
		resp["expires_at"] = sess.ExpiresAt
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAuthSetup 首次打开页面时设置唯一管理员（admin）的登录密码，并自动签发登录会话。
// 一旦初始化完成，再次调用将严格返回 409 already_initialized。
func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	if !s.loginLimiter.Allow("setup:" + clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many attempts; try again later")
		return
	}
	initialized, err := s.authSvc.IsAdminInitialized(r.Context())
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if initialized {
		writeError(w, http.StatusConflict, "already_initialized", "管理员密码已初始化，请直接登录")
		return
	}
	var req struct {
		Username        string `json:"username"`
		Password        string `json:"password"`
		ConfirmPassword string `json:"confirm_password"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" {
		username = clusterauth.DefaultAdminID
	}
	if username != clusterauth.DefaultAdminID {
		writeError(w, http.StatusBadRequest, "bad_request", "仅支持唯一管理员账号 admin")
		return
	}
	password := strings.TrimSpace(req.Password)
	if len(password) < 6 {
		writeError(w, http.StatusBadRequest, "bad_request", "密码长度至少需要 6 位")
		return
	}
	if confirm := strings.TrimSpace(req.ConfirmPassword); confirm != "" && confirm != password {
		writeError(w, http.StatusBadRequest, "bad_request", "两次输入的密码不一致")
		return
	}
	if _, err := s.authSvc.InitAdminKey(r.Context(), password); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	sess, err := s.authSvc.LoginAdmin(r.Context(), password, clusterauth.DefaultSessionTTL)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    sess.SessionID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"username":   clusterauth.DefaultAdminID,
		"admin_id":   sess.AdminID,
		"session_id": sess.SessionID,
		"csrf_token": sess.CSRFToken,
		"expires_at": sess.ExpiresAt,
		"created_at": sess.CreatedAt,
	})
}

// handleAuthLogin 校验唯一管理员（admin）密码（或 CLI 传入的 admin_key）并签发 Admin Session Cookie（内存限流）。
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if !s.loginLimiter.Allow("login:" + clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many login attempts; try again later")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		AdminKey string `json:"admin_key"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	if u := strings.TrimSpace(req.Username); u != "" && u != clusterauth.DefaultAdminID {
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "用户名或密码错误")
		return
	}
	secret := strings.TrimSpace(req.Password)
	if secret == "" {
		secret = strings.TrimSpace(req.AdminKey)
	}
	if secret == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "password is required")
		return
	}
	sess, err := s.authSvc.LoginAdmin(r.Context(), secret, clusterauth.DefaultSessionTTL)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    sess.SessionID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"username":   clusterauth.DefaultAdminID,
		"admin_id":   sess.AdminID,
		"session_id": sess.SessionID,
		"csrf_token": sess.CSRFToken,
		"expires_at": sess.ExpiresAt,
		"created_at": sess.CreatedAt,
	})
}

// handleAuthLogout 吊销当前 Admin Session；写操作必须通过 CSRF 校验。
func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.adminSession(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid admin session")
		return
	}
	if !s.authSvc.VerifyCSRF(sess, strings.TrimSpace(r.Header.Get(csrfHeader))) {
		writeError(w, http.StatusForbidden, "csrf_invalid", "missing or invalid CSRF token")
		return
	}
	if err := s.authSvc.RevokeSession(r.Context(), sess.SessionID); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session_id": sess.SessionID, "logged_out": true})
}

// handleAuthMe 返回当前 Admin Session 的基础信息与 CSRF Token。
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.adminSession(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid admin session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"authenticated": true,
		"admin_id":      sess.AdminID,
		"session_id":    sess.SessionID,
		"csrf_token":    sess.CSRFToken,
		"created_at":    sess.CreatedAt,
		"expires_at":    sess.ExpiresAt,
		"last_seen_at":  sess.LastSeenAt,
	})
}

// handleNodeHello 注册/刷新节点并返回短时效 pending_token。
func (s *Server) handleNodeHello(w http.ResponseWriter, r *http.Request) {
	if !s.nodeLimiter.Allow("hello:" + clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many node hello requests; try again later")
		return
	}
	var req struct {
		NodeID           string   `json:"node_id"`
		Role             string   `json:"role"`
		HostApp          string   `json:"host_app"`
		AgentID          string   `json:"agent_id"`
		Hostname         string   `json:"hostname"`
		AgentCLIVersion  string   `json:"agent_cli_version"`
		GitVersion       string   `json:"git_version"`
		ProtocolVersion  string   `json:"protocol_version"`
		Capabilities     []string `json:"capabilities"`
		CapabilitiesJSON string   `json:"capabilities_json"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	capsJSON := strings.TrimSpace(req.CapabilitiesJSON)
	if capsJSON == "" {
		if raw, err := json.Marshal(req.Capabilities); err == nil {
			capsJSON = string(raw)
		}
	}
	if capsJSON == "" {
		capsJSON = "[]"
	}
	node, pendingToken, err := s.authSvc.RegisterNodeHello(r.Context(), db.AgentNode{
		NodeID:           strings.TrimSpace(req.NodeID),
		Role:             strings.TrimSpace(req.Role),
		HostApp:          strings.TrimSpace(req.HostApp),
		AgentID:          strings.TrimSpace(req.AgentID),
		Hostname:         strings.TrimSpace(req.Hostname),
		AgentCLIVersion:  strings.TrimSpace(req.AgentCLIVersion),
		GitVersion:       strings.TrimSpace(req.GitVersion),
		ProtocolVersion:  strings.TrimSpace(req.ProtocolVersion),
		CapabilitiesJSON: capsJSON,
	})
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	s.pendingNodes.register(pendingToken, node.NodeID, node.Role, pendingTokenTTL)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"node":          node,
		"node_id":       node.NodeID,
		"status":        node.Status,
		"role":          node.Role,
		"pending_token": pendingToken,
		"expires_in":    int(pendingTokenTTL.Seconds()),
	})
}

// askNodeToken 从请求中取 Node Token（Bearer 或 HTTP Basic 密码字段）。
func askNodeToken(r *http.Request) string {
	if token := bearerTokenFromHeader(r.Header.Get("Authorization")); token != "" {
		return token
	}
	return basicTokenFromHeader(r.Header.Get("Authorization"))
}

// handleNodePendingStream 是通道 A：节点携带 pending_token 订阅 SSE，等待管理员一键授权。
func (s *Server) handleNodePendingStream(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("pending_token"))
	if token == "" {
		token = bearerTokenFromHeader(r.Header.Get("Authorization"))
	}
	entry, ok := s.pendingNodes.lookup(token)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid pending token")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "response writer does not support streaming")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if err := writeSSEFrame(w, "pending", map[string]any{
		"ok":      true,
		"node_id": entry.nodeID,
		"role":    entry.role,
		"status":  "waiting_authorization",
	}); err != nil {
		return
	}
	flusher.Flush()

	pushes, unsubscribe := s.pendingNodes.subscribe(entry.nodeID)
	defer unsubscribe()
	ticker := time.NewTicker(sseKeepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case push := <-pushes:
			_ = writeSSEFrame(w, "node_authorized", push)
			flusher.Flush()
			s.pendingNodes.forget(token)
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// writeSSEFrame 写一帧标准 SSE：event + data，末尾空行。
func writeSSEFrame(w http.ResponseWriter, event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); err != nil {
		return err
	}
	return nil
}

// handleNodeExchange 是通道 B：凭一次性 Pairing Code 兑换 Node Token。
func (s *Server) handleNodeExchange(w http.ResponseWriter, r *http.Request) {
	if !s.loginLimiter.Allow("exchange:" + clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many pairing-code attempts; try again later")
		return
	}
	var req struct {
		PairingCode string `json:"pairing_code"`
		NodeID      string `json:"node_id"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	code := strings.TrimSpace(req.PairingCode)
	if code == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "pairing_code is required")
		return
	}
	token, cred, err := s.authSvc.ExchangePairingCode(r.Context(), code, strings.TrimSpace(req.NodeID), 0)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"node_id":       cred.NodeID,
		"role":          cred.Role,
		"node_token":    token,
		"credential_id": cred.CredentialID,
		"fingerprint":   cred.Fingerprint,
		"expires_at":    cred.ExpiresAt,
	})
}

// handleNodeConfirm 确认凭证已落盘并刷新节点在线状态。
func (s *Server) handleNodeConfirm(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.PathValue("node_id"))
	if nodeID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "node_id is required")
		return
	}
	token := askNodeToken(r)
	if token == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing node token")
		return
	}
	ctx := r.Context()
	var credentialID, fingerprint string
	var node db.AgentNode
	if strings.HasPrefix(token, "thn_") {
		cred, authenticated, err := s.authSvc.AuthenticateNodeToken(ctx, token)
		if err != nil {
			s.writeClusterErr(w, err)
			return
		}
		if authenticated.NodeID != nodeID {
			writeError(w, http.StatusForbidden, "forbidden", "node token does not belong to this node")
			return
		}
		node = authenticated
		credentialID = cred.CredentialID
		fingerprint = cred.Fingerprint
	} else {
		entry, ok := s.pendingNodes.lookup(token)
		if !ok || entry.nodeID != nodeID {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid pending token")
			return
		}
		current, err := s.store.GetAgentNode(ctx, nodeID)
		if err != nil {
			s.writeClusterErr(w, err)
			return
		}
		if current.Status != "authorized" {
			writeError(w, http.StatusConflict, "not_authorized", "node is not authorized yet")
			return
		}
		node = current
	}
	node.Online = true
	node.LastSeenAt = model.Now()
	if err := s.store.UpsertAgentNode(ctx, node); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"node_id":       node.NodeID,
		"status":        node.Status,
		"online":        true,
		"confirmed":     true,
		"credential_id": credentialID,
		"fingerprint":   fingerprint,
	})
}

// handleNodeUnbind 允许节点凭自己的 Node Token 主动解绑并吊销全部令牌。
func (s *Server) handleNodeUnbind(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.PathValue("node_id"))
	token := askNodeToken(r)
	if token == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing node token")
		return
	}
	_, node, err := s.authSvc.AuthenticateNodeToken(r.Context(), token)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if node.NodeID != nodeID {
		writeError(w, http.StatusForbidden, "forbidden", "node token does not belong to this node")
		return
	}
	if err := s.authSvc.RevokeNode(r.Context(), nodeID, nodeID); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"node_id": nodeID,
		"status":  "revoked",
		"unbound": true,
	})
}

// handleAuthNodesList 支持 status/role/online/q 组合筛选节点。
func (s *Server) handleAuthNodesList(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	filter := db.NodeFilter{
		Status: strings.TrimSpace(query.Get("status")),
		Role:   strings.TrimSpace(query.Get("role")),
		Query:  strings.TrimSpace(query.Get("q")),
	}
	if raw := strings.ToLower(strings.TrimSpace(query.Get("online"))); raw != "" {
		switch raw {
		case "1", "true", "yes":
			value := true
			filter.Online = &value
		case "0", "false", "no":
			value := false
			filter.Online = &value
		default:
			writeError(w, http.StatusBadRequest, "bad_request", "online must be true or false")
			return
		}
	}
	nodes, err := s.store.ListAgentNodes(r.Context(), filter)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	if nodes == nil {
		nodes = []db.AgentNode{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"nodes": nodes,
		"count": len(nodes),
	})
}

// parseTTLSeconds 解析可选 TTL（秒）；0 表示使用领域默认 TTL。
func parseTTLSeconds(raw int) time.Duration {
	if raw <= 0 {
		return 0
	}
	return time.Duration(raw) * time.Second
}

// handleAuthNodeApprove 一键授权节点、签发 Node Token 并经通道 A 推送。
func (s *Server) handleAuthNodeApprove(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.PathValue("node_id"))
	var req struct {
		TTLSeconds int `json:"ttl_seconds"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	token, cred, err := s.authSvc.ApproveNode(r.Context(), nodeID, clusterauth.DefaultAdminID, parseTTLSeconds(req.TTLSeconds))
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	pushed := s.pendingNodes.notify(nodeID, pendingNodePush{
		NodeID:       nodeID,
		NodeToken:    token,
		CredentialID: cred.CredentialID,
		Fingerprint:  cred.Fingerprint,
		Role:         cred.Role,
		ExpiresAt:    cred.ExpiresAt,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"node_id":       nodeID,
		"role":          cred.Role,
		"node_token":    token,
		"credential_id": cred.CredentialID,
		"fingerprint":   cred.Fingerprint,
		"status":        "authorized",
		"pushed":        pushed,
		"expires_at":    cred.ExpiresAt,
	})
}

// handleAuthNodePairingCode 生成一次性 Pairing Code（仅管理端可见明文）。
func (s *Server) handleAuthNodePairingCode(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.PathValue("node_id"))
	node, err := s.store.GetAgentNode(r.Context(), nodeID)
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	var req struct {
		Role       string `json:"role"`
		TTLSeconds int    `json:"ttl_seconds"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = node.Role
	}
	code, rec, err := s.authSvc.CreatePairingCode(r.Context(), nodeID, role, clusterauth.DefaultAdminID, parseTTLSeconds(req.TTLSeconds))
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"node_id":      rec.NodeID,
		"role":         rec.Role,
		"pairing_code": code,
		"code_id":      rec.CodeID,
		"created_at":   rec.CreatedAt,
		"expires_at":   rec.ExpiresAt,
	})
}

// handleAuthNodeRotate 轮换节点令牌，旧令牌立即失效。
func (s *Server) handleAuthNodeRotate(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.PathValue("node_id"))
	var req struct {
		TTLSeconds int `json:"ttl_seconds"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	token, cred, err := s.authSvc.RotateNodeToken(r.Context(), nodeID, clusterauth.DefaultAdminID, parseTTLSeconds(req.TTLSeconds))
	if err != nil {
		s.writeClusterErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"node_id":       nodeID,
		"role":          cred.Role,
		"node_token":    token,
		"credential_id": cred.CredentialID,
		"fingerprint":   cred.Fingerprint,
		"status":        "authorized",
		"rotated":       true,
		"expires_at":    cred.ExpiresAt,
	})
}

// handleAuthNodeRevoke 吊销节点及全部令牌。
func (s *Server) handleAuthNodeRevoke(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.PathValue("node_id"))
	if err := s.authSvc.RevokeNode(r.Context(), nodeID, clusterauth.DefaultAdminID); err != nil {
		s.writeClusterErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"node_id": nodeID,
		"status":  "revoked",
		"revoked": true,
	})
}
