package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/procutil"
	"github.com/744855705/agent-taskhub/core/internal/server"
)

// cmdServe 启动 HTTP/SSE 服务。--daemon 由自拉起路径传入，仅影响日志措辞。
func cmdServe(args []string) int {
	fs := newCommand("serve")
	addr := fs.String("addr", "", "兼容旧参数：监听地址（仅回环），默认取 TASKHUB_ADDR")
	listen := fs.String("listen", "", "显式监听地址（默认 127.0.0.1:7420；跨机可传 0.0.0.0:7420）")
	daemonMode := fs.Bool("daemon", false, "以守护进程方式运行（由 taskhub up/ui 自拉起时使用）")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	home := daemon.HomeDir()
	var (
		normalized string
		err        error
	)
	switch {
	case strings.TrimSpace(*listen) != "":
		// 显式 --listen 允许 0.0.0.0 / 内网 IP 跨机监听；缺省与旧 --addr 仍只允许回环。
		normalized, err = daemon.NormalizeServeAddr(*listen)
	default:
		listenAddr := strings.TrimSpace(*addr)
		if listenAddr == "" {
			listenAddr = daemon.Addr()
		}
		normalized, err = daemon.NormalizeAddr(listenAddr)
	}
	if err != nil {
		return fail(err)
	}
	architect, executor, err := daemon.EnsureTokens(home)
	if err != nil {
		return fail(err)
	}
	logger := log.New(os.Stderr, "taskhub: ", log.LstdFlags)
	srv, err := server.New(server.Options{
		HomeDir:        home,
		Addr:           normalized,
		Version:        daemon.Version,
		ArchitectToken: architect,
		ExecutorToken:  executor,
		Logger:         logger,
	})
	if err != nil {
		return fail(err)
	}
	defer func() { _ = srv.Close() }()

	// 启动自愈：对账失败不阻断服务（可用性优先），但必须写日志留痕。
	if report, reconcileErr := srv.Reconcile(context.Background()); reconcileErr != nil {
		logger.Printf("startup reconcile failed: %v", reconcileErr)
	} else {
		logger.Printf("startup reconcile: observers_detached=%d aborted_merges=%d reverted=%d pending_plans=%d pending_submits=%d",
			report.DetachedObservers, len(report.AbortedMerges), len(report.RevertedTasks),
			len(report.PendingPlans), len(report.PendingSubmits))
	}

	listener, err := net.Listen("tcp", normalized)
	if err != nil {
		return fail(fmt.Errorf("listen on %s: %w", normalized, err))
	}
	baseURL := "http://" + normalized
	info := daemon.Info{
		PID:       os.Getpid(),
		Addr:      normalized,
		URL:       baseURL,
		Version:   daemon.Version,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := daemon.WriteInfo(home, info); err != nil {
		logger.Printf("write daemon.json: %v", err)
	}
	defer func() { _ = os.Remove(filepath.Join(home, daemon.InfoFileName)) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *daemonMode {
		logger.Printf("daemon listening on %s (home %s)", normalized, home)
	} else {
		fmt.Fprintf(os.Stdout, "{\"ok\":true,\"addr\":%q,\"url\":%q,\"home\":%q,\"pid\":%d}\n", normalized, baseURL, home, os.Getpid())
	}
	if err := srv.Serve(ctx, listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fail(err)
	}
	return exitOK
}

// cmdUp 确保守护进程在跑（必要时自拉起），输出守护元数据。
func cmdUp(args []string) int {
	fs := newCommand("up")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	ctx, cancel := withTimeout()
	defer cancel()
	alreadyRunning := daemon.ProbeHealth(ctx, e.baseURL)
	if err := e.ensureServer(ctx); err != nil {
		return fail(err)
	}
	info, infoErr := daemon.ReadInfo(e.home)
	if infoErr != nil {
		info = daemon.Info{Addr: e.addr, URL: e.baseURL, Version: daemon.Version}
	}
	payload := map[string]any{
		"ok":      true,
		"url":     e.baseURL,
		"addr":    e.addr,
		"home":    e.home,
		"pid":     info.PID,
		"version": daemon.Version,
		"started": !alreadyRunning,
		"daemon":  info,
	}
	if healthInfo, ok := daemon.ProbeHealthInfo(ctx, e.baseURL); ok && daemon.VersionDrifted(healthInfo.Version) {
		payload["version_drift"] = true
		payload["drift_hint"] = driftHint(healthInfo.Version)
	}
	return printJSON(payload)
}

// cmdDown 按 daemon.json 记录的 PID 停止守护进程。
func cmdDown(args []string) int {
	fs := newCommand("down")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	running := daemon.ProbeHealth(context.Background(), e.baseURL)
	if err := daemon.StopDaemon(context.Background(), e.home); err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":      true,
		"stopped": running,
		"url":     e.baseURL,
		"home":    e.home,
	})
}

