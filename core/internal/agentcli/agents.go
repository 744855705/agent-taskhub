package agentcli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// RoleArchitect marks a TaskHub architect identity.
	RoleArchitect = "architect"
	// RoleExecutor marks a TaskHub executor identity.
	RoleExecutor = "executor"
)

// AgentIdentity is one host registration on this machine. Multiple hosts may
// register different roles side by side; their credentials stay isolated.
type AgentIdentity struct {
	AgentID       string   `json:"agent_id"`
	Host          string   `json:"host"`
	Role          string   `json:"role"`
	HostConfigDir string   `json:"host_config_dir"`
	Workspaces    []string `json:"workspaces"`
	RegisteredAt  string   `json:"registered_at,omitempty"`
	UpdatedAt     string   `json:"updated_at,omitempty"`
}

// HostDeclaration is the lightweight pointer file written into a host's own
// config directory (for example ~/.dsh/taskhub/agent.json). It never contains
// any Node Token.
type HostDeclaration struct {
	AgentID    string `json:"agent_id"`
	Host       string `json:"host"`
	Role       string `json:"role"`
	StateDir   string `json:"state_dir"`
	AgentsFile string `json:"agents_file"`
	UpdatedAt  string `json:"updated_at"`
}

type agentsFile struct {
	Version int             `json:"version"`
	Agents  []AgentIdentity `json:"agents"`
}

// HostDeclarationPath returns the declaration file path for a host config dir.
func HostDeclarationPath(hostConfigDir string) string {
	return filepath.Join(hostConfigDir, hostDeclarationFileName)
}

func (s *Store) readAgentsLocked() (*agentsFile, error) {
	data, err := os.ReadFile(s.AgentsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return &agentsFile{Version: stateFileVersion, Agents: []AgentIdentity{}}, nil
		}
		return nil, fmt.Errorf("agentcli: read agents file: %v", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &agentsFile{Version: stateFileVersion, Agents: []AgentIdentity{}}, nil
	}
	var file agentsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("agentcli: parse agents file: %w", err)
	}
	if file.Version == 0 {
		file.Version = stateFileVersion
	}
	if file.Agents == nil {
		file.Agents = []AgentIdentity{}
	}
	return &file, nil
}

