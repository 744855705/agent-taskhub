package mgit

import (
	"strings"
	"testing"
)

func TestNormalizeRemoteURL(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"git@GitHub.com:Org/Repo.git", "github.com/Org/Repo"},
		{"ssh://git@github.com/Org/Repo.git", "github.com/Org/Repo"},
		{"ssh://git@github.com:22/Org/Repo/", "github.com/Org/Repo"},
		{"ssh://git@github.com:2222/Org/Repo.git", "github.com:2222/Org/Repo"},
		{"https://user:secret@github.com/Org/Repo.git", "github.com/Org/Repo"},
		{"https://github.com/Org/Repo/", "github.com/Org/Repo"},
		{"https://github.com:443/Org/Repo.GIT/", "github.com/Org/Repo"},
		{"http://github.com:80/Org/Repo", "github.com/Org/Repo"},
		{"http://GitHub.com/Org/Repo.git", "github.com/Org/Repo"},
		{"https://github.com:8443/Org/Repo.git", "github.com:8443/Org/Repo"},
		{"git@github.com:Org/Repo/", "github.com/Org/Repo"},
		{"git@github.com:/Org/Repo.git", "github.com/Org/Repo"},
		{"/tmp/Org/Repo.git", "/tmp/Org/Repo"},
		{"file:///tmp/Org/Repo.git", "/tmp/Org/Repo"},
		{"https://github.com/Other/Repo.git", "github.com/Other/Repo"},
		{"https://github.com/Org/Repo2.git", "github.com/Org/Repo2"},
	}
	for _, tc := range cases {
		if got := NormalizeRemoteURL(tc.raw); got != tc.want {
			t.Errorf("NormalizeRemoteURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestComputeRepoFingerprint(t *testing.T) {
	root := strings.Repeat("a", 40)
	fp1 := ComputeRepoFingerprint("git@GitHub.com:Org/Repo.git", strings.ToUpper(root))
	fp2 := ComputeRepoFingerprint("https://user:secret@github.com/Org/Repo/", root)
	if fp1 != fp2 {
		t.Fatalf("fingerprint differs across equivalent remote URLs:\n%s\n%s", fp1, fp2)
	}
	if len(fp1) != 64 {
		t.Fatalf("fingerprint length = %d, want 64 hex chars: %q", len(fp1), fp1)
	}
	for _, c := range fp1 {
		if !strings.ContainsRune("0123456789abcdef", c) {
			t.Fatalf("fingerprint %q is not lowercase hex", fp1)
		}
	}
	if other := ComputeRepoFingerprint("git@github.com:Org/Repo.git", strings.Repeat("b", 40)); other == fp1 {
		t.Fatalf("fingerprint did not change with root commit")
	}
	if other := ComputeRepoFingerprint("git@github.com:Org/Other.git", root); other == fp1 {
		t.Fatalf("fingerprint did not change with remote URL")
	}
}

func TestEvaluateK1(t *testing.T) {
	base := K1Request{
		FolderExists:   true,
		FolderName:     "/home/user/agent-taskhub/",
		ExpectedFolder: "agent-taskhub",
		IsGitRepo:      false,
	}

	if res := EvaluateK1(base); !res.OK || !res.NeedsInit || res.Code != "" {
		t.Fatalf("fresh empty folder result = %+v, want OK+NeedsInit", res)
	}

	missing := base
	missing.FolderExists = false
	if res := EvaluateK1(missing); res.OK || res.Code != CodeWorkspaceFolderMissing {
		t.Fatalf("missing folder result = %+v, want %s", res, CodeWorkspaceFolderMissing)
	}

	mismatch := base
	mismatch.FolderName = "/home/user/some-other-name"
	if res := EvaluateK1(mismatch); res.OK || res.Code != CodeFolderNameMismatch {
		t.Fatalf("folder mismatch result = %+v, want %s", res, CodeFolderNameMismatch)
	}

	oldCLI := base
	oldCLI.AgentCLIVersion = "0.1.0"
	oldCLI.MinAgentCLIVersion = "0.2.0"
	if res := EvaluateK1(oldCLI); res.OK || res.Code != CodeVersionIncompatible {
		t.Fatalf("old agent cli result = %+v, want %s", res, CodeVersionIncompatible)
	}

	goodCLI := base
	goodCLI.AgentCLIVersion = "v0.2.0"
	goodCLI.MinAgentCLIVersion = "0.2.0"
	goodCLI.GitVersion = "git version 2.98.0"
	goodCLI.MinGitVersion = "2.40.0"
	if res := EvaluateK1(goodCLI); !res.OK {
		t.Fatalf("satisfied version gates result = %+v, want OK", res)
	}

	oldGit := base
	oldGit.GitVersion = "git version 2.30.0"
	oldGit.MinGitVersion = "2.40.0"
	if res := EvaluateK1(oldGit); res.OK || res.Code != CodeVersionIncompatible {
		t.Fatalf("old git result = %+v, want %s", res, CodeVersionIncompatible)
	}

	missingCap := base
	missingCap.Capabilities = []string{"git"}
	missingCap.RequiredCapabilities = []string{"git", "worktree"}
	if res := EvaluateK1(missingCap); res.OK || res.Code != CodeVersionIncompatible {
		t.Fatalf("missing capability result = %+v, want %s", res, CodeVersionIncompatible)
	}
	withCap := base
	withCap.Capabilities = []string{"Git", "WORKTREE"}
	withCap.RequiredCapabilities = []string{"git", "worktree"}
	if res := EvaluateK1(withCap); !res.OK {
		t.Fatalf("capability gate with case variants result = %+v, want OK", res)
	}

	existing := base
	existing.IsGitRepo = true
	existing.RepoFingerprint = "fp-1"
	existing.ExpectedFingerprint = "fp-1"
	if res := EvaluateK1(existing); !res.OK || res.NeedsInit {
		t.Fatalf("existing repo matching fingerprint result = %+v, want OK without NeedsInit", res)
	}
	drifted := existing
	drifted.RepoFingerprint = "fp-2"
	if res := EvaluateK1(drifted); res.OK || res.Code != CodeRepoFingerprintMismatch {
		t.Fatalf("fingerprint mismatch result = %+v, want %s", res, CodeRepoFingerprintMismatch)
	}
	emptyButExpectedRepo := base
	emptyButExpectedRepo.ExpectedFingerprint = "fp-existing"
	if res := EvaluateK1(emptyButExpectedRepo); res.OK || res.Code != CodeRepoFingerprintMismatch {
		t.Fatalf("fresh folder against an expected existing repo result = %+v, want %s", res, CodeRepoFingerprintMismatch)
	}
}

func TestEvaluateK2(t *testing.T) {
	contains := true
	notContains := false
	base := K1Request{
		FolderExists:   true,
		FolderName:     "agent-taskhub",
		ExpectedFolder: "agent-taskhub",
		IsGitRepo:      false,
	}
	okReq := K2Request{
		K1Request:                    base,
		BaseBranch:                   "main",
		ExpectedBaseBranch:           "main",
		BaseCommit:                   strings.Repeat("a", 40),
		BaseCommitReachable:          true,
		BaseBranchContainsBaseCommit: &contains,
	}
	if res := EvaluateK2(okReq); !res.OK || !res.NeedsInit {
		t.Fatalf("K2 pass result = %+v, want OK+NeedsInit", res)
	}

	branchMismatch := okReq
	branchMismatch.BaseBranch = "develop"
	if res := EvaluateK2(branchMismatch); res.OK || res.Code != CodeBaseBranchMismatch {
		t.Fatalf("K2 branch mismatch result = %+v, want %s", res, CodeBaseBranchMismatch)
	}
	unreachable := okReq
	unreachable.BaseCommitReachable = false
	if res := EvaluateK2(unreachable); res.OK || res.Code != CodeBaseCommitUnreachable {
		t.Fatalf("K2 unreachable base commit result = %+v, want %s", res, CodeBaseCommitUnreachable)
	}
	notContained := okReq
	notContained.BaseBranchContainsBaseCommit = &notContains
	if res := EvaluateK2(notContained); res.OK || res.Code != CodeBaseBranchMissingBaseCommit {
		t.Fatalf("K2 base branch missing commit result = %+v, want %s", res, CodeBaseBranchMissingBaseCommit)
	}
	k1Fail := okReq
	k1Fail.FolderExists = false
	if res := EvaluateK2(k1Fail); res.OK || res.Code != CodeWorkspaceFolderMissing {
		t.Fatalf("K2 should propagate K1 failure, got %+v", res)
	}
}

func TestEvaluateK3(t *testing.T) {
	base := K3Request{
		NodeID:                        "node-1",
		WorkspaceID:                   "ws-1",
		TaskID:                        "T1",
		GroupID:                       "G1",
		ExpectedNodeID:                "node-1",
		ExpectedWorkspaceID:           "ws-1",
		ExpectedTaskID:                "T1",
		ExpectedGroupID:               "G1",
		TaskBaseCommit:                "base-commit",
		HeadCommit:                    "task-head",
		CurrentGroupBaseTip:           "advanced-base-tip",
		TaskBaseIsAncestorOfHead:      true,
		TaskBaseIsAncestorOfGroupBase: true,
	}

	// The group base has advanced past the task base commit; this is normal
	// and must NOT be rejected.
	if res := EvaluateK3(base); !res.OK {
		t.Fatalf("K3 rejected an advanced group base: %+v", res)
	}

	lostHead := base
	lostHead.TaskBaseIsAncestorOfHead = false
	if res := EvaluateK3(lostHead); res.OK || res.Code != CodeBaseNotAncestor {
		t.Fatalf("K3 broken head ancestry result = %+v, want %s", res, CodeBaseNotAncestor)
	}
	lostGroupBase := base
	lostGroupBase.TaskBaseIsAncestorOfGroupBase = false
	if res := EvaluateK3(lostGroupBase); res.OK || res.Code != CodeBaseNotAncestorOfGroupBase {
		t.Fatalf("K3 broken group base ancestry result = %+v, want %s", res, CodeBaseNotAncestorOfGroupBase)
	}
	wrongNode := base
	wrongNode.NodeID = "node-2"
	if res := EvaluateK3(wrongNode); res.OK || res.Code != CodeIdentityMismatch {
		t.Fatalf("K3 node identity mismatch result = %+v, want %s", res, CodeIdentityMismatch)
	}
	wrongWorkspace := base
	wrongWorkspace.WorkspaceID = "ws-2"
	if res := EvaluateK3(wrongWorkspace); res.OK || res.Code != CodeIdentityMismatch {
		t.Fatalf("K3 workspace identity mismatch result = %+v, want %s", res, CodeIdentityMismatch)
	}

	scoped := base
	scoped.AllowedPaths = []string{"src/", "docs/*.md"}
	scoped.ForbiddenPaths = []string{"src/secret/"}
	scoped.ChangedFiles = []string{"src/main.go", "docs/guide.md"}
	if res := EvaluateK3(scoped); !res.OK {
		t.Fatalf("K3 in-scope changes result = %+v, want OK", res)
	}

	outOfScope := scoped
	outOfScope.ChangedFiles = []string{"README.md"}
	if res := EvaluateK3(outOfScope); res.OK || res.Code != CodeScopeViolation {
		t.Fatalf("K3 out-of-scope change result = %+v, want %s", res, CodeScopeViolation)
	}
	forbidden := scoped
	forbidden.ChangedFiles = []string{"src/secret/key.txt"}
	if res := EvaluateK3(forbidden); res.OK || res.Code != CodeScopeViolation {
		t.Fatalf("K3 forbidden change result = %+v, want %s", res, CodeScopeViolation)
	}
}

func TestVersionComparison(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.9.0", "1.10.0", -1},
		{"1.10.0", "1.9.0", 1},
		{"v2.0", "2.0.0", 0},
		{"git version 2.98.0", "2.98.0", 0},
		{"2.39.3 (Apple Git-146)", "2.39.3", 0},
		{"2.39.3", "2.40.0", -1},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
	if !VersionAtLeast("", "") || !VersionAtLeast("1.0.0", "") {
		t.Fatalf("empty minimum should always pass")
	}
	if VersionAtLeast("", "1.0.0") {
		t.Fatalf("missing actual version must fail a non-empty minimum")
	}
	if !VersionAtLeast("git version 2.39.3 (Apple Git-146)", "2.30.0") {
		t.Fatalf("git version string should satisfy 2.30.0")
	}
	if VersionAtLeast("2.30.0", "2.40.0") {
		t.Fatalf("2.30.0 should not satisfy 2.40.0")
	}
}
