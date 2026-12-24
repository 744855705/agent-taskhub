// Package daemon 负责 TaskHub 守护进程的跨平台引导。
//
// 关注点集中在一处：
//   - TASKHUB_HOME / TASKHUB_ADDR / TASKHUB_URL / TASKHUB_NO_AUTOSTART 的唯一解析口径；
//   - 双 Token（architect.token / executor.token）的首次生成与读写；
//   - 150ms 探活 → 排他文件锁 → 二次探活 → 脱离父进程组拉起 → 等 /health 就绪；
//   - daemon.json 运维元数据，以及 CLI 与 MCP 复用的 HTTP 客户端。
package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Version 是当前二进制版本号，/api/v1/health 与 daemon.json 共用同一口径。
var Version = "0.1.0"

const (
	// DefaultAddr 是未显式配置时绑定的默认地址：仅回环，绝不对外监听。
	DefaultAddr = "127.0.0.1:7420"

	// ArchitectTokenFile / ExecutorTokenFile 是双 Token 的落盘文件名。
	ArchitectTokenFile = "architect.token"
	ExecutorTokenFile  = "executor.token"

	// LockFileName / InfoFileName / LogFileName 是守护进程的运行时文件。
	LockFileName = "daemon.lock"
	InfoFileName = "daemon.json"
	LogFileName  = "daemon.log"

	// DBFileName 是 SQLite 真值源的文件名（与 server 包保持同一口径）。
	DBFileName = "taskhub.db"

	tokenBytes = 32
	dirMode    = 0o700
	fileMode   = 0o600

	probeTimeout  = 150 * time.Millisecond
	readyTimeout  = 2 * time.Second
	lockTimeout   = 10 * time.Second
	probeInterval = 25 * time.Millisecond

	noAutoStartEnv = "TASKHUB_NO_AUTOSTART"
)

// Info 是 daemon.json 的内容：看板与 status 子命令据此展示守护进程身份。
type Info struct {
	PID       int    `json:"pid"`
	Addr      string `json:"addr"`
	URL       string `json:"url"`
	Version   string `json:"version"`
	StartedAt string `json:"started_at"`
}

// probeClient 专门用于毫秒级探活：超时极短，避免 CLI 启动路径被拖慢。
var probeClient = &http.Client{Timeout: probeTimeout}

// HomeDir 解析 TASKHUB_HOME，缺省为 ~/.taskhub。
func HomeDir() string {
	if raw := strings.TrimSpace(os.Getenv("TASKHUB_HOME")); raw != "" {
		if resolved, err := expandHome(raw); err == nil {
			return resolved
		}
		return raw
	}
	base, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = "."
	}
	return filepath.Join(base, ".taskhub")
}

// Addr 解析 TASKHUB_ADDR，缺省为 127.0.0.1:7420。
func Addr() string {
	if raw := strings.TrimSpace(os.Getenv("TASKHUB_ADDR")); raw != "" {
		return raw
	}
	return DefaultAddr
}

// BaseURL 解析 TASKHUB_URL，缺省为 http://<Addr>，并去掉尾部斜杠。
func BaseURL() string {
	if raw := strings.TrimSpace(os.Getenv("TASKHUB_URL")); raw != "" {
		return strings.TrimSuffix(raw, "/")
	}
	return "http://" + Addr()
}

// AutoStartDisabled 判断是否禁止 CLI 自动拉起守护进程。
func AutoStartDisabled() bool {
	return strings.TrimSpace(os.Getenv(noAutoStartEnv)) == "1"
}

// NormalizeAddr 校验并规范化监听地址：只允许回环地址，杜绝把控制面暴露到局域网。
func NormalizeAddr(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("daemon: empty listen address")
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		return "", fmt.Errorf("daemon: invalid listen address %q: %w", raw, err)
	}
	if strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("daemon: listen address %q has no port", raw)
	}
	normalizedHost := strings.Trim(strings.ToLower(host), "[]")
	switch normalizedHost {
	case "127.0.0.1", "localhost", "::1":
	default:
		return "", fmt.Errorf("daemon: refusing to listen on %q: TaskHub only binds loopback", raw)
	}
	return net.JoinHostPort(normalizedHost, port), nil
}

