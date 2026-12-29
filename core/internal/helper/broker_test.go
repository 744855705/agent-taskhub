package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// fakeExecutors 是 ExecutorLookup 的测试替身。
type fakeExecutors struct {
	mu      sync.Mutex
	records map[string]model.ExecutorRecord
}

func newFakeExecutors() *fakeExecutors {
	return &fakeExecutors{records: map[string]model.ExecutorRecord{}}
}

func (f *fakeExecutors) put(rec model.ExecutorRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records[rec.ExecutorID] = rec
}

func (f *fakeExecutors) Get(_ context.Context, id string) (*model.ExecutorRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[id]
	if !ok {
		return nil, fmt.Errorf("%w: executor %s", model.ErrNotFound, id)
	}
	copyRec := rec
	copyRec.Models = append([]model.ExecutorModelInfo(nil), rec.Models...)
	return &copyRec, nil
}

func (f *fakeExecutors) List(_ context.Context, onlineOnly bool) ([]model.ExecutorRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]model.ExecutorRecord, 0, len(f.records))
	for _, rec := range f.records {
		if onlineOnly && rec.Status != model.ExecutorStatusOnline {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

// fakeDispatched 记录一次 SSE 定向投递。
type fakeDispatched struct {
	executorID string
	payload    []byte
}

// fakeDispatcher 是 Dispatcher 的测试替身。
type fakeDispatcher struct {
	mu           sync.Mutex
	onRequest    func(executorID string, payload []byte)
	requests     chan fakeDispatched
	cancels      chan fakeDispatched
	requestCount int
	cancelCount  int
}

func newFakeDispatcher() *fakeDispatcher {
	return &fakeDispatcher{
		requests: make(chan fakeDispatched, 32),
		cancels:  make(chan fakeDispatched, 32),
	}
}

func (d *fakeDispatcher) setOnRequest(fn func(executorID string, payload []byte)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onRequest = fn
}

func (d *fakeDispatcher) SendHelperRequest(_ context.Context, executorID string, payload []byte) error {
	cp := append([]byte(nil), payload...)
	d.mu.Lock()
	d.requestCount++
	cb := d.onRequest
	d.mu.Unlock()
	select {
	case d.requests <- fakeDispatched{executorID: executorID, payload: cp}:
	default:
	}
	if cb != nil {
		cb(executorID, cp)
	}
	return nil
}

func (d *fakeDispatcher) SendHelperCancel(_ context.Context, executorID string, payload []byte) error {
	cp := append([]byte(nil), payload...)
	d.mu.Lock()
	d.cancelCount++
	d.mu.Unlock()
	select {
	case d.cancels <- fakeDispatched{executorID: executorID, payload: cp}:
	default:
	}
	return nil
}

// brokerFixture 是集成真实 SQLite 与真实留痕实现的测试夹具。
type brokerFixture struct {
	t            *testing.T
	store        *db.Store
	repo         string
	artifactRoot string
	execs        *fakeExecutors
	disp         *fakeDispatcher
	broker       *Broker
}

func newBrokerFixture(t *testing.T, tweak func(*Options)) *brokerFixture {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "taskhub.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	execs := newFakeExecutors()
	execs.put(model.ExecutorRecord{
		ExecutorID:   "dsh",
		DisplayName:  "DSH",
		Kind:         "dsh",
		Status:       model.ExecutorStatusOnline,
		Capabilities: model.ExecutorCapabilities{Helper: true},
		Models: []model.ExecutorModelInfo{
			{ID: "flash", Provider: "google", DisplayName: "Flash", ReasoningEfforts: []string{"low", "medium"}},
		},
	})
	artifactRoot := t.TempDir()
	disp := newFakeDispatcher()
	opts := Options{
		Store:        store,
		Executors:    execs,
		Dispatcher:   disp,
		Artifacts:    NewArtifactWriterAt(artifactRoot),
		ClaimTimeout: 500 * time.Millisecond,
	}
	if tweak != nil {
		tweak(&opts)
	}
	broker, err := NewBroker(opts)
	if err != nil {
		_ = store.Close()
		t.Fatalf("new broker: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &brokerFixture{
		t:            t,
		store:        store,
		repo:         initHelperTestRepo(t),
		artifactRoot: artifactRoot,
		execs:        execs,
		disp:         disp,
		broker:       broker,
	}
}

func initHelperTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.name", "Helper Test")
	run("config", "user.email", "helper@test.local")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".tasks/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	return dir
}

func configureTestHelperRoute(t *testing.T, fx *brokerFixture) {
	t.Helper()
	route, err := fx.broker.ConfigureRoute(context.Background(), "Arch", model.HelperRoute{
		ExecutorID:      "dsh",
		ModelID:         "flash",
		Provider:        "google",
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatalf("configure route: %v", err)
	}
	if route.ArchitectID != "arch" {
		t.Fatalf("architect id should be normalized, got %q", route.ArchitectID)
	}
}

// installAutoResponder 模拟执行器：认领后回传结果；返回 done 通道用于接收执行器侧错误。
func installAutoResponder(fx *brokerFixture, patch func(runID string, cb *model.HelperCallbackPayload)) <-chan error {
	done := make(chan error, 8)
	fx.disp.setOnRequest(func(executorID string, payload []byte) {
		var req model.HelperRequestPayload
		if err := json.Unmarshal(payload, &req); err != nil {
			done <- fmt.Errorf("decode helper_request: %w", err)
			return
		}
		go func() {
			if _, err := fx.broker.Claim(context.Background(), req.RunID, "inst-1", executorID); err != nil {
				done <- fmt.Errorf("claim: %w", err)
				return
			}
			cb := model.HelperCallbackPayload{
				Status:        model.HelperStatusOk,
				Answer:        "ok",
				Transcript:    []model.HelperTranscriptEvent{},
				AccessedFiles: []model.HelperAccessedFile{},
				Commands:      []model.HelperCommandRecord{},
				RawArtifacts:  []model.HelperRawArtifact{},
			}
			if patch != nil {
				patch(req.RunID, &cb)
			}
			if _, err := fx.broker.Complete(context.Background(), req.RunID, cb); err != nil {
				done <- fmt.Errorf("complete: %w", err)
				return
			}
			done <- nil
		}()
	})
	return done
}

func waitErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	return nil
}

func requireHelperError(t *testing.T, err error, code string) *Error {
	t.Helper()
	var helperErr *Error
	if !errors.As(err, &helperErr) {
		t.Fatalf("expected helper error code %q, got %v", code, err)
	}
	if helperErr.Code != code {
		t.Fatalf("expected helper error code %q, got %q (%s)", code, helperErr.Code, helperErr.Message)
	}
	return helperErr
}

func TestBrokerRunRoundTripWritesAllArtifacts(t *testing.T) {
	fx := newBrokerFixture(t, nil)
	configureTestHelperRoute(t, fx)
	requestCh := make(chan model.HelperRequestPayload, 1)
	done := make(chan error, 1)
	fx.disp.setOnRequest(func(executorID string, payload []byte) {
		var req model.HelperRequestPayload
		if err := json.Unmarshal(payload, &req); err != nil {
			done <- err
			return
		}
		requestCh <- req
		go func() {
			if _, err := fx.broker.Claim(context.Background(), req.RunID, "inst-1", executorID); err != nil {
				done <- err
				return
			}
			_, err := fx.broker.Complete(context.Background(), req.RunID, model.HelperCallbackPayload{
				Status: model.HelperStatusOk,
				Answer: "Found main at main.go:2.",
				Transcript: []model.HelperTranscriptEvent{
					{Seq: 1, Type: "tool_call", ToolName: "read_file", Input: map[string]any{"path": "main.go"}},
				},
				AccessedFiles: []model.HelperAccessedFile{
					{Path: "main.go", Root: "repo", Operation: "read", LineStart: 1, LineEnd: 2, RawID: "raw-001"},
				},
				Commands:     []model.HelperCommandRecord{{Command: "go test ./...", ExitCode: 0, DurationMs: 50}},
				RawArtifacts: []model.HelperRawArtifact{{ID: "raw-001", Kind: "file", Label: "main.go", Content: "package main\nfunc main() {}\n"}},
				Usage:        &model.HelperUsage{InputTokens: 120, OutputTokens: 30},
			})
			done <- err
		}()
	})
	resp, err := fx.broker.Run(context.Background(), "ARCH", model.HelperRunRequest{
		ExecutorID:      "dsh",
		ModelID:         "flash",
		Provider:        "google",
		ReasoningEffort: "low",
		Kind:            model.HelperKindInspect,
		Prompt:          "Find main function",
		RepoPath:        fx.repo,
		FocusPaths:      []string{"main.go"},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := waitErr(t, done, "executor callback"); err != nil {
		t.Fatalf("executor side failed: %v", err)
	}
	if !resp.OK || resp.Status != model.HelperStatusOk {
		t.Fatalf("unexpected response status: %+v", resp)
	}
	if resp.AccessedFilesCount != 1 || len(resp.AccessedFilesSummary) != 1 {
		t.Fatalf("unexpected accessed files: %+v", resp)
	}
	if resp.Snapshot == nil || resp.Snapshot.WorkspaceMutated {
		t.Fatalf("workspace_mutated should be false: %+v", resp.Snapshot)
	}
	if len(resp.CommandsSummary) != 1 || resp.CommandsSummary[0].Command != "go test ./..." || resp.CommandsSummary[0].Output != "" {
		t.Fatalf("unexpected commands summary: %+v", resp.CommandsSummary)
	}
	if resp.Answer != "Found main at main.go:2." || resp.AnswerTruncated {
		t.Fatalf("unexpected answer: %+v", resp)
	}
	if resp.ArtifactRelDir == "" || resp.ResultRelPath != resp.ArtifactRelDir+"/result.md" {
		t.Fatalf("unexpected artifact paths: rel=%q result=%q", resp.ArtifactRelDir, resp.ResultRelPath)
	}
	for _, name := range []string{"request.json", "run.json", "result.md", "accessed_files.json", "commands.json", "transcript.jsonl"} {
		if info, err := os.Stat(filepath.Join(fx.artifactRoot, resp.ArtifactRelDir, name)); err != nil || info.IsDir() {
			t.Fatalf("missing artifact %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(fx.artifactRoot, resp.ArtifactRelDir, "raw", "raw-001.txt")); err != nil {
		t.Fatalf("missing raw artifact: %v", err)
	}
	resultBody, err := os.ReadFile(filepath.Join(fx.artifactRoot, resp.ArtifactRelDir, "result.md"))
	if err != nil || !strings.Contains(string(resultBody), "main.go:2") {
		t.Fatalf("result.md must contain full answer: %q err=%v", resultBody, err)
	}
	// git status 不得被 .tasks/ 污染。
	statusOut, err := exec.Command("git", "-C", fx.repo, "status", "--porcelain").CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v\n%s", err, statusOut)
	}
	if strings.TrimSpace(string(statusOut)) != "" {
		t.Fatalf(".tasks leaked into git status: %q", statusOut)
	}
	// 校验 SSE 载荷与最终 prompt。
	var sse model.HelperRequestPayload
	select {
	case sse = <-requestCh:
	case <-time.After(time.Second):
		t.Fatal("helper_request was not dispatched")
	}
	if sse.Kind != model.HelperKindInspect || sse.ExecMode != model.HelperExecModeReadonly {
		t.Fatalf("bad request payload: %+v", sse)
	}
	if !strings.Contains(sse.Prompt, "[helper_params]") || !strings.Contains(sse.Prompt, "focus_paths") {
		t.Fatalf("kind-specific params missing from final prompt: %s", sse.Prompt)
	}
	if sse.ExecutorID != "dsh" || sse.ArchitectID != "arch" || sse.ModelID != "flash" {
		t.Fatalf("bad routing fields: %+v", sse)
	}
	// 数据库记录与留痕一致。
	runs, err := fx.store.ListHelperRuns(context.Background(), model.HelperRunFilter{Limit: 1})
	if err != nil || len(runs) != 1 {
		t.Fatalf("list runs: %+v err=%v", runs, err)
	}
	rec := runs[0]
	if rec.Status != model.HelperStatusOk || rec.ClaimedBy != "inst-1" || rec.ArtifactRelDir != resp.ArtifactRelDir {
		t.Fatalf("unexpected run record: %+v", rec)
	}
	if rec.AccessedFilesCnt != 1 || rec.CommandsCnt != 1 || rec.InputTokens != 120 || rec.OutputTokens != 30 {
		t.Fatalf("unexpected run counters: %+v", rec)
	}
}

func TestBrokerNotConfiguredReturnsCandidates(t *testing.T) {
	fx := newBrokerFixture(t, nil)
	_, err := fx.broker.Run(context.Background(), "nobody", model.HelperRunRequest{
		Kind: model.HelperKindInspect, Prompt: "x", RepoPath: fx.repo,
	})
	helperErr := requireHelperError(t, err, model.HelperErrNotConfigured)
	if len(helperErr.Candidates) != 1 || helperErr.Candidates[0].ExecutorID != "dsh" {
		t.Fatalf("unexpected candidates: %+v", helperErr.Candidates)
	}
	if len(helperErr.Candidates[0].Models) != 1 || helperErr.Candidates[0].Models[0].ID != "flash" {
		t.Fatalf("candidate models missing: %+v", helperErr.Candidates[0].Models)
	}
}

func TestBrokerRouteAndScopeValidation(t *testing.T) {
	ctx := context.Background()
	fx := newBrokerFixture(t, nil)
	// 路由配置坏样本：离线、不支持 helper、模型/档位不匹配。
	fx.execs.put(model.ExecutorRecord{ExecutorID: "offline", Status: model.ExecutorStatusOffline, Capabilities: model.ExecutorCapabilities{Helper: true}, Models: []model.ExecutorModelInfo{{ID: "flash", ReasoningEfforts: []string{"low"}}}})
	fx.execs.put(model.ExecutorRecord{ExecutorID: "plain", Status: model.ExecutorStatusOnline, Capabilities: model.ExecutorCapabilities{Helper: false}, Models: []model.ExecutorModelInfo{{ID: "flash", ReasoningEfforts: []string{"low"}}}})
	fx.execs.put(model.ExecutorRecord{ExecutorID: "nomodels", Status: model.ExecutorStatusOnline, Capabilities: model.ExecutorCapabilities{Helper: true}})
	if _, err := fx.broker.ConfigureRoute(ctx, "arch", model.HelperRoute{ExecutorID: "plain", ModelID: "flash", ReasoningEffort: "low"}); err == nil {
		t.Fatal("plain executor must be rejected")
	} else {
		requireHelperError(t, err, model.HelperErrCapabilityUnsupported)
	}
	if _, err := fx.broker.ConfigureRoute(ctx, "arch", model.HelperRoute{ExecutorID: "offline", ModelID: "flash", ReasoningEffort: "low"}); err == nil {
		t.Fatal("offline executor must be rejected")
	} else {
		requireHelperError(t, err, model.HelperErrExecutorOffline)
	}
	if _, err := fx.broker.ConfigureRoute(ctx, "arch", model.HelperRoute{ExecutorID: "dsh", ModelID: "flash", ReasoningEffort: "high"}); err == nil {
		t.Fatal("unsupported effort must be rejected")
	} else {
		requireHelperError(t, err, model.HelperErrModelUnavailable)
	}
	if _, err := fx.broker.ConfigureRoute(ctx, "arch", model.HelperRoute{ExecutorID: "dsh", ModelID: "flash", Provider: "other", ReasoningEffort: "low"}); err == nil {
		t.Fatal("provider mismatch must be rejected")
	} else {
		requireHelperError(t, err, model.HelperErrModelUnavailable)
	}
	if _, err := fx.broker.ConfigureRoute(ctx, "arch", model.HelperRoute{ExecutorID: "dsh", ModelID: "missing", ReasoningEffort: "low"}); err == nil {
		t.Fatal("unknown model must be rejected")
	} else {
		requireHelperError(t, err, model.HelperErrModelUnavailable)
	}
	configureTestHelperRoute(t, fx)

	// 运行期每次调用的显式执行器/模型校验坏样本（无默认路由，每次必须显式传入）。
	_, err := fx.broker.Run(ctx, "arch", model.HelperRunRequest{ExecutorID: "offline", ModelID: "flash", ReasoningEffort: "low", Kind: model.HelperKindInspect, Prompt: "x", RepoPath: fx.repo})
	requireHelperError(t, err, model.HelperErrExecutorOffline)

	_, err = fx.broker.Run(ctx, "arch", model.HelperRunRequest{ExecutorID: "plain", ModelID: "flash", ReasoningEffort: "low", Kind: model.HelperKindInspect, Prompt: "x", RepoPath: fx.repo})
	requireHelperError(t, err, model.HelperErrCapabilityUnsupported)

	_, err = fx.broker.Run(ctx, "arch", model.HelperRunRequest{ExecutorID: "nomodels", ModelID: "flash", ReasoningEffort: "low", Kind: model.HelperKindInspect, Prompt: "x", RepoPath: fx.repo})
	requireHelperError(t, err, model.HelperErrModelUnavailable)

	_, err = fx.broker.Run(ctx, "arch", model.HelperRunRequest{ExecutorID: "dsh", ModelID: "flash", ReasoningEffort: "high", Kind: model.HelperKindInspect, Prompt: "x", RepoPath: fx.repo})
	requireHelperError(t, err, model.HelperErrModelUnavailable)

	// 路径校验坏样本。
	for _, req := range []model.HelperRunRequest{
		{ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low", Kind: model.HelperKindInspect, Prompt: "x", RepoPath: "relative/path"},
		{ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low", Kind: model.HelperKindInspect, Prompt: "x", RepoPath: filepath.Join(fx.repo, "does-not-exist")},
		{ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low", Kind: model.HelperKindInspect, Prompt: "x", RepoPath: fx.repo, WorktreePath: "relative-worktree"},
		{ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low", Kind: model.HelperKindInspect, Prompt: "x", RepoPath: fx.repo, WorktreePath: filepath.Join(fx.repo, "missing-worktree")},
	} {
		_, err = fx.broker.Run(ctx, "arch", req)
		requireHelperError(t, err, model.HelperErrInvalidPath)
	}
	_, err = fx.broker.Run(ctx, "arch", model.HelperRunRequest{ExecutorID: "dsh", ModelID: "flash", ReasoningEffort: "low", Kind: model.HelperKindInspect, RepoPath: fx.repo})
	requireHelperError(t, err, model.HelperErrRunner) // 空 prompt
	_, err = fx.broker.Run(ctx, "arch", model.HelperRunRequest{ExecutorID: "dsh", ModelID: "flash", ReasoningEffort: "low", Kind: "bogus", Prompt: "x", RepoPath: fx.repo})
	requireHelperError(t, err, model.HelperErrRunner) // 非法 kind
}

func TestBrokerClaimTimeoutMarksError(t *testing.T) {
	fx := newBrokerFixture(t, func(o *Options) { o.ClaimTimeout = 80 * time.Millisecond })
	started := time.Now()
	_, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
		ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
		Kind: model.HelperKindInspect, Prompt: "nobody claims", RepoPath: fx.repo,
	})
	requireHelperError(t, err, model.HelperErrExecutorUnreachable)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("claim timeout took too long: %s", elapsed)
	}
	runs, err := fx.store.ListHelperRuns(context.Background(), model.HelperRunFilter{Limit: 1})
	if err != nil || len(runs) != 1 {
		t.Fatalf("list runs: %+v err=%v", runs, err)
	}
	if runs[0].Status != model.HelperStatusError || runs[0].ErrorCode != model.HelperErrExecutorUnreachable {
		t.Fatalf("unexpected run state after claim timeout: %+v", runs[0])
	}
	// 认领超时后迟到认领必须被拒绝。
	if _, err := fx.broker.Claim(context.Background(), runs[0].RunID, "late", "dsh"); err == nil {
		t.Fatal("late claim after timeout must fail")
	}
	select {
	case dispatched := <-fx.disp.requests:
		if dispatched.executorID != "dsh" {
			t.Fatalf("helper_request routed to %q", dispatched.executorID)
		}
	case <-time.After(time.Second):
		t.Fatal("helper_request was not dispatched")
	}
}

func TestBrokerConcurrencyBusyAndRelease(t *testing.T) {
	fx := newBrokerFixture(t, func(o *Options) {
		o.MaxConcurrent = 1
		o.ClaimTimeout = 3 * time.Second
	})
	configureTestHelperRoute(t, fx)
	firstRequest := make(chan struct{}, 1)
	fx.disp.setOnRequest(func(string, []byte) {
		select {
		case firstRequest <- struct{}{}:
		default:
		}
	})
	ctxFirst, cancelFirst := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, err := fx.broker.Run(ctxFirst, "arch", model.HelperRunRequest{
			ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
			Kind: model.HelperKindInspect, Prompt: "first", RepoPath: fx.repo,
		})
		firstErr <- err
	}()
	select {
	case <-firstRequest:
	case <-time.After(2 * time.Second):
		t.Fatal("first helper_request was not dispatched")
	}
	_, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
		ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
		Kind: model.HelperKindInspect, Prompt: "second", RepoPath: fx.repo,
	})
	requireHelperError(t, err, model.HelperErrBusy)
	cancelFirst()
	if err := waitErr(t, firstErr, "first run cancellation"); err == nil {
		t.Fatal("cancelled run must return an error")
	} else {
		requireHelperError(t, err, model.HelperErrCancelled)
	}
	// 槽位释放后可继续成功调用。
	done := installAutoResponder(fx, nil)
	resp, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
		ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
		Kind: model.HelperKindInspect, Prompt: "third", RepoPath: fx.repo,
	})
	if err != nil || resp.Status != model.HelperStatusOk {
		t.Fatalf("slot not released: resp=%+v err=%v", resp, err)
	}
	if err := waitErr(t, done, "third callback"); err != nil {
		t.Fatalf("executor side failed: %v", err)
	}
}

func TestBrokerContextCancelDispatchesHelperCancel(t *testing.T) {
	fx := newBrokerFixture(t, func(o *Options) { o.ClaimTimeout = 2 * time.Second })
	configureTestHelperRoute(t, fx)
	claimed := make(chan string, 1)
	fx.disp.setOnRequest(func(executorID string, payload []byte) {
		var req model.HelperRequestPayload
		if err := json.Unmarshal(payload, &req); err != nil {
			return
		}
		go func() {
			if _, err := fx.broker.Claim(context.Background(), req.RunID, "inst-1", executorID); err == nil {
				claimed <- req.RunID
			}
		}()
	})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := fx.broker.Run(ctx, "arch", model.HelperRunRequest{
			ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
			Kind: model.HelperKindTest, Prompt: "run tests", RepoPath: fx.repo,
		})
		errCh <- err
	}()
	var runID string
	select {
	case runID = <-claimed:
	case <-time.After(2 * time.Second):
		t.Fatal("run was not claimed")
	}
	cancel()
	err := waitErr(t, errCh, "cancelled run")
	requireHelperError(t, err, model.HelperErrCancelled)
	select {
	case dispatched := <-fx.disp.cancels:
		if dispatched.executorID != "dsh" {
			t.Fatalf("helper_cancel routed to %q", dispatched.executorID)
		}
		var payload model.HelperCancelPayload
		if err := json.Unmarshal(dispatched.payload, &payload); err != nil {
			t.Fatalf("decode helper_cancel: %v", err)
		}
		if payload.RunID != runID {
			t.Fatalf("helper_cancel run_id=%q want %q", payload.RunID, runID)
		}
	case <-time.After(time.Second):
		t.Fatal("helper_cancel was not dispatched")
	}
	rec, err := fx.store.GetHelperRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if rec.Status != model.HelperStatusCancelled || rec.ErrorCode != model.HelperErrCancelled || rec.ArtifactRelDir == "" {
		t.Fatalf("unexpected cancelled run record: %+v", rec)
	}
	if _, err := os.Stat(filepath.Join(fx.artifactRoot, rec.ArtifactRelDir, "run.json")); err != nil {
		t.Fatalf("failure metadata not persisted: %v", err)
	}
}

