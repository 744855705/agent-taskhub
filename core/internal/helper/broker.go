// Package helper 实现 Helper 打杂能力的中心 Broker：路由校验、认领抢占、SSE 转发/取消、
// 前后 git status 防污染检测与统一全量留痕落盘。
//
// 该包通过 Store / Dispatcher / GitSnapshotter / ArtifactWriter 接口分层，
// 便于 server 层注入真实依赖、测试层注入替身。
package helper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	defaultClaimTimeout     = 5 * time.Second
	defaultHelperTimeout    = 30 * time.Minute
	maxHelperTimeout        = 60 * time.Minute
	defaultMaxConcurrent    = 3
	maxCompactAnswerBytes   = 12 * 1024
	maxAccessSummaryEntries = 30
	promptExcerptBytes      = 512
	envClaimTimeoutMS       = "TASKHUB_HELPER_CLAIM_TIMEOUT_MS"
	envMaxConcurrency       = "TASKHUB_HELPER_MAX_CONCURRENCY"
	dispatchTimeout         = 3 * time.Second
	failurePersistTimeout   = 5 * time.Second

	defaultArtifactRetentionDays = 30
	defaultArtifactMaxKeep       = 200
)

// Store 是 Helper 路由与运行记录的持久层接口，由 *db.Store 适配。
type Store interface {
	UpsertHelperRoute(ctx context.Context, route model.HelperRoute) (*model.HelperRoute, error)
	GetHelperRoute(ctx context.Context, architectID string) (*model.HelperRoute, error)
	ListHelperRoutes(ctx context.Context) ([]model.HelperRoute, error)
	CreateHelperRun(ctx context.Context, rec model.HelperRunRecord) (*model.HelperRunRecord, error)
	ClaimHelperRun(ctx context.Context, runID, instanceID, executorID string) (*model.HelperRunRecord, error)
	UpdateHelperRunResult(ctx context.Context, rec model.HelperRunRecord) (*model.HelperRunRecord, error)
	GetHelperRun(ctx context.Context, runID string) (*model.HelperRunRecord, error)
	ListHelperRuns(ctx context.Context, filter model.HelperRunFilter) ([]model.HelperRunRecord, error)
}

// ExecutorLookup 是 Broker 读取执行器在线状态与能力声明所需的最小接口。
type ExecutorLookup interface {
	Get(ctx context.Context, executorID string) (*model.ExecutorRecord, error)
	List(ctx context.Context, onlineOnly bool) ([]model.ExecutorRecord, error)
}

// Dispatcher 负责把 helper_request / helper_cancel 定向推送给目标执行器。
type Dispatcher interface {
	SendHelperRequest(ctx context.Context, executorID string, payload []byte) error
	SendHelperCancel(ctx context.Context, executorID string, payload []byte) error
}

// Candidate 描述未配置路由时可供架构师选择的在线 Helper 执行器与模型。
type Candidate struct {
	ExecutorID string                    `json:"executor_id"`
	Models     []model.ExecutorModelInfo `json:"models"`
}

// Error 是带规范错误码的结构化失败；HTTP 层据此映射状态码与错误信封。
type Error struct {
	Code       string
	Message    string
	Candidates []Candidate
}

// Error 实现 error 接口。
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// HTTPStatus 把规范错误码映射成 HTTP 状态码。
func (e *Error) HTTPStatus() int {
	if e == nil {
		return 500
	}
	switch e.Code {
	case model.HelperErrNotConfigured, model.HelperErrInvalidPath:
		return 400
	case model.HelperErrCapabilityUnsupported, model.HelperErrModelUnavailable:
		return 409
	case model.HelperErrExecutorOffline:
		return 503
	case model.HelperErrExecutorUnreachable, model.HelperErrTimeout:
		return 504
	case model.HelperErrBusy:
		return 429
	case model.HelperErrCancelled:
		return 408
	case model.HelperErrArtifactWriteFailed:
		return 500
	case model.HelperErrRunner:
		return 502
	}
	return 500
}

// NewError 构造结构化 Helper 错误。
func NewError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// KindPolicy 描述一种 Helper 调用类型的执行模式与超时边界。
type KindPolicy struct {
	ExecMode       string
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
}

// Options 是构造 Broker 所需的全部依赖与可调参数。
type Options struct {
	Store         Store
	Executors     ExecutorLookup
	Dispatcher    Dispatcher
	Snapshots     GitSnapshotter
	Artifacts     ArtifactWriter
	ClaimTimeout  time.Duration
	MaxConcurrent int
	Policies      map[string]KindPolicy

	// ArtifactRetentionDays / ArtifactMaxKeep 控制留痕自动清理（默认 30 天 / 200 份）。
	ArtifactRetentionDays int
	ArtifactMaxKeep       int
}

// Broker 持有 Helper 调用的进程内协调状态（等待认领、等待完成、并发槽位）。
type Broker struct {
	store         Store
	executors     ExecutorLookup
	dispatcher    Dispatcher
	snapshots     GitSnapshotter
	artifacts     ArtifactWriter
	claimTimeout  time.Duration
	maxConcurrent int
	policies      map[string]KindPolicy

	artifactRetentionDays int
	artifactMaxKeep       int

	mu      sync.Mutex
	waiters map[string]*runWaiter
	active  map[string]int
}

// runWaiter 是一次运行的内存等待句柄；所有字段都在 Broker.mu 保护下读写。
type runWaiter struct {
	claimed     chan struct{}
	done        chan *model.HelperCallbackPayload
	claimedFlag bool
	completed   bool
	expired     bool
}

