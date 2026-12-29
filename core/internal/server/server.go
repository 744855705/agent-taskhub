// Package server 组装 TaskHub 的本地 HTTP/SSE 控制面。
//
// 职责边界：
//   - 双 Token 角色鉴权（architect / executor 物理隔离，执行器访问写接口一律 403）；
//   - 双闸门状态机与 git worktree 生命周期的编排（dag/gitwt 只提供原子原语）；
//   - SSE 事件总线（task / group / launcher / ui 四个主题 + 断线续传 + 兜底唤醒）；
//   - 启动容灾对账（僵尸观察者、残留合并态、离线暂存的 .pending_*.json 补交）。
//
// 服务只监听 127.0.0.1（地址校验在 daemon.NormalizeAddr），绝不把控制面暴露到局域网。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	clusterauth "github.com/744855705/agent-taskhub/core/internal/auth"
	"github.com/744855705/agent-taskhub/core/internal/config"
	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/gitwt"
	"github.com/744855705/agent-taskhub/core/internal/helper"
	"github.com/744855705/agent-taskhub/core/internal/mgit"
	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/notify"
	"github.com/744855705/agent-taskhub/core/web"
)

const (
	dbFileName      = "taskhub.db"
	homeDirMode     = 0o700
	maxRequestBody  = 1 << 20
	shutdownTimeout = 5 * time.Second
	sseKeepAlive    = 30 * time.Second

	// eventChannelUI / eventChannelLauncher 是跨任务的聚合主题。
	eventChannelUI       = "ui"
	eventChannelLauncher = "launcher"
)

// Options 是构造 Server 所需的全部外部依赖。
type Options struct {
	HomeDir        string
	Addr           string
	Version        string
	ArchitectToken string
	ExecutorToken  string
	Logger         *log.Logger
	// v1.2 看门狗参数；0 值按 TASKHUB_* 环境变量再按默认值回退。
	WatchdogTick         time.Duration
	IdleGrace            time.Duration
	NudgeCooldown        time.Duration
	MaxAutoNudges        int
	BridgeSilenceTimeout time.Duration
	RunningStallTimeout  time.Duration
	// 组级梯度恢复：固定梯度可由测试注入短周期；AttemptGrace 是单档尝试的观察窗口。
	RecoveryIntervals    []time.Duration
	RecoveryTick         time.Duration
	RecoveryAttemptGrace time.Duration
	RecoveryProbe        func(ctx context.Context, rec *dag.GroupRecovery, tasks []model.Task) (bool, string)
}

// Server 持有一次守护进程运行期的全部组件。
type Server struct {
	opts       Options
	store      *db.Store
	engine     *dag.Engine
	git        *gitwt.Manager
	notifier   *notify.Engine
	hub        *hub
	authorizer ArchitectAuthorizer
	executors  ExecutorRegistry
	launcher   LauncherRouter
	helper     *helper.Broker
	leases     *leaseStore
	logger     *log.Logger

	started  time.Time
	uiSecret string
	mux      http.Handler
	flushMu  sync.Mutex

	httpServer *http.Server
	listener   net.Listener
	closeOnce  sync.Once
	// v1.2 看门狗生命周期句柄：Close 取消 context 并等待 goroutine 退出后才关库。
	watchdogCfg    watchdogConfig
	watchdogCancel context.CancelFunc
	watchdogDone   chan struct{}
	watchdogMu     sync.Mutex

	// v2.3 统一配置快照与看门狗热更新锁；cfg 与 watchdogCfg 同由 cfgMu 保护。
	cfgMu        sync.RWMutex
	cfg          config.Config
	gitOverrides map[string]gitwt.GitIdentity

	// 集群鉴权、节点双通道授权、Managed Git 与合并任务状态机的运行期组件。
	authSvc      *clusterauth.Service
	mgitStore    *mgit.Store
	loginLimiter *clusterauth.RateLimiter
	nodeLimiter  *clusterauth.RateLimiter
	pendingNodes *pendingNodeRegistry
	mergeLocks   map[string]*sync.Mutex
	mergeLocksMu sync.Mutex

	// 任务组级唯一梯度恢复器运行期状态（单 goroutine 巡检）。
	recoveryMu        sync.Mutex
	recoveryCancel    context.CancelFunc
	recoveryDone      chan struct{}
	recoveryIntervals []time.Duration
	recoveryTick      time.Duration
	recoveryGrace     time.Duration
	recoveryProbe     func(ctx context.Context, rec *dag.GroupRecovery, tasks []model.Task) (bool, string)
	recoveryClock     func() time.Time
	recoveryClockMu   sync.RWMutex
}