func TestBrokerTimeoutDispatchesHelperCancel(t *testing.T) {
	fx := newBrokerFixture(t, func(o *Options) {
		o.ClaimTimeout = 2 * time.Second
		o.Policies = map[string]KindPolicy{
			model.HelperKindInspect: {ExecMode: model.HelperExecModeReadonly, DefaultTimeout: 120 * time.Millisecond, MaxTimeout: 300 * time.Millisecond},
		}
	})
	configureTestHelperRoute(t, fx)
	claimed := make(chan string, 1)
	fx.disp.setOnRequest(func(executorID string, payload []byte) {
		var req model.HelperRequestPayload
		if err := json.Unmarshal(payload, &req); err != nil {
			return
		}
		go func() {
			if _, err := fx.broker.Claim(context.Background(), req.RunID, "inst-1", executorID); err == nil {
				claimed <- req.RunID
			}
		}()
	})
	errCh := make(chan error, 1)
	go func() {
		_, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
			ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
			Kind: model.HelperKindInspect, Prompt: "never completes", RepoPath: fx.repo,
		})
		errCh <- err
	}()
	var runID string
	select {
	case runID = <-claimed:
	case <-time.After(2 * time.Second):
		t.Fatal("run was not claimed")
	}
	err := waitErr(t, errCh, "timed out run")
	requireHelperError(t, err, model.HelperErrTimeout)
	select {
	case dispatched := <-fx.disp.cancels:
		var payload model.HelperCancelPayload
		if err := json.Unmarshal(dispatched.payload, &payload); err != nil || payload.RunID != runID {
			t.Fatalf("unexpected helper_cancel: %+v err=%v", payload, err)
		}
	case <-time.After(time.Second):
		t.Fatal("helper_cancel was not dispatched on timeout")
	}
	rec, err := fx.store.GetHelperRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if rec.Status != model.HelperStatusTimeout || rec.ErrorCode != model.HelperErrTimeout {
		t.Fatalf("unexpected timeout run record: %+v", rec)
	}
}