// defaultPolicies 是各 kind 的默认执行模式与超时（统一默认 1800s（30 分钟）、上限 3600s（60 分钟），避免误杀长耗时核查与测试任务）。
func defaultPolicies() map[string]KindPolicy {
	return map[string]KindPolicy{
		model.HelperKindInspect: {ExecMode: model.HelperExecModeReadonly, DefaultTimeout: defaultHelperTimeout, MaxTimeout: maxHelperTimeout},
		model.HelperKindReview:  {ExecMode: model.HelperExecModeReadonly, DefaultTimeout: defaultHelperTimeout, MaxTimeout: maxHelperTimeout},
		model.HelperKindTest:    {ExecMode: model.HelperExecModeTest, DefaultTimeout: defaultHelperTimeout, MaxTimeout: maxHelperTimeout},
		model.HelperKindTriage:  {ExecMode: model.HelperExecModeTest, DefaultTimeout: defaultHelperTimeout, MaxTimeout: maxHelperTimeout},
	}
}

// NewBroker 组装默认 Broker；ClaimTimeout / MaxConcurrent 支持环境变量覆盖。
func NewBroker(opts Options) (*Broker, error) {
	if opts.Store == nil {
		return nil, errors.New("helper: store is required")
	}
	if opts.Executors == nil {
		return nil, errors.New("helper: executor lookup is required")
	}
	if opts.Dispatcher == nil {
		return nil, errors.New("helper: dispatcher is required")
	}
	if opts.Snapshots == nil {
		opts.Snapshots = NewGitSnapshotter()
	}
	if opts.Artifacts == nil {
		opts.Artifacts = NewArtifactWriter()
	}
	claimTimeout := opts.ClaimTimeout
	if claimTimeout <= 0 {
		claimTimeout = envDurationMS(envClaimTimeoutMS, defaultClaimTimeout)
	}
	maxConcurrent := opts.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = envInt(envMaxConcurrency, defaultMaxConcurrent)
	}
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrent
	}
	artifactRetentionDays := opts.ArtifactRetentionDays
	if artifactRetentionDays <= 0 {
		artifactRetentionDays = defaultArtifactRetentionDays
	}
	artifactMaxKeep := opts.ArtifactMaxKeep
	if artifactMaxKeep <= 0 {
		artifactMaxKeep = defaultArtifactMaxKeep
	}
	policies := defaultPolicies()
	for kind, policy := range opts.Policies {
		if strings.TrimSpace(policy.ExecMode) == "" {
			policy.ExecMode = policies[kind].ExecMode
		}
		if policy.DefaultTimeout <= 0 {
			policy.DefaultTimeout = policies[kind].DefaultTimeout
		}
		if policy.MaxTimeout <= 0 {
			policy.MaxTimeout = policies[kind].MaxTimeout
		}
		policies[kind] = policy
	}
	return &Broker{
		store:         opts.Store,
		executors:     opts.Executors,
		dispatcher:    opts.Dispatcher,
		snapshots:     opts.Snapshots,
		artifacts:     opts.Artifacts,
		claimTimeout:  claimTimeout,
		maxConcurrent: maxConcurrent,
		policies:      policies,

		artifactRetentionDays: artifactRetentionDays,
		artifactMaxKeep:       artifactMaxKeep,
		waiters:               make(map[string]*runWaiter),
		active:                make(map[string]int),
	}, nil
}

// NormalizeArchitectID 规范化架构师身份：去空白转小写，空则落到 default。
func NormalizeArchitectID(raw string) string {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if normalized == "" {
		return "default"
	}
	return normalized
}

// GetRoute 读取指定架构师的 Helper 路由。
func (b *Broker) GetRoute(ctx context.Context, architectID string) (*model.HelperRoute, error) {
	if b == nil || b.store == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	return b.store.GetHelperRoute(ctx, NormalizeArchitectID(architectID))
}

// ListRoutes 列出全部架构师的 Helper 路由。
func (b *Broker) ListRoutes(ctx context.Context) ([]model.HelperRoute, error) {
	if b == nil || b.store == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	return b.store.ListHelperRoutes(ctx)
}

// ConfigureRoute 校验执行器在线、支持 Helper 且模型/推理强度合法后写入路由。
func (b *Broker) ConfigureRoute(ctx context.Context, architectID string, route model.HelperRoute) (*model.HelperRoute, error) {
	if b == nil || b.store == nil || b.executors == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	route.ArchitectID = NormalizeArchitectID(architectID)
	route.ExecutorID = strings.TrimSpace(route.ExecutorID)
	route.ModelID = strings.TrimSpace(route.ModelID)
	route.Provider = strings.TrimSpace(route.Provider)
	route.ReasoningEffort = strings.TrimSpace(route.ReasoningEffort)
	if route.ExecutorID == "" || route.ModelID == "" || route.ReasoningEffort == "" {
		return nil, NewError(model.HelperErrRunner, "executor_id, model_id and reasoning_effort are required")
	}
	rec, err := b.executors.Get(ctx, route.ExecutorID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return nil, NewError(model.HelperErrExecutorOffline, fmt.Sprintf("executor %q is not registered", route.ExecutorID))
		}
		return nil, NewError(model.HelperErrRunner, "load executor: "+err.Error())
	}
	if rec == nil || rec.Status != model.ExecutorStatusOnline {
		return nil, NewError(model.HelperErrExecutorOffline, fmt.Sprintf("executor %q is offline", route.ExecutorID))
	}
	if !rec.Capabilities.Helper {
		return nil, NewError(model.HelperErrCapabilityUnsupported, fmt.Sprintf("executor %q does not declare helper capability", route.ExecutorID))
	}
	if err := validateModelSelection(rec, route.ModelID, route.Provider, route.ReasoningEffort); err != nil {
		return nil, NewError(model.HelperErrModelUnavailable, err.Error())
	}
	saved, err := b.store.UpsertHelperRoute(ctx, route)
	if err != nil {
		return nil, fmt.Errorf("helper: save route: %w", err)
	}
	return saved, nil
}