// HealthURL 返回指定 base URL 的健康检查地址。
func HealthURL(baseURL string) string {
	return strings.TrimSuffix(baseURL, "/") + "/api/v1/health"
}

// EnsureTokens 确保 homeDir 下的双 Token 存在，返回 architect 与 executor token。
//
// 两者必须不相等：协议层靠它物理隔离「自批」路径。
func EnsureTokens(homeDir string) (architect string, executor string, err error) {
	if strings.TrimSpace(homeDir) == "" {
		return "", "", errors.New("daemon: empty home dir")
	}
	dir, err := filepath.Abs(homeDir)
	if err != nil {
		return "", "", fmt.Errorf("daemon: resolve home %q: %w", homeDir, err)
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return "", "", fmt.Errorf("daemon: create home %q: %w", dir, err)
	}
	architect, err = ensureToken(filepath.Join(dir, ArchitectTokenFile))
	if err != nil {
		return "", "", err
	}
	executor, err = ensureToken(filepath.Join(dir, ExecutorTokenFile))
	if err != nil {
		return "", "", err
	}
	if architect == executor {
		// 历史文件被人工复制成同一值时重签执行器 Token，绝不共用同一凭证。
		executor, err = writeToken(filepath.Join(dir, ExecutorTokenFile))
		if err != nil {
			return "", "", err
		}
	}
	return architect, executor, nil
}

// ReadToken 读取单份 Token；不存在时返回空串而不是错误，便于调用方决定是否自动生成。
func ReadToken(homeDir, name string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(homeDir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("daemon: read token %q: %w", name, err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func ensureToken(path string) (string, error) {
	if raw, err := os.ReadFile(path); err == nil {
		if token := strings.TrimSpace(string(raw)); token != "" {
			return token, nil
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("daemon: read token %q: %w", path, err)
	}
	return writeToken(path)
}

func writeToken(path string) (string, error) {
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("daemon: generate token: %w", err)
	}
	token := hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(token+"\n"), fileMode); err != nil {
		return "", fmt.Errorf("daemon: write token %q: %w", path, err)
	}
	// 某些平台（含 Windows 的部分文件系统）不继承 mode，显式再 chmod 一次。
	if err := os.Chmod(path, fileMode); err != nil {
		return "", fmt.Errorf("daemon: chmod token %q: %w", path, err)
	}
	return token, nil
}

// ProbeHealth 在 150ms 预算内探活 /api/v1/health，返回是否已就绪。
func ProbeHealth(ctx context.Context, baseURL string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, HealthURL(baseURL), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "application/json")
	resp, err := probeClient.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false
	}
	return payload.OK
}

// WaitHealthy 轮询等待服务就绪，超过 timeout 即判定失败。
func WaitHealthy(ctx context.Context, baseURL string, timeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(timeout)
	for {
		if ProbeHealth(ctx, baseURL) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon: %s did not become ready within %s", baseURL, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(probeInterval):
		}
	}
}

// EnsureDaemon 引导守护进程：已存活则复用，否则在排他锁内二次探活后独立拉起。
func EnsureDaemon(ctx context.Context, homeDir, addr string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if AutoStartDisabled() {
		return errors.New("daemon: autostart disabled (" + noAutoStartEnv + "=1) and the server is not running")
	}
	normalized, err := NormalizeAddr(addr)
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(homeDir)
	if err != nil {
		return fmt.Errorf("daemon: resolve home %q: %w", homeDir, err)
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("daemon: create home %q: %w", dir, err)
	}
	baseURL := "http://" + normalized
	if ProbeHealth(ctx, baseURL) {
		return nil
	}

	lock, err := acquireLock(filepath.Join(dir, LockFileName), lockTimeout)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	// 二次探活：另一个 CLI（或 Web/Desktop 双端）可能刚在等锁期间拉起成功。
	if ProbeHealth(ctx, baseURL) {
		return nil
	}
	if _, err := spawnServe(dir, normalized); err != nil {
		return err
	}
	if err := WaitHealthy(ctx, baseURL, readyTimeout); err != nil {
		return err
	}
	return nil
}