// New 打开数据库并组装服务；homeDir 下同时落 taskhub.db 与 notifiers.json。
func New(opts Options) (*Server, error) {
	if strings.TrimSpace(opts.HomeDir) == "" {
		return nil, errors.New("server: empty home dir")
	}
	architect := strings.TrimSpace(opts.ArchitectToken)
	executor := strings.TrimSpace(opts.ExecutorToken)
	if architect == "" || executor == "" {
		return nil, errors.New("server: both architect and executor tokens are required")
	}
	if architect == executor {
		return nil, errors.New("server: architect and executor tokens must differ")
	}
	home, err := filepath.Abs(opts.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("server: resolve home dir %q: %w", opts.HomeDir, err)
	}
	opts.HomeDir = home
	if err := os.MkdirAll(home, homeDirMode); err != nil {
		return nil, fmt.Errorf("server: create home dir %q: %w", home, err)
	}
	cfg, err := config.Load(home)
	if err != nil {
		return nil, err
	}
	store, err := db.Open(filepath.Join(home, dbFileName))
	if err != nil {
		return nil, err
	}
	notifier, err := notify.NewEngine(home, store)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.New(os.Stderr, "taskhub: ", log.LstdFlags)
	}
	if strings.TrimSpace(opts.Version) == "" {
		opts.Version = daemon.Version
	}
	uiSecret, err := generateUISecret()
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	authSvc := clusterauth.NewService(store)
	mgitStore, err := mgit.NewStore(filepath.Join(home, "git", "repos"))
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	s := &Server{
		opts:         opts,
		store:        store,
		engine:       dag.NewEngine(store),
		git:          gitwt.NewManager(),
		notifier:     notifier,
		hub:          newHub(),
		leases:       newLeaseStore(),
		logger:       logger,
		started:      time.Now(),
		uiSecret:     uiSecret,
		cfg:          cfg,
		gitOverrides: make(map[string]gitwt.GitIdentity),
		authSvc:      authSvc,
		mgitStore:    mgitStore,
		loginLimiter: clusterauth.NewRateLimiter(10, time.Minute),
		nodeLimiter:  clusterauth.NewRateLimiter(60, time.Minute),
		pendingNodes: newPendingNodeRegistry(),
		mergeLocks:   make(map[string]*sync.Mutex),
	}
	if len(opts.RecoveryIntervals) > 0 {
		s.recoveryIntervals = append([]time.Duration(nil), opts.RecoveryIntervals...)
	}
	s.recoveryTick = opts.RecoveryTick
	s.recoveryGrace = opts.RecoveryAttemptGrace
	s.recoveryProbe = opts.RecoveryProbe
	// 用真实 taskhub 二进制运行时让裸仓 hook 指向自身绝对路径，避免依赖 PATH；
	// 测试二进制不满足命名条件，保留 mgit 默认的 "taskhub git hook pre-receive"。
	if exe, exeErr := os.Executable(); exeErr == nil && isTaskhubExecutable(exe) {
		_ = s.mgitStore.SetHookCommand(exe, "git", "hook", "pre-receive")
	}
	s.authorizer = StrictOwnerAuthorizer{}
	s.executors = newSQLiteExecutorRegistry(store)
	s.launcher = newDefaultLauncherRouter(s.hub, s.executors)
	helperBroker, err := helper.NewBroker(helper.Options{
		Store:                 store,
		Executors:             s.executors,
		Dispatcher:            &launcherHelperDispatcher{router: s.launcher},
		Snapshots:             helper.NewGitSnapshotter(),
		Artifacts:             helper.NewArtifactWriter(),
		MaxConcurrent:         cfg.Helper.MaxConcurrency,
		ArtifactRetentionDays: cfg.Helper.ArtifactRetentionDays,
		ArtifactMaxKeep:       cfg.Helper.ArtifactMaxKeep,
	})
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	s.helper = helperBroker
	if err := s.seedEventCursor(context.Background()); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.notifier.Start(context.Background()); err != nil {
		_ = s.Close()
		return nil, err
	}
	s.routes()
	s.startWatchdog()
	s.startRecoveryLoop()
	return s, nil
}