// GetRun 读取单条运行记录。
func (b *Broker) GetRun(ctx context.Context, runID string) (*model.HelperRunRecord, error) {
	if b == nil || b.store == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	return b.store.GetHelperRun(ctx, runID)
}

// ListRuns 按过滤条件列出运行记录。
func (b *Broker) ListRuns(ctx context.Context, filter model.HelperRunFilter) ([]model.HelperRunRecord, error) {
	if b == nil || b.store == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	return b.store.ListHelperRuns(ctx, filter)
}

// ReadArtifact 读取指定运行的留痕文件（委托 ArtifactWriter 做路径安全校验）。
func (b *Broker) ReadArtifact(repoPath, relDir, relPath string) ([]byte, error) {
	if b == nil || b.artifacts == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	return b.artifacts.ReadArtifact(repoPath, relDir, relPath)
}

// Run 执行一次同步 Helper 调用：强制校验本次显式传入的执行器/模型/推理强度（绝不使用默认或持久化路由）、
// 经 TaskHub 派发 SSE、等待认领与回传、落盘并返回紧凑结果。
func (b *Broker) Run(ctx context.Context, architectID string, req model.HelperRunRequest) (*model.HelperRunResponse, error) {
	if b == nil || b.store == nil || b.executors == nil || b.dispatcher == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	arch := NormalizeArchitectID(architectID)
	req.ExecutorID = strings.TrimSpace(req.ExecutorID)
	req.ModelID = strings.TrimSpace(req.ModelID)
	req.Provider = strings.TrimSpace(req.Provider)
	req.ReasoningEffort = strings.TrimSpace(req.ReasoningEffort)
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	req.Prompt = strings.TrimSpace(req.Prompt)
	req.RepoPath = strings.TrimSpace(req.RepoPath)
	req.WorktreePath = strings.TrimSpace(req.WorktreePath)
	if req.Prompt == "" {
		return nil, NewError(model.HelperErrRunner, "prompt is required")
	}
	policy, ok := b.policyFor(req.Kind, req.AllowRepro)
	if !ok {
		return nil, NewError(model.HelperErrRunner, fmt.Sprintf("unsupported helper kind %q", req.Kind))
	}
	if req.ExecutorID == "" || req.ModelID == "" || req.ReasoningEffort == "" {
		candidates, listErr := b.helperCandidates(ctx)
		if listErr != nil {
			candidates = []Candidate{}
		}
		return nil, &Error{
			Code:       model.HelperErrNotConfigured,
			Message:    "executor_id, model_id and reasoning_effort must be explicitly selected before calling helper",
			Candidates: candidates,
		}
	}
	route := &model.HelperRoute{
		ArchitectID:     arch,
		ExecutorID:      req.ExecutorID,
		ModelID:         req.ModelID,
		Provider:        req.Provider,
		ReasoningEffort: req.ReasoningEffort,
	}
	executorID := route.ExecutorID
	execRecord, err := b.executors.Get(ctx, executorID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return nil, NewError(model.HelperErrExecutorOffline, fmt.Sprintf("executor %q is not registered", executorID))
		}
		return nil, NewError(model.HelperErrRunner, "load executor: "+err.Error())
	}
	if execRecord == nil || execRecord.Status != model.ExecutorStatusOnline {
		return nil, NewError(model.HelperErrExecutorOffline, fmt.Sprintf("executor %q is offline", executorID))
	}
	if !execRecord.Capabilities.Helper {
		return nil, NewError(model.HelperErrCapabilityUnsupported, fmt.Sprintf("executor %q does not declare helper capability", executorID))
	}
	if err := validateModelSelection(execRecord, route.ModelID, route.Provider, route.ReasoningEffort); err != nil {
		return nil, NewError(model.HelperErrModelUnavailable, err.Error())
	}
	repoPath, worktreePath, err := validateScopePaths(req.RepoPath, req.WorktreePath)
	if err != nil {
		return nil, err
	}
	req.RepoPath = repoPath
	req.WorktreePath = worktreePath

	timeout := policy.DefaultTimeout
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
		if policy.MaxTimeout > 0 && timeout > policy.MaxTimeout {
			timeout = policy.MaxTimeout
		}
	}
	if timeout <= 0 {
		timeout = policy.DefaultTimeout
	}

	if err := b.acquireSlot(executorID); err != nil {
		return nil, err
	}
	defer b.releaseSlot(executorID)

	targetDir := repoPath
	if worktreePath != "" {
		targetDir = worktreePath
	}
	beforeSnap, err := b.snapshots.Capture(ctx, targetDir)
	if err != nil {
		return nil, NewError(model.HelperErrRunner, "capture pre-run snapshot: "+err.Error())
	}
	finalPrompt := buildHelperPrompt(req, policy.ExecMode, timeout)
	startedAt := model.Now()
	started := time.Now()
	runID := newHelperRunID()
	record := model.HelperRunRecord{
		RunID:           runID,
		ArchitectID:     arch,
		ExecutorID:      executorID,
		ModelID:         route.ModelID,
		Provider:        route.Provider,
		ReasoningEffort: route.ReasoningEffort,
		Kind:            req.Kind,
		ExecMode:        policy.ExecMode,
		RepoPath:        repoPath,
		WorktreePath:    worktreePath,
		GroupID:         strings.TrimSpace(req.GroupID),
		TaskID:          strings.TrimSpace(req.TaskID),
		PromptExcerpt:   excerptPrompt(req.Prompt),
		Status:          model.HelperStatusPendingClaim,
		StartedAt:       startedAt,
	}
	if _, err := b.store.CreateHelperRun(ctx, record); err != nil {
		return nil, NewError(model.HelperErrRunner, "create helper run: "+err.Error())
	}
	w := &runWaiter{claimed: make(chan struct{}), done: make(chan *model.HelperCallbackPayload, 1)}
	b.mu.Lock()
	b.waiters[runID] = w
	b.mu.Unlock()
	defer b.removeWaiter(runID)

	ssePayload, err := json.Marshal(model.HelperRequestPayload{
		RunID:           runID,
		ArchitectID:     arch,
		ExecutorID:      executorID,
		Kind:            req.Kind,
		ExecMode:        policy.ExecMode,
		ModelID:         route.ModelID,
		Model:           route.ModelID,
		Provider:        route.Provider,
		ModelProvider:   route.Provider,
		ReasoningEffort: route.ReasoningEffort,
		Prompt:          finalPrompt,
		RepoPath:        repoPath,
		WorktreePath:    worktreePath,
		ContextPaths:    req.FocusPaths,
		GroupID:         strings.TrimSpace(req.GroupID),
		TaskID:          strings.TrimSpace(req.TaskID),
		TimeoutSec:      int(timeout / time.Second),
		TimeoutMs:       timeout.Milliseconds(),
		ClaimTimeoutMs:  b.claimTimeout.Milliseconds(),
		CreatedAt:       startedAt,
	})
	if err != nil {
		msg := "encode helper request: " + err.Error()
		if perr := b.persistFailure(&record, route, req, beforeSnap, targetDir, model.HelperStatusError, model.HelperErrRunner, msg, started); perr != nil {
			msg += "; " + perr.Error()
		}
		return nil, NewError(model.HelperErrRunner, msg)
	}
	dispatchCtx, cancelDispatch := context.WithTimeout(ctx, dispatchTimeout)
	dispatchErr := b.dispatcher.SendHelperRequest(dispatchCtx, executorID, ssePayload)
	cancelDispatch()
	if dispatchErr != nil {
		msg := "dispatch helper_request: " + dispatchErr.Error()
		if perr := b.persistFailure(&record, route, req, beforeSnap, targetDir, model.HelperStatusError, model.HelperErrExecutorUnreachable, msg, started); perr != nil {
			msg += "; " + perr.Error()
		}
		return nil, NewError(model.HelperErrExecutorUnreachable, msg)
	}

	claimTimer := time.NewTimer(b.claimTimeout)
	defer claimTimer.Stop()
	select {
	case <-w.claimed:
	case <-claimTimer.C:
		if b.expireWaiter(runID, w) {
			msg := fmt.Sprintf("helper executor %q did not claim run within %s", executorID, b.claimTimeout)
			if perr := b.persistFailure(&record, route, req, beforeSnap, targetDir, model.HelperStatusError, model.HelperErrExecutorUnreachable, msg, started); perr != nil {
				msg += "; " + perr.Error()
			}
			return nil, NewError(model.HelperErrExecutorUnreachable, msg)
		}
	case <-ctx.Done():
		if b.expireWaiter(runID, w) {
			msg := "helper request cancelled before claim"
			if perr := b.persistFailure(&record, route, req, beforeSnap, targetDir, model.HelperStatusCancelled, model.HelperErrCancelled, msg, started); perr != nil {
				msg += "; " + perr.Error()
			}
			return nil, NewError(model.HelperErrCancelled, msg)
		}
	}

	runCtx, cancelRun := context.WithTimeout(ctx, timeout)
	defer cancelRun()
	var payload *model.HelperCallbackPayload
	select {
	case payload = <-w.done:
	case <-runCtx.Done():
		b.mu.Lock()
		completed := w.completed
		if !completed {
			b.expireWaiterLocked(runID, w)
		}
		b.mu.Unlock()
		if completed {
			payload = <-w.done
			break
		}
		status := model.HelperStatusTimeout
		code := model.HelperErrTimeout
		msg := fmt.Sprintf("helper run %s timed out after %s", runID, timeout)
		if ctx.Err() != nil {
			status = model.HelperStatusCancelled
			code = model.HelperErrCancelled
			msg = "helper run cancelled"
		}
		if cancelErr := b.sendCancel(executorID, runID, msg); cancelErr != nil {
			msg += "; dispatch helper_cancel: " + cancelErr.Error()
		}
		if perr := b.persistFailure(&record, route, req, beforeSnap, targetDir, status, code, msg, started); perr != nil {
			msg += "; " + perr.Error()
		}
		return nil, NewError(code, msg)
	}
	return b.completeRun(ctx, &record, route, req, beforeSnap, targetDir, timeout, started, payload)
}

