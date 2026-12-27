package main

import (
	"net/url"
	"testing"
	"time"
)

// TestHelperClientTimeoutDefaultsAndMax 覆盖默认 1800s（30 分钟）、上限 3600s（60 分钟）。
func TestHelperClientTimeoutDefaultsAndMax(t *testing.T) {
	cases := []struct {
		input int
		want  time.Duration
	}{
		{0, 1830 * time.Second},
		{1800, 1830 * time.Second},
		{3600, 3630 * time.Second},
		{3601, 3630 * time.Second},
		{600, 630 * time.Second},
	}
	for _, tc := range cases {
		if got := helperClientTimeout(tc.input); got != tc.want {
			t.Fatalf("helperClientTimeout(%d) = %s, want %s", tc.input, got, tc.want)
		}
	}
}

// TestParseCapabilitiesCSVSupportsHelper 覆盖 register-executor --capabilities 支持 helper。
func TestParseCapabilitiesCSVSupportsHelper(t *testing.T) {
	caps, err := parseCapabilitiesCSV("helper,auto_session,interrupt")
	if err != nil {
		t.Fatalf("parse capabilities: %v", err)
	}
	if !caps["helper"] || !caps["auto_session"] || !caps["interrupt"] || caps["steer"] || caps["question_modal"] {
		t.Fatalf("unexpected capabilities: %v", caps)
	}
	if _, err := parseCapabilitiesCSV("helper,unknown_cap"); err == nil {
		t.Fatal("unknown capability must be rejected")
	}
}

// TestParseHelperRunArgsBuildsKindSpecificRequests 覆盖四类 helper run 的参数映射。
func TestParseHelperRunArgsBuildsKindSpecificRequests(t *testing.T) {
	common := []string{
		"--repo", "/tmp/repo",
		"--prompt", "do the thing",
		"--worktree", "/tmp/repo/.worktrees/G1-T01",
		"--focus-paths", "a.go, b.go",
		"--group", "G1",
		"--task", "G1-T01",
		"--timeout", "20",
	}
	t.Run("inspect", func(t *testing.T) {
		args := append(append([]string{}, common...), "--include-git-history")
		req, err := parseHelperRunArgs("inspect", args)
		if err != nil {
			t.Fatalf("parse inspect: %v", err)
		}
		if req.Kind != "inspect" || req.RepoPath != "/tmp/repo" || req.Prompt != "do the thing" || !req.IncludeGitHistory {
			t.Fatalf("unexpected inspect request: %+v", req)
		}
		if req.WorktreePath != "/tmp/repo/.worktrees/G1-T01" || req.GroupID != "G1" || req.TaskID != "G1-T01" || req.TimeoutSec != 20 {
			t.Fatalf("common fields lost: %+v", req)
		}
		if len(req.FocusPaths) != 2 || req.FocusPaths[0] != "a.go" || req.FocusPaths[1] != "b.go" {
			t.Fatalf("focus paths: %v", req.FocusPaths)
		}
	})
	t.Run("review", func(t *testing.T) {
		args := append(append([]string{}, common...), "--base-ref", "main", "--spec-paths", "SPEC.md,DESIGN.md")
		req, err := parseHelperRunArgs("review", args)
		if err != nil {
			t.Fatalf("parse review: %v", err)
		}
		if req.Kind != "review" || req.BaseRef != "main" || len(req.SpecPaths) != 2 {
			t.Fatalf("unexpected review request: %+v", req)
		}
	})
	t.Run("test", func(t *testing.T) {
		args := append(append([]string{}, common...), "--spec-paths", "TEST.md", "--test-commands", "go test ./...,go vet ./...")
		req, err := parseHelperRunArgs("test", args)
		if err != nil {
			t.Fatalf("parse test: %v", err)
		}
		if req.Kind != "test" || len(req.TestCommands) != 2 || req.TestCommands[0] != "go test ./..." {
			t.Fatalf("unexpected test request: %+v", req)
		}
	})
	t.Run("triage", func(t *testing.T) {
		args := append(append([]string{}, common...), "--log-paths", "a.log,b.log", "--allow-repro=false")
		req, err := parseHelperRunArgs("triage", args)
		if err != nil {
			t.Fatalf("parse triage: %v", err)
		}
		if req.Kind != "triage" || len(req.LogPaths) != 2 || req.AllowRepro == nil || *req.AllowRepro {
			t.Fatalf("unexpected triage request: %+v", req)
		}
	})
	t.Run("triage defaults allow repro true", func(t *testing.T) {
		req, err := parseHelperRunArgs("triage", []string{"--repo", "/tmp/repo", "--prompt", "p"})
		if err != nil {
			t.Fatalf("parse triage default: %v", err)
		}
		if req.AllowRepro == nil || !*req.AllowRepro {
			t.Fatalf("allow_repro should default true: %+v", req)
		}
	})
	t.Run("missing required repo", func(t *testing.T) {
		if _, err := parseHelperRunArgs("inspect", []string{"--prompt", "p"}); err == nil {
			t.Fatal("missing --repo must fail")
		}
	})
	t.Run("missing required prompt", func(t *testing.T) {
		if _, err := parseHelperRunArgs("inspect", []string{"--repo", "/tmp/repo"}); err == nil {
			t.Fatal("missing --prompt must fail")
		}
	})
	t.Run("unexpected positional", func(t *testing.T) {
		if _, err := parseHelperRunArgs("inspect", []string{"--repo", "/tmp/repo", "--prompt", "p", "extra"}); err == nil {
			t.Fatal("positional argument must fail")
		}
	})
}

// TestBuildHelperListPath 覆盖 list 查询串与非法 kind/limit。
func TestBuildHelperListPath(t *testing.T) {
	path, err := buildHelperListPath("/tmp/repo", "inspect", "G1", 5)
	if err != nil {
		t.Fatalf("build list path: %v", err)
	}
	parsed, err := url.Parse(path)
	if err != nil {
		t.Fatalf("parse list path: %v", err)
	}
	if parsed.Path != "/api/v1/helper/runs" {
		t.Fatalf("unexpected path: %s", parsed.Path)
	}
	query := parsed.Query()
	if query.Get("repo") != "/tmp/repo" || query.Get("kind") != "inspect" || query.Get("group") != "G1" || query.Get("limit") != "5" {
		t.Fatalf("unexpected query: %v", query)
	}
	if _, err := buildHelperListPath("", "bogus", "", 20); err == nil {
		t.Fatal("invalid kind must fail")
	}
	if _, err := buildHelperListPath("", "inspect", "", 0); err == nil {
		t.Fatal("non-positive limit must fail")
	}
}

// TestHelperCommandRejectsBadUsage 覆盖 helper 子命令非法用法不会误触网络。
func TestHelperCommandRejectsBadUsage(t *testing.T) {
	cases := [][]string{
		{"helper"},
		{"helper", "bogus"},
		{"helper", "configure", "--executor", "dsh"},
		{"helper", "show"},
		{"helper", "list", "--kind", "bogus"},
		{"helper", "inspect", "--repo", "/tmp/repo"},
	}
	for _, args := range cases {
		if code := run(args); code == exitOK {
			t.Fatalf("run(%v) should fail, got exitOK", args)
		}
	}
}