// seedEventCursor 记录启动瞬间的事件水位：只推送本次启动之后的新事件。
func (s *Server) seedEventCursor(ctx context.Context) error {
	var seq int64
	if err := s.store.DB().QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM events").Scan(&seq); err != nil {
		return fmt.Errorf("server: read event cursor: %w", err)
	}
	s.hub.lastSeq = seq
	return nil
}

// Handler 返回可挂到 httptest 的完整路由。
func (s *Server) Handler() http.Handler { return s.mux }

// Engine 暴露状态机，供同进程测试直接断言数据库中的跃迁结果。
func (s *Server) Engine() *dag.Engine { return s.engine }

// Notifier 暴露推送引擎，供测试与看板断言脱敏配置。
func (s *Server) Notifier() *notify.Engine { return s.notifier }

// Close 释放数据库、推送后台连接与监听器；可重复调用。
func (s *Server) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.watchdogMu.Lock()
		if s.watchdogCancel != nil {
			s.watchdogCancel()
		}
		if s.watchdogDone != nil {
			<-s.watchdogDone
		}
		s.watchdogMu.Unlock()
		s.stopRecoveryLoop()
		if s.notifier != nil {
			err = errors.Join(err, s.notifier.Stop())
		}
		if s.store != nil {
			err = errors.Join(err, s.store.Close())
		}
	})
	return err
}

// Serve 在给定监听器上提供服务，ctx 结束后优雅关闭。
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.listener = ln
	srv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.httpServer = srv
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		<-errCh
		return s.Close()
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return s.Close()
		}
		return errors.Join(err, s.Close())
	}
}