// Claim 处理执行器的认领请求：原子抢占并在成功时唤醒等待中的 Run。
func (b *Broker) Claim(ctx context.Context, runID, instanceID, executorID string) (*model.HelperRunRecord, error) {
	if b == nil || b.store == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	runID = strings.TrimSpace(runID)
	executorID = strings.TrimSpace(executorID)
	if runID == "" || executorID == "" {
		return nil, fmt.Errorf("%w: run_id and executor_id are required", model.ErrInvalidTransition)
	}
	b.mu.Lock()
	w := b.waiters[runID]
	if w == nil || w.expired || w.completed || w.claimedFlag {
		b.mu.Unlock()
		rec, err := b.store.GetHelperRun(ctx, runID)
		if err != nil {
			return nil, err
		}
		if rec.Status == model.HelperStatusPendingClaim {
			return nil, fmt.Errorf("%w: helper run %s is not awaiting claim", model.ErrInvalidTransition, runID)
		}
		return nil, fmt.Errorf("%w: helper run %s status=%s", model.ErrAlreadyClaimed, runID, rec.Status)
	}
	rec, err := b.store.ClaimHelperRun(ctx, runID, strings.TrimSpace(instanceID), executorID)
	if err != nil {
		b.mu.Unlock()
		return nil, err
	}
	w.claimedFlag = true
	close(w.claimed)
	b.mu.Unlock()
	return rec, nil
}

