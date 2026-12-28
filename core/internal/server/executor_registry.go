package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// ExecutorRegistry 统一封装执行器注册、心跳续活、断连下线与在线查询。
type ExecutorRegistry interface {
	Register(ctx context.Context, record model.ExecutorRecord) (*model.ExecutorRecord, error)
	Heartbeat(ctx context.Context, executorID string) (*model.ExecutorRecord, error)
	MarkOffline(ctx context.Context, executorID string) error
	List(ctx context.Context, onlineOnly bool) ([]model.ExecutorRecord, error)
	Get(ctx context.Context, executorID string) (*model.ExecutorRecord, error)
}

// SQLiteExecutorRegistry 是 ExecutorRegistry 的默认持久化实现。
type SQLiteExecutorRegistry struct {
	store *db.Store
}

// newSQLiteExecutorRegistry 绑定 SQLite 存储构造默认执行器注册中心。
func newSQLiteExecutorRegistry(store *db.Store) *SQLiteExecutorRegistry {
	return &SQLiteExecutorRegistry{store: store}
}

// NewExecutorRegistry 是默认实现的导出构造器，便于外部装配与测试。
func NewExecutorRegistry(store *db.Store) *SQLiteExecutorRegistry {
	return newSQLiteExecutorRegistry(store)
}

// Register 写入或刷新执行器注册信息；注册即视为在线并刷新心跳。
func (r *SQLiteExecutorRegistry) Register(ctx context.Context, record model.ExecutorRecord) (*model.ExecutorRecord, error) {
	if r == nil || r.store == nil {
		return nil, errors.New("server: executor registry is not initialized")
	}
	record.ExecutorID = strings.TrimSpace(record.ExecutorID)
	if record.ExecutorID == "" {
		return nil, fmt.Errorf("%w: executor_id must not be empty", model.ErrInvalidTransition)
	}
	record.DisplayName = strings.TrimSpace(record.DisplayName)
	record.Kind = strings.TrimSpace(record.Kind)
	record.Profile = strings.TrimSpace(record.Profile)
	now := model.Now()
	record.Status = model.ExecutorStatusOnline
	record.LastSeenAt = now
	record.UpdatedAt = now
	return r.store.UpsertExecutor(ctx, record)
}

// Heartbeat 刷新执行器在线状态与最近心跳时间。
func (r *SQLiteExecutorRegistry) Heartbeat(ctx context.Context, executorID string) (*model.ExecutorRecord, error) {
	if r == nil || r.store == nil {
		return nil, errors.New("server: executor registry is not initialized")
	}
	return r.store.HeartbeatExecutor(ctx, executorID)
}

// MarkOffline 将执行器标记为离线。
func (r *SQLiteExecutorRegistry) MarkOffline(ctx context.Context, executorID string) error {
	if r == nil || r.store == nil {
		return errors.New("server: executor registry is not initialized")
	}
	return r.store.MarkExecutorOffline(ctx, executorID)
}

// List 列出执行器并附带实时 active_tasks 计数。
func (r *SQLiteExecutorRegistry) List(ctx context.Context, onlineOnly bool) ([]model.ExecutorRecord, error) {
	if r == nil || r.store == nil {
		return nil, errors.New("server: executor registry is not initialized")
	}
	return r.store.ListExecutors(ctx, onlineOnly)
}

// Get 读取单个执行器记录。
func (r *SQLiteExecutorRegistry) Get(ctx context.Context, executorID string) (*model.ExecutorRecord, error) {
	if r == nil || r.store == nil {
		return nil, errors.New("server: executor registry is not initialized")
	}
	return r.store.GetExecutor(ctx, executorID)
}

// LauncherSubscription 表示一条 launcher SSE 连接的路由订阅句柄。
type LauncherSubscription struct {
	ExecutorID string
	sub        *subscriber
	channel    string
	once       sync.Once
}

// LauncherRouter 按 executor_id 维护定向订阅，并精确路由 launch/wake/cancel 帧。
type LauncherRouter interface {
	Subscribe(ctx context.Context, executorID string) (*LauncherSubscription, error)
	Unsubscribe(ctx context.Context, subscription *LauncherSubscription) error
	RouteLaunch(ctx context.Context, task *model.Task, payload []byte)
	RouteWake(ctx context.Context, task *model.Task, payload []byte)
	RouteCancel(ctx context.Context, task *model.Task, payload []byte)
	RouteHelperRequest(ctx context.Context, executorID string, payload []byte)
	RouteHelperCancel(ctx context.Context, executorID string, payload []byte)
}

// DefaultLauncherRouter 是 LauncherRouter 的默认进程内实现。
type DefaultLauncherRouter struct {
	hub      *hub
	registry ExecutorRegistry
	mu       sync.Mutex
	counts   map[string]int
}

// newDefaultLauncherRouter 绑定事件总线与执行器注册中心构造默认路由器。
func newDefaultLauncherRouter(h *hub, registry ExecutorRegistry) *DefaultLauncherRouter {
	return &DefaultLauncherRouter{
		hub:      h,
		registry: registry,
		counts:   make(map[string]int),
	}
}

// launcherExecutorChannel 返回执行器定向通道名；空 executor_id 对应历史默认广播通道。
func launcherExecutorChannel(executorID string) string {
	executorID = strings.TrimSpace(executorID)
	if executorID == "" {
		return eventChannelLauncher
	}
	return eventChannelLauncher + ":" + executorID
}