func TestDefaultHelperPoliciesTimeouts(t *testing.T) {
	for kind, policy := range defaultPolicies() {
		if policy.DefaultTimeout != 30*time.Minute || policy.MaxTimeout != 60*time.Minute {
			t.Fatalf("kind %s default/max timeout = %s/%s, want 30m/60m", kind, policy.DefaultTimeout, policy.MaxTimeout)
		}
	}
}

func TestBrokerWorkspaceMutatedDetection(t *testing.T) {
	t.Run("dirty file marks workspace_mutated", func(t *testing.T) {
		fx := newBrokerFixture(t, nil)
		configureTestHelperRoute(t, fx)
		done := installAutoResponder(fx, func(string, *model.HelperCallbackPayload) {
			_ = os.WriteFile(filepath.Join(fx.repo, "dirty_leftover.txt"), []byte("oops\n"), 0o644)
		})
		resp, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
			ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
			Kind: model.HelperKindTest, Prompt: "run regression", RepoPath: fx.repo,
		})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if err := waitErr(t, done, "callback"); err != nil {
			t.Fatalf("executor side failed: %v", err)
		}
		if resp.Snapshot == nil || !resp.Snapshot.WorkspaceMutated {
			t.Fatalf("workspace_mutated should be true: %+v", resp.Snapshot)
		}
	})
	t.Run(".tasks changes are ignored", func(t *testing.T) {
		fx := newBrokerFixture(t, nil)
		done := installAutoResponder(fx, func(string, *model.HelperCallbackPayload) {
			_ = os.MkdirAll(filepath.Join(fx.repo, ".tasks"), 0o755)
			_ = os.WriteFile(filepath.Join(fx.repo, ".tasks", "note.txt"), []byte("ignored\n"), 0o644)
		})
		resp, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
			ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
			Kind: model.HelperKindInspect, Prompt: "read only", RepoPath: fx.repo,
		})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if err := waitErr(t, done, "callback"); err != nil {
			t.Fatalf("executor side failed: %v", err)
		}
		if resp.Snapshot == nil || resp.Snapshot.WorkspaceMutated {
			t.Fatalf("changes under .tasks must be ignored: %+v", resp.Snapshot)
		}
	})
}

