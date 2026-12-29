package gitwt_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/gitwt"
)

func TestLoadRepoConfigYAMLSubset(t *testing.T) {
	dir := t.TempDir()
	content := `# repository config
isolation_mode: worktree
worktree:
  copy_files:
    - .env.local
    - config/local.json
  symlink_paths: ["node_modules", 'vendor']
  post_create_cmd: "echo 'hi' && true" # inline comment
  post_create_timeout_sec: 60 # seconds
  init_submodules: true
guardrails:
  protected_paths:
  - .tasks/**
  - "verify_*.py"
`
	writeFile(t, filepath.Join(dir, ".taskhub.yml"), content)

	cfg, err := gitwt.LoadRepoConfig(dir)
	requireNoError(t, err)
	if cfg.IsolationMode != "worktree" {
		t.Fatalf("isolation_mode = %q, want worktree", cfg.IsolationMode)
	}
	if !slices.Equal(cfg.Worktree.CopyFiles, []string{".env.local", "config/local.json"}) {
		t.Fatalf("copy_files = %v", cfg.Worktree.CopyFiles)
	}
	if !slices.Equal(cfg.Worktree.SymlinkPaths, []string{"node_modules", "vendor"}) {
		t.Fatalf("symlink_paths = %v", cfg.Worktree.SymlinkPaths)
	}
	if cfg.Worktree.PostCreateCmd != "echo 'hi' && true" {
		t.Fatalf("post_create_cmd = %q", cfg.Worktree.PostCreateCmd)
	}
	if cfg.Worktree.PostCreateTimeoutSec != 60 {
		t.Fatalf("post_create_timeout_sec = %d, want 60", cfg.Worktree.PostCreateTimeoutSec)
	}
	if !cfg.Worktree.InitSubmodules {
		t.Fatal("init_submodules = false, want true")
	}
	if !slices.Equal(cfg.Guardrails.ProtectedPaths, []string{".tasks/**", "verify_*.py"}) {
		t.Fatalf("protected_paths = %v", cfg.Guardrails.ProtectedPaths)
	}
}

func TestLoadRepoConfigDiscoveryOrderAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg, err := gitwt.LoadRepoConfig(dir)
	requireNoError(t, err)
	if cfg.Worktree.PostCreateTimeoutSec != 120 {
		t.Fatalf("default timeout = %d, want 120", cfg.Worktree.PostCreateTimeoutSec)
	}
	if len(cfg.Worktree.CopyFiles) != 0 || len(cfg.Guardrails.ProtectedPaths) != 0 {
		t.Fatalf("default config should be empty: %+v", cfg)
	}

	writeFile(t, filepath.Join(dir, ".taskhub.json"), `{"isolation_mode":"none","worktree":{"copy_files":[".env"],"post_create_timeout_sec":30},"guardrails":{"protected_paths":["a.txt"]}}`)
	cfg, err = gitwt.LoadRepoConfig(dir)
	requireNoError(t, err)
	if cfg.IsolationMode != "none" || cfg.Worktree.PostCreateTimeoutSec != 30 || !slices.Equal(cfg.Worktree.CopyFiles, []string{".env"}) {
		t.Fatalf("json config = %+v", cfg)
	}

	writeFile(t, filepath.Join(dir, ".taskhub.yaml"), "isolation_mode: worktree\n")
	cfg, err = gitwt.LoadRepoConfig(dir)
	requireNoError(t, err)
	if cfg.IsolationMode != "worktree" {
		t.Fatalf("yaml config isolation_mode = %q, want worktree", cfg.IsolationMode)
	}
	if cfg.Worktree.PostCreateTimeoutSec != 120 {
		t.Fatalf("yaml default timeout = %d, want 120", cfg.Worktree.PostCreateTimeoutSec)
	}

	writeFile(t, filepath.Join(dir, ".taskhub.yml"), "isolation_mode: none\n")
	cfg, err = gitwt.LoadRepoConfig(dir)
	requireNoError(t, err)
	if cfg.IsolationMode != "none" {
		t.Fatalf(".taskhub.yml must win over .taskhub.yaml, got %q", cfg.IsolationMode)
	}
}

func TestLoadRepoConfigRejectsMalformedValues(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "bad int", content: "worktree:\n  post_create_timeout_sec: nope\n"},
		{name: "bad bool", content: "worktree:\n  init_submodules: maybe\n"},
		{name: "unterminated list", content: "worktree:\n  copy_files: [\".env\", \"a\"\n"},
		{name: "unterminated quote", content: "worktree:\n  copy_files:\n    - \"broken\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, ".taskhub.yml"), tc.content)
			if _, err := gitwt.LoadRepoConfig(dir); err == nil {
				t.Fatalf("malformed config must fail: %q", tc.content)
			}
		})
	}
}

func TestIsGitRepository(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	if !gitwt.IsGitRepository(ctx, repo) {
		t.Fatal("git repo must be detected")
	}
	subdir := filepath.Join(repo, "sub")
	requireNoError(t, os.MkdirAll(subdir, 0o755))
	if !gitwt.IsGitRepository(ctx, subdir) {
		t.Fatal("subdirectory of a git repo must be detected")
	}
	plain := t.TempDir()
	if gitwt.IsGitRepository(ctx, plain) {
		t.Fatal("plain directory must not be detected as a git repo")
	}
	if gitwt.IsGitRepository(ctx, filepath.Join(plain, "missing")) {
		t.Fatal("missing directory must not be detected as a git repo")
	}
	if gitwt.IsGitRepository(ctx, "") {
		t.Fatal("empty path must not be detected as a git repo")
	}
}
