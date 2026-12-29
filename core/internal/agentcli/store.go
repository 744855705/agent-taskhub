// Package agentcli implements the cross-platform core library behind
// taskhub-agent: multi-Hub profiles, role-isolated credential storage,
// zero-intrusion workspace/Git primitives and idempotent native installation.
package agentcli

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultStateDirName is the per-user state directory for taskhub-agent.
	DefaultStateDirName = ".taskhub-agent"
	// StateDirEnvVar overrides the state directory for isolated profiles/tests.
	StateDirEnvVar = "TASKHUB_AGENT_STATE_DIR"
	// HubsFileName stores the shared multi-Hub profile list.
	HubsFileName = "hubs.json"
	// AgentsFileName stores the locally registered host identities.
	AgentsFileName = "agents.json"
	// CredentialsDirName stores per-hub, per-agent Node Tokens (0600).
	CredentialsDirName = "credentials"

	hostDeclarationFileName = "agent.json"
	stateFileVersion        = 1
)

var (
	ErrInvalidStateDir         = errors.New("agentcli: invalid state directory")
	ErrInvalidID               = errors.New("agentcli: invalid identifier")
	ErrInvalidHub              = errors.New("agentcli: invalid hub profile")
	ErrHubNotFound             = errors.New("agentcli: hub profile not found")
	ErrHubExists               = errors.New("agentcli: hub profile already exists")
	ErrNoDefaultHub            = errors.New("agentcli: no default hub configured")
	ErrInvalidAgent            = errors.New("agentcli: invalid agent identity")
	ErrAgentNotFound           = errors.New("agentcli: agent identity not found")
	ErrRoleMismatch            = errors.New("agentcli: role does not match registered identity")
	ErrCredentialNotFound      = errors.New("agentcli: credential not found")
	ErrInsecureCredential      = errors.New("agentcli: credential permissions are too broad")
	ErrCredentialMismatch      = errors.New("agentcli: credential file does not belong to the requested hub and agent")
	ErrWorkspaceNotFound       = errors.New("agentcli: workspace folder does not exist")
	ErrWorkspaceNotDirectory   = errors.New("agentcli: workspace path is not a directory")
	ErrAlreadyGitRepository    = errors.New("agentcli: folder is already a git repository")
	ErrInvalidRemoteURL        = errors.New("agentcli: invalid remote URL")
	ErrMissingToken            = errors.New("agentcli: node token is required")
	ErrInvalidWorktree         = errors.New("agentcli: invalid worktree name")
	ErrWorktreeExists          = errors.New("agentcli: worktree path unavailable")
	ErrBaseCommitNotFound      = errors.New("agentcli: base commit not found")
	ErrGitUnavailable          = errors.New("agentcli: git is not available")
	ErrInvalidManifest         = errors.New("agentcli: invalid manifest")
	ErrInvalidBinary           = errors.New("agentcli: invalid binary path")
	ErrInstalledVersionUnknown = errors.New("agentcli: unable to determine installed binary version")
	ErrInvalidMCPConfig        = errors.New("agentcli: invalid MCP config")
	ErrInvalidVersion          = errors.New("agentcli: invalid version string")
	ErrInvalidRef              = errors.New("agentcli: invalid git ref")
)

// Store owns the taskhub-agent state directory. All config files live under a
// single directory so upgrades never touch user repositories.
type Store struct {
	mu       sync.Mutex
	stateDir string
}

// ResolveStateDir resolves the state directory: explicit override, then the
// TASKHUB_AGENT_STATE_DIR environment variable, then ~/.taskhub-agent.
func ResolveStateDir(override string) (string, error) {
	candidate := strings.TrimSpace(override)
	if candidate == "" {
		candidate = strings.TrimSpace(os.Getenv(StateDirEnvVar))
	}
	if candidate == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("%w: resolve user home: %v", ErrInvalidStateDir, err)
		}
		candidate = filepath.Join(home, DefaultStateDirName)
	}
	abs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %q: %v", ErrInvalidStateDir, candidate, err)
	}
	clean := filepath.Clean(abs)
	if clean == "" || clean == string(filepath.Separator) {
		return "", fmt.Errorf("%w: %q is not usable", ErrInvalidStateDir, candidate)
	}
	return clean, nil
}

// DefaultStateDir returns the default per-user state directory.
func DefaultStateDir() (string, error) { return ResolveStateDir("") }