// cmdStatus 汇报守护进程与数据库状态（服务不在跑也照常输出 JSON，不报错）。
func cmdStatus(args []string) int {
	fs := newCommand("status")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	ctx, cancel := withTimeout()
	defer cancel()
	healthInfo, healthy := daemon.ProbeHealthInfo(ctx, e.baseURL)
	payload := map[string]any{
		"ok":      true,
		"running": healthy,
		"url":     e.baseURL,
		"addr":    e.addr,
		"home":    e.home,
		"version": daemon.Version,
		"db":      filepath.Join(e.home, daemon.DBFileName),
	}
	if info, infoErr := daemon.ReadInfo(e.home); infoErr == nil {
		payload["daemon"] = info
	}
	if healthy {
		status, raw, err := e.client(roleArchitect).Do(ctx, http.MethodGet, "/api/v1/health", nil)
		if err == nil && status == http.StatusOK {
			var health map[string]any
			if json.Unmarshal(raw, &health) == nil {
				payload["health"] = health
			}
		}
		if daemon.VersionDrifted(healthInfo.Version) {
			payload["version_drift"] = true
			payload["drift_hint"] = driftHint(healthInfo.Version)
		}
	}
	return printJSON(payload)
}

// driftHint 生成版本漂移的统一修复提示。
func driftHint(runningVersion string) string {
	return fmt.Sprintf("daemon version %s differs from CLI %s; run 'taskhub restart'", runningVersion, daemon.Version)
}

// cmdRestart 平滑重启守护进程：切换到当前二进制版本并返回新进程信息。
func cmdRestart(args []string) int {
	fs := newCommand("restart")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	ctx, cancel := withTimeout()
	defer cancel()
	previousVersion, info, err := daemon.RestartDaemon(ctx, e.home, e.addr)
	if err != nil {
		return fail(err)
	}
	url := strings.TrimSpace(info.URL)
	if url == "" {
		url = e.baseURL
	}
	return printJSON(map[string]any{
		"ok":               true,
		"previous_version": previousVersion,
		"version":          info.Version,
		"pid":              info.PID,
		"url":              url,
	})
}

// cmdUI 确保守护进程在跑并打印看板 URL（--open 时尝试打开浏览器）。
func cmdUI(args []string) int {
	fs := newCommand("ui")
	open := fs.Bool("open", false, "在默认浏览器中打开看板")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	ctx, cancel := withTimeout()
	defer cancel()
	if err := e.ensureServer(ctx); err != nil {
		return fail(err)
	}
	opened := false
	if *open {
		if err := openURL(e.baseURL); err == nil {
			opened = true
		}
	}
	return printJSON(map[string]any{
		"ok":     true,
		"url":    e.baseURL,
		"opened": opened,
	})
}

// cmdRecover 触发容灾对账与离线暂存补交。
func cmdRecover(args []string) int {
	fs := newCommand("recover")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/recover", nil)
}

// cmdNotifyTest 发送一条强制测试推送。
func cmdNotifyTest(args []string) int {
	fs := newCommand("notify-test")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/notifiers/test", nil)
}

// openURL 用平台默认方式打开 URL；失败只作为提示，不影响命令结果。
func openURL(target string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
		procutil.HideWindow(cmd)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	return cmd.Start()
}

// cmdMCP 启动分角色 stdio MCP Server。
func cmdMCP(args []string) int {
	fs := newCommand("mcp")
	role := fs.String("role", "", "architect 或 executor")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	normalizedRole := strings.TrimSpace(*role)
	if normalizedRole != roleArchitect && normalizedRole != roleExecutor {
		return fail(errors.New("--role must be architect or executor"))
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	// MCP 只在工具调用时才真正访问服务；这里做一次尽力而为的引导，失败不阻断 tools/list。
	bootstrapCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = e.ensureServer(bootstrapCtx)
	cancel()
	architect := ""
	if normalizedRole == roleArchitect {
		architect = e.architectID
	}
	server, err := mcpNew(normalizedRole, e.baseURL, e.token(normalizedRole), architect)
	if err != nil {
		return fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := server.Serve(ctx); err != nil {
		return fail(err)
	}
	return exitOK
}
