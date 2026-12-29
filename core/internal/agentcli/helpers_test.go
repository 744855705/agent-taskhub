package agentcli_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

func unmarshalJSON(data string, target any) error {
	return json.Unmarshal([]byte(data), target)
}

// isolateGitEnv gives every test a deterministic git identity and config so
// results never depend on the developer's global git setup.
func isolateGitEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	config := filepath.Join(home, "gitconfig")
	writeTestFile(t, config, `[user]
	name = TaskHub Test
	email = test@example.com
[init]
	defaultBranch = main
[commit]
	gpgsign = false
[protocol "file"]
	allow = always
`, 0o600)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_AUTHOR_NAME", "TaskHub Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "TaskHub Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("TASKHUB_AGENT_STATE_DIR", "")
}

func writeTestFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func runGitAllowFail(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, _ := cmd.CombinedOutput()
	return strings.TrimSpace(string(out))
}

func runBinary(t *testing.T, path string, args ...string) string {
	t.Helper()
	cmd := exec.Command(path, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run %s %s: %v\n%s", path, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func newTestStore(t *testing.T) *agentcli.Store {
	t.Helper()
	store, err := agentcli.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store
}

func writeFakeBinary(t *testing.T, path, version string) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"version\" ] || [ \"$1\" = \"--version\" ]; then\n" +
		"  echo \"taskhub-agent " + version + "\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake binary %s: %v", path, err)
	}
}

type fileSnapshot struct {
	Mode os.FileMode
	Hash string
}

func snapshotDir(t *testing.T, root string) map[string]fileSnapshot {
	t.Helper()
	out := map[string]fileSnapshot{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[rel] = fileSnapshot{Mode: info.Mode().Perm(), Hash: hex.EncodeToString(sum[:])}
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return out
}

func assertSnapshotsEqual(t *testing.T, label string, before, after map[string]fileSnapshot) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s: snapshot entry count changed: %d -> %d", label, len(before), len(after))
	}
	for path, want := range before {
		got, ok := after[path]
		if !ok {
			t.Errorf("%s: file %s disappeared", label, path)
			continue
		}
		if got != want {
			t.Errorf("%s: file %s changed: %+v -> %+v", label, path, want, got)
		}
	}
}

func treeContains(t *testing.T, root, needle string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || found {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		if strings.Contains(string(data), needle) {
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return found
}

type repoSnapshot struct {
	Remotes     string
	LocalConfig string
	Hooks       string
	Gitignore   string
}

func hashHooksDir(t *testing.T, hooksDir string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(hooksDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		rel, err := filepath.Rel(hooksDir, path)
		if err != nil {
			return err
		}
		lines = append(lines, rel+":"+hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatalf("walk hooks %s: %v", hooksDir, err)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func takeRepoSnapshot(t *testing.T, repo string) repoSnapshot {
	t.Helper()
	gitDir := filepath.Join(repo, ".git")
	ignore := "<missing>"
	if data, err := os.ReadFile(filepath.Join(repo, ".gitignore")); err == nil {
		ignore = string(data)
	} else if !os.IsNotExist(err) {
		t.Fatalf("read .gitignore: %v", err)
	}
	return repoSnapshot{
		Remotes:     runGit(t, repo, "remote", "-v"),
		LocalConfig: runGit(t, repo, "config", "--local", "--list"),
		Hooks:       hashHooksDir(t, filepath.Join(gitDir, "hooks")),
		Gitignore:   ignore,
	}
}

func assertRepoUnchanged(t *testing.T, label string, before, after repoSnapshot) {
	t.Helper()
	if before.Remotes != after.Remotes {
		t.Errorf("%s: git remote -v changed:\nbefore:\n%s\nafter:\n%s", label, before.Remotes, after.Remotes)
	}
	if before.LocalConfig != after.LocalConfig {
		t.Errorf("%s: git config --local --list changed:\nbefore:\n%s\nafter:\n%s", label, before.LocalConfig, after.LocalConfig)
	}
	if before.Hooks != after.Hooks {
		t.Errorf("%s: .git/hooks changed:\nbefore:\n%s\nafter:\n%s", label, before.Hooks, after.Hooks)
	}
	if before.Gitignore != after.Gitignore {
		t.Errorf("%s: .gitignore changed:\nbefore:\n%q\nafter:\n%q", label, before.Gitignore, after.Gitignore)
	}
}