// NewStore opens (and creates) the taskhub-agent state directory.
func NewStore(stateDir string) (*Store, error) {
	abs, err := ResolveStateDir(stateDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create %q: %v", ErrInvalidStateDir, abs, err)
	}
	if err := os.Chmod(abs, 0o700); err != nil {
		return nil, fmt.Errorf("%w: tighten %q: %v", ErrInvalidStateDir, abs, err)
	}
	return &Store{stateDir: abs}, nil
}

// StateDir returns the canonical state directory.
func (s *Store) StateDir() string { return s.stateDir }

// HubsPath returns the path of hubs.json.
func (s *Store) HubsPath() string { return filepath.Join(s.stateDir, HubsFileName) }

// AgentsPath returns the path of agents.json.
func (s *Store) AgentsPath() string { return filepath.Join(s.stateDir, AgentsFileName) }

// CredentialsDir returns the directory holding isolated credential files.
func (s *Store) CredentialsDir() string { return filepath.Join(s.stateDir, CredentialsDirName) }

// HubProfile is one TaskHub connection definition. It deliberately carries no
// token or secret field: Node Tokens live only in credential files.
type HubProfile struct {
	HubID     string `json:"hub_id"`
	Alias     string `json:"alias"`
	URL       string `json:"url"`
	Status    string `json:"status,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type hubsFile struct {
	Version    int          `json:"version"`
	DefaultHub string       `json:"default_hub,omitempty"`
	Hubs       []HubProfile `json:"hubs"`
}

// HubUpdate carries optional mutable fields for UpdateHub. Empty values keep
// the current value.
type HubUpdate struct {
	Alias  string `json:"alias,omitempty"`
	URL    string `json:"url,omitempty"`
	Status string `json:"status,omitempty"`
}

func (s *Store) readHubsLocked() (*hubsFile, error) {
	data, err := os.ReadFile(s.HubsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return &hubsFile{Version: stateFileVersion, Hubs: []HubProfile{}}, nil
		}
		return nil, fmt.Errorf("agentcli: read hubs file: %v", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &hubsFile{Version: stateFileVersion, Hubs: []HubProfile{}}, nil
	}
	var file hubsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("agentcli: parse hubs file: %w", err)
	}
	if file.Version == 0 {
		file.Version = stateFileVersion
	}
	if file.Hubs == nil {
		file.Hubs = []HubProfile{}
	}
	return &file, nil
}

func (s *Store) writeHubsLocked(file *hubsFile) error {
	file.Version = stateFileVersion
	if file.Hubs == nil {
		file.Hubs = []HubProfile{}
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("agentcli: encode hubs file: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(s.HubsPath(), data, 0o600)
}

func findHub(file *hubsFile, key string) (*HubProfile, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		if strings.TrimSpace(file.DefaultHub) == "" {
			return nil, ErrNoDefaultHub
		}
		key = strings.TrimSpace(file.DefaultHub)
	}
	for i := range file.Hubs {
		if file.Hubs[i].Alias == key || file.Hubs[i].HubID == key {
			return &file.Hubs[i], nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrHubNotFound, key)
}

// ListHubs returns all configured Hub profiles (default dealt with separately).
func (s *Store) ListHubs() ([]HubProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readHubsLocked()
	if err != nil {
		return nil, err
	}
	out := make([]HubProfile, len(file.Hubs))
	copy(out, file.Hubs)
	return out, nil
}

// GetHub resolves a Hub by alias or hub_id; an empty key resolves the default.
func (s *Store) GetHub(nameOrID string) (*HubProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readHubsLocked()
	if err != nil {
		return nil, err
	}
	hub, err := findHub(file, nameOrID)
	if err != nil {
		return nil, err
	}
	copyHub := *hub
	return &copyHub, nil
}

// AddHub registers a Hub profile. Reusing an existing URL returns the existing
// profile without duplicating it; the first Hub becomes the default.
func (s *Store) AddHub(rawURL, alias string) (*HubProfile, error) {
	normalized, err := normalizeHubURL(rawURL)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readHubsLocked()
	if err != nil {
		return nil, err
	}
	for i := range file.Hubs {
		if file.Hubs[i].URL == normalized {
			existing := file.Hubs[i]
			return &existing, nil
		}
	}
	alias = strings.TrimSpace(alias)
	if alias == "" {
		alias, err = uniqueHubAlias(file, defaultHubAlias(normalized))
		if err != nil {
			return nil, err
		}
	} else {
		if err := validateID("hub alias", alias); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidHub, err)
		}
		for _, hub := range file.Hubs {
			if hub.Alias == alias {
				return nil, fmt.Errorf("%w: alias %q already used by another hub", ErrHubExists, alias)
			}
		}
	}
	hubID, err := newHubID(file)
	if err != nil {
		return nil, err
	}
	now := nowRFC3339()
	hub := HubProfile{HubID: hubID, Alias: alias, URL: normalized, CreatedAt: now, UpdatedAt: now}
	file.Hubs = append(file.Hubs, hub)
	if strings.TrimSpace(file.DefaultHub) == "" {
		file.DefaultHub = alias
	}
	if err := s.writeHubsLocked(file); err != nil {
		return nil, err
	}
	copyHub := hub
	return &copyHub, nil
}

// UpdateHub updates alias, URL and/or status of a Hub profile.
func (s *Store) UpdateHub(nameOrID string, update HubUpdate) (*HubProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readHubsLocked()
	if err != nil {
		return nil, err
	}
	hub, err := findHub(file, nameOrID)
	if err != nil {
		return nil, err
	}
	oldAlias := hub.Alias
	if alias := strings.TrimSpace(update.Alias); alias != "" {
		if err := validateID("hub alias", alias); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidHub, err)
		}
		if alias != hub.Alias {
			for i := range file.Hubs {
				if file.Hubs[i].Alias == alias {
					return nil, fmt.Errorf("%w: alias %q already used by another hub", ErrHubExists, alias)
				}
			}
			hub.Alias = alias
		}
	}
	if rawURL := strings.TrimSpace(update.URL); rawURL != "" {
		normalized, err := normalizeHubURL(rawURL)
		if err != nil {
			return nil, err
		}
		if normalized != hub.URL {
			for i := range file.Hubs {
				if file.Hubs[i].URL == normalized && file.Hubs[i].HubID != hub.HubID {
					return nil, fmt.Errorf("%w: URL %q already used by another hub", ErrHubExists, normalized)
				}
			}
			hub.URL = normalized
		}
	}
	if status := strings.TrimSpace(update.Status); status != "" {
		if err := validateID("hub status", status); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidHub, err)
		}
		hub.Status = status
	}
	hub.UpdatedAt = nowRFC3339()
	if file.DefaultHub == oldAlias {
		file.DefaultHub = hub.Alias
	}
	if err := s.writeHubsLocked(file); err != nil {
		return nil, err
	}
	copyHub := *hub
	return &copyHub, nil
}

// SetDefaultHub switches the default target Hub.
func (s *Store) SetDefaultHub(nameOrID string) (*HubProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readHubsLocked()
	if err != nil {
		return nil, err
	}
	hub, err := findHub(file, nameOrID)
	if err != nil {
		return nil, err
	}
	if file.DefaultHub != hub.Alias {
		file.DefaultHub = hub.Alias
		hub.UpdatedAt = nowRFC3339()
		if err := s.writeHubsLocked(file); err != nil {
			return nil, err
		}
	}
	copyHub := *hub
	return &copyHub, nil
}

// DefaultHub returns the currently selected default Hub.
func (s *Store) DefaultHub() (*HubProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readHubsLocked()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(file.DefaultHub) == "" {
		return nil, ErrNoDefaultHub
	}
	hub, err := findHub(file, file.DefaultHub)
	if err != nil {
		if errors.Is(err, ErrHubNotFound) {
			return nil, ErrNoDefaultHub
		}
		return nil, err
	}
	copyHub := *hub
	return &copyHub, nil
}

// RemoveHub deletes a Hub profile together with its local credential directory.
// If the removed Hub was the default, the first remaining Hub becomes default.
func (s *Store) RemoveHub(nameOrID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readHubsLocked()
	if err != nil {
		return err
	}
	hub, err := findHub(file, nameOrID)
	if err != nil {
		return err
	}
	removed := *hub
	remaining := make([]HubProfile, 0, len(file.Hubs))
	for _, current := range file.Hubs {
		if current.HubID == removed.HubID {
			continue
		}
		remaining = append(remaining, current)
	}
	file.Hubs = remaining
	if file.DefaultHub == removed.Alias {
		file.DefaultHub = ""
		if len(remaining) > 0 {
			file.DefaultHub = remaining[0].Alias
		}
	}
	if err := s.writeHubsLocked(file); err != nil {
		return err
	}
	if removed.HubID != "" {
		if err := validateID("hub id", removed.HubID); err != nil {
			return fmt.Errorf("%w: stored hub id %q is invalid: %v", ErrInvalidHub, removed.HubID, err)
		}
		credDir, err := secureJoin(s.CredentialsDir(), removed.HubID)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(credDir); err != nil {
			return fmt.Errorf("agentcli: remove credentials for hub %q: %v", removed.Alias, err)
		}
	}
	return nil
}

// normalizeHubURL canonicalizes a Hub base URL and rejects embedded secrets.
func normalizeHubURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: URL is empty", ErrInvalidHub)
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%w: URL must not start with '-'", ErrInvalidHub)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: parse URL %q: %v", ErrInvalidHub, trimmed, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: unsupported scheme %q (want http or https)", ErrInvalidHub, parsed.Scheme)
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("%w: missing host in %q", ErrInvalidHub, trimmed)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%w: URL must not embed credentials", ErrInvalidHub)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: URL must not contain query or fragment", ErrInvalidHub)
	}
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	hostPort := host
	if port != "" {
		hostPort = net.JoinHostPort(host, port)
	}
	canonical := url.URL{Scheme: scheme, Host: hostPort, Path: strings.TrimRight(parsed.Path, "/")}
	return canonical.String(), nil
}

func defaultHubAlias(normalizedURL string) string {
	parsed, err := url.Parse(normalizedURL)
	if err == nil {
		host := strings.ToLower(parsed.Hostname())
		if host != "" && validateID("hub alias", host) == nil {
			return host
		}
	}
	return "hub"
}

func uniqueHubAlias(file *hubsFile, base string) (string, error) {
	if err := validateID("hub alias", base); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidHub, err)
	}
	taken := func(alias string) bool {
		for _, hub := range file.Hubs {
			if hub.Alias == alias {
				return true
			}
		}
		return false
	}
	if !taken(base) {
		return base, nil
	}
	for i := 2; i < 10000; i++ {
		candidate := fmt.Sprintf("%s-%d", base, i)
		if !taken(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: cannot allocate hub alias for %q", ErrInvalidHub, base)
}

func newHubID(file *hubsFile) (string, error) {
	for attempt := 0; attempt < 32; attempt++ {
		candidate, err := randomHex(6)
		if err != nil {
			return "", fmt.Errorf("%w: generate hub id: %v", ErrInvalidHub, err)
		}
		id := "hub-" + candidate
		conflict := false
		for _, hub := range file.Hubs {
			if hub.HubID == id {
				conflict = true
				break
			}
		}
		if !conflict {
			return id, nil
		}
	}
	return "", fmt.Errorf("%w: cannot allocate hub id", ErrInvalidHub)
}

// validateID accepts the conservative identifier alphabet used for file and
// path segments (hub ids, agent ids, aliases and host names).
func validateID(kind, value string) error {
	if value == "" || value == "." || value == ".." {
		return fmt.Errorf("%w: %s %q is empty or reserved", ErrInvalidID, kind, value)
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return fmt.Errorf("%w: %s %q contains unsupported character %q", ErrInvalidID, kind, value, r)
		}
	}
	return nil
}

// secureJoin joins base with untrusted path segments and guarantees the result
// stays inside base.
func secureJoin(base string, segments ...string) (string, error) {
	joined := base
	for _, segment := range segments {
		if err := validateID("path segment", segment); err != nil {
			return "", fmt.Errorf("%w: %v", ErrInvalidID, err)
		}
		joined = filepath.Join(joined, segment)
	}
	cleanBase := filepath.Clean(base)
	cleanJoined := filepath.Clean(joined)
	rel, err := filepath.Rel(cleanBase, cleanJoined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: path escapes %q", ErrInvalidID, base)
	}
	return cleanJoined, nil
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

// writeFileAtomic writes data to a temporary sibling file and renames it into
// place so readers never observe a partially written file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("agentcli: create directory %q: %v", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("agentcli: create temp file in %q: %v", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("agentcli: chmod temp file: %v", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("agentcli: write %q: %v", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("agentcli: sync %q: %v", path, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("agentcli: close %q: %v", path, err)
	}
	if err := replaceFile(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// replaceFile renames src over dst. On platforms where rename cannot replace an
// existing file (Windows), it moves the old file aside first and restores it on
// failure.
func replaceFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if _, statErr := os.Stat(dst); statErr != nil {
		return fmt.Errorf("agentcli: replace %q: %v", dst, statErr)
	}
	suffix, err := randomHex(4)
	if err != nil {
		return fmt.Errorf("agentcli: replace %q: %v", dst, err)
	}
	backup := dst + ".bak-" + suffix
	if err := os.Rename(dst, backup); err != nil {
		return fmt.Errorf("agentcli: replace %q: %v", dst, err)
	}
	if err := os.Rename(src, dst); err != nil {
		_ = os.Rename(backup, dst)
		return fmt.Errorf("agentcli: replace %q: %v", dst, err)
	}
	_ = os.Remove(backup)
	return nil
}