// Complete 接收执行器回传结果，校验认领态后交给等待中的 Run 做后处理。
func (b *Broker) Complete(ctx context.Context, runID string, payload model.HelperCallbackPayload) (*model.HelperRunRecord, error) {
	if b == nil || b.store == nil {
		return nil, errors.New("helper: broker is not initialized")
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, fmt.Errorf("%w: run_id is required", model.ErrInvalidTransition)
	}
	status := strings.ToLower(strings.TrimSpace(payload.Status))
	if status == "" {
		status = model.HelperStatusOk
	}
	switch status {
	case model.HelperStatusOk, model.HelperStatusNeedsClarification, model.HelperStatusError, model.HelperStatusTimeout, model.HelperStatusCancelled:
	default:
		return nil, NewError(model.HelperErrRunner, fmt.Sprintf("invalid helper result status %q", payload.Status))
	}
	payload.Status = status
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, err := b.store.GetHelperRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if rec.Status == model.HelperStatusPendingClaim {
		return nil, fmt.Errorf("%w: helper run %s has not been claimed", model.ErrInvalidTransition, runID)
	}
	w := b.waiters[runID]
	if w == nil || w.expired || w.completed || !w.claimedFlag {
		return nil, fmt.Errorf("%w: helper run %s already completed", model.ErrAlreadyClaimed, runID)
	}
	w.completed = true
	if b.waiters[runID] == w {
		delete(b.waiters, runID)
	}
	w.done <- &payload
	return rec, nil
}

// completeRun 收到回传后采样执行后 git 快照、写全量留痕、落库并组装紧凑响应。
func (b *Broker) completeRun(ctx context.Context, record *model.HelperRunRecord, route *model.HelperRoute, req model.HelperRunRequest, beforeSnap *model.HelperSnapshot, targetDir string, timeout time.Duration, started time.Time, payload *model.HelperCallbackPayload) (*model.HelperRunResponse, error) {
	if payload == nil {
		return nil, NewError(model.HelperErrRunner, "empty helper callback payload")
	}
	status := strings.ToLower(strings.TrimSpace(payload.Status))
	if status == "" {
		status = model.HelperStatusOk
	}
	errorCode := strings.TrimSpace(payload.ErrorCode)
	errorMessage := strings.TrimSpace(payload.ErrorMessage)
	if status == model.HelperStatusError && errorCode == "" {
		errorCode = model.HelperErrRunner
	}
	afterSnap, snapErr := b.snapshots.Capture(ctx, targetDir)
	if snapErr != nil || afterSnap == nil {
		afterSnap = &model.HelperSnapshot{Files: []string{}}
	}
	mutated := b.snapshots.DiffStatus(beforeSnap, afterSnap)
	afterSnap.WorkspaceMutated = mutated
	elapsedMs := time.Since(started).Milliseconds()
	inputTokens := 0
	outputTokens := 0
	if payload.Usage != nil {
		inputTokens = payload.Usage.InputTokens
		outputTokens = payload.Usage.OutputTokens
	}
	compactAnswer, truncated := truncateCompactAnswer(payload.Answer)
	filesSummary := accessedFilesSummary(payload.AccessedFiles)
	commandsSummary := commandsSummary(payload.Commands)
	relDir := artifactRelDir(record.RunID)
	resultRelPath := relDir + "/result.md"
	record.Status = status
	if status == model.HelperStatusError {
		record.ErrorCode = errorCode
		record.ErrorMessage = errorMessage
	}
	record.AccessedFilesCnt = len(payload.AccessedFiles)
	record.CommandsCnt = len(payload.Commands)
	record.WorkspaceMutated = mutated
	record.ArtifactRelDir = relDir
	record.ResultRelPath = resultRelPath
	record.FinishedAt = model.Now()
	record.ElapsedMs = elapsedMs
	record.InputTokens = inputTokens
	record.OutputTokens = outputTokens
	resp := &model.HelperRunResponse{
		OK:                   status == model.HelperStatusOk || status == model.HelperStatusNeedsClarification,
		RunID:                record.RunID,
		Status:               status,
		Kind:                 record.Kind,
		ExecMode:             record.ExecMode,
		Answer:               compactAnswer,
		AnswerTruncated:      truncated,
		AccessedFilesCount:   len(payload.AccessedFiles),
		AccessedFilesSummary: filesSummary,
		CommandsSummary:      commandsSummary,
		Snapshot:             afterSnap,
		ArtifactRelDir:       relDir,
		ResultRelPath:        resultRelPath,
		Usage: &model.HelperUsage{
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
			ElapsedMs:    elapsedMs,
		},
		ErrorCode:    errorCode,
		ErrorMessage: errorMessage,
		ElapsedMs:    elapsedMs,
	}
	if status != model.HelperStatusError {
		resp.ErrorCode = ""
		resp.ErrorMessage = ""
	}
	bundle := ArtifactBundle{
		Request:        req,
		Route:          route,
		Run:            *record,
		Callback:       *payload,
		Response:       *resp,
		ResultMarkdown: buildResultMarkdown(resp, payload),
	}
	if rel, resultPath, err := b.artifacts.WriteRunArtifacts(record.RepoPath, record.RunID, bundle); err != nil {
		record.Status = model.HelperStatusError
		record.ErrorCode = model.HelperErrArtifactWriteFailed
		record.ErrorMessage = err.Error()
		record.ArtifactRelDir = ""
		record.ResultRelPath = ""
		if _, updateErr := b.store.UpdateHelperRunResult(ctx, *record); updateErr != nil {
			return nil, NewError(model.HelperErrArtifactWriteFailed, err.Error()+"; persist run: "+updateErr.Error())
		}
		return nil, NewError(model.HelperErrArtifactWriteFailed, err.Error())
	} else {
		record.ArtifactRelDir = rel
		record.ResultRelPath = resultPath
		resp.ArtifactRelDir = rel
		resp.ResultRelPath = resultPath
	}
	if _, err := b.store.UpdateHelperRunResult(ctx, *record); err != nil {
		return nil, NewError(model.HelperErrRunner, "update helper run: "+err.Error())
	}
	b.cleanupOldRuns(record.RepoPath)
	return resp, nil
}

