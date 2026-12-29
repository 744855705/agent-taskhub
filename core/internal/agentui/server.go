// Package agentui serves the lightweight local taskhub-agent settings page.
// It binds to the loopback interface only and embeds every asset so the page
// never loads third-party scripts or styles.
package agentui

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

// LoopbackHost is the only network address the settings page may bind to.
const LoopbackHost = "127.0.0.1"

// AgentProtocolVersion is advertised to the Hub during node hello.
const AgentProtocolVersion = "v1"

//go:embed static/index.html
var indexHTML []byte

// Server exposes the settings page and its same-origin JSON API.
type Server struct {
	store   *agentcli.Store
	client  *http.Client
	mux     *http.ServeMux
	version string
}

// New builds a settings server over an existing agentcli state store.
func New(store *agentcli.Store) (*Server, error) {
	if store == nil {
		return nil, errors.New("agentui: state store is required")
	}
	s := &Server{
		store:   store,
		client:  &http.Client{},
		mux:     http.NewServeMux(),
		version: "2.0.0",
	}
	s.registerRoutes()
	return s, nil
}

// SetVersion overrides the version reported by the settings API.
func (s *Server) SetVersion(version string) {
	if trimmed := strings.TrimSpace(version); trimmed != "" {
		s.version = trimmed
	}
}

// Handler returns the settings page handler for embedding in tests or hosts.
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/overview", s.handleOverview)
	s.mux.HandleFunc("GET /api/v1/hubs", s.handleListHubs)
	s.mux.HandleFunc("POST /api/v1/hubs", s.handleAddHub)
	s.mux.HandleFunc("DELETE /api/v1/hubs/{alias}", s.handleRemoveHub)
	s.mux.HandleFunc("POST /api/v1/hubs/{alias}/default", s.handleSetDefaultHub)
	s.mux.HandleFunc("GET /api/v1/agents", s.handleListAgents)
	s.mux.HandleFunc("POST /api/v1/agents/{agent_id}/hubs/{alias}/wait-auth", s.handleWaitAuth)
	s.mux.HandleFunc("POST /api/v1/agents/{agent_id}/hubs/{alias}/pair", s.handlePair)
	s.mux.HandleFunc("POST /api/v1/agents/{agent_id}/hubs/{alias}/test", s.handleTestConnection)
	s.mux.HandleFunc("DELETE /api/v1/agents/{agent_id}/hubs/{alias}/credential", s.handleUnbind)
	s.mux.HandleFunc("DELETE /api/v1/agents/{agent_id}", s.handleUnregisterAgent)
}

// Listen creates the loopback listener on a random port when port is 0.
func (s *Server) Listen(port int) (net.Listener, string, error) {
	if port < 0 || port > 65535 {
		return nil, "", fmt.Errorf("agentui: port %d out of range", port)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(LoopbackHost, strconv.Itoa(port)))
	if err != nil {
		return nil, "", fmt.Errorf("agentui: listen on %s:%d: %w", LoopbackHost, port, err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		_ = listener.Close()
		return nil, "", fmt.Errorf("agentui: refusing non-loopback listener %s", addr.String())
	}
	return listener, "http://" + net.JoinHostPort(LoopbackHost, strconv.Itoa(addr.Port)), nil
}

// Serve serves the settings page on the loopback interface until ctx ends.
func (s *Server) Serve(ctx context.Context, port int) (string, error) {
	listener, baseURL, err := s.Listen(port)
	if err != nil {
		return "", err
	}
	httpServer := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		<-errCh
		return baseURL, nil
	case err := <-errCh:
		return baseURL, err
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only GET is supported")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(indexHTML)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"service": "taskhub-agent-ui",
		"version": s.version,
		"bind":    LoopbackHost,
	})
}

type overviewPayload struct {
	DefaultHub string      `json:"default_hub"`
	Hubs       []hubView   `json:"hubs"`
	Agents     []agentView `json:"agents"`
}

type hubView struct {
	agentcli.HubProfile
	IsDefault bool            `json:"is_default"`
	Agents    []hubAgentState `json:"agents"`
}

