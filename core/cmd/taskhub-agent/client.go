package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

type hubTarget struct {
	Hub        *agentcli.HubProfile
	Agent      *agentcli.AgentIdentity
	Credential *agentcli.NodeCredential
}

func (e *env) resolveHub(alias string) (*agentcli.HubProfile, error) {
	store, err := e.stateStore()
	if err != nil {
		return nil, err
	}
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return store.DefaultHub()
	}
	return store.GetHub(alias)
}

func (e *env) resolveTarget(hubAlias, agentID string, requireCredential bool) (*hubTarget, error) {
	store, err := e.stateStore()
	if err != nil {
		return nil, err
	}
	hub, err := e.resolveHub(hubAlias)
	if err != nil {
		return nil, err
	}
	agent, err := store.GetAgent(strings.TrimSpace(agentID))
	if err != nil {
		return nil, err
	}
	target := &hubTarget{Hub: hub, Agent: agent}
	if requireCredential {
		credential, err := store.LoadCredential(hub.HubID, agent.AgentID)
		if err != nil {
			return nil, err
		}
		if credential.Role != agent.Role {
			return nil, fmt.Errorf("%w: credential role %q, agent role %q", agentcli.ErrRoleMismatch, credential.Role, agent.Role)
		}
		target.Credential = credential
	}
	return target, nil
}

func (e *env) saveNodeToken(hub *agentcli.HubProfile, agent *agentcli.AgentIdentity, token string) error {
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	_, err = store.SaveCredential(&agentcli.NodeCredential{
		HubID:     hub.HubID,
		AgentID:   agent.AgentID,
		Role:      agent.Role,
		Token:     strings.TrimSpace(token),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	})
	return err
}

// sseHeader is the accepts header for pending authorization streams.
const sseHeader = "text/event-stream"

// helloPayload is the node registration payload documented by the cluster spec.
func helloPayload(agent *agentcli.AgentIdentity, version string) map[string]any {
	return map[string]any{
		"role":              agent.Role,
		"host_app":          agent.Host,
		"agent_id":          agent.AgentID,
		"hostname":          clientHostname(),
		"agent_cli_version": version,
		"protocol_version":  protocolVersion,
		"capabilities":      capabilities,
	}
}

func clientHostname() string {
	name, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return name
}

func (e *env) apiJSON(ctx context.Context, method, baseURL, token, path string, payload any) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return e.apiJSONWithContext(ctx, method, baseURL, token, path, payload)
}

func (e *env) apiJSONWithContext(ctx context.Context, method, baseURL, token, path string, payload any) (any, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	endpoint := strings.TrimRight(baseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, errorDetail(raw))
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("%s %s returned invalid JSON: %w", method, path, err)
	}
	return decoded, nil
}

func (e *env) targetJSON(ctx context.Context, target *hubTarget, method, path string, payload any) (any, error) {
	if target == nil || target.Hub == nil {
		return nil, errors.New("hub target is not resolved")
	}
	token := ""
	if target.Credential != nil {
		token = target.Credential.Token
	}
	return e.apiJSON(ctx, method, target.Hub.URL, token, path, payload)
}

// waitForNodeToken runs channel A: node hello followed by the pending
// authorization SSE stream. emit is called for every streamed event.
func (e *env) waitForNodeToken(ctx context.Context, hub *agentcli.HubProfile, agent *agentcli.AgentIdentity, emit func(map[string]any) error) (string, string, error) {
	helloRaw, err := e.apiJSONWithContext(ctx, http.MethodPost, hub.URL, "", "/api/v1/nodes/hello", helloPayload(agent, e.version))
	if err != nil {
		return "", "", err
	}
	hello, _ := helloRaw.(map[string]any)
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
	req.Header.Set("Accept", sseHeader)
	resp, err := e.client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return "", "", fmt.Errorf("GET /api/v1/nodes/pending/stream: HTTP %d: %s", resp.StatusCode, errorDetail(raw))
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
		if emit != nil {
			if err := emit(event); err != nil {
				return "", "", err
			}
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

func (e *env) exchangePairingCode(ctx context.Context, hub *agentcli.HubProfile, agent *agentcli.AgentIdentity, code string) (string, error) {
	raw, err := e.apiJSONWithContext(ctx, http.MethodPost, hub.URL, "", "/api/v1/nodes/exchange", map[string]any{
		"code":              code,
		"pairing_code":      code,
		"role":              agent.Role,
		"host_app":          agent.Host,
		"agent_id":          agent.AgentID,
		"hostname":          clientHostname(),
		"agent_cli_version": e.version,
		"protocol_version":  protocolVersion,
		"capabilities":      capabilities,
	})
	if err != nil {
		return "", err
	}
	payload, _ := raw.(map[string]any)
	token := extractToken(payload)
	if token == "" {
		return "", errors.New("hub response did not include a node token")
	}
	return token, nil
}

func (e *env) testHubConnection(ctx context.Context, hub *agentcli.HubProfile, credential *agentcli.NodeCredential) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result := map[string]any{
		"ok":         false,
		"hub":        hub.Alias,
		"url":        hub.URL,
		"reachable":  false,
		"authorized": credential != nil && strings.TrimSpace(credential.Token) != "",
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(hub.URL, "/")+"/api/v1/health", nil)
	if err != nil {
		result["error"] = err.Error()
		return result, nil
	}
	req.Header.Set("Accept", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		result["error"] = err.Error()
		return result, nil
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		result["error"] = readErr.Error()
		return result, nil
	}
	result["status_code"] = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		result["error"] = fmt.Sprintf("hub health returned HTTP %d", resp.StatusCode)
		return result, nil
	}
	var health map[string]any
	if err := json.Unmarshal(raw, &health); err != nil {
		result["error"] = "hub health response is not valid JSON"
		return result, nil
	}
	result["reachable"] = true
	if ok, _ := health["ok"].(bool); ok {
		result["hub_healthy"] = true
	}
	if version := stringField(health, "version"); version != "" {
		result["hub_version"] = version
	}
	if protocol := stringField(health, "protocol_version"); protocol != "" {
		result["protocol_version"] = protocol
		result["compatible"] = strings.TrimPrefix(protocol, "v") == strings.TrimPrefix(protocolVersion, "v")
	} else {
		result["compatible"] = true
	}
	result["ok"] = result["reachable"] == true
	return result, nil
}

func errorDetail(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "empty response"
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err == nil {
		for _, key := range []string{"error", "message", "detail"} {
			if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	if len(trimmed) > 400 {
		return trimmed[:400]
	}
	return trimmed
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
	if payload == nil {
		return ""
	}
	if value, ok := payload[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}
