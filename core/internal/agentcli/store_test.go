package agentcli_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

func TestHubsCRUDAndDefault(t *testing.T) {
	store := newTestStore(t)
	hubs, err := store.ListHubs()
	if err != nil {
		t.Fatalf("ListHubs: %v", err)
	}
	if len(hubs) != 0 {
		t.Fatalf("expected empty hub list, got %d", len(hubs))
	}
	if _, err := store.DefaultHub(); !errors.Is(err, agentcli.ErrNoDefaultHub) {
		t.Fatalf("DefaultHub on empty store = %v, want ErrNoDefaultHub", err)
	}

	first, err := store.AddHub("HTTP://127.0.0.1:7420/", "local")
	if err != nil {
		t.Fatalf("AddHub local: %v", err)
	}
	if first.HubID == "" || !strings.HasPrefix(first.HubID, "hub-") {
		t.Fatalf("unexpected hub id %q", first.HubID)
	}
	if first.URL != "http://127.0.0.1:7420" {
		t.Fatalf("hub URL = %q, want canonical http://127.0.0.1:7420", first.URL)
	}
	def, err := store.DefaultHub()
	if err != nil {
		t.Fatalf("DefaultHub after first AddHub: %v", err)
	}
	if def.Alias != "local" {
		t.Fatalf("default hub = %q, want local", def.Alias)
	}

	again, err := store.AddHub("http://127.0.0.1:7420", "other-alias")
	if err != nil {
		t.Fatalf("AddHub duplicate URL: %v", err)
	}
	if again.HubID != first.HubID || again.Alias != "local" {
		t.Fatalf("duplicate URL should reuse existing hub, got %+v", again)
	}

	second, err := store.AddHub("http://10.0.0.5:7420/", "remote")
	if err != nil {
		t.Fatalf("AddHub remote: %v", err)
	}
	if second.Alias != "remote" {
		t.Fatalf("second alias = %q", second.Alias)
	}
	def, err = store.DefaultHub()
	if err != nil || def.Alias != "local" {
		t.Fatalf("default should stay local, got %+v err=%v", def, err)
	}

	switched, err := store.SetDefaultHub("remote")
	if err != nil {
		t.Fatalf("SetDefaultHub: %v", err)
	}
	if switched.Alias != "remote" {
		t.Fatalf("SetDefaultHub returned %q", switched.Alias)
	}
	def, err = store.DefaultHub()
	if err != nil || def.Alias != "remote" {
		t.Fatalf("default after switch = %+v err=%v", def, err)
	}

	updated, err := store.UpdateHub("remote", agentcli.HubUpdate{
		Alias:  "lab",
		URL:    "https://Example.COM:443/taskhub/",
		Status: "authorized",
	})
	if err != nil {
		t.Fatalf("UpdateHub: %v", err)
	}
	if updated.Alias != "lab" || updated.URL != "https://example.com/taskhub" || updated.Status != "authorized" {
		t.Fatalf("unexpected updated hub %+v", updated)
	}
	def, err = store.DefaultHub()
	if err != nil || def.Alias != "lab" {
		t.Fatalf("default should follow rename, got %+v err=%v", def, err)
	}

	rawHubs, err := os.ReadFile(store.HubsPath())
	if err != nil {
		t.Fatalf("read hubs.json: %v", err)
	}
	lower := strings.ToLower(string(rawHubs))
	for _, secretWord := range []string{"token", "secret", "password"} {
		if strings.Contains(lower, secretWord) {
			t.Fatalf("hubs.json must not contain secret fields, found %q", secretWord)
		}
	}

	// Persistence across a fresh Store instance.
	reopened, err := agentcli.NewStore(store.StateDir())
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	hubs, err = reopened.ListHubs()
	if err != nil {
		t.Fatalf("ListHubs reopened: %v", err)
	}
	if len(hubs) != 2 {
		t.Fatalf("expected 2 hubs after reopen, got %d", len(hubs))
	}

	// Bad samples: invalid scheme, duplicate alias, unknown lookup.
	if _, err := store.AddHub("ftp://example.com", "bad"); !errors.Is(err, agentcli.ErrInvalidHub) {
		t.Fatalf("AddHub ftp = %v, want ErrInvalidHub", err)
	}
	if _, err := store.AddHub("http://10.0.0.9:7420", "local"); !errors.Is(err, agentcli.ErrHubExists) {
		t.Fatalf("AddHub duplicate alias = %v, want ErrHubExists", err)
	}
	if _, err := store.AddHub("http://user:pass@example.com", "creds"); !errors.Is(err, agentcli.ErrInvalidHub) {
		t.Fatalf("AddHub embedded credentials = %v, want ErrInvalidHub", err)
	}
	if _, err := store.GetHub("missing"); !errors.Is(err, agentcli.ErrHubNotFound) {
		t.Fatalf("GetHub missing = %v, want ErrHubNotFound", err)
	}

	if err := store.RemoveHub("local"); err != nil {
		t.Fatalf("RemoveHub local: %v", err)
	}
	hubs, err = store.ListHubs()
	if err != nil {
		t.Fatalf("ListHubs after remove: %v", err)
	}
	if len(hubs) != 1 || hubs[0].Alias != "lab" {
		t.Fatalf("unexpected hubs after removal: %+v", hubs)
	}
	if err := store.RemoveHub("lab"); err != nil {
		t.Fatalf("RemoveHub lab: %v", err)
	}
	if _, err := store.DefaultHub(); !errors.Is(err, agentcli.ErrNoDefaultHub) {
		t.Fatalf("DefaultHub after removing all = %v, want ErrNoDefaultHub", err)
	}
}