type hubAgentState struct {
	AgentID     string `json:"agent_id"`
	Role        string `json:"role"`
	Authorized  bool   `json:"authorized"`
	CredentialE string `json:"credential_error,omitempty"`
}

type agentView struct {
	agentcli.AgentIdentity
	Hubs []agentHubState `json:"hubs"`
}

type agentHubState struct {
	HubID      string `json:"hub_id"`
	Alias      string `json:"alias"`
	Authorized bool   `json:"authorized"`
}

func (s *Server) overview() (overviewPayload, error) {
	hubs, err := s.store.ListHubs()
	if err != nil {
		return overviewPayload{}, err
	}
	agents, err := s.store.ListAgents()
	if err != nil {
		return overviewPayload{}, err
	}
	defaultAlias := ""
	if def, err := s.store.DefaultHub(); err == nil && def != nil {
		defaultAlias = def.Alias
	} else if err != nil && !errors.Is(err, agentcli.ErrNoDefaultHub) && !errors.Is(err, agentcli.ErrHubNotFound) {
		return overviewPayload{}, err
	}
	hubViews := make([]hubView, 0, len(hubs))
	for _, hub := range hubs {
		view := hubView{HubProfile: hub, IsDefault: hub.Alias == defaultAlias, Agents: []hubAgentState{}}
		for _, agent := range agents {
			state := hubAgentState{AgentID: agent.AgentID, Role: agent.Role}
			if _, err := s.store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
				state.Authorized = true
			} else if !errors.Is(err, agentcli.ErrCredentialNotFound) {
				state.CredentialE = err.Error()
			}
			view.Agents = append(view.Agents, state)
		}
		hubViews = append(hubViews, view)
	}
	agentViews := make([]agentView, 0, len(agents))
	for _, agent := range agents {
		view := agentView{AgentIdentity: agent, Hubs: []agentHubState{}}
		for _, hub := range hubs {
			state := agentHubState{HubID: hub.HubID, Alias: hub.Alias}
			if _, err := s.store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
				state.Authorized = true
			}
			view.Hubs = append(view.Hubs, state)
		}
		agentViews = append(agentViews, view)
	}
	return overviewPayload{DefaultHub: defaultAlias, Hubs: hubViews, Agents: agentViews}, nil
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	payload, err := s.overview()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "overview_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleListHubs(w http.ResponseWriter, r *http.Request) {
	payload, err := s.overview()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_hubs_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"default_hub": payload.DefaultHub, "hubs": payload.Hubs})
}