// Subscribe 为 executorID 建立路由订阅；非空 executor 建连即续活为 online。
func (r *DefaultLauncherRouter) Subscribe(ctx context.Context, executorID string) (*LauncherSubscription, error) {
	if r == nil || r.hub == nil {
		return nil, errors.New("server: launcher router is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	executorID = strings.TrimSpace(executorID)
	if executorID != "" {
		if r.registry == nil {
			return nil, errors.New("server: executor registry is not initialized")
		}
		if err := r.ensureOnline(ctx, executorID); err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.counts[executorID]++
		r.mu.Unlock()
	}
	channel := launcherExecutorChannel(executorID)
	sub := r.hub.subscribe(channel)
	return &LauncherSubscription{ExecutorID: executorID, sub: sub, channel: channel}, nil
}

// ensureOnline 在已有记录时续活，缺失时自动登记最小执行器记录。
func (r *DefaultLauncherRouter) ensureOnline(ctx context.Context, executorID string) error {
	_, err := r.registry.Heartbeat(ctx, executorID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, model.ErrNotFound) {
		return err
	}
	_, err = r.registry.Register(ctx, model.ExecutorRecord{
		ExecutorID:  executorID,
		DisplayName: executorID,
		Kind:        "unknown",
	})
	return err
}

// Unsubscribe 移除一条连接；同一 executor 的最后一条连接关闭时自动标为 offline。
func (r *DefaultLauncherRouter) Unsubscribe(ctx context.Context, subscription *LauncherSubscription) error {
	if subscription == nil || r == nil || r.hub == nil {
		return nil
	}
	var result error
	subscription.once.Do(func() {
		r.hub.unsubscribe(subscription.channel, subscription.sub)
		if subscription.ExecutorID == "" {
			return
		}
		r.mu.Lock()
		if r.counts[subscription.ExecutorID] > 0 {
			r.counts[subscription.ExecutorID]--
		}
		last := r.counts[subscription.ExecutorID] <= 0
		if last {
			delete(r.counts, subscription.ExecutorID)
		}
		r.mu.Unlock()
		if last && r.registry != nil {
			offlineCtx := ctx
			if offlineCtx == nil {
				offlineCtx = context.Background()
			}
			err := r.registry.MarkOffline(offlineCtx, subscription.ExecutorID)
			if err != nil && !errors.Is(err, model.ErrNotFound) {
				result = err
			}
		}
	})
	return result
}

// RouteLaunch 路由 launch_session 帧。
func (r *DefaultLauncherRouter) RouteLaunch(ctx context.Context, task *model.Task, payload []byte) {
	r.route(ctx, "launch_session", task, payload)
}

// RouteWake 路由 wake_session 帧。
func (r *DefaultLauncherRouter) RouteWake(ctx context.Context, task *model.Task, payload []byte) {
	r.route(ctx, "wake_session", task, payload)
}

// RouteCancel 路由 cancel_session 帧。
func (r *DefaultLauncherRouter) RouteCancel(ctx context.Context, task *model.Task, payload []byte) {
	r.route(ctx, "cancel_session", task, payload)
}

// RouteHelperRequest 定向推送 helper_request；helper 必须绑定目标执行器，绝不广播。
func (r *DefaultLauncherRouter) RouteHelperRequest(_ context.Context, executorID string, payload []byte) {
	r.routeExecutor(executorID, "helper_request", payload)
}

// RouteHelperCancel 定向推送 helper_cancel，仅发往 launcher:<executorID>。
func (r *DefaultLauncherRouter) RouteHelperCancel(_ context.Context, executorID string, payload []byte) {
	r.routeExecutor(executorID, "helper_cancel", payload)
}

// routeExecutor 向指定执行器的定向通道投递一帧；空执行器不投递。
func (r *DefaultLauncherRouter) routeExecutor(executorID, name string, payload []byte) {
	if r == nil || r.hub == nil {
		return
	}
	executorID = strings.TrimSpace(executorID)
	if executorID == "" {
		return
	}
	r.hub.publish(launcherExecutorChannel(executorID), frame{name: name, data: payload})
}

// launcherHelperDispatcher 把 helper.Broker 的 Dispatcher 接口适配到 LauncherRouter。
type launcherHelperDispatcher struct {
	router LauncherRouter
}

// SendHelperRequest 定向投递 helper_request 帧。
func (d *launcherHelperDispatcher) SendHelperRequest(ctx context.Context, executorID string, payload []byte) error {
	if d == nil || d.router == nil {
		return errors.New("server: launcher router is not initialized")
	}
	d.router.RouteHelperRequest(ctx, executorID, payload)
	return nil
}

// SendHelperCancel 定向投递 helper_cancel 帧。
func (d *launcherHelperDispatcher) SendHelperCancel(ctx context.Context, executorID string, payload []byte) error {
	if d == nil || d.router == nil {
		return errors.New("server: launcher router is not initialized")
	}
	d.router.RouteHelperCancel(ctx, executorID, payload)
	return nil
}

// route 实现定向投递：有 target_executor 时只发对应定向通道；为空时兼容广播到
// 默认通道与所有在线定向通道，确保历史未指定执行器的任务不被遗漏。
func (r *DefaultLauncherRouter) route(_ context.Context, name string, task *model.Task, payload []byte) {
	if r == nil || r.hub == nil {
		return
	}
	f := frame{name: name, data: payload}
	target := ""
	if task != nil {
		target = strings.TrimSpace(task.TargetExecutor)
	}
	if target != "" {
		r.hub.publish(launcherExecutorChannel(target), f)
		return
	}
	r.hub.publish(eventChannelLauncher, f)
	r.mu.Lock()
	executorIDs := make([]string, 0, len(r.counts))
	for executorID := range r.counts {
		executorIDs = append(executorIDs, executorID)
	}
	r.mu.Unlock()
	for _, executorID := range executorIDs {
		r.hub.publish(launcherExecutorChannel(executorID), f)
	}
}
