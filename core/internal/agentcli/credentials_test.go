package agentcli_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

func TestCredentialStrictIsolationAndPermissions(t *testing.T) {
	store := newTestStore(t)
	hubA, err := store.AddHub("http://127.0.0.1:7420", "hub-a")
	if err != nil {
		t.Fatalf("AddHub hub-a: %v", err)
	}
	hubB, err := store.AddHub("http://10.0.0.8:7420", "hub-b")
	if err != nil {
		t.Fatalf("AddHub hub-b: %v", err)
	}
	architect, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "claude-code", Role: "architect"})
	if err != nil {
		t.Fatalf("RegisterAgent architect: %v", err)
	}
	executor, err := store.RegisterAgent(agentcli.AgentIdentity{Host: "dsh", Role: "executor"})
	if err != nil {
		t.Fatalf("RegisterAgent executor: %v", err)
	}

	archPath, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubA.HubID, AgentID: architect.AgentID, Role: "architect", Token: "arch-hub-a-token",
	})
	if err != nil {
		t.Fatalf("SaveCredential architect@hubA: %v", err)
	}
	execPath, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubA.HubID, AgentID: executor.AgentID, Role: "executor", Token: "exec-hub-a-token",
	})
	if err != nil {
		t.Fatalf("SaveCredential executor@hubA: %v", err)
	}
	archHubBPath, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubB.HubID, AgentID: architect.AgentID, Role: "architect", Token: "arch-hub-b-token",
	})
	if err != nil {
		t.Fatalf("SaveCredential architect@hubB: %v", err)
	}

	wantArchPath := filepath.Join(store.StateDir(), "credentials", hubA.HubID, architect.AgentID+".json")
	if archPath != wantArchPath {
		t.Fatalf("architect credential path = %q, want %q", archPath, wantArchPath)
	}
	if archPath == execPath || archPath == archHubBPath || execPath == archHubBPath {
		t.Fatalf("credential paths must be distinct: %s %s %s", archPath, execPath, archHubBPath)
	}
	for _, path := range []string{archPath, execPath, archHubBPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("credential %s mode = %04o, want 0600", path, perm)
		}
		dirInfo, err := os.Stat(filepath.Dir(path))
		if err != nil {
			t.Fatalf("stat credential dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("credential dir %s mode = %04o, want 0700", filepath.Dir(path), perm)
		}
	}

	loadedArch, err := store.LoadCredential(hubA.HubID, architect.AgentID)
	if err != nil {
		t.Fatalf("LoadCredential architect@hubA: %v", err)
	}
	if loadedArch.Token != "arch-hub-a-token" || loadedArch.Role != "architect" {
		t.Fatalf("unexpected architect/hubA credential %+v", loadedArch)
	}
	loadedExec, err := store.LoadCredential(hubA.HubID, executor.AgentID)
	if err != nil {
		t.Fatalf("LoadCredential executor@hubA: %v", err)
	}
	if loadedExec.Token != "exec-hub-a-token" || loadedExec.Role != "executor" {
		t.Fatalf("unexpected executor/hubA credential %+v", loadedExec)
	}
	if loadedArch.Token == loadedExec.Token {
		t.Fatal("architect and executor must not share a token")
	}
	loadedArchB, err := store.LoadCredential(hubB.HubID, architect.AgentID)
	if err != nil {
		t.Fatalf("LoadCredential architect@hubB: %v", err)
	}
	if loadedArchB.Token != "arch-hub-b-token" {
		t.Fatalf("unexpected architect/hubB credential %+v", loadedArchB)
	}
	if _, err := store.LoadCredential(hubB.HubID, executor.AgentID); !errors.Is(err, agentcli.ErrCredentialNotFound) {
		t.Fatalf("executor@hubB should not exist, got %v", err)
	}
	if strings.Contains(readTestFile(t, execPath), "arch-hub-a-token") {
		t.Fatal("executor credential file must not contain the architect token")
	}
	if strings.Contains(readTestFile(t, archPath), "exec-hub-a-token") {
		t.Fatal("architect credential file must not contain the executor token")
	}

	// Bad samples: wrong role, unknown hub/agent, traversal, tampering, perms.
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubA.HubID, AgentID: architect.AgentID, Role: "executor", Token: "cross-role-token",
	}); !errors.Is(err, agentcli.ErrRoleMismatch) {
		t.Fatalf("cross-role save = %v, want ErrRoleMismatch", err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: "hub-missing", AgentID: executor.AgentID, Role: "executor", Token: "token",
	}); !errors.Is(err, agentcli.ErrHubNotFound) {
		t.Fatalf("unknown hub save = %v, want ErrHubNotFound", err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubA.HubID, AgentID: "ghost", Role: "executor", Token: "token",
	}); !errors.Is(err, agentcli.ErrAgentNotFound) {
		t.Fatalf("unknown agent save = %v, want ErrAgentNotFound", err)
	}
	if _, err := store.CredentialPath("../escape", architect.AgentID); !errors.Is(err, agentcli.ErrInvalidID) {
		t.Fatalf("traversal hub id = %v, want ErrInvalidID", err)
	}
	if _, err := store.LoadCredential(hubA.HubID, "../"+executor.AgentID); !errors.Is(err, agentcli.ErrInvalidID) {
		t.Fatalf("traversal agent id = %v, want ErrInvalidID", err)
	}

	// Copying the architect file onto the executor path must be detected.
	archBytes := []byte(readTestFile(t, archPath))
	if err := os.WriteFile(execPath, archBytes, 0o600); err != nil {
		t.Fatalf("tamper with executor credential: %v", err)
	}
	if _, err := store.LoadCredential(hubA.HubID, executor.AgentID); !errors.Is(err, agentcli.ErrCredentialMismatch) {
		t.Fatalf("tampered credential = %v, want ErrCredentialMismatch", err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubA.HubID, AgentID: executor.AgentID, Role: "executor", Token: "exec-hub-a-token",
	}); err != nil {
		t.Fatalf("restore executor credential: %v", err)
	}

	if err := os.Chmod(execPath, 0o644); err != nil {
		t.Fatalf("chmod credential: %v", err)
	}
	if _, err := store.LoadCredential(hubA.HubID, executor.AgentID); !errors.Is(err, agentcli.ErrInsecureCredential) {
		t.Fatalf("insecure credential = %v, want ErrInsecureCredential", err)
	}
	if _, err := store.SaveCredential(&agentcli.NodeCredential{
		HubID: hubA.HubID, AgentID: executor.AgentID, Role: "executor", Token: "exec-hub-a-token",
	}); err != nil {
		t.Fatalf("re-save to tighten permissions: %v", err)
	}
	if _, err := store.LoadCredential(hubA.HubID, executor.AgentID); err != nil {
		t.Fatalf("LoadCredential after tightening: %v", err)
	}

	if err := store.DeleteCredential(hubB.HubID, architect.AgentID); err != nil {
		t.Fatalf("DeleteCredential: %v", err)
	}
	if _, err := store.LoadCredential(hubB.HubID, architect.AgentID); !errors.Is(err, agentcli.ErrCredentialNotFound) {
		t.Fatalf("deleted credential still loadable: %v", err)
	}
	if err := store.DeleteCredential(hubB.HubID, architect.AgentID); err != nil {
		t.Fatalf("second DeleteCredential should be idempotent: %v", err)
	}

	if err := store.RemoveHub("hub-a"); err != nil {
		t.Fatalf("RemoveHub hub-a: %v", err)
	}
	hubACredDir := filepath.Join(store.StateDir(), "credentials", hubA.HubID)
	if _, err := os.Stat(hubACredDir); !os.IsNotExist(err) {
		t.Fatalf("hub credential dir should be removed with the hub, stat err=%v", err)
	}
	if _, err := store.LoadCredential(hubA.HubID, architect.AgentID); !errors.Is(err, agentcli.ErrCredentialNotFound) {
		t.Fatalf("credential after hub removal = %v, want ErrCredentialNotFound", err)
	}
}
