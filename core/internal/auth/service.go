// Package auth implements TaskHub's domain-free cluster authentication engine:
// Admin Key + Admin Session (with CSRF), Node Token (thn_<id>.<secret>),
// one-time Pairing Codes, scoped one-time merge grants, memory rate limiting,
// and audit logging using only the Go standard library and SQLite.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/db"
)

const (
	DefaultAdminID     = "admin"
	DefaultSessionTTL  = 24 * time.Hour
	DefaultPairingTTL  = 10 * time.Minute
	hashIterations     = 60000
	nodeTokenPrefix    = "thn_"
	pairingCodePrefix  = "thp_"
	mergeGrantPrefix   = "thg_"
	pendingTokenPrefix = "thw_"
)

var (
	ErrAdminNotInitialized = errors.New("auth: admin key not initialized")
	ErrInvalidCredentials  = errors.New("auth: invalid credentials")
	ErrSessionExpired      = errors.New("auth: session expired or revoked")
	ErrTokenRevoked        = errors.New("auth: node token revoked or expired")
	ErrPairingCodeInvalid  = errors.New("auth: pairing code invalid, expired, or already used")
	ErrInvalidRole         = errors.New("auth: invalid role")
)

type Service struct {
	store *db.Store
	now   func() time.Time
}

func NewService(store *db.Store) *Service {
	return &Service{
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func randomBase64URL(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// pbkdf2SHA256 derives a 32-byte key using PBKDF2-HMAC-SHA256 (stdlib only).
func pbkdf2SHA256(password, salt []byte, iter int) []byte {
	prf := func(msg []byte) []byte {
		m := hmac.New(sha256.New, password)
		m.Write(msg)
		return m.Sum(nil)
	}
	var block [4]byte
	block[3] = 1
	u := prf(append(append([]byte{}, salt...), block[:]...))
	out := make([]byte, len(u))
	copy(out, u)
	for i := 1; i < iter; i++ {
		u = prf(u)
		for j := range out {
			out[j] ^= u[j]
		}
	}
	return out
}

func hashSecretSalted(raw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2SHA256([]byte(raw), salt, hashIterations)
	return fmt.Sprintf("pbkdf2$sha256$%d$%s$%s",
		hashIterations,
		hex.EncodeToString(salt),
		hex.EncodeToString(dk),
	), nil
}

func verifySecretSalted(raw, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "pbkdf2" || parts[1] != "sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[2])
	if err != nil || iter <= 0 {
		return false
	}
	salt, err := hex.DecodeString(parts[3])
	if err != nil {
		return false
	}
	expected, err := hex.DecodeString(parts[4])
	if err != nil {
		return false
	}
	actual := pbkdf2SHA256([]byte(raw), salt, iter)
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

func hashOpaqueSHA256(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func shortFingerprint(raw string) string {
	return hashOpaqueSHA256(raw)[:16]
}

// InitAdminKey initializes or resets the Admin Key, storing only its salted hash.
func (s *Service) InitAdminKey(ctx context.Context, rawKey string) (string, error) {
	key := strings.TrimSpace(rawKey)
	if key == "" {
		gen, err := randomBase64URL(24)
		if err != nil {
			return "", err
		}
		key = "tha_" + gen
	}
	hash, err := hashSecretSalted(key)
	if err != nil {
		return "", err
	}
	if err := s.store.UpsertAdminAuth(ctx, db.AdminAuth{
		AdminID:   DefaultAdminID,
		KeyHash:   hash,
		UpdatedAt: s.now().Format(time.RFC3339Nano),
	}); err != nil {
		return "", err
	}
	_ = s.RecordAudit(ctx, "system", DefaultAdminID, "admin_key_init", DefaultAdminID, nil)
	return key, nil
}

func (s *Service) IsAdminInitialized(ctx context.Context) (bool, error) {
	_, err := s.store.GetAdminAuth(ctx, DefaultAdminID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *Service) VerifyAdminKey(ctx context.Context, rawKey string) (bool, error) {
	rec, err := s.store.GetAdminAuth(ctx, DefaultAdminID)
	if errors.Is(err, db.ErrNotFound) {
		return false, ErrAdminNotInitialized
	}
	if err != nil {
		return false, err
	}
	return verifySecretSalted(strings.TrimSpace(rawKey), rec.KeyHash), nil
}

func (s *Service) LoginAdmin(ctx context.Context, rawKey string, ttl time.Duration) (db.AuthSession, error) {
	ok, err := s.VerifyAdminKey(ctx, rawKey)
	if err != nil {
		return db.AuthSession{}, err
	}
	if !ok {
		_ = s.RecordAudit(ctx, "admin", DefaultAdminID, "admin_login_failed", DefaultAdminID, nil)
		return db.AuthSession{}, ErrInvalidCredentials
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	sid, err := randomHex(24)
	if err != nil {
		return db.AuthSession{}, err
	}
	csrf, err := randomHex(24)
	if err != nil {
		return db.AuthSession{}, err
	}
	now := s.now()
	sess := db.AuthSession{
		SessionID:  sid,
		AdminID:    DefaultAdminID,
		CSRFToken:  csrf,
		CreatedAt:  now.Format(time.RFC3339Nano),
		ExpiresAt:  now.Add(ttl).Format(time.RFC3339Nano),
		LastSeenAt: now.Format(time.RFC3339Nano),
	}
	if err := s.store.CreateAuthSession(ctx, sess); err != nil {
		return db.AuthSession{}, err
	}
	_ = s.RecordAudit(ctx, "admin", DefaultAdminID, "admin_login", sid, nil)
	return sess, nil
}

func (s *Service) ValidateSession(ctx context.Context, sessionID string) (db.AuthSession, error) {
	if strings.TrimSpace(sessionID) == "" {
		return db.AuthSession{}, ErrSessionExpired
	}
	sess, err := s.store.GetAuthSession(ctx, sessionID)
	if errors.Is(err, db.ErrNotFound) {
		return db.AuthSession{}, ErrSessionExpired
	}
	if err != nil {
		return db.AuthSession{}, err
	}
	if sess.RevokedAt != "" {
		return db.AuthSession{}, ErrSessionExpired
	}
	exp, err := time.Parse(time.RFC3339Nano, sess.ExpiresAt)
	if err != nil || !exp.After(s.now()) {
		return db.AuthSession{}, ErrSessionExpired
	}
	_ = s.store.TouchAuthSession(ctx, sessionID, s.now().Format(time.RFC3339Nano))
	return sess, nil
}

func (s *Service) VerifyCSRF(sess db.AuthSession, token string) bool {
	if sess.CSRFToken == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sess.CSRFToken), []byte(token)) == 1
}

func (s *Service) RevokeSession(ctx context.Context, sessionID string) error {
	if err := s.store.RevokeAuthSession(ctx, sessionID, s.now().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	_ = s.RecordAudit(ctx, "admin", DefaultAdminID, "session_revoke", sessionID, nil)
	return nil
}

func (s *Service) ListActiveSessions(ctx context.Context) ([]db.AuthSession, error) {
	return s.store.ListActiveAuthSessions(ctx, s.now().Format(time.RFC3339Nano))
}

func (s *Service) RecordAudit(ctx context.Context, actorType, actorID, action, target string, detail map[string]any) error {
	raw := "{}"
	if len(detail) > 0 {
		if b, err := json.Marshal(detail); err == nil {
			raw = string(b)
		}
	}
	return s.store.AppendAuthAuditLog(ctx, db.AuthAuditLog{
		ActorType:  actorType,
		ActorID:    actorID,
		Action:     action,
		Target:     target,
		DetailJSON: raw,
		CreatedAt:  s.now().Format(time.RFC3339Nano),
	})
}