// persistFailure 把认领超时/取消等失败终态落库并尽力落盘元信息。
func (b *Broker) persistFailure(record *model.HelperRunRecord, route *model.HelperRoute, req model.HelperRunRequest, beforeSnap *model.HelperSnapshot, targetDir, status, code, message string, started time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), failurePersistTimeout)
	defer cancel()
	record.Status = status
	record.ErrorCode = code
	record.ErrorMessage = message
	record.FinishedAt = model.Now()
	record.ElapsedMs = time.Since(started).Milliseconds()
	afterSnap, err := b.snapshots.Capture(ctx, targetDir)
	if err == nil && afterSnap != nil {
		record.WorkspaceMutated = b.snapshots.DiffStatus(beforeSnap, afterSnap)
	}
	relDir := artifactRelDir(record.RunID)
	resultRelPath := relDir + "/result.md"
	record.ArtifactRelDir = relDir
	record.ResultRelPath = resultRelPath
	resp := &model.HelperRunResponse{
		RunID:          record.RunID,
		Status:         status,
		Kind:           record.Kind,
		ExecMode:       record.ExecMode,
		ErrorCode:      code,
		ErrorMessage:   message,
		Snapshot:       afterSnap,
		ArtifactRelDir: relDir,
		ResultRelPath:  resultRelPath,
	}
	bundle := ArtifactBundle{
		Request: req,
		Route:   route,
		Run:     *record,
		Callback: model.HelperCallbackPayload{
			Status:        status,
			Transcript:    []model.HelperTranscriptEvent{},
			AccessedFiles: []model.HelperAccessedFile{},
			Commands:      []model.HelperCommandRecord{},
			RawArtifacts:  []model.HelperRawArtifact{},
			ErrorCode:     code,
			ErrorMessage:  message,
		},
		Response:       *resp,
		ResultMarkdown: formatFailureResult(resp),
	}
	if rel, resultPath, writeErr := b.artifacts.WriteRunArtifacts(record.RepoPath, record.RunID, bundle); writeErr != nil {
		// 留痕写失败不覆盖原始失败码，但把原因带回给调用方。
		record.ArtifactRelDir = ""
		record.ResultRelPath = ""
		if _, updateErr := b.store.UpdateHelperRunResult(ctx, *record); updateErr != nil {
			return fmt.Errorf("write artifacts: %v; persist run: %w", writeErr, updateErr)
		}
		return fmt.Errorf("write artifacts: %w", writeErr)
	} else {
		record.ArtifactRelDir = rel
		record.ResultRelPath = resultPath
	}
	if _, err := b.store.UpdateHelperRunResult(ctx, *record); err != nil {
		return fmt.Errorf("persist run: %w", err)
	}
	b.cleanupOldRuns(record.RepoPath)
	return nil
}

// cleanupOldRuns 在留痕成功写入后同步清理过期/超额的旧运行目录；
// CleanupOldRuns 本身不返回错误，清理失败绝不阻断主结果返回。
func (b *Broker) cleanupOldRuns(repoPath string) {
	if b == nil || b.artifacts == nil || strings.TrimSpace(repoPath) == "" {
		return
	}
	maxAge := time.Duration(b.artifactRetentionDays) * 24 * time.Hour
	b.artifacts.CleanupOldRuns(repoPath, maxAge, b.artifactMaxKeep)
}

