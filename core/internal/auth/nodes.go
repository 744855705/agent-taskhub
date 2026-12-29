package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/db"
)

func validRole(role string) bool {
	return role == "architect" || role == "executor"
}

// RegisterNodeHello registers or refreshes an incoming agent node and returns a
// short-lived pending token for channel-A authorization push streams.
func (s *Service) RegisterNodeHello(ctx context.Context, node db.AgentNode) (db.AgentNode, string, error) {
	if !validRole(node.Role) {
		return db.AgentNode{}, "", ErrInvalidRole
	}
	if strings.TrimSpace(node.NodeID) == "" {
		id, err := randomHex(8)
		if err != nil {
			return db.AgentNode{}, "", err
		}
		node.NodeID = "node_" + id
	}
	now := s.now().Format(time.RFC3339Nano)
	node.Online = true
	node.LastSeenAt = now
	if existing, err := s.store.GetAgentNode(ctx, node.NodeID); err == nil {
		node.Status = existing.Status
		node.CreatedAt = existing.CreatedAt
	} else {
		node.Status = "pending"
		node.CreatedAt = now
	}
	if err := s.store.UpsertAgentNode(ctx, node); err != nil {
		return db.AgentNode{}, "", err
	}
	sec, err := randomBase64URL(24)
	if err != nil {
		return db.AgentNode{}, "", err
	}
	pendingToken := pendingTokenPrefix + sec
	_ = s.RecordAudit(ctx, "node", node.NodeID, "node_hello", node.NodeID, map[string]any{
		"role":     node.Role,
		"host_app": node.HostApp,
	})
	return node, pendingToken, nil
}

func (s *Service) issueNodeCredential(ctx context.Context, node db.AgentNode, ttl time.Duration) (string, db.NodeCredential, error) {
	credID, err := randomHex(8)
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	secret, err := randomBase64URL(32)
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	plainToken := nodeTokenPrefix + credID + "." + secret
	now := s.now()
	expiresAt := ""
	if ttl > 0 {
		expiresAt = now.Add(ttl).Format(time.RFC3339Nano)
	}
	cred := db.NodeCredential{
		CredentialID: credID,
		NodeID:       node.NodeID,
		TokenHash:    hashOpaqueSHA256(plainToken),
		Role:         node.Role,
		ScopesJSON:   `["api","git"]`,
		Fingerprint:  shortFingerprint(plainToken),
		CreatedAt:    now.Format(time.RFC3339Nano),
		ExpiresAt:    expiresAt,
	}
	if err := s.store.CreateNodeCredential(ctx, cred); err != nil {
		return "", db.NodeCredential{}, err
	}
	return plainToken, cred, nil
}

// ApproveNode authorizes a pending/revoked node and issues a new Node Token.
func (s *Service) ApproveNode(ctx context.Context, nodeID, actorID string, ttl time.Duration) (string, db.NodeCredential, error) {
	node, err := s.store.GetAgentNode(ctx, nodeID)
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	if err := s.store.RevokeNodeCredentials(ctx, nodeID, s.now().Format(time.RFC3339Nano)); err != nil {
		return "", db.NodeCredential{}, err
	}
	plainToken, cred, err := s.issueNodeCredential(ctx, node, ttl)
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	if err := s.store.UpdateAgentNodeStatus(ctx, nodeID, "authorized"); err != nil {
		return "", db.NodeCredential{}, err
	}
	_ = s.RecordAudit(ctx, "admin", actorID, "node_approve", nodeID, map[string]any{
		"credential_id": cred.CredentialID,
		"fingerprint":   cred.Fingerprint,
	})
	return plainToken, cred, nil
}

// CreatePairingCode generates a one-time short-TTL Pairing Code (only hash stored).
func (s *Service) CreatePairingCode(ctx context.Context, nodeID, role, actorID string, ttl time.Duration) (string, db.NodePairingCode, error) {
	if role != "" && !validRole(role) {
		return "", db.NodePairingCode{}, ErrInvalidRole
	}
	if nodeID != "" {
		if node, err := s.store.GetAgentNode(ctx, nodeID); err == nil && role == "" {
			role = node.Role
		}
	}
	if ttl <= 0 {
		ttl = DefaultPairingTTL
	}
	codeID, err := randomHex(8)
	if err != nil {
		return "", db.NodePairingCode{}, err
	}
	secret, err := randomBase64URL(18)
	if err != nil {
		return "", db.NodePairingCode{}, err
	}
	plainCode := pairingCodePrefix + secret
	now := s.now()
	rec := db.NodePairingCode{
		CodeID:     codeID,
		CodeHash:   hashOpaqueSHA256(plainCode),
		NodeID:     nodeID,
		Role:       role,
		ScopesJSON: `["api","git"]`,
		CreatedBy:  actorID,
		CreatedAt:  now.Format(time.RFC3339Nano),
		ExpiresAt:  now.Add(ttl).Format(time.RFC3339Nano),
	}
	if err := s.store.CreatePairingCode(ctx, rec); err != nil {
		return "", db.NodePairingCode{}, err
	}
	_ = s.RecordAudit(ctx, "admin", actorID, "pairing_code_create", nodeID, map[string]any{
		"code_id": codeID,
	})
	return plainCode, rec, nil
}