func TestBrokerAnswerTruncationAndSummaryCap(t *testing.T) {
	fx := newBrokerFixture(t, nil)
	configureTestHelperRoute(t, fx)
	fullAnswer := strings.Repeat("中", 5000) // 15000 bytes > 12KB
	accessed := make([]model.HelperAccessedFile, 0, 40)
	for i := 0; i < 40; i++ {
		accessed = append(accessed, model.HelperAccessedFile{Path: fmt.Sprintf("src/file_%02d.go", i), Operation: "read"})
	}
	done := installAutoResponder(fx, func(_ string, cb *model.HelperCallbackPayload) {
		cb.Answer = fullAnswer
		cb.AccessedFiles = accessed
		cb.Commands = []model.HelperCommandRecord{{Command: "go test ./...", ExitCode: 0, DurationMs: 50, Output: "long output"}}
	})
	resp, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
		ExecutorID: "dsh", ModelID: "flash", Provider: "google", ReasoningEffort: "low",
		Kind: model.HelperKindInspect, Prompt: "big answer", RepoPath: fx.repo,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := waitErr(t, done, "callback"); err != nil {
		t.Fatalf("executor side failed: %v", err)
	}
	if !resp.AnswerTruncated {
		t.Fatal("answer_truncated should be true")
	}
	if len(resp.Answer) > maxCompactAnswerBytes || !utf8.ValidString(resp.Answer) {
		t.Fatalf("truncated answer invalid: len=%d valid=%v", len(resp.Answer), utf8.ValidString(resp.Answer))
	}
	if len(resp.AccessedFilesSummary) != maxAccessSummaryEntries {
		t.Fatalf("accessed_files_summary should be capped at %d, got %d", maxAccessSummaryEntries, len(resp.AccessedFilesSummary))
	}
	if resp.AccessedFilesCount != 40 {
		t.Fatalf("accessed_files_count should keep full count, got %d", resp.AccessedFilesCount)
	}
	if len(resp.CommandsSummary) != 1 || resp.CommandsSummary[0].Output != "" {
		t.Fatalf("commands_summary should omit output: %+v", resp.CommandsSummary)
	}
	resultBody, err := os.ReadFile(filepath.Join(fx.artifactRoot, resp.ArtifactRelDir, "result.md"))
	if err != nil {
		t.Fatalf("read result.md: %v", err)
	}
	if string(resultBody) != fullAnswer {
		t.Fatalf("result.md must contain full answer, got %d bytes", len(resultBody))
	}
}

