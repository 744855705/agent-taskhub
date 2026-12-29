package auth

import (
	"context"
	"strings"
)

// IssueMergeGrant generates a one-time scoped merge grant bound to mergeTaskID,
// storing only its SHA-256 hash on the merge_tasks row.
func (s *Service) IssueMergeGrant(ctx context.Context, mergeTaskID string) (string, error) {
	sec, err := randomBase64URL(32)
	if err != nil {
		return "", err
	}
	plainGrant := mergeGrantPrefix + sec
	if err := s.store.UpdateMergeTaskGrantHash(ctx, mergeTaskID, hashOpaqueSHA256(plainGrant)); err != nil {
		return "", err
	}
	_ = s.RecordAudit(ctx, "system", "merge", "merge_grant_issue", mergeTaskID, nil)
	return plainGrant, nil
}

// ConsumeMergeGrant atomically verifies and consumes the one-time merge grant.
// Concurrent or repeated consumption returns false.
func (s *Service) ConsumeMergeGrant(ctx context.Context, mergeTaskID, plainGrant string) (bool, error) {
	plainGrant = strings.TrimSpace(plainGrant)
	if mergeTaskID == "" || plainGrant == "" {
		return false, nil
	}
	ok, err := s.store.ConsumeMergeTaskGrantHash(ctx, mergeTaskID, hashOpaqueSHA256(plainGrant))
	if err != nil {
		return false, err
	}
	if ok {
		_ = s.RecordAudit(ctx, "node", "merge", "merge_grant_consume", mergeTaskID, nil)
	}
	return ok, nil
}
