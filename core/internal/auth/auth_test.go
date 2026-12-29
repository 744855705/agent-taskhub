package auth

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/db"
)

func openTestService(t *testing.T) (*Service, *db.Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "taskhub.db")
	store, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return NewService(store), store, dbPath
}

func TestAdminKeySessionAndNoPlaintextInDB(t *testing.T) {
	ctx := context.Background()
	svc, _, dbPath := openTestService(t)

	if _, err := svc.LoginAdmin(ctx, "anything", time.Hour); err != ErrAdminNotInitialized {
		t.Fatalf("expected ErrAdminNotInitialized, got %v", err)
	}
	adminKey, err := svc.InitAdminKey(ctx, "")
	if err != nil || !strings.HasPrefix(adminKey, "tha_") {
		t.Fatalf("InitAdminKey = (%q, %v)", adminKey, err)
	}
	if _, err := svc.LoginAdmin(ctx, "wrong-key", time.Hour); err != ErrInvalidCredentials {
		t.Fatalf("expected ErrInvalidCredentials, got %v", err)
	}
	sess, err := svc.LoginAdmin(ctx, adminKey, time.Hour)
	if err != nil || sess.SessionID == "" || sess.CSRFToken == "" {
		t.Fatalf("LoginAdmin = (%+v, %v)", sess, err)
	}
	if !svc.VerifyCSRF(sess, sess.CSRFToken) || svc.VerifyCSRF(sess, "bad") {
		t.Fatalf("CSRF check failed")
	}
	if _, err := svc.ValidateSession(ctx, sess.SessionID); err != nil {
		t.Fatalf("ValidateSession: %v", err)
	}

	// Expired session rejected
	now := time.Now().UTC()
	svc.now = func() time.Time { return now.Add(2 * time.Hour) }
	if _, err := svc.ValidateSession(ctx, sess.SessionID); err != ErrSessionExpired {
		t.Fatalf("expected ErrSessionExpired, got %v", err)
	}
	svc.now = func() time.Time { return now }

	// Revoke session
	if err := svc.RevokeSession(ctx, sess.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if _, err := svc.ValidateSession(ctx, sess.SessionID); err != ErrSessionExpired {
		t.Fatalf("expected ErrSessionExpired after revoke, got %v", err)
	}

	// Plaintext Admin Key must not appear in DB file
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile db: %v", err)
	}
	if strings.Contains(string(rawDB), adminKey) {
		t.Fatalf("plaintext admin key leaked into SQLite database")
	}
}

func TestNodeTokenApproveRotateRevokeAndPairingConcurrency(t *testing.T) {
	ctx := context.Background()
	svc, store, dbPath := openTestService(t)

	node, pending, err := svc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "exec-1", Role: "executor", HostApp: "dsh", Hostname: "host1",
	})
	if err != nil || node.Status != "pending" || !strings.HasPrefix(pending, pendingTokenPrefix) {
		t.Fatalf("RegisterNodeHello = (%+v, %q, %v)", node, pending, err)
	}

	// Channel A: Approve
	tok1, cred1, err := svc.ApproveNode(ctx, "exec-1", "admin", time.Hour)
	if err != nil || !strings.HasPrefix(tok1, nodeTokenPrefix) || cred1.Fingerprint == "" {
		t.Fatalf("ApproveNode = (%q, %+v, %v)", tok1, cred1, err)
	}
	if _, gotNode, err := svc.AuthenticateNodeToken(ctx, tok1); err != nil || gotNode.NodeID != "exec-1" {
		t.Fatalf("AuthenticateNodeToken tok1 = (%+v, %v)", gotNode, err)
	}

	// Rotate: old token must fail immediately
	tok2, _, err := svc.RotateNodeToken(ctx, "exec-1", "admin", time.Hour)
	if err != nil || tok2 == tok1 {
		t.Fatalf("RotateNodeToken = (%q, %v)", tok2, err)
	}
	if _, _, err := svc.AuthenticateNodeToken(ctx, tok1); err != ErrTokenRevoked {
		t.Fatalf("old token should be revoked, got %v", err)
	}
	if _, _, err := svc.AuthenticateNodeToken(ctx, tok2); err != nil {
		t.Fatalf("rotated token should work, got %v", err)
	}

	// Revoke: immediate 401/ErrTokenRevoked
	if err := svc.RevokeNode(ctx, "exec-1", "admin"); err != nil {
		t.Fatalf("RevokeNode: %v", err)
	}
	if _, _, err := svc.AuthenticateNodeToken(ctx, tok2); err != ErrTokenRevoked {
		t.Fatalf("revoked node token should fail, got %v", err)
	}

	// Channel B: Concurrent Pairing Code double-spend prevention
	code, _, err := svc.CreatePairingCode(ctx, "exec-1", "executor", "admin", 5*time.Minute)
	if err != nil || !strings.HasPrefix(code, pairingCodePrefix) {
		t.Fatalf("CreatePairingCode = (%q, %v)", code, err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := svc.ExchangePairingCode(ctx, code, "exec-1", time.Hour); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent pairing code win, got %d", wins.Load())
	}

	// Merge grant concurrent single-use
	if err := store.CreateMergeTask(ctx, db.MergeTask{
		MergeTaskID: "mt-race", SourceTaskID: "T1", GroupID: "G1",
		SourceTaskBranch: "taskhub/G1/task/T1", TargetBaseBranch: "main", TaskBaseCommit: "abc",
	}); err != nil {
		t.Fatalf("CreateMergeTask: %v", err)
	}
	grant, err := svc.IssueMergeGrant(ctx, "mt-race")
	if err != nil || !strings.HasPrefix(grant, mergeGrantPrefix) {
		t.Fatalf("IssueMergeGrant = (%q, %v)", grant, err)
	}
	var grantWins atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := svc.ConsumeMergeGrant(ctx, "mt-race", grant); err == nil && ok {
				grantWins.Add(1)
			}
		}()
	}
	wg.Wait()
	if grantWins.Load() != 1 {
		t.Fatalf("expected exactly 1 merge grant consumption, got %d", grantWins.Load())
	}

	// Verify no plaintext secrets in DB
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile db: %v", err)
	}
	for name, secret := range map[string]string{
		"tok1": tok1, "tok2": tok2, "code": code, "grant": grant,
	} {
		if strings.Contains(string(rawDB), secret) {
			t.Fatalf("plaintext %s leaked into SQLite database", name)
		}
	}
}

func TestRateLimiter(t *testing.T) {
	rl := NewRateLimiter(3, time.Minute)
	base := time.Now().UTC()
	rl.now = func() time.Time { return base }
	for i := 0; i < 3; i++ {
		if !rl.Allow("10.0.0.1") {
			t.Fatalf("call %d should be allowed", i)
		}
	}
	if rl.Allow("10.0.0.1") {
		t.Fatalf("4th call within window should be blocked")
	}
	if !rl.Allow("10.0.0.2") {
		t.Fatalf("independent key should be allowed")
	}
	rl.now = func() time.Time { return base.Add(2 * time.Minute) }
	if !rl.Allow("10.0.0.1") {
		t.Fatalf("call after window expiry should be allowed")
	}
}