// policyFor 返回 kind 对应的执行模式与超时策略。
func (b *Broker) policyFor(kind string, allowRepro *bool) (KindPolicy, bool) {
	policy, ok := b.policies[kind]
	if !ok {
		return KindPolicy{}, false
	}
	if kind == model.HelperKindTriage {
		if allowRepro != nil && !*allowRepro {
			policy.ExecMode = model.HelperExecModeReadonly
		} else {
			policy.ExecMode = model.HelperExecModeTest
		}
	}
	return policy, true
}

// acquireSlot 尝试占用执行器并发槽位，满则返回 helper_busy。
func (b *Broker) acquireSlot(executorID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active[executorID] >= b.maxConcurrent {
		return NewError(model.HelperErrBusy, fmt.Sprintf("helper concurrency for executor %q is full (%d)", executorID, b.maxConcurrent))
	}
	b.active[executorID]++
	return nil
}

// releaseSlot 释放执行器并发槽位。
func (b *Broker) releaseSlot(executorID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active[executorID] <= 1 {
		delete(b.active, executorID)
		return
	}
	b.active[executorID]--
}

// removeWaiter 在 Run 退出时移除本次等待句柄。
func (b *Broker) removeWaiter(runID string) {
	b.mu.Lock()
	delete(b.waiters, runID)
	b.mu.Unlock()
}

// expireWaiter 在认领超时/取消时把等待句柄标记过期并移除；已被认领则返回 false。
func (b *Broker) expireWaiter(runID string, w *runWaiter) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if w.claimedFlag {
		return false
	}
	b.expireWaiterLocked(runID, w)
	return true
}

// expireWaiterLocked 在已持有 b.mu 时标记过期并移除等待句柄。
func (b *Broker) expireWaiterLocked(runID string, w *runWaiter) {
	if w.completed || w.expired {
		return
	}
	w.expired = true
	if b.waiters[runID] == w {
		delete(b.waiters, runID)
	}
}

// sendCancel 向目标执行器定向推送 helper_cancel。
func (b *Broker) sendCancel(executorID, runID, reason string) error {
	if b.dispatcher == nil {
		return errors.New("helper: dispatcher is not initialized")
	}
	payload, err := json.Marshal(model.HelperCancelPayload{RunID: runID, ExecutorID: executorID, Reason: reason})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), dispatchTimeout)
	defer cancel()
	return b.dispatcher.SendHelperCancel(ctx, executorID, payload)
}

// helperCandidates 列出在线且声明 helper 能力的执行器（用于未配置路由时的候选提示）。
func (b *Broker) helperCandidates(ctx context.Context) ([]Candidate, error) {
	records, err := b.executors.List(ctx, true)
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(records))
	for _, rec := range records {
		if rec.Status != model.ExecutorStatusOnline || !rec.Capabilities.Helper {
			continue
		}
		models := rec.Models
		if models == nil {
			models = []model.ExecutorModelInfo{}
		}
		out = append(out, Candidate{ExecutorID: rec.ExecutorID, Models: models})
	}
	return out, nil
}

// validateModelSelection 校验所选模型、provider 与推理强度档位。
// 规则：执行器必须已上报 models[]；模型存在；provider 若填写需匹配；
// 模型无档位时仅 default 合法，有档位时 effort 必须命中。
func validateModelSelection(rec *model.ExecutorRecord, modelID, provider, effort string) error {
	if rec == nil {
		return errors.New("executor record is nil")
	}
	modelID = strings.TrimSpace(modelID)
	provider = strings.TrimSpace(provider)
	effort = strings.TrimSpace(effort)
	if modelID == "" || effort == "" {
		return errors.New("model_id and reasoning_effort are required")
	}
	if len(rec.Models) == 0 {
		return fmt.Errorf("executor %q has not reported any models", rec.ExecutorID)
	}
	var selected *model.ExecutorModelInfo
	for i := range rec.Models {
		if strings.EqualFold(strings.TrimSpace(rec.Models[i].ID), modelID) {
			selected = &rec.Models[i]
			break
		}
	}
	if selected == nil {
		return fmt.Errorf("model %q is not offered by executor %q", modelID, rec.ExecutorID)
	}
	if provider != "" && strings.TrimSpace(selected.Provider) != "" && !strings.EqualFold(provider, strings.TrimSpace(selected.Provider)) {
		return fmt.Errorf("provider %q does not match model %q provider %q", provider, modelID, selected.Provider)
	}
	if len(selected.ReasoningEfforts) == 0 {
		if !strings.EqualFold(effort, "default") {
			return fmt.Errorf("model %q has no reasoning efforts; only default is allowed", modelID)
		}
		return nil
	}
	for _, offered := range selected.ReasoningEfforts {
		if strings.EqualFold(strings.TrimSpace(offered), effort) {
			return nil
		}
	}
	return fmt.Errorf("reasoning_effort %q is not supported by model %q", effort, modelID)
}