// ExchangePairingCode atomically consumes a one-time Pairing Code and issues a Node Token.
func (s *Service) ExchangePairingCode(ctx context.Context, plainCode, nodeID string, ttl time.Duration) (string, db.NodeCredential, error) {
	plainCode = strings.TrimSpace(plainCode)
	if plainCode == "" {
		return "", db.NodeCredential{}, ErrPairingCodeInvalid
	}
	rec, err := s.store.ConsumePairingCodeByHash(ctx, hashOpaqueSHA256(plainCode), s.now().Format(time.RFC3339Nano))
	if errors.Is(err, db.ErrNotFound) {
		return "", db.NodeCredential{}, ErrPairingCodeInvalid
	}
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	targetNodeID := strings.TrimSpace(nodeID)
	if rec.NodeID != "" && targetNodeID != "" && rec.NodeID != targetNodeID {
		return "", db.NodeCredential{}, ErrPairingCodeInvalid
	}
	if targetNodeID == "" {
		targetNodeID = rec.NodeID
	}
	node, err := s.store.GetAgentNode(ctx, targetNodeID)
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	if err := s.store.RevokeNodeCredentials(ctx, node.NodeID, s.now().Format(time.RFC3339Nano)); err != nil {
		return "", db.NodeCredential{}, err
	}
	plainToken, cred, err := s.issueNodeCredential(ctx, node, ttl)
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	if err := s.store.UpdateAgentNodeStatus(ctx, node.NodeID, "authorized"); err != nil {
		return "", db.NodeCredential{}, err
	}
	_ = s.RecordAudit(ctx, "node", node.NodeID, "pairing_code_exchange", node.NodeID, map[string]any{
		"code_id":       rec.CodeID,
		"credential_id": cred.CredentialID,
	})
	return plainToken, cred, nil
}

// AuthenticateNodeToken verifies a thn_<credID>.<secret> token against the DB.
func (s *Service) AuthenticateNodeToken(ctx context.Context, plainToken string) (db.NodeCredential, db.AgentNode, error) {
	plainToken = strings.TrimSpace(plainToken)
	if !strings.HasPrefix(plainToken, nodeTokenPrefix) {
		return db.NodeCredential{}, db.AgentNode{}, ErrTokenRevoked
	}
	rest := strings.TrimPrefix(plainToken, nodeTokenPrefix)
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 || dot == len(rest)-1 {
		return db.NodeCredential{}, db.AgentNode{}, ErrTokenRevoked
	}
	credID := rest[:dot]
	cred, err := s.store.GetNodeCredentialByID(ctx, credID)
	if errors.Is(err, db.ErrNotFound) {
		return db.NodeCredential{}, db.AgentNode{}, ErrTokenRevoked
	}
	if err != nil {
		return db.NodeCredential{}, db.AgentNode{}, err
	}
	if cred.RevokedAt != "" {
		return db.NodeCredential{}, db.AgentNode{}, ErrTokenRevoked
	}
	if cred.ExpiresAt != "" {
		exp, err := time.Parse(time.RFC3339Nano, cred.ExpiresAt)
		if err != nil || !exp.After(s.now()) {
			return db.NodeCredential{}, db.AgentNode{}, ErrTokenRevoked
		}
	}
	actualHash := hashOpaqueSHA256(plainToken)
	if subtle.ConstantTimeCompare([]byte(actualHash), []byte(cred.TokenHash)) != 1 {
		return db.NodeCredential{}, db.AgentNode{}, ErrTokenRevoked
	}
	node, err := s.store.GetAgentNode(ctx, cred.NodeID)
	if err != nil {
		return db.NodeCredential{}, db.AgentNode{}, ErrTokenRevoked
	}
	if node.Status != "authorized" {
		return db.NodeCredential{}, db.AgentNode{}, ErrTokenRevoked
	}
	_ = s.store.TouchNodeCredential(ctx, cred.CredentialID, s.now().Format(time.RFC3339Nano))
	return cred, node, nil
}

// RotateNodeToken immediately revokes existing credentials and issues a new one.
func (s *Service) RotateNodeToken(ctx context.Context, nodeID, actorID string, ttl time.Duration) (string, db.NodeCredential, error) {
	node, err := s.store.GetAgentNode(ctx, nodeID)
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	if err := s.store.RevokeNodeCredentials(ctx, nodeID, s.now().Format(time.RFC3339Nano)); err != nil {
		return "", db.NodeCredential{}, err
	}
	plainToken, cred, err := s.issueNodeCredential(ctx, node, ttl)
	if err != nil {
		return "", db.NodeCredential{}, err
	}
	if err := s.store.UpdateAgentNodeStatus(ctx, nodeID, "authorized"); err != nil {
		return "", db.NodeCredential{}, err
	}
	_ = s.RecordAudit(ctx, "admin", actorID, "node_rotate", nodeID, map[string]any{
		"credential_id": cred.CredentialID,
	})
	return plainToken, cred, nil
}

// RevokeNode immediately revokes the node and all of its credentials.
func (s *Service) RevokeNode(ctx context.Context, nodeID, actorID string) error {
	if err := s.store.RevokeNodeCredentials(ctx, nodeID, s.now().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if err := s.store.UpdateAgentNodeStatus(ctx, nodeID, "revoked"); err != nil {
		return err
	}
	_ = s.RecordAudit(ctx, "admin", actorID, "node_revoke", nodeID, nil)
	return nil
}
