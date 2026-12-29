package mgit

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	// TaskHubRefPrefix is the namespace that may be written through Managed Git.
	TaskHubRefPrefix = "refs/heads/taskhub/"
)

var (
	// ErrTaskBindingMismatch is returned when a push to a task branch does not
	// come from the executor bound to that task.
	ErrTaskBindingMismatch = errors.New("mgit: task binding mismatch")
	// ErrBaseRefProtected is returned when a base ref is pushed without a valid
	// one-time merge grant.
	ErrBaseRefProtected = errors.New("mgit: base ref is protected")
	// ErrMergeGrantInvalid is returned when a merge grant does not authorize
	// the exact ref/group being updated.
	ErrMergeGrantInvalid = errors.New("mgit: merge grant does not authorize this update")
	// ErrForcePushRejected is returned for non-fast-forward history rewrites.
	ErrForcePushRejected = errors.New("mgit: non-fast-forward update rejected")
	// ErrRefDeletionRejected is returned when a push tries to delete a managed
	// ref. Branch archival deletion goes through Store.DeleteBranchRef instead.
	ErrRefDeletionRejected = errors.New("mgit: ref deletion via push is not allowed")
	// ErrRoleNotAllowed is returned when a non-executor identity pushes.
	ErrRoleNotAllowed = errors.New("mgit: role is not allowed to update refs")
)

// RefUpdateInput is one pre-receive ref update together with the identity and
// authorization facts the Go hook collected for it.
type RefUpdateInput struct {
	// Ref is the full ref name, e.g. refs/heads/taskhub/<group>/task/<task>.
	Ref string
	// OldSHA is the current tip (all zeros for a new ref).
	OldSHA string
	// NewSHA is the proposed tip (all zeros for a delete). An empty NewSHA
	// means "not specified" and is not treated as a deletion.
	NewSHA string

	// Identity of the pushing executor propagated from the Node Token.
	GroupID string
	TaskID  string
	// Role is optional; when set it must be "executor".
	Role string

	// MergeGrantValid must be true to update refs/heads/taskhub/<g>/base.
	MergeGrantValid bool
	// MergeGrantGroup and MergeGrantRef, when non-empty, further scope the
	// grant and must match the ref being updated.
	MergeGrantGroup string
	MergeGrantRef   string

	// NonFastForward is true when OldSHA is not an ancestor of NewSHA. The
	// hook computes it with Store.EvaluateRefUpdate; base updates must stay
	// fast-forward.
	NonFastForward bool
}

// GroupBaseRef returns the group integration base ref name.
func GroupBaseRef(groupID string) string {
	return TaskHubRefPrefix + groupID + "/base"
}

// TaskBranchRef returns the per-task development branch ref name.
func TaskBranchRef(groupID, taskID string) string {
	return TaskHubRefPrefix + groupID + "/task/" + taskID
}

// ParseTaskRef parses refs/heads/taskhub/<group>/task/<task>.
func ParseTaskRef(ref string) (groupID, taskID string, ok bool) {
	if !strings.HasPrefix(ref, TaskHubRefPrefix) {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(ref, TaskHubRefPrefix), "/")
	if len(parts) != 3 || parts[1] != "task" {
		return "", "", false
	}
	if !validRefComponent(parts[0]) || !validRefComponent(parts[2]) {
		return "", "", false
	}
	return parts[0], parts[2], true
}

// ParseBaseRef parses refs/heads/taskhub/<group>/base.
func ParseBaseRef(ref string) (groupID string, ok bool) {
	if !strings.HasPrefix(ref, TaskHubRefPrefix) {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(ref, TaskHubRefPrefix), "/")
	if len(parts) != 2 || parts[1] != "base" || !validRefComponent(parts[0]) {
		return "", false
	}
	return parts[0], true
}

// IsTaskRef reports whether ref is a well-formed task branch ref.
func IsTaskRef(ref string) bool {
	_, _, ok := ParseTaskRef(ref)
	return ok
}

// IsBaseRef reports whether ref is a well-formed group base ref.
func IsBaseRef(ref string) bool {
	_, ok := ParseBaseRef(ref)
	return ok
}

// AllowedTaskRef reports whether ref is exactly the task branch of the given
// group and task.
func AllowedTaskRef(ref, groupID, taskID string) bool {
	if !validRefComponent(groupID) || !validRefComponent(taskID) {
		return false
	}
	g, t, ok := ParseTaskRef(ref)
	return ok && g == groupID && t == taskID
}