// routes 注册全部端点。方法前缀使用 Go 1.22+ 的增强路由语法。
func (s *Server) routes() {
	mux := http.NewServeMux()

	// 本地控制台只读端点：健康检查免鉴权，守护进程探活与看板首屏都依赖它。
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)

	// 任务组。
	mux.HandleFunc("POST /api/v1/groups", s.guard(roleArchitect, s.handleCreateGroup))
	mux.HandleFunc("GET /api/v1/groups", s.guardWithUICookie(roleAny, s.handleListGroups))
	mux.HandleFunc("GET /api/v1/groups/{id}", s.guardWithUICookie(roleAny, s.requireGroupArchitect(s.handleGetGroup)))
	mux.HandleFunc("GET /api/v1/groups/{id}/detail", s.guardWithUICookie(roleAny, s.requireGroupArchitect(s.handleGroupDetail)))
	mux.HandleFunc("PATCH /api/v1/groups/{id}/notes", s.guardWithUICookie(roleArchitect, s.requireGroupArchitect(s.handleUpdateGroupNotes)))
	mux.HandleFunc("DELETE /api/v1/groups/{id}", s.guardWithUICookie(roleArchitect, s.requireGroupArchitect(s.handleDeleteGroup)))
	mux.HandleFunc("POST /api/v1/groups/{id}/start", s.guard(roleAny, s.requireGroupArchitect(s.handleStartGroup)))
	// v1.1 渐进门控派发：追加任务与显式派发均为 Architect 特权（执行器一律 403）。
	mux.HandleFunc("POST /api/v1/groups/{id}/tasks", s.guard(roleArchitect, s.requireGroupArchitect(s.handleAddTask)))
	mux.HandleFunc("POST /api/v1/groups/{id}/dispatch", s.guardWithUICookie(roleArchitect, s.requireGroupArchitect(s.handleDispatchGroup)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/dispatch", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleDispatchTask)))

	// v2.0 执行器注册中心与架构师待办聚合。
	mux.HandleFunc("POST /api/v1/executors/register", s.guard(roleAny, s.handleRegisterExecutor))
	mux.HandleFunc("POST /api/v1/executors/{id}/heartbeat", s.guard(roleAny, s.handleExecutorHeartbeat))
	mux.HandleFunc("GET /api/v1/executors", s.guardWithUICookie(roleAny, s.handleListExecutors))
	mux.HandleFunc("GET /api/v1/architect/pending-actions", s.guardWithUICookie(roleArchitect, s.handleArchitectPendingActions))

	// 任务读端点（Agent 仍须 Bearer Token；同源看板浏览器凭首页签发的 HttpOnly Cookie 读取）。
	mux.HandleFunc("GET /api/v1/tasks", s.guardWithUICookie(roleAny, s.handleListTasks))
	mux.HandleFunc("GET /api/v1/tasks/{id}", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleGetTask)))
	mux.HandleFunc("GET /api/v1/tasks/{id}/files", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleTaskFiles)))
	mux.HandleFunc("GET /api/v1/tasks/{id}/events", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleTaskEvents)))
	mux.HandleFunc("GET /api/v1/tasks/{id}/detail", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleTaskDetail)))
	mux.HandleFunc("PATCH /api/v1/tasks/{id}/notes", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleUpdateTaskNotes)))
	mux.HandleFunc("GET /api/v1/observers", s.guardWithUICookie(roleAny, s.handleObservers))

	// 执行器与架构师均可调用的任务流转端点。
	mux.HandleFunc("POST /api/v1/tasks/{id}/launch-lease", s.guard(roleAny, s.requireTaskArchitect(s.handleLaunchLease)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/session-bound", s.guard(roleAny, s.requireTaskArchitect(s.handleSessionBound)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/claim", s.guard(roleAny, s.requireTaskArchitect(s.handleClaim)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/submit-plan", s.guard(roleAny, s.requireTaskArchitect(s.handleSubmitPlan)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/start-execution", s.guard(roleAny, s.requireTaskArchitect(s.handleStartExecution)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/submit-verify", s.guard(roleAny, s.requireTaskArchitect(s.handleSubmitVerify)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/progress", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleTaskProgress)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/sandbox-approval", s.guard(roleAny, s.requireTaskArchitect(s.handleSandboxApproval)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/wake", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleWake)))
	// 架构师自由发消息：写审计事件 + 按 auto/session/watch 三模式投递；执行器一律 403。
	mux.HandleFunc("POST /api/v1/tasks/{id}/message", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleArchitectMessage)))
	// 活文档与问题账本：两种角色都可读写（source 按调用角色自动判定）。
	mux.HandleFunc("GET /api/v1/tasks/{id}/report", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleTaskReport)))
	mux.HandleFunc("GET /api/v1/tasks/{id}/issues", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleListIssues)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/issues", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleAddIssue)))
	mux.HandleFunc("PATCH /api/v1/tasks/{id}/issues/{issue_id}", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleUpdateIssue)))

	// v1.2 运行态上报/查询、手动抽动与托管问答闭环。
	mux.HandleFunc("POST /api/v1/tasks/{id}/session-state", s.guard(roleAny, s.requireTaskArchitect(s.handlePostSessionState)))
	mux.HandleFunc("GET /api/v1/tasks/{id}/session-state", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleGetSessionState)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/nudge", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleNudge)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/interrupt", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleInterrupt)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/intervene", s.guardIntervene(s.requireTaskArchitect(s.handleIntervene)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/reset-session", s.guardIntervene(s.requireTaskArchitect(s.handleResetSession)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/questions", s.guard(roleAny, s.requireTaskArchitect(s.handleCreateQuestion)))
	mux.HandleFunc("GET /api/v1/tasks/{id}/questions", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleListQuestions)))
	mux.HandleFunc("GET /api/v1/tasks/{id}/questions/{qid}", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleGetQuestion)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/questions/{qid}/answer", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleAnswerQuestion)))

	// Architect 专用写端点：双闸门审批强制纯 Bearer Token；人工运维操作支持同源看板 Cookie。
	mux.HandleFunc("POST /api/v1/tasks/{id}/approve-plan", s.guard(roleArchitect, s.requireTaskArchitect(s.handleApprovePlan)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/reject-plan", s.guard(roleArchitect, s.requireTaskArchitect(s.handleRejectPlan)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/request-rework", s.guard(roleArchitect, s.requireTaskArchitect(s.handleRequestRework)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/approve-delivery", s.guard(roleArchitect, s.requireTaskArchitect(s.handleApproveDelivery)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/resolve-escalation", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleResolveEscalation)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/hold", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleHoldTask)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/release", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleReleaseTask)))
	mux.HandleFunc("POST /api/v1/tasks/{id}/cancel", s.guardWithUICookie(roleArchitect, s.requireTaskArchitect(s.handleCancel)))
	mux.HandleFunc("POST /api/v1/recover", s.guardWithUICookie(roleArchitect, s.handleRecover))

	// SSE 事件流。
	mux.HandleFunc("GET /api/v1/events/task", s.guard(roleAny, s.requireTaskArchitect(s.handleTaskEvents)))
	mux.HandleFunc("GET /api/v1/events/group", s.guard(roleAny, s.requireGroupArchitect(s.handleGroupEvents)))
	mux.HandleFunc("GET /api/v1/events/launcher", s.guard(roleAny, s.handleLauncherEvents))
	mux.HandleFunc("GET /api/v1/events/ui", s.guardLocalUI(roleAny, s.handleUIEvents))
	mux.HandleFunc("GET /api/v1/events/history", s.guard(roleAny, s.handleEventHistory))

	// v2.3 统一配置热读写、运维端点、效能度量、Patch Diff 与交付收口。
	mux.HandleFunc("GET /api/v1/config", s.guardLocalUI(roleAny, s.handleGetConfig))
	mux.HandleFunc("PUT /api/v1/config", s.guardLocalUI(roleArchitect, s.handlePutConfig))
	mux.HandleFunc("GET /api/v1/ops/logs", s.guardLocalUI(roleArchitect, s.handleOpsLogs))
	mux.HandleFunc("POST /api/v1/ops/prune", s.guardLocalUI(roleArchitect, s.handleOpsPrune))
	mux.HandleFunc("POST /api/v1/ops/backup", s.guardLocalUI(roleArchitect, s.handleOpsBackup))
	mux.HandleFunc("GET /api/v1/metrics", s.guardWithUICookie(roleAny, s.handleMetrics))
	mux.HandleFunc("GET /api/v1/groups/{id}/metrics", s.guardWithUICookie(roleAny, s.requireGroupArchitect(s.handleGroupMetrics)))
	mux.HandleFunc("GET /api/v1/groups/{id}/diff", s.guardWithUICookie(roleAny, s.requireGroupArchitect(s.handleGroupDiff)))
	mux.HandleFunc("POST /api/v1/groups/{id}/finish", s.guardWithUICookie(roleArchitect, s.requireGroupArchitect(s.handleFinishGroup)))
	mux.HandleFunc("GET /api/v1/tasks/{id}/diff", s.guardWithUICookie(roleAny, s.requireTaskArchitect(s.handleTaskDiff)))

	// v2.2 Helper 打杂控制面：路由配置、同步运行、回调与留痕读取。
	mux.HandleFunc("GET /api/v1/helper/route", s.guardWithUICookie(roleAny, s.handleHelperGetRoute))
	mux.HandleFunc("PUT /api/v1/helper/route", s.guardWithUICookie(roleArchitect, s.handleHelperPutRoute))
	mux.HandleFunc("POST /api/v1/helper/runs", s.guard(roleArchitect, s.handleHelperCreateRun))
	mux.HandleFunc("GET /api/v1/helper/runs", s.guardWithUICookie(roleAny, s.handleHelperListRuns))
	mux.HandleFunc("GET /api/v1/helper/runs/{run_id}", s.guardWithUICookie(roleAny, s.handleHelperGetRun))
	mux.HandleFunc("GET /api/v1/helper/runs/{run_id}/artifact", s.guardWithUICookie(roleAny, s.handleHelperArtifact))
	mux.HandleFunc("POST /api/v1/helper/runs/{run_id}/claim", s.guard(roleAny, s.handleHelperClaim))
	mux.HandleFunc("POST /api/v1/helper/runs/{run_id}/result", s.guard(roleAny, s.handleHelperResult))

	// 集群鉴权：Admin Session、通道 A/B 节点授权与节点管理。
	mux.HandleFunc("POST /api/v1/auth/login", s.handleAuthLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("GET /api/v1/auth/me", s.handleAuthMe)
	mux.HandleFunc("POST /api/v1/nodes/hello", s.handleNodeHello)
	mux.HandleFunc("GET /api/v1/nodes/pending/stream", s.handleNodePendingStream)
	mux.HandleFunc("POST /api/v1/nodes/exchange", s.handleNodeExchange)
	mux.HandleFunc("POST /api/v1/nodes/{node_id}/confirm", s.handleNodeConfirm)
	mux.HandleFunc("POST /api/v1/nodes/{node_id}/unbind", s.handleNodeUnbind)
	mux.HandleFunc("GET /api/v1/auth/nodes", s.guardAdmin(false, s.handleAuthNodesList))
	mux.HandleFunc("POST /api/v1/auth/nodes/{node_id}/approve", s.guardAdmin(true, s.handleAuthNodeApprove))
	mux.HandleFunc("POST /api/v1/auth/nodes/{node_id}/pairing-code", s.guardAdmin(true, s.handleAuthNodePairingCode))
	mux.HandleFunc("POST /api/v1/auth/nodes/{node_id}/rotate", s.guardAdmin(true, s.handleAuthNodeRotate))
	mux.HandleFunc("POST /api/v1/auth/nodes/{node_id}/revoke", s.guardAdmin(true, s.handleAuthNodeRevoke))

	// 工作区预检、Managed Git Smart HTTP 与合并任务闭环。
	mux.HandleFunc("POST /api/v1/workspaces/preflight", s.handleWorkspacePreflight)
	mux.Handle("/git/", s.gitHTTPHandler())
	mux.HandleFunc("POST /api/v1/groups/{id}/git/merge", s.guardAdmin(true, s.handleGroupGitMerge))
	mux.HandleFunc("GET /api/v1/merge-tasks/{mergeTaskID}/context", s.handleMergeTaskContext)
	mux.HandleFunc("POST /api/v1/merge-tasks/{mergeTaskID}/report", s.handleMergeTaskReport)
	mux.HandleFunc("DELETE /api/v1/groups/{id}/git/branches/{taskID}", s.guardAdmin(true, s.handleDeleteTaskBranch))

	// 单向推送配置与投递台账（仅绑回环的本地控制台管理接口，防跨站且拒收 executor.token）。
	mux.HandleFunc("GET /api/v1/notifiers", s.guardLocalUI(roleAny, s.handleNotifiersGet))
	mux.HandleFunc("GET /api/v1/notifiers/status", s.guardLocalUI(roleAny, s.handleNotifiersStatus))
	mux.HandleFunc("PUT /api/v1/notifiers", s.guardLocalUI(roleArchitect, s.handleNotifiersPut))
	mux.HandleFunc("POST /api/v1/notifiers/test", s.guardLocalUI(roleArchitect, s.handleNotifyTest))
	mux.HandleFunc("POST /api/v1/notifiers/wecom-aibot/qr/start", s.guardLocalUI(roleArchitect, s.handleQRStart))
	mux.HandleFunc("GET /api/v1/notifiers/wecom-aibot/qr/poll", s.guardLocalUI(roleArchitect, s.handleQRPoll))
	mux.HandleFunc("GET /api/v1/notifiers/deliveries", s.guardLocalUI(roleArchitect, s.handleDeliveries))

	// 内嵌控制台的本地静态资源；首页仍由 handleIndex 签发 UI Cookie。
	mux.HandleFunc("GET /app.css", s.handleWebAsset("app.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /app.js", s.handleWebAsset("app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /modules/{name}", s.handleWebModule)
	mux.HandleFunc("/", s.handleIndex)
	s.mux = mux
}

// handleWebModule 服务内嵌的离线前端模块（仅 modules/<name>.js）。
// 文件名严格限定为不含路径分隔符、不含 .. 的 .js 文件名，越界与非法名统一 404。
func (s *Server) handleWebModule(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validWebModuleName(name) {
		writeError(w, http.StatusNotFound, "not_found", "module not found")
		return
	}
	data, err := web.FS.ReadFile("modules/" + name)
	if err != nil {
		s.logger.Printf("read embedded module %s: %v", name, err)
		writeError(w, http.StatusNotFound, "not_found", "module not found")
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// validWebModuleName 校验 /modules/{name} 的模块文件名：必须是 .js 且不含 /、\、..。
func validWebModuleName(name string) bool {
	if name == "" || !strings.HasSuffix(name, ".js") {
		return false
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") || strings.ContainsRune(name, '\x00') {
		return false
	}
	return true
}

// handleHealth 是唯一免鉴权端点：只暴露进程身份与运行时长，不含任何业务数据。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"pid":        os.Getpid(),
		"uptime_sec": int64(time.Since(s.started).Seconds()),
		"version":    s.opts.Version,
		"commit":     daemon.Commit,
		"addr":       s.opts.Addr,
	})
}

// handleIndex 提供内嵌控制台首页；非页面路径统一 404，避免把 API 拼错静默成 HTML。
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "not_found", "unknown endpoint "+r.URL.Path)
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if s.uiSecret != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     uiSessionCookie,
			Value:    s.uiSecret,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
	}
	index, err := web.FS.ReadFile("index.html")
	if err != nil {
		s.logger.Printf("read embedded index: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "embedded console unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(index)
}

// writeJSON 统一 JSON 输出。
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(payload)
}