// spawnServe 以脱离父进程组的方式拉起 taskhub serve，并把输出重定向到 daemon.log。
func spawnServe(homeDir, addr string) (Info, error) {
	exe, err := os.Executable()
	if err != nil {
		return Info{}, fmt.Errorf("daemon: locate executable: %w", err)
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	logPath := filepath.Join(homeDir, LogFileName)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, fileMode)
	if err != nil {
		return Info{}, fmt.Errorf("daemon: open log %q: %w", logPath, err)
	}
	cmd := exec.Command(exe, "serve", "--addr", addr, "--daemon")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(),
		"TASKHUB_HOME="+homeDir,
		"TASKHUB_ADDR="+addr,
		"TASKHUB_URL=http://"+addr,
		"TASKHUB_DAEMON=1",
	)
	cmd.SysProcAttr = detachSysProcAttr()
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return Info{}, fmt.Errorf("daemon: spawn serve: %w", err)
	}
	pid := cmd.Process.Pid
	_ = logFile.Close()
	// Release 让子进程彻底脱离父进程句柄，父进程退出不会连带杀掉守护进程。
	_ = cmd.Process.Release()
	info := Info{
		PID:       pid,
		Addr:      addr,
		URL:       "http://" + addr,
		Version:   Version,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := WriteInfo(homeDir, info); err != nil {
		return Info{}, err
	}
	return info, nil
}

// WriteInfo 原子写 daemon.json（先写临时文件再 rename，避免读到半截 JSON）。
func WriteInfo(homeDir string, info Info) error {
	raw, err := json.Marshal(info)
	if err != nil {
		return fmt.Errorf("daemon: encode daemon info: %w", err)
	}
	path := filepath.Join(homeDir, InfoFileName)
	tmp, err := os.CreateTemp(homeDir, InfoFileName+".*")
	if err != nil {
		return fmt.Errorf("daemon: create temp daemon info: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("daemon: write daemon info: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("daemon: close daemon info: %w", err)
	}
	if err := os.Chmod(tmpName, fileMode); err != nil {
		return fmt.Errorf("daemon: chmod daemon info: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("daemon: replace daemon info %q: %w", path, err)
	}
	return nil
}

// ReadInfo 读取 daemon.json；不存在时返回 os.ErrNotExist 语义的错误。
func ReadInfo(homeDir string) (Info, error) {
	var info Info
	raw, err := os.ReadFile(filepath.Join(homeDir, InfoFileName))
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return info, fmt.Errorf("daemon: decode daemon info: %w", err)
	}
	return info, nil
}

// StopDaemon 按 daemon.json 记录的 PID 终止守护进程，并清理元数据。
func StopDaemon(ctx context.Context, homeDir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	info, err := ReadInfo(homeDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	path := filepath.Join(homeDir, InfoFileName)
	if info.PID <= 0 || !ProbeHealth(ctx, info.URL) {
		_ = os.Remove(path)
		return nil
	}
	if err := terminateProcess(info.PID); err != nil {
		return fmt.Errorf("daemon: terminate pid %d: %w", info.PID, err)
	}
	deadline := time.Now().Add(readyTimeout * 2)
	for ProbeHealth(ctx, info.URL) {
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon: pid %d did not exit within %s", info.PID, readyTimeout*2)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(probeInterval):
		}
	}
	_ = os.Remove(path)
	return nil
}

// expandHome 展开 ~ 前缀并转成绝对路径。
func expandHome(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", errors.New("daemon: empty path")
	}
	if strings.HasPrefix(trimmed, "~") {
		base, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("daemon: resolve home dir: %w", err)
		}
		trimmed = filepath.Join(base, strings.TrimPrefix(trimmed, "~"))
	}
	return filepath.Abs(trimmed)
}
