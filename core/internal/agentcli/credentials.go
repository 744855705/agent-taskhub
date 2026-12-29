package agentcli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// NodeCredential is the per-Hub, per-agent Node Token record stored at
// credentials/<hub_id>/<agent_id>.json with 0600 permissions.
type NodeCredential struct {
	HubID     string `json:"hub_id"`
	AgentID   string `json:"agent_id"`
	Role      string `json:"role"`
	Token     string `json:"token"`
	UpdatedAt string `json:"updated_at"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// CredentialPath returns the isolated credential path for a hub and agent.
func (s *Store) CredentialPath(hubID, agentID string) (string, error) {
	if err := validateID("hub id", hubID); err != nil {
		return "", err
	}
	if err := validateID("agent id", agentID); err != nil {
		return "", err
	}
	return secureJoin(s.CredentialsDir(), hubID, agentID+".json")
}

// SaveCredential persists a Node Token for an already registered (hub, agent)
// pair. The credential role must match the registered agent role so an executor
// identity can never hold or overwrite an architect credential.
func (s *Store) SaveCredential(credential *NodeCredential) (string, error) {
	if credential == nil {
		return "", fmt.Errorf("agentcli: credential is nil")
	}
	hubID := strings.TrimSpace(credential.HubID)
	agentID := strings.TrimSpace(credential.AgentID)
	role, err := normalizeRole(credential.Role)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(credential.Token)
	if token == "" {
		return "", fmt.Errorf("%w: credential token is empty", ErrInvalidAgent)
	}
	if strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("%w: credential token must be a single line", ErrInvalidAgent)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hubs, err := s.readHubsLocked()
	if err != nil {
		return "", err
	}
	hubFound := false
	for _, hub := range hubs.Hubs {
		if hub.HubID == hubID {
			hubFound = true
			break
		}
	}
	if !hubFound {
		return "", fmt.Errorf("%w: %q", ErrHubNotFound, hubID)
	}
	agents, err := s.readAgentsLocked()
	if err != nil {
		return "", err
	}
	var agent *AgentIdentity
	for i := range agents.Agents {
		if agents.Agents[i].AgentID == agentID {
			agent = &agents.Agents[i]
			break
		}
	}
	if agent == nil {
		return "", fmt.Errorf("%w: %q", ErrAgentNotFound, agentID)
	}
	if agent.Role != role {
		return "", fmt.Errorf("%w: agent %q is %q, refusing to store %q credential", ErrRoleMismatch, agentID, agent.Role, role)
	}
	path, err := s.CredentialPath(hubID, agentID)
	if err != nil {
		return "", err
	}
	created := nowRFC3339()
	updated := strings.TrimSpace(credential.UpdatedAt)
	if updated == "" {
		updated = created
	}
	record := NodeCredential{
		HubID:     hubID,
		AgentID:   agentID,
		Role:      role,
		Token:     token,
		UpdatedAt: updated,
		ExpiresAt: strings.TrimSpace(credential.ExpiresAt),
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return "", fmt.Errorf("agentcli: encode credential: %w", err)
	}
	data = append(data, '\n')
	hubDir := filepath.Dir(path)
	if err := os.MkdirAll(hubDir, 0o700); err != nil {
		return "", fmt.Errorf("agentcli: create credential dir %q: %v", hubDir, err)
	}
	if err := os.Chmod(hubDir, 0o700); err != nil {
		return "", fmt.Errorf("agentcli: tighten credential dir %q: %v", hubDir, err)
	}
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", fmt.Errorf("agentcli: enforce credential permissions %q: %v", path, err)
	}
	return path, nil
}

// LoadCredential reads the Node Token bound to exactly (hub_id, agent_id). The
// file must be 0600 and its embedded ids must match the requested pair.
func (s *Store) LoadCredential(hubID, agentID string) (*NodeCredential, error) {
	hubID = strings.TrimSpace(hubID)
	agentID = strings.TrimSpace(agentID)
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.CredentialPath(hubID, agentID)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: hub %q agent %q", ErrCredentialNotFound, hubID, agentID)
		}
		return nil, fmt.Errorf("agentcli: stat credential %q: %v", path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("agentcli: credential path %q is a directory", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: %q has mode %04o, want 0600", ErrInsecureCredential, path, info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agentcli: read credential %q: %v", path, err)
	}
	var record NodeCredential
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("agentcli: parse credential %q: %w", path, err)
	}
	if record.HubID != hubID || record.AgentID != agentID {
		return nil, fmt.Errorf("%w: file claims hub %q agent %q", ErrCredentialMismatch, record.HubID, record.AgentID)
	}
	if strings.TrimSpace(record.Token) == "" {
		return nil, fmt.Errorf("agentcli: credential %q has an empty token", path)
	}
	if _, err := normalizeRole(record.Role); err != nil {
		return nil, err
	}
	hubs, err := s.readHubsLocked()
	if err != nil {
		return nil, err
	}
	hubFound := false
	for _, hub := range hubs.Hubs {
		if hub.HubID == hubID {
			hubFound = true
			break
		}
	}
	if !hubFound {
		return nil, fmt.Errorf("%w: %q", ErrHubNotFound, hubID)
	}
	agents, err := s.readAgentsLocked()
	if err != nil {
		return nil, err
	}
	var registeredRole string
	for _, agent := range agents.Agents {
		if agent.AgentID == agentID {
			registeredRole = agent.Role
			break
		}
	}
	if registeredRole == "" {
		return nil, fmt.Errorf("%w: %q", ErrAgentNotFound, agentID)
	}
	if registeredRole != record.Role {
		return nil, fmt.Errorf("%w: credential role %q does not match agent role %q", ErrRoleMismatch, record.Role, registeredRole)
	}
	return &record, nil
}

// DeleteCredential removes one isolated credential file. It is idempotent and
// never touches other agents or Hubs.
func (s *Store) DeleteCredential(hubID, agentID string) error {
	hubID = strings.TrimSpace(hubID)
	agentID = strings.TrimSpace(agentID)
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.CredentialPath(hubID, agentID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("agentcli: remove credential %q: %v", path, err)
	}
	_ = os.Remove(filepath.Dir(path)) // remove empty hub directory only
	return nil
}