func TestAgentsRegistrationDeclarationAndUnregister(t *testing.T) {
	store := newTestStore(t)
	hostConfigDir := filepath.Join(t.TempDir(), ".dsh", "taskhub")
	executor, err := store.RegisterAgent(agentcli.AgentIdentity{
		Host:          "dsh",
		Role:          "executor",
		HostConfigDir: hostConfigDir,
		Workspaces:    []string{" /ws/a ", "/ws/a", "/ws/b"},
	})
	if err != nil {
		t.Fatalf("RegisterAgent executor: %v", err)
	}
	if executor.AgentID == "" || executor.Role != "executor" || executor.Host != "dsh" {
		t.Fatalf("unexpected executor identity %+v", executor)
	}
	if len(executor.Workspaces) != 2 || executor.Workspaces[0] != "/ws/a" || executor.Workspaces[1] != "/ws/b" {
		t.Fatalf("workspaces not normalized: %+v", executor.Workspaces)
	}

	declarationPath := agentcli.HostDeclarationPath(hostConfigDir)
	declarationRaw := readTestFile(t, declarationPath)
	var declaration agentcli.HostDeclaration
	if err := unmarshalJSON(declarationRaw, &declaration); err != nil {
		t.Fatalf("parse host declaration: %v", err)
	}
	if declaration.AgentID != executor.AgentID || declaration.StateDir != store.StateDir() {
		t.Fatalf("declaration does not point at store: %+v", declaration)
	}
	if strings.Contains(strings.ToLower(declarationRaw), "token") {
		t.Fatalf("host declaration must not contain tokens: %s", declarationRaw)
	}

	// Re-registering the same host+role reuses the existing agent id.
	again, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "dsh", Role: "executor"})
	if err != nil {
		t.Fatalf("re-register executor: %v", err)
	}
	if again.AgentID != executor.AgentID {
		t.Fatalf("re-register changed agent id: %q -> %q", executor.AgentID, again.AgentID)
	}
	if len(again.Workspaces) != 2 {
		t.Fatalf("re-register should keep workspaces, got %+v", again.Workspaces)
	}

	architect, err := store.RegisterAgent(agentcli.AgentIdentity{
		AgentID:       "arch-1",
		Host:          "claude-code",
		Role:          "architect",
		HostConfigDir: filepath.Join(t.TempDir(), ".claude", "taskhub"),
	})
	if err != nil {
		t.Fatalf("RegisterAgent architect: %v", err)
	}
	if architect.AgentID != "arch-1" || architect.Role != "architect" {
		t.Fatalf("unexpected architect identity %+v", architect)
	}

	agents, err := store.ListAgents()
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("expected 2 agents, got %d", len(agents))
	}

	updated, err := store.UpdateAgentWorkspaces("arch-1", []string{"/workspace/one", " /workspace/one "})
	if err != nil {
		t.Fatalf("UpdateAgentWorkspaces: %v", err)
	}
	if len(updated.Workspaces) != 1 || updated.Workspaces[0] != "/workspace/one" {
		t.Fatalf("unexpected updated workspaces %+v", updated.Workspaces)
	}

	// Bad samples: invalid role, invalid host, role mutation on an existing id.
	if _, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "dsh", Role: "admin"}); !errors.Is(err, agentcli.ErrInvalidAgent) {
		t.Fatalf("invalid role = %v, want ErrInvalidAgent", err)
	}
	if _, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "../evil", Role: "executor"}); !errors.Is(err, agentcli.ErrInvalidAgent) {
		t.Fatalf("invalid host = %v, want ErrInvalidAgent", err)
	}
	if _, err := store.RegisterAgent(agentcli.AgentIdentity{AgentID: "arch-1", Host: "claude-code", Role: "executor"}); !errors.Is(err, agentcli.ErrRoleMismatch) {
		t.Fatalf("role mutation = %v, want ErrRoleMismatch", err)
	}
	if _, err := store.GetAgent("missing"); !errors.Is(err, agentcli.ErrAgentNotFound) {
		t.Fatalf("GetAgent missing = %v, want ErrAgentNotFound", err)
	}

	// Credentials survive only for identities that remain registered.
	hub, err := store.AddHub("http://127.0.0.1:7420", "local")
	if err != nil {
		t.Fatalf("AddHub: %v", err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{HubID: hub.HubID, AgentID: executor.AgentID, Role: "executor", Token: "thn_exec"}); err != nil {
		t.Fatalf("SaveCredential executor: %v", err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{HubID: hub.HubID, AgentID: "arch-1", Role: "architect", Token: "thn_arch"}); err != nil {
		t.Fatalf("SaveCredential architect: %v", err)
	}

	if err := store.UnregisterAgent(executor.AgentID); err != nil {
		t.Fatalf("UnregisterAgent: %v", err)
	}
	if _, err := os.Stat(declarationPath); !os.IsNotExist(err) {
		t.Fatalf("host declaration should be removed, stat err=%v", err)
	}
	if _, err := store.GetAgent(executor.AgentID); !errors.Is(err, agentcli.ErrAgentNotFound) {
		t.Fatalf("GetAgent after unregister = %v, want ErrAgentNotFound", err)
	}
	if _, err := store.LoadCredential(hub.HubID, executor.AgentID); !errors.Is(err, agentcli.ErrCredentialNotFound) {
		t.Fatalf("executor credential should be removed, got %v", err)
	}
	if _, err := store.LoadCredential(hub.HubID, "arch-1"); err != nil {
		t.Fatalf("architect credential should survive: %v", err)
	}
	if err := store.UnregisterAgent(executor.AgentID); !errors.Is(err, agentcli.ErrAgentNotFound) {
		t.Fatalf("second unregister = %v, want ErrAgentNotFound", err)
	}
}