func testArtifactBundle() ArtifactBundle {
	return ArtifactBundle{
		Request: model.HelperRunRequest{Kind: model.HelperKindInspect, Prompt: "p", RepoPath: "/tmp/repo"},
		Run:     model.HelperRunRecord{RunID: "hr_safe", Status: model.HelperStatusOk},
		Callback: model.HelperCallbackPayload{
			Status:        model.HelperStatusOk,
			Transcript:    []model.HelperTranscriptEvent{{Seq: 1, Type: "text"}},
			AccessedFiles: []model.HelperAccessedFile{{Path: "main.go"}},
			Commands:      []model.HelperCommandRecord{{Command: "go test ./...", ExitCode: 0}},
			RawArtifacts:  []model.HelperRawArtifact{{ID: "raw-001", Content: "raw body"}},
		},
		ResultMarkdown: "found main.go:2",
	}
}

func TestArtifactWriterSecurityAndCleanup(t *testing.T) {
	writer := NewArtifactWriter()
	repo := t.TempDir()
	relDir, resultRel, err := writer.WriteRunArtifacts(repo, "hr_safe", testArtifactBundle())
	if err != nil {
		t.Fatalf("write artifacts: %v", err)
	}
	if relDir != "helper/runs/hr_safe" || resultRel != relDir+"/result.md" {
		t.Fatalf("unexpected artifact paths: rel=%q result=%q", relDir, resultRel)
	}
	body, err := writer.ReadArtifact(repo, relDir, "result.md")
	if err != nil || string(body) != "found main.go:2" {
		t.Fatalf("read result.md: %q err=%v", body, err)
	}
	if body, err := writer.ReadArtifact(repo, relDir, "raw/raw-001.txt"); err != nil || string(body) != "raw body" {
		t.Fatalf("read raw artifact: %q err=%v", body, err)
	}

	// 坏样本：路径穿越与绝对路径。
	for _, bad := range []string{"../../main.go", "/etc/passwd", "raw/../../../escape.txt"} {
		if _, err := writer.ReadArtifact(repo, relDir, bad); !errors.Is(err, ErrArtifactPathInvalid) {
			t.Fatalf("path %q must be rejected with ErrArtifactPathInvalid, got %v", bad, err)
		}
	}
	for _, badRelDir := range []string{"../../etc", "helper/runs/../../x", "helper/runs/hr_safe/extra"} {
		if _, err := writer.ReadArtifact(repo, badRelDir, "result.md"); !errors.Is(err, ErrArtifactPathInvalid) {
			t.Fatalf("relDir %q must be rejected with ErrArtifactPathInvalid, got %v", badRelDir, err)
		}
	}
	if _, err := writer.ReadArtifact(repo, relDir, "missing.md"); !errors.Is(err, ErrArtifactNotFound) {
		t.Fatalf("missing artifact must be ErrArtifactNotFound, got %v", err)
	}

	// 坏样本：符号链接逃逸。
	runDir := filepath.Join(repo, "helper", "runs", "hr_safe")
	secret := filepath.Join(repo, "secret.txt")
	if err := os.WriteFile(secret, []byte("top secret"), 0o644); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	if err := os.Symlink(secret, filepath.Join(runDir, "escape.txt")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	if _, err := writer.ReadArtifact(repo, relDir, "escape.txt"); !errors.Is(err, ErrArtifactPathInvalid) {
		t.Fatalf("symlink escape must be ErrArtifactPathInvalid, got %v", err)
	}

	// 坏样本：非法 run_id 与 raw_id。
	if _, _, err := writer.WriteRunArtifacts(repo, "../evil", testArtifactBundle()); !errors.Is(err, ErrArtifactPathInvalid) {
		t.Fatalf("unsafe run_id must be rejected, got %v", err)
	}
	badRaw := testArtifactBundle()
	badRaw.Callback.RawArtifacts = []model.HelperRawArtifact{{ID: "../evil", Content: "x"}}
	if _, _, err := writer.WriteRunArtifacts(repo, "hr_bad_raw", badRaw); !errors.Is(err, ErrArtifactPathInvalid) {
		t.Fatalf("unsafe raw id must be rejected, got %v", err)
	}

	// 坏样本：预置符号链接目录。
	repo2 := t.TempDir()
	outside := t.TempDir()
	runLinkParent := filepath.Join(repo2, "helper", "runs")
	if err := os.MkdirAll(runLinkParent, 0o755); err != nil {
		t.Fatalf("mkdir link parent: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(runLinkParent, "hr_link")); err != nil {
		t.Fatalf("symlink run dir: %v", err)
	}
	if _, _, err := writer.WriteRunArtifacts(repo2, "hr_link", testArtifactBundle()); !errors.Is(err, ErrArtifactPathInvalid) {
		t.Fatalf("symlinked run dir must be rejected, got %v", err)
	}
	// 预置 raw 子目录为符号链接也必须拒绝。
	safeRunDir := filepath.Join(runLinkParent, "hr_symlink_sub")
	if err := os.MkdirAll(safeRunDir, 0o755); err != nil {
		t.Fatalf("mkdir safe run dir: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(safeRunDir, "raw")); err != nil {
		t.Fatalf("symlink raw dir: %v", err)
	}
	if _, _, err := writer.WriteRunArtifacts(repo2, "hr_symlink_sub", testArtifactBundle()); !errors.Is(err, ErrArtifactPathInvalid) {
		t.Fatalf("symlinked raw subdir must be rejected, got %v", err)
	}

	// CleanupOldRuns 仅清理超出保留数的旧目录。
	for _, id := range []string{"hr_old_1", "hr_old_2"} {
		if _, _, err := writer.WriteRunArtifacts(repo, id, testArtifactBundle()); err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
	}
	writer.CleanupOldRuns(repo, 0, 2)
	entries, err := os.ReadDir(filepath.Join(repo, "helper", "runs"))
	if err != nil {
		t.Fatalf("read runs dir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("CleanupOldRuns should keep 2 runs, got %d", len(entries))
	}
}

// TestBrokerAutomaticallyCleansOldArtifacts 覆盖 persistFailure 成功写留痕后
// 自动调用 CleanupOldRuns，使超出 maxKeep 的旧 hr_* 目录被真实清理。
func TestBrokerAutomaticallyCleansOldArtifacts(t *testing.T) {
	fx := newBrokerFixture(t, func(o *Options) {
		o.ClaimTimeout = 30 * time.Millisecond
		o.ArtifactMaxKeep = 2
		o.ArtifactRetentionDays = 30
	})
	configureTestHelperRoute(t, fx)

	runsRoot := filepath.Join(fx.artifactRoot, "helper", "runs")
	keepDir := filepath.Join(runsRoot, "hr_keep_recent")
	dropDir := filepath.Join(runsRoot, "hr_drop_oldest")
	for _, dir := range []string{keepDir, dropDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	now := time.Now()
	if err := os.Chtimes(dropDir, now.Add(-3*time.Hour), now.Add(-3*time.Hour)); err != nil {
		t.Fatalf("chtimes drop: %v", err)
	}
	if err := os.Chtimes(keepDir, now.Add(-1*time.Hour), now.Add(-1*time.Hour)); err != nil {
		t.Fatalf("chtimes keep: %v", err)
	}

	if _, err := fx.broker.Run(context.Background(), "ARCH", model.HelperRunRequest{
		ExecutorID:      "dsh",
		ModelID:         "flash",
		Provider:        "google",
		ReasoningEffort: "low",
		Kind:            model.HelperKindInspect,
		Prompt:          "cleanup test",
		RepoPath:        fx.repo,
	}); err == nil {
		t.Fatal("run should fail when the executor never claims")
	}

	entries, err := os.ReadDir(runsRoot)
	if err != nil {
		t.Fatalf("read runs dir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("auto cleanup should keep 2 runs (new + recent old), got %d: %v", len(entries), entries)
	}
	for _, entry := range entries {
		if entry.Name() == "hr_drop_oldest" {
			t.Fatal("oldest artifact directory should have been cleaned automatically")
		}
	}
	if _, err := os.Stat(keepDir); err != nil {
		t.Fatalf("recent old artifact dir should be kept: %v", err)
	}
}