// validateScopePaths 校验 repo_path / worktree_path 为存在的绝对目录。
func validateScopePaths(repoPath, worktreePath string) (string, string, error) {
	repoPath = strings.TrimSpace(repoPath)
	if repoPath == "" {
		return "", "", NewError(model.HelperErrInvalidPath, "repo_path is required")
	}
	if !filepath.IsAbs(repoPath) {
		return "", "", NewError(model.HelperErrInvalidPath, fmt.Sprintf("repo_path %q must be absolute", repoPath))
	}
	repoPath = filepath.Clean(repoPath)
	info, err := os.Stat(repoPath)
	if err != nil || !info.IsDir() {
		return "", "", NewError(model.HelperErrInvalidPath, fmt.Sprintf("repo_path %q is not an existing directory", repoPath))
	}
	worktreePath = strings.TrimSpace(worktreePath)
	if worktreePath != "" {
		if !filepath.IsAbs(worktreePath) {
			return "", "", NewError(model.HelperErrInvalidPath, fmt.Sprintf("worktree_path %q must be absolute", worktreePath))
		}
		worktreePath = filepath.Clean(worktreePath)
		info, err := os.Stat(worktreePath)
		if err != nil || !info.IsDir() {
			return "", "", NewError(model.HelperErrInvalidPath, fmt.Sprintf("worktree_path %q is not an existing directory", worktreePath))
		}
	}
	return repoPath, worktreePath, nil
}

// buildHelperPrompt 把 kind 专属参数结构化并入最终 prompt 发给执行器。
func buildHelperPrompt(req model.HelperRunRequest, execMode string, timeout time.Duration) string {
	params := map[string]any{
		"kind":        req.Kind,
		"exec_mode":   execMode,
		"timeout_sec": int(timeout / time.Second),
	}
	if len(req.FocusPaths) > 0 {
		params["focus_paths"] = req.FocusPaths
	}
	switch req.Kind {
	case model.HelperKindInspect:
		params["include_git_history"] = req.IncludeGitHistory
	case model.HelperKindReview:
		if ref := strings.TrimSpace(req.BaseRef); ref != "" {
			params["base_ref"] = ref
		}
		if len(req.SpecPaths) > 0 {
			params["spec_paths"] = req.SpecPaths
		}
	case model.HelperKindTest:
		if len(req.SpecPaths) > 0 {
			params["spec_paths"] = req.SpecPaths
		}
		if len(req.TestCommands) > 0 {
			params["test_commands"] = req.TestCommands
		}
	case model.HelperKindTriage:
		if len(req.LogPaths) > 0 {
			params["log_paths"] = req.LogPaths
		}
		params["allow_repro"] = req.AllowRepro == nil || *req.AllowRepro
	}
	if wh := strings.TrimSpace(req.WorktreePath); wh != "" {
		params["worktree_path"] = wh
	}
	if gid := strings.TrimSpace(req.GroupID); gid != "" {
		params["group_id"] = gid
	}
	if tid := strings.TrimSpace(req.TaskID); tid != "" {
		params["task_id"] = tid
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return req.Prompt
	}
	return req.Prompt + "\n\n[helper_params]\n" + string(raw)
}

// excerptPrompt 截断 prompt 供数据库摘要保存。
func excerptPrompt(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if len(prompt) <= promptExcerptBytes {
		return prompt
	}
	cut := promptExcerptBytes
	for cut > 0 && !utf8.RuneStart(prompt[cut]) {
		cut--
	}
	return prompt[:cut]
}

// truncateCompactAnswer 把超过 12KB 的 answer 截断到上限内（保持 UTF-8 合法）。
func truncateCompactAnswer(answer string) (string, bool) {
	if len(answer) <= maxCompactAnswerBytes {
		return answer, false
	}
	cut := maxCompactAnswerBytes
	for cut > 0 && !utf8.RuneStart(answer[cut]) {
		cut--
	}
	return answer[:cut], true
}

// accessedFilesSummary 生成最多 30 条的路径摘要（不返回文件内容）。
func accessedFilesSummary(files []model.HelperAccessedFile) []string {
	out := make([]string, 0, len(files))
	for _, file := range files {
		path := strings.TrimSpace(file.Path)
		if path == "" {
			continue
		}
		if len(out) >= maxAccessSummaryEntries {
			break
		}
		label := path
		if root := strings.TrimSpace(file.Root); root != "" && root != "repo" {
			label = root + ":" + label
		}
		if file.LineStart > 0 {
			label += ":" + strconv.Itoa(file.LineStart)
			if file.LineEnd > file.LineStart {
				label += "-" + strconv.Itoa(file.LineEnd)
			}
		}
		if op := strings.TrimSpace(file.Operation); op != "" {
			label += " (" + op + ")"
		}
		out = append(out, label)
	}
	return out
}

// commandsSummary 汇总命令/退出码/耗时（不携带完整输出）。
func commandsSummary(commands []model.HelperCommandRecord) []model.HelperCommandRecord {
	out := make([]model.HelperCommandRecord, 0, len(commands))
	for _, command := range commands {
		out = append(out, model.HelperCommandRecord{
			Command:    command.Command,
			ExitCode:   command.ExitCode,
			DurationMs: command.DurationMs,
		})
	}
	return out
}

// buildResultMarkdown 生成 result.md 正文：有 answer 时原样保存完整正文，否则写入状态元信息。
func buildResultMarkdown(resp *model.HelperRunResponse, payload *model.HelperCallbackPayload) string {
	if payload != nil && payload.Answer != "" {
		return payload.Answer
	}
	return formatFailureResult(resp)
}

// newHelperRunID 生成路径安全的运行 ID。
func newHelperRunID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "hr_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return "hr_" + time.Now().UTC().Format("20060102_150405") + "_" + hex.EncodeToString(buf)
}

// envDurationMS 读取毫秒级环境变量，缺失或非法时回退默认值。
func envDurationMS(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms <= 0 {
		return fallback
	}
	return time.Duration(ms) * time.Millisecond
}

// envInt 读取正整数环境变量，缺失或非法时回退默认值。
func envInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}