// IsZeroSHA reports whether sha is the all-zero object id git uses to denote a
// missing ref. The empty string is not considered a zero SHA.
func IsZeroSHA(sha string) bool {
	if sha == "" {
		return false
	}
	for _, c := range sha {
		if c != '0' {
			return false
		}
	}
	return true
}

// ValidateRefUpdate enforces the Managed Git ref ACL:
//   - executors may only update refs/heads/taskhub/<g>/task/<t> for the task
//     they are bound to;
//   - refs/heads/taskhub/<g>/base may only be updated (fast-forward) with a
//     valid one-time merge grant;
//   - other namespaces, ref deletions and non-executor roles are rejected.
//
// Deletions are only recognized when NewSHA is an explicit all-zero object id.
func ValidateRefUpdate(in RefUpdateInput) error {
	if err := validateRefName(in.Ref); err != nil {
		return err
	}
	if in.Role != "" && in.Role != "executor" {
		return fmt.Errorf("%w: %q", ErrRoleNotAllowed, in.Role)
	}
	if IsZeroSHA(in.NewSHA) {
		return fmt.Errorf("%w: %s", ErrRefDeletionRejected, in.Ref)
	}

	if groupID, ok := ParseBaseRef(in.Ref); ok {
		if !in.MergeGrantValid {
			return fmt.Errorf("%w: %s requires a valid one-time merge grant", ErrBaseRefProtected, in.Ref)
		}
		if in.MergeGrantRef != "" && in.MergeGrantRef != in.Ref {
			return fmt.Errorf("%w: grant for %q cannot update %q", ErrMergeGrantInvalid, in.MergeGrantRef, in.Ref)
		}
		if in.MergeGrantGroup != "" && in.MergeGrantGroup != groupID {
			return fmt.Errorf("%w: grant for group %q cannot update group %q", ErrMergeGrantInvalid, in.MergeGrantGroup, groupID)
		}
		if in.NonFastForward {
			return fmt.Errorf("%w: %s", ErrForcePushRejected, in.Ref)
		}
		return nil
	}

	if groupID, taskID, ok := ParseTaskRef(in.Ref); ok {
		if in.GroupID != groupID || in.TaskID != taskID {
			return fmt.Errorf("%w: executor bound to %s/%s cannot write %s", ErrTaskBindingMismatch, in.GroupID, in.TaskID, in.Ref)
		}
		// A task's own branch may be rewritten during rework; ownership was
		// already enforced above, so NonFastForward is intentionally allowed.
		return nil
	}

	return fmt.Errorf("%w: only refs/heads/taskhub/<group>/task/<task> (or base with a merge grant) may be written: %q", ErrRefNotAllowed, in.Ref)
}

// EvaluateRefUpdate validates one ref update and, for base refs with both tips
// present, verifies fast-forward ancestry against the bare repository before
// running ValidateRefUpdate. Use it from the pre-receive hook so force-pushes
// to base are rejected even with a merge grant.
func (s *Store) EvaluateRefUpdate(ctx context.Context, repoID string, in RefUpdateInput) error {
	if err := ValidateRefUpdate(in); err != nil {
		return err
	}
	if _, ok := ParseBaseRef(in.Ref); !ok {
		return nil
	}
	if in.OldSHA == "" || IsZeroSHA(in.OldSHA) || in.NewSHA == "" || IsZeroSHA(in.NewSHA) {
		return nil
	}
	ancestor, err := s.IsAncestor(ctx, repoID, in.OldSHA, in.NewSHA)
	if err != nil {
		return err
	}
	if !ancestor {
		in.NonFastForward = true
		return ValidateRefUpdate(in)
	}
	return nil
}

func validateRefName(ref string) error {
	if ref == "" {
		return fmt.Errorf("%w: empty ref", ErrInvalidRef)
	}
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	if strings.ContainsAny(ref, " \t\r\n\x00~^:?*[\\") ||
		strings.Contains(ref, "..") ||
		strings.Contains(ref, "//") ||
		strings.Contains(ref, "@{") ||
		strings.HasSuffix(ref, "/") ||
		strings.HasSuffix(ref, ".") ||
		strings.HasSuffix(ref, ".lock") {
		return fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	return nil
}

func validRefComponent(component string) bool {
	if !refSegmentRegex.MatchString(component) {
		return false
	}
	if strings.Contains(component, "..") || strings.HasSuffix(component, ".lock") || strings.HasSuffix(component, ".") {
		return false
	}
	return true
}
