package mgit

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSmartHTTPPushFetchAndPreReceive exercises the whole Smart HTTP path with
// a real `git http-backend`, a real temporary bare repository and real git
// push/fetch clients. The generated pre-receive hook delegates to
// TestPreReceiveHelper (this same test binary) so the ACL code path is the
// production ValidateRefUpdate code.
func TestSmartHTTPPushFetchAndPreReceive(t *testing.T) {
	requireGit(t)
	setupGitIsolation(t)

	store := newTestStore(t)
	server := httptest.NewServer(NewHTTPHandler(store, smartAuth))
	defer server.Close()

	work := t.TempDir()
	initWorkRepo(t, work)
	c1 := strings.TrimSpace(gitOK(t, work, "rev-parse", "HEAD"))

	// 1. Push a task branch via Smart HTTP: the bare repo is lazily created.
	gitOK(t, work, "push", basicURL(server.URL, "exec-t1", "tok", repoID),
		"refs/heads/main:refs/heads/taskhub/G1/task/T1")
	if tip := storeBranchTip(t, store, repoID, "refs/heads/taskhub/G1/task/T1"); tip != c1 {
		t.Fatalf("task branch tip = %q, want %q", tip, c1)
	}

	// 2. Fetch the pushed branch through Smart HTTP (git-upload-pack).
	fetchDir := t.TempDir()
	gitOK(t, fetchDir, "init", "-b", "main")
	gitOK(t, fetchDir, "fetch", basicURL(server.URL, "reader", "tok", repoID),
		"refs/heads/taskhub/G1/task/T1")
	if fetched := strings.TrimSpace(gitOK(t, fetchDir, "rev-parse", "FETCH_HEAD")); fetched != c1 {
		t.Fatalf("fetched commit = %q, want %q", fetched, c1)
	}

	// 3. Base ref push without a merge grant must be rejected by the real
	// server-side pre-receive hook.
	out, err := runGit(t, work, "push", basicURL(server.URL, "exec-t1", "tok", repoID),
		"refs/heads/main:refs/heads/taskhub/G1/base")
	if err == nil {
		t.Fatalf("base push without merge grant unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "merge grant") {
		t.Fatalf("expected pre-receive rejection mentioning merge grant, got:\n%s", out)
	}

	// 4. Base ref push with a valid merge grant is allowed.
	gitOK(t, work, "push", basicURL(server.URL, "merger", "tok", repoID),
		"refs/heads/main:refs/heads/taskhub/G1/base")
	if tip := storeBranchTip(t, store, repoID, "refs/heads/taskhub/G1/base"); tip != c1 {
		t.Fatalf("base tip = %q, want %q", tip, c1)
	}

	// 5. Fast-forward advancement of base is allowed with the grant.
	c2 := commitFile(t, work, "second.txt", "second\n", "second commit")
	gitOK(t, work, "push", basicURL(server.URL, "merger", "tok", repoID),
		"refs/heads/main:refs/heads/taskhub/G1/base")
	if tip := storeBranchTip(t, store, repoID, "refs/heads/taskhub/G1/base"); tip != c2 {
		t.Fatalf("base tip after fast-forward = %q, want %q", tip, c2)
	}

	// 6. Force-pushing base backwards is rejected even with a merge grant.
	out, err = runGit(t, work, "push", "--force", basicURL(server.URL, "merger", "tok", repoID),
		c1+":refs/heads/taskhub/G1/base")
	if err == nil {
		t.Fatalf("force-push of base unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "non-fast-forward") {
		t.Fatalf("expected non-fast-forward rejection, got:\n%s", out)
	}
	if tip := storeBranchTip(t, store, repoID, "refs/heads/taskhub/G1/base"); tip != c2 {
		t.Fatalf("base tip changed after rejected force-push: %q", tip)
	}

	// 7. Another executor cannot write somebody else's task branch.
	out, err = runGit(t, work, "push", basicURL(server.URL, "exec-t2", "tok", repoID),
		"refs/heads/main:refs/heads/taskhub/G1/task/T1")
	if err == nil {
		t.Fatalf("cross-task push unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "binding mismatch") {
		t.Fatalf("expected binding mismatch rejection, got:\n%s", out)
	}

	// 8. The bound executor can fast-forward its own task branch.
	gitOK(t, work, "push", basicURL(server.URL, "exec-t1", "tok", repoID),
		"refs/heads/main:refs/heads/taskhub/G1/task/T1")
	if tip := storeBranchTip(t, store, repoID, "refs/heads/taskhub/G1/task/T1"); tip != c2 {
		t.Fatalf("task branch tip after update = %q, want %q", tip, c2)
	}

	// 9. Non-executor role and branch deletion via push are rejected.
	out, err = runGit(t, work, "push", basicURL(server.URL, "architect", "tok", repoID),
		"refs/heads/main:refs/heads/taskhub/G1/task/T2")
	if err == nil {
		t.Fatalf("architect push unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "role is not allowed") {
		t.Fatalf("expected role rejection, got:\n%s", out)
	}
	out, err = runGit(t, work, "push", basicURL(server.URL, "exec-t1", "tok", repoID),
		":refs/heads/taskhub/G1/task/T1")
	if err == nil {
		t.Fatalf("task branch deletion via push unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "deletion") {
		t.Fatalf("expected deletion rejection, got:\n%s", out)
	}
}

// TestPreReceiveHelper is not an ordinary assertion test: when the generated
// pre-receive hook invokes this test binary (MGIT_TEST_HOOK=1), it reads the
// ref update lines from stdin and exits with the hook's status.
func TestPreReceiveHelper(t *testing.T) {
	if os.Getenv("MGIT_TEST_HOOK") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	grantValid := strings.EqualFold(os.Getenv("TASKHUB_GIT_MERGE_GRANT_VALID"), "true")
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 3 {
			fmt.Fprintf(os.Stderr, "taskhub pre-receive: malformed update line %q\n", scanner.Text())
			os.Exit(1)
		}
		in := RefUpdateInput{
			Ref:             fields[2],
			OldSHA:          fields[0],
			NewSHA:          fields[1],
			GroupID:         os.Getenv(EnvGroupID),
			TaskID:          os.Getenv(EnvTaskID),
			Role:            os.Getenv(EnvRole),
			MergeGrantValid: grantValid,
			MergeGrantGroup: os.Getenv("TASKHUB_GIT_MERGE_GRANT_GROUP"),
			MergeGrantRef:   os.Getenv("TASKHUB_GIT_MERGE_GRANT_REF"),
		}
		if _, ok := ParseBaseRef(in.Ref); ok && !IsZeroSHA(in.OldSHA) && !IsZeroSHA(in.NewSHA) {
			check := exec.Command("git", "merge-base", "--is-ancestor", in.OldSHA, in.NewSHA)
			if gitDir := os.Getenv("GIT_DIR"); gitDir != "" {
				check.Dir = gitDir
			}
			if err := check.Run(); err != nil {
				in.NonFastForward = true
			}
		}
		if err := ValidateRefUpdate(in); err != nil {
			fmt.Fprintf(os.Stderr, "taskhub pre-receive: %v\n", err)
			os.Exit(1)
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "taskhub pre-receive: read stdin: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestHTTPHandlerAuthStatusAndTraversal(t *testing.T) {
	store := newTestStore(t)
	if _, err := store.EnsureRepo(context.Background(), "good"); err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}

	mode := "unauthorized"
	var authCalls int
	handler := NewHTTPHandler(store, func(r *http.Request, rid string) (*AuthIdentity, error) {
		authCalls++
		switch mode {
		case "unauthorized":
			return nil, ErrUnauthorized
		case "forbidden":
			return nil, fmt.Errorf("wrapped: %w", ErrForbidden)
		default:
			return nil, nil
		}
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	check := func(name, target string, want int, wantAuthCalls int) {
		t.Helper()
		authCalls = 0
		resp, err := http.Get(server.URL + target)
		if err != nil {
			t.Fatalf("%s: GET failed: %v", name, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: status = %d, want %d", name, resp.StatusCode, want)
		}
		if wantAuthCalls >= 0 && authCalls != wantAuthCalls {
			t.Fatalf("%s: auth calls = %d, want %d", name, authCalls, wantAuthCalls)
		}
	}

	mode = "unauthorized"
	check("unauthenticated", "/git/good.git/info/refs?service=git-upload-pack", http.StatusUnauthorized, 1)
	mode = "forbidden"
	check("forbidden", "/git/good.git/info/refs?service=git-upload-pack", http.StatusForbidden, 1)
	mode = "allow"
	check("missing repo", "/git/missing.git/info/refs?service=git-upload-pack", http.StatusNotFound, 1)
	check("missing git suffix", "/git/good/info/refs?service=git-upload-pack", http.StatusNotFound, 0)
	check("stripped prefix", "/good.git/info/refs?service=git-upload-pack", http.StatusOK, 1)

	// Path traversal attempts are rejected before authentication.
	for _, path := range []string{
		"/git/..%2fevil.git/info/refs",
		"/git/%2e%2e/evil.git/info/refs",
		"/git/good.git/info/refs/../x",
		"/git/good.git/%2e%2e/evil/info/refs",
		"/git/good.git/..%5cevil/info/refs",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		authCalls = 0
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("traversal %q: status = %d, want 404", path, rec.Code)
		}
		if authCalls != 0 {
			t.Errorf("traversal %q: auth callback should not run, got %d calls", path, authCalls)
		}
	}
}

const (
	repoID    = "project-1"
	testGroup = "G1"
	testTask  = "T1"
)

// smartAuth authenticates the test git clients by Basic username. Password is
// always "tok" so credentials are easy to reason about in push URLs.
func smartAuth(r *http.Request, rid string) (*AuthIdentity, error) {
	if rid != repoID {
		return nil, ErrForbidden
	}
	user, pass, ok := r.BasicAuth()
	if !ok || pass != "tok" {
		return nil, ErrUnauthorized
	}
	ident := &AuthIdentity{
		Env: map[string]string{
			"MGIT_TEST_HOOK":                "1",
			"TASKHUB_GIT_MERGE_GRANT_VALID": "false",
		},
	}
	switch user {
	case "exec-t1":
		ident.NodeID = "node-1"
		ident.Role = "executor"
		ident.GroupID = testGroup
		ident.TaskID = testTask
	case "exec-t2":
		ident.NodeID = "node-2"
		ident.Role = "executor"
		ident.GroupID = testGroup
		ident.TaskID = "T2"
	case "merger":
		ident.NodeID = "node-1"
		ident.Role = "executor"
		ident.GroupID = testGroup
		ident.Env["TASKHUB_GIT_MERGE_GRANT_VALID"] = "true"
		ident.Env["TASKHUB_GIT_MERGE_GRANT_REF"] = "refs/heads/taskhub/G1/base"
	case "architect":
		ident.NodeID = "arch"
		ident.Role = "architect"
	case "reader":
		ident.NodeID = "reader"
		ident.Role = "executor"
	default:
		return nil, ErrUnauthorized
	}
	return ident, nil
}

func basicURL(serverURL, user, pass, rid string) string {
	withAuth := strings.Replace(serverURL, "http://", fmt.Sprintf("http://%s:%s@", user, pass), 1)
	return withAuth + "/git/" + rid + ".git"
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("a real git binary is required for mgit tests: %v", err)
	}
}

func setupGitIsolation(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty-gitconfig"))
	t.Setenv("GIT_AUTHOR_NAME", "TaskHub Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@taskhub.local")
	t.Setenv("GIT_COMMITTER_NAME", "TaskHub Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@taskhub.local")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(filepath.Join(t.TempDir(), "repos"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.SetHookCommand(os.Args[0], "-test.run=^TestPreReceiveHelper$"); err != nil {
		t.Fatalf("SetHookCommand: %v", err)
	}
	return store
}

func runGit(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func gitOK(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(t, dir, args...)
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

func initWorkRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	gitOK(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	gitOK(t, dir, "add", "README.md")
	gitOK(t, dir, "commit", "-m", "initial commit")
}

func commitFile(t *testing.T, dir, name, content, message string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	gitOK(t, dir, "add", name)
	gitOK(t, dir, "commit", "-m", message)
	return strings.TrimSpace(gitOK(t, dir, "rev-parse", "HEAD"))
}

func storeBranchTip(t *testing.T, store *Store, rid, ref string) string {
	t.Helper()
	tip, err := store.ResolveRef(context.Background(), rid, ref)
	if err != nil {
		t.Fatalf("ResolveRef(%s): %v", ref, err)
	}
	return tip
}
