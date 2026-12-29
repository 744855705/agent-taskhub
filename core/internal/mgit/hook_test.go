package mgit

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateRefUpdate(t *testing.T) {
	sha := strings.Repeat("a", 40)
	zero := strings.Repeat("0", 40)
	taskRef := TaskBranchRef("G1", "T1")
	baseRef := GroupBaseRef("G1")

	cases := []struct {
		name    string
		in      RefUpdateInput
		wantErr error
	}{
		{
			name: "bound executor writes own task ref",
			in:   RefUpdateInput{Ref: taskRef, NewSHA: sha, GroupID: "G1", TaskID: "T1", Role: "executor"},
		},
		{
			name: "unspecified NewSHA is not treated as deletion",
			in:   RefUpdateInput{Ref: taskRef, GroupID: "G1", TaskID: "T1"},
		},
		{
			name:    "executor writes another task ref",
			in:      RefUpdateInput{Ref: TaskBranchRef("G1", "T2"), NewSHA: sha, GroupID: "G1", TaskID: "T1"},
			wantErr: ErrTaskBindingMismatch,
		},
		{
			name:    "executor writes another group task ref",
			in:      RefUpdateInput{Ref: TaskBranchRef("G2", "T1"), NewSHA: sha, GroupID: "G1", TaskID: "T1"},
			wantErr: ErrTaskBindingMismatch,
		},
		{
			name:    "missing task binding",
			in:      RefUpdateInput{Ref: taskRef, NewSHA: sha},
			wantErr: ErrTaskBindingMismatch,
		},
		{
			name:    "foreign namespace",
			in:      RefUpdateInput{Ref: "refs/heads/main", NewSHA: sha, GroupID: "G1", TaskID: "T1"},
			wantErr: ErrRefNotAllowed,
		},
		{
			name:    "tags namespace",
			in:      RefUpdateInput{Ref: "refs/tags/v1", NewSHA: sha, GroupID: "G1", TaskID: "T1"},
			wantErr: ErrRefNotAllowed,
		},
		{
			name:    "base without merge grant",
			in:      RefUpdateInput{Ref: baseRef, NewSHA: sha, GroupID: "G1", TaskID: "T1"},
			wantErr: ErrBaseRefProtected,
		},
		{
			name: "base with valid merge grant",
			in:   RefUpdateInput{Ref: baseRef, NewSHA: sha, GroupID: "G1", MergeGrantValid: true},
		},
		{
			name: "base with grant and unspecified NewSHA",
			in:   RefUpdateInput{Ref: baseRef, MergeGrantValid: true},
		},
		{
			name:    "base with grant for another ref",
			in:      RefUpdateInput{Ref: baseRef, NewSHA: sha, MergeGrantValid: true, MergeGrantRef: GroupBaseRef("G2")},
			wantErr: ErrMergeGrantInvalid,
		},
		{
			name:    "base with grant for another group",
			in:      RefUpdateInput{Ref: baseRef, NewSHA: sha, MergeGrantValid: true, MergeGrantGroup: "G2"},
			wantErr: ErrMergeGrantInvalid,
		},
		{
			name:    "force-push base rejected",
			in:      RefUpdateInput{Ref: baseRef, OldSHA: sha, NewSHA: sha, MergeGrantValid: true, NonFastForward: true},
			wantErr: ErrForcePushRejected,
		},
		{
			name:    "base deletion via push rejected",
			in:      RefUpdateInput{Ref: baseRef, NewSHA: zero, MergeGrantValid: true},
			wantErr: ErrRefDeletionRejected,
		},
		{
			name:    "task deletion via push rejected",
			in:      RefUpdateInput{Ref: taskRef, OldSHA: sha, NewSHA: zero, GroupID: "G1", TaskID: "T1", Role: "executor"},
			wantErr: ErrRefDeletionRejected,
		},
		{
			name:    "architect role rejected",
			in:      RefUpdateInput{Ref: taskRef, NewSHA: sha, GroupID: "G1", TaskID: "T1", Role: "architect"},
			wantErr: ErrRoleNotAllowed,
		},
		{
			name:    "malformed task ref with extra segment",
			in:      RefUpdateInput{Ref: "refs/heads/taskhub/G1/task/T1/extra", NewSHA: sha, GroupID: "G1", TaskID: "T1"},
			wantErr: ErrRefNotAllowed,
		},
		{
			name:    "traversal ref rejected as invalid",
			in:      RefUpdateInput{Ref: "refs/heads/taskhub/G1/../G1/task/T1", NewSHA: sha, GroupID: "G1", TaskID: "T1"},
			wantErr: ErrInvalidRef,
		},
		{
			name:    "empty ref rejected",
			in:      RefUpdateInput{NewSHA: sha, GroupID: "G1", TaskID: "T1"},
			wantErr: ErrInvalidRef,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRefUpdate(tc.in)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("ValidateRefUpdate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateRefUpdate() = nil, want %v", tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateRefUpdate() = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestRefHelpers(t *testing.T) {
	taskRef := TaskBranchRef("G261229-002", "G261229-002-T02")
	if taskRef != "refs/heads/taskhub/G261229-002/task/G261229-002-T02" {
		t.Fatalf("TaskBranchRef = %q", taskRef)
	}
	if base := GroupBaseRef("G261229-002"); base != "refs/heads/taskhub/G261229-002/base" {
		t.Fatalf("GroupBaseRef = %q", base)
	}
	if !AllowedTaskRef(taskRef, "G261229-002", "G261229-002-T02") {
		t.Fatalf("AllowedTaskRef should accept the bound task ref")
	}
	if AllowedTaskRef(taskRef, "G261229-002", "other") {
		t.Fatalf("AllowedTaskRef accepted another task")
	}
	if AllowedTaskRef("refs/heads/taskhub/G1/base", "G1", "") {
		t.Fatalf("AllowedTaskRef accepted a base ref")
	}
	if AllowedTaskRef("refs/heads/main", "G1", "T1") {
		t.Fatalf("AllowedTaskRef accepted a foreign ref")
	}

	group, task, ok := ParseTaskRef(taskRef)
	if !ok || group != "G261229-002" || task != "G261229-002-T02" {
		t.Fatalf("ParseTaskRef(%q) = %q, %q, %v", taskRef, group, task, ok)
	}
	if _, _, ok := ParseTaskRef("refs/heads/taskhub/G1/task/"); ok {
		t.Fatalf("ParseTaskRef accepted an empty task id")
	}
	if g, ok := ParseBaseRef("refs/heads/taskhub/G1/base"); !ok || g != "G1" {
		t.Fatalf("ParseBaseRef = %q, %v", g, ok)
	}
	if _, ok := ParseBaseRef(taskRef); ok {
		t.Fatalf("ParseBaseRef accepted a task ref")
	}
	if !IsTaskRef(taskRef) || !IsBaseRef(GroupBaseRef("G1")) {
		t.Fatalf("IsTaskRef/IsBaseRef helpers disagreed with parsers")
	}
	if IsZeroSHA("") || IsZeroSHA(strings.Repeat("0", 40)+"a") {
		t.Fatalf("IsZeroSHA classified a non-zero SHA as zero")
	}
	if !IsZeroSHA(strings.Repeat("0", 40)) {
		t.Fatalf("IsZeroSHA classified an all-zero SHA as non-zero")
	}
}