func (s *Store) writeAgentsLocked(file *agentsFile) error {
	file.Version = stateFileVersion
	if file.Agents == nil {
		file.Agents = []AgentIdentity{}
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("agentcli: encode agents file: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(s.AgentsPath(), data, 0o600)
}

func cloneAgent(agent AgentIdentity) AgentIdentity {
	out := agent
	out.Workspaces = append([]string(nil), agent.Workspaces...)
	return out
}

// normalizeRole validates and canonicalizes a role value.
func normalizeRole(role string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(role))
	if normalized != RoleArchitect && normalized != RoleExecutor {
		return "", fmt.Errorf("%w: role %q must be %q or %q", ErrInvalidAgent, role, RoleArchitect, RoleExecutor)
	}
	return normalized, nil
}

func normalizeWorkspaces(in []string) []string {
	if in == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, workspace := range in {
		trimmed := strings.TrimSpace(workspace)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func newAgentID(file *agentsFile, host, role string) (string, error) {
	for attempt := 0; attempt < 32; attempt++ {
		suffix, err := randomHex(4)
		if err != nil {
			return "", fmt.Errorf("%w: generate agent id: %v", ErrInvalidAgent, err)
		}
		candidate := host + "-" + role + "-" + suffix
		conflict := false
		for _, agent := range file.Agents {
			if agent.AgentID == candidate {
				conflict = true
				break
			}
		}
		if !conflict {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: cannot allocate agent id", ErrInvalidAgent)
}

// RegisterAgent registers or updates a local host identity. Re-registering the
// same host and role is idempotent and reuses the existing agent_id. A host
// config directory receives a lightweight declaration pointing at the store.
func (s *Store) RegisterAgent(identity AgentIdentity) (*AgentIdentity, error) {
	identity.Host = strings.ToLower(strings.TrimSpace(identity.Host))
	if err := validateID("host", identity.Host); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidAgent, err)
	}
	role, err := normalizeRole(identity.Role)
	if err != nil {
		return nil, err
	}
	identity.Role = role
	identity.AgentID = strings.TrimSpace(identity.AgentID)
	if identity.AgentID != "" {
		if err := validateID("agent id", identity.AgentID); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidAgent, err)
		}
	}
	if strings.TrimSpace(identity.HostConfigDir) != "" {
		abs, err := filepath.Abs(strings.TrimSpace(identity.HostConfigDir))
		if err != nil {
			return nil, fmt.Errorf("%w: resolve host config dir %q: %v", ErrInvalidAgent, identity.HostConfigDir, err)
		}
		identity.HostConfigDir = filepath.Clean(abs)
	} else {
		identity.HostConfigDir = ""
	}
	identity.Workspaces = normalizeWorkspaces(identity.Workspaces)

	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readAgentsLocked()
	if err != nil {
		return nil, err
	}
	now := nowRFC3339()
	var current *AgentIdentity
	if identity.AgentID != "" {
		for i := range file.Agents {
			if file.Agents[i].AgentID == identity.AgentID {
				current = &file.Agents[i]
				break
			}
		}
		if current != nil && (current.Host != identity.Host || current.Role != identity.Role) {
			return nil, fmt.Errorf("%w: agent %q is registered as %s/%s", ErrRoleMismatch, current.AgentID, current.Host, current.Role)
		}
	} else {
		for i := range file.Agents {
			if file.Agents[i].Host == identity.Host && file.Agents[i].Role == identity.Role {
				current = &file.Agents[i]
				break
			}
		}
	}
	if current != nil {
		if identity.HostConfigDir != "" {
			current.HostConfigDir = identity.HostConfigDir
		}
		if identity.Workspaces != nil {
			current.Workspaces = identity.Workspaces
		}
		if current.RegisteredAt == "" {
			current.RegisteredAt = now
		}
		current.UpdatedAt = now
	} else {
		if identity.AgentID == "" {
			id, err := newAgentID(file, identity.Host, identity.Role)
			if err != nil {
				return nil, err
			}
			identity.AgentID = id
		} else {
			for _, agent := range file.Agents {
				if agent.AgentID == identity.AgentID {
					return nil, fmt.Errorf("%w: agent id %q already registered with another host or role", ErrInvalidAgent, identity.AgentID)
				}
			}
		}
		identity.RegisteredAt = now
		identity.UpdatedAt = now
		file.Agents = append(file.Agents, identity)
		current = &file.Agents[len(file.Agents)-1]
	}
	if err := s.writeAgentsLocked(file); err != nil {
		return nil, err
	}
	result := cloneAgent(*current)
	if result.HostConfigDir != "" {
		declaration := HostDeclaration{
			AgentID:    result.AgentID,
			Host:       result.Host,
			Role:       result.Role,
			StateDir:   s.stateDir,
			AgentsFile: s.AgentsPath(),
			UpdatedAt:  now,
		}
		if err := writeHostDeclaration(result.HostConfigDir, declaration); err != nil {
			return nil, err
		}
	}
	return &result, nil
}

func writeHostDeclaration(hostConfigDir string, declaration HostDeclaration) error {
	if err := os.MkdirAll(hostConfigDir, 0o700); err != nil {
		return fmt.Errorf("agentcli: create host config dir %q: %v", hostConfigDir, err)
	}
	data, err := json.MarshalIndent(declaration, "", "  ")
	if err != nil {
		return fmt.Errorf("agentcli: encode host declaration: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(HostDeclarationPath(hostConfigDir), data, 0o600)
}

// ListAgents returns all registered identities on this machine.
func (s *Store) ListAgents() ([]AgentIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readAgentsLocked()
	if err != nil {
		return nil, err
	}
	out := make([]AgentIdentity, len(file.Agents))
	for i, agent := range file.Agents {
		out[i] = cloneAgent(agent)
	}
	return out, nil
}

// GetAgent returns one registered identity by agent_id.
func (s *Store) GetAgent(agentID string) (*AgentIdentity, error) {
	agentID = strings.TrimSpace(agentID)
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readAgentsLocked()
	if err != nil {
		return nil, err
	}
	for _, agent := range file.Agents {
		if agent.AgentID == agentID {
			copied := cloneAgent(agent)
			return &copied, nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrAgentNotFound, agentID)
}

// UpdateAgentWorkspaces replaces the workspace list of a registered identity.
func (s *Store) UpdateAgentWorkspaces(agentID string, workspaces []string) (*AgentIdentity, error) {
	agentID = strings.TrimSpace(agentID)
	normalized := normalizeWorkspaces(workspaces)
	if normalized == nil {
		normalized = []string{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readAgentsLocked()
	if err != nil {
		return nil, err
	}
	for i := range file.Agents {
		if file.Agents[i].AgentID == agentID {
			file.Agents[i].Workspaces = normalized
			file.Agents[i].UpdatedAt = nowRFC3339()
			if err := s.writeAgentsLocked(file); err != nil {
				return nil, err
			}
			copied := cloneAgent(file.Agents[i])
			return &copied, nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrAgentNotFound, agentID)
}

// UnregisterAgent removes a registered identity, its host declaration pointer
// and every credential stored for that agent across all Hubs. Other hosts and
// their credentials are left untouched.
func (s *Store) UnregisterAgent(agentID string) error {
	agentID = strings.TrimSpace(agentID)
	if err := validateID("agent id", agentID); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAgent, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readAgentsLocked()
	if err != nil {
		return err
	}
	found := -1
	for i := range file.Agents {
		if file.Agents[i].AgentID == agentID {
			found = i
			break
		}
	}
	if found < 0 {
		return fmt.Errorf("%w: %q", ErrAgentNotFound, agentID)
	}
	removed := cloneAgent(file.Agents[found])
	file.Agents = append(file.Agents[:found], file.Agents[found+1:]...)
	if err := s.writeAgentsLocked(file); err != nil {
		return err
	}
	if removed.HostConfigDir != "" {
		declarationPath := HostDeclarationPath(removed.HostConfigDir)
		data, readErr := os.ReadFile(declarationPath)
		if readErr == nil {
			var declaration HostDeclaration
			if json.Unmarshal(data, &declaration) == nil && declaration.AgentID == removed.AgentID {
				if err := os.Remove(declarationPath); err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("agentcli: remove host declaration %q: %v", declarationPath, err)
				}
			}
		} else if !os.IsNotExist(readErr) {
			return fmt.Errorf("agentcli: read host declaration %q: %v", declarationPath, readErr)
		}
	}
	if err := s.deleteAgentCredentialsLocked(removed.AgentID); err != nil {
		return err
	}
	return nil
}

// deleteAgentCredentialsLocked removes credentials/<hub_id>/<agent_id>.json for
// every Hub and cleans up now-empty hub credential directories.
func (s *Store) deleteAgentCredentialsLocked(agentID string) error {
	entries, err := os.ReadDir(s.CredentialsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("agentcli: read credentials directory: %v", err)
	}
	for _, entry := range entries {
		hubDir := filepath.Join(s.CredentialsDir(), entry.Name())
		info, statErr := os.Stat(hubDir)
		if statErr != nil || !info.IsDir() {
			continue
		}
		if err := validateID("hub id", entry.Name()); err != nil {
			continue
		}
		path, err := secureJoin(s.CredentialsDir(), entry.Name(), agentID+".json")
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("agentcli: remove credential %q: %v", path, err)
		}
		_ = os.Remove(hubDir) // only succeeds when empty
	}
	return nil
}