func (s *Server) handleAddHub(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL   string `json:"url"`
		Alias string `json:"alias"`
		Name  string `json:"name"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	alias := strings.TrimSpace(body.Alias)
	if alias == "" {
		alias = strings.TrimSpace(body.Name)
	}
	hub, err := s.store.AddHub(body.URL, alias)
	if err != nil {
		writeError(w, http.StatusBadRequest, "add_hub_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "hub": hub})
}

func (s *Server) handleRemoveHub(w http.ResponseWriter, r *http.Request) {
	alias := strings.TrimSpace(r.PathValue("alias"))
	if err := s.store.RemoveHub(alias); err != nil {
		writeError(w, statusForStoreError(err), "remove_hub_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": alias})
}

func (s *Server) handleSetDefaultHub(w http.ResponseWriter, r *http.Request) {
	alias := strings.TrimSpace(r.PathValue("alias"))
	hub, err := s.store.SetDefaultHub(alias)
	if err != nil {
		writeError(w, statusForStoreError(err), "set_default_hub_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "default_hub": hub.Alias, "hub": hub})
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	payload, err := s.overview()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_agents_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": payload.Agents})
}

func (s *Server) handleUnregisterAgent(w http.ResponseWriter, r *http.Request) {
	agentID := strings.TrimSpace(r.PathValue("agent_id"))
	if err := s.store.UnregisterAgent(agentID); err != nil {
		writeError(w, statusForStoreError(err), "unregister_agent_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": agentID})
}

func (s *Server) handleUnbind(w http.ResponseWriter, r *http.Request) {
	hub, agent, err := s.resolveAgentHub(r)
	if err != nil {
		writeError(w, statusForStoreError(err), "unbind_failed", err.Error())
		return
	}
	if err := s.store.DeleteCredential(hub.HubID, agent.AgentID); err != nil {
		writeError(w, http.StatusInternalServerError, "unbind_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hub": hub.Alias, "agent_id": agent.AgentID, "unbound": true})
}

func (s *Server) handleWaitAuth(w http.ResponseWriter, r *http.Request) {
	hub, agent, err := s.resolveAgentHub(r)
	if err != nil {
		writeError(w, statusForStoreError(err), "wait_auth_failed", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	nodeID, token, err := s.waitForApproval(ctx, hub, agent)
	if err != nil {
		writeError(w, http.StatusBadGateway, "wait_auth_failed", err.Error())
		return
	}
	if err := s.saveNodeToken(hub, agent, token); err != nil {
		writeError(w, http.StatusInternalServerError, "save_credential_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "authorized": true, "node_id": nodeID, "hub": hub.Alias, "agent_id": agent.AgentID})
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	hub, agent, err := s.resolveAgentHub(r)
	if err != nil {
		writeError(w, statusForStoreError(err), "pair_failed", err.Error())
		return
	}
	var body struct {
		Code        string `json:"code"`
		PairingCode string `json:"pairing_code"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	code := strings.TrimSpace(body.Code)
	if code == "" {
		code = strings.TrimSpace(body.PairingCode)
	}
	if code == "" {
		writeError(w, http.StatusBadRequest, "invalid_body", "pairing code is required")
		return
	}
	payload, err := s.requestHubJSON(r.Context(), hub, "", http.MethodPost, "/api/v1/nodes/exchange", map[string]any{
		"code":              code,
		"pairing_code":      code,
		"role":              agent.Role,
		"host_app":          agent.Host,
		"agent_id":          agent.AgentID,
		"hostname":          hostname(),
		"agent_cli_version": s.version,
		"protocol_version":  AgentProtocolVersion,
		"capabilities":      []string{"ui", "mcp", "connect", "workspace", "git"},
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, "pair_failed", err.Error())
		return
	}
	token := extractToken(payload)
	if token == "" {
		writeError(w, http.StatusBadGateway, "pair_failed", "hub response did not include a node token")
		return
	}
	if err := s.saveNodeToken(hub, agent, token); err != nil {
		writeError(w, http.StatusInternalServerError, "save_credential_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "authorized": true, "hub": hub.Alias, "agent_id": agent.AgentID})
}

func (s *Server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	hub, agent, err := s.resolveAgentHub(r)
	if err != nil {
		writeError(w, statusForStoreError(err), "test_failed", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	result := map[string]any{
		"ok":         false,
		"hub":        hub.Alias,
		"url":        hub.URL,
		"reachable":  false,
		"authorized": false,
		"agent_id":   agent.AgentID,
		"role":       agent.Role,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(hub.URL, "/")+"/api/v1/health", nil)
	if err != nil {
		result["error"] = err.Error()
		writeJSON(w, http.StatusOK, result)
		return
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		result["error"] = err.Error()
		writeJSON(w, http.StatusOK, result)
		return
	}
	defer resp.Body.Close()
	var health map[string]any
	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		result["error"] = readErr.Error()
		writeJSON(w, http.StatusOK, result)
		return
	}
	if resp.StatusCode != http.StatusOK {
		result["status_code"] = resp.StatusCode
		result["error"] = fmt.Sprintf("hub health returned HTTP %d", resp.StatusCode)
		writeJSON(w, http.StatusOK, result)
		return
	}
	if err := json.Unmarshal(bodyBytes, &health); err != nil {
		result["error"] = "hub health response is not valid JSON"
		writeJSON(w, http.StatusOK, result)
		return
	}
	result["reachable"] = true
	result["status_code"] = resp.StatusCode
	if ok, _ := health["ok"].(bool); ok {
		result["hub_healthy"] = true
	}
	if version, ok := health["version"].(string); ok && strings.TrimSpace(version) != "" {
		result["hub_version"] = version
	}
	if credential, err := s.store.LoadCredential(hub.HubID, agent.AgentID); err == nil && credential != nil {
		result["authorized"] = strings.TrimSpace(credential.Token) != ""
	} else if err != nil && !errors.Is(err, agentcli.ErrCredentialNotFound) {
		result["credential_error"] = err.Error()
	}
	if protocol, ok := health["protocol_version"].(string); ok && strings.TrimSpace(protocol) != "" {
		result["protocol_version"] = protocol
		result["compatible"] = strings.TrimPrefix(protocol, "v") == strings.TrimPrefix(AgentProtocolVersion, "v")
	} else {
		result["compatible"] = true
	}
	result["ok"] = result["reachable"] == true
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) resolveAgentHub(r *http.Request) (*agentcli.HubProfile, *agentcli.AgentIdentity, error) {
	hub, err := s.store.GetHub(strings.TrimSpace(r.PathValue("alias")))
	if err != nil {
		return nil, nil, err
	}
	agent, err := s.store.GetAgent(strings.TrimSpace(r.PathValue("agent_id")))
	if err != nil {
		return nil, nil, err
	}
	return hub, agent, nil
}

// helloPayload is the node registration body documented by the cluster spec.
func helloPayload(agent *agentcli.AgentIdentity, version string) map[string]any {
	return map[string]any{
		"role":              agent.Role,
		"host_app":          agent.Host,
		"agent_id":          agent.AgentID,
		"hostname":          hostname(),
		"agent_cli_version": version,
		"protocol_version":  AgentProtocolVersion,
		"capabilities":      []string{"ui", "mcp", "connect", "workspace", "git"},
	}
}

func (s *Server) waitForApproval(ctx context.Context, hub *agentcli.HubProfile, agent *agentcli.AgentIdentity) (string, string, error) {
	hello, err := s.requestHubJSON(ctx, hub, "", http.MethodPost, "/api/v1/nodes/hello", helloPayload(agent, s.version))
	if err != nil {
		return "", "", err
	}
	nodeID := stringField(hello, "node_id")
	if nodeID == "" {
		nodeID = stringField(hello, "id")
	}
	pendingToken := stringField(hello, "pending_token")
	if pendingToken == "" {
		if token := extractToken(hello); token != "" {
			return nodeID, token, nil
		}
		return "", "", errors.New("hub hello response did not include a pending token")
	}
	endpoint := strings.TrimRight(hub.URL, "/") + "/api/v1/nodes/pending/stream?" + url.Values{"node_id": {nodeID}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+pendingToken)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("pending authorization stream returned HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			continue
		}
		if token := extractToken(event); token != "" {
			if id := stringField(event, "node_id"); id != "" {
				nodeID = id
			}
			return nodeID, token, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", err
	}
	return "", "", errors.New("authorization stream ended without a node token")
}

func (s *Server) requestHubJSON(ctx context.Context, hub *agentcli.HubProfile, token, method, path string, payload any) (map[string]any, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(hub.URL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("hub %s %s returned HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("hub %s %s returned invalid JSON: %w", method, path, err)
	}
	return out, nil
}

func (s *Server) saveNodeToken(hub *agentcli.HubProfile, agent *agentcli.AgentIdentity, token string) error {
	credential := &agentcli.NodeCredential{
		HubID:     hub.HubID,
		AgentID:   agent.AgentID,
		Role:      agent.Role,
		Token:     strings.TrimSpace(token),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	_, err := s.store.SaveCredential(credential)
	return err
}

func extractToken(payload map[string]any) string {
	for _, key := range []string{"token", "node_token", "plain_token"} {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	for _, key := range []string{"credential", "node_credential", "data"} {
		if nested, ok := payload[key].(map[string]any); ok {
			if token := extractToken(nested); token != "" {
				return token
			}
		}
	}
	return ""
}

func stringField(payload map[string]any, key string) string {
	if value, ok := payload[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

func hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return name
}

func statusForStoreError(err error) int {
	switch {
	case errors.Is(err, agentcli.ErrHubNotFound), errors.Is(err, agentcli.ErrAgentNotFound), errors.Is(err, agentcli.ErrCredentialNotFound):
		return http.StatusNotFound
	case errors.Is(err, agentcli.ErrHubExists):
		return http.StatusConflict
	default:
		return http.StatusBadRequest
	}
}

func decodeJSONBody(r *http.Request, out any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": code, "message": message})
}