// writeError 统一错误信封：{"ok":false,"error":{"code","message"}}。
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"ok": false,
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

// httpStatusFor 把领域哨兵错误映射成 HTTP 状态码，保持 API 语义稳定。
func httpStatusFor(err error) (int, string) {
	switch {
	case errors.Is(err, model.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, model.ErrInvalidTransition):
		return http.StatusConflict, "invalid_transition"
	case errors.Is(err, model.ErrAlreadyClaimed):
		return http.StatusConflict, "already_claimed"
	case errors.Is(err, model.ErrDuplicateID):
		return http.StatusConflict, "duplicate_id"
	case errors.Is(err, model.ErrDepsNotSatisfied):
		return http.StatusConflict, "deps_not_satisfied"
	case errors.Is(err, model.ErrCycleDetected):
		return http.StatusBadRequest, "cycle_detected"
	case errors.Is(err, model.ErrUnknownDependency):
		return http.StatusBadRequest, "unknown_dependency"
	case errors.Is(err, gitwt.ErrMissingGitIdentity):
		return http.StatusBadRequest, "missing_git_identity"
	}
	return http.StatusInternalServerError, "internal_error"
}

// writeErr 是 handler 层统一的错误出口。
func (s *Server) writeErr(w http.ResponseWriter, err error) {
	status, code := httpStatusFor(err)
	if status >= http.StatusInternalServerError {
		s.logger.Printf("request failed: %v", err)
	}
	writeError(w, status, code, err.Error())
}
