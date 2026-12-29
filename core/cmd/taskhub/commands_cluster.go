package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
	clusterauth "github.com/744855705/agent-taskhub/core/internal/auth"
	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/server"
)

// defaultInstallDir 返回服务端二进制的默认安装目录（~/.local/bin）。
func defaultInstallDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, ".local", "bin"), nil
}

// installedTaskhubName 返回当前平台的 taskhub 可执行文件名。
func installedTaskhubName() string {
	if runtime.GOOS == "windows" {
		return "taskhub.exe"
	}
	return "taskhub"
}

// cmdInstall 用纯 Go 原子安装当前服务端二进制（幂等，不降级、不覆盖配置）。
func cmdInstall(args []string) int {
	fs := newCommand("install")
	dir := fs.String("dir", "", "安装目录（默认 ~/.local/bin）")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	targetDir := strings.TrimSpace(*dir)
	if targetDir == "" {
		resolved, err := defaultInstallDir()
		if err != nil {
			return fail(err)
		}
		targetDir = resolved
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fail(fmt.Errorf("create install dir %q: %w", targetDir, err))
	}
	target := filepath.Join(targetDir, installedTaskhubName())
	src, err := os.Executable()
	if err != nil {
		return fail(fmt.Errorf("locate current executable: %w", err))
	}
	if resolved, resolveErr := filepath.EvalSymlinks(src); resolveErr == nil {
		src = resolved
	}
	if srcInfo, srcErr := os.Stat(src); srcErr == nil {
		if targetInfo, targetErr := os.Stat(target); targetErr == nil && os.SameFile(srcInfo, targetInfo) {
			return printJSON(map[string]any{
				"ok":                true,
				"action":            string(agentcli.InstallActionSkipped),
				"target_path":       target,
				"source_path":       src,
				"installed_version": daemon.Version,
				"already_in_place":  true,
			})
		}
	}
	result, err := agentcli.InstallBinaryIdempotent(src, target, daemon.Version)
	if err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":                true,
		"action":            string(result.Action),
		"target_path":       result.TargetPath,
		"source_path":       result.SourcePath,
		"source_version":    result.SourceVersion,
		"installed_version": result.InstalledVersion,
		"previous_version":  result.PreviousVersion,
		"version":           daemon.Version,
	})
}

// cmdUninstall 移除已安装的 taskhub 二进制，保留 ~/.taskhub 数据目录。
func cmdUninstall(args []string) int {
	fs := newCommand("uninstall")
	dir := fs.String("dir", "", "安装目录（默认 ~/.local/bin）")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	targetDir := strings.TrimSpace(*dir)
	if targetDir == "" {
		resolved, err := defaultInstallDir()
		if err != nil {
			return fail(err)
		}
		targetDir = resolved
	}
	target := filepath.Join(targetDir, installedTaskhubName())
	removed, err := agentcli.UninstallBinaryIdempotent(target)
	if err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":             true,
		"removed":        removed,
		"target_path":    target,
		"data_preserved": true,
	})
}

// cmdGit 分发 `taskhub git ...` 子命令。
func cmdGit(args []string) int {
	if len(args) < 2 || !strings.EqualFold(args[0], "hook") || !strings.EqualFold(args[1], "pre-receive") {
		return fail(errors.New("usage: taskhub git hook pre-receive"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err := server.RunPreReceiveHook(ctx, server.PreReceiveHookOptions{
		HomeDir: daemon.HomeDir(),
		Stdin:   os.Stdin,
		Getenv:  os.Getenv,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "taskhub pre-receive: %v\n", err)
		return exitError
	}
	return exitOK
}

// cmdAuth 分发 `taskhub auth ...` 子命令群。
func cmdAuth(args []string) int {
	if len(args) == 0 {
		return fail(errors.New("usage: taskhub auth <init|session|node> ..."))
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "init":
		return cmdAuthInit(rest)
	case "session":
		return cmdAuthSession(rest)
	case "node":
		return cmdAuthNode(rest)
	default:
		return fail(fmt.Errorf("unknown auth subcommand %q", sub))
	}
}

// openLocalAuth 打开本机 ~/.taskhub/taskhub.db 并构造鉴权服务。
func openLocalAuth() (*db.Store, *clusterauth.Service, error) {
	home := daemon.HomeDir()
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create taskhub home %q: %w", home, err)
	}
	store, err := db.Open(filepath.Join(home, "taskhub.db"))
	if err != nil {
		return nil, nil, err
	}
	return store, clusterauth.NewService(store), nil
}

// probeEnv 探测本地服务是否可达；不可达时返回 false 走离线直连数据库。
func probeEnv() (*env, bool) {
	e, err := loadEnv()
	if err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !daemon.ProbeHealth(ctx, e.baseURL) {
		return e, false
	}
	return e, true
}

// callAndPrintNoStart 对已确认在线的服务发起一次调用（不触发自动拉起）。
func callAndPrintNoStart(e *env, role, method, path string, body any) int {
	ctx, cancel := context.WithTimeout(context.Background(), apiTimeout)
	defer cancel()
	var out any
	if err := e.client(role).WithTimeout(apiTimeout).Call(ctx, method, path, body, &out); err != nil {
		return fail(err)
	}
	return printJSON(out)
}

// cmdAuthInit 初始化/重置本机 Admin Key（明文只输出一次，数据库仅存哈希）。
func cmdAuthInit(args []string) int {
	fs := newCommand("auth init")
	key := fs.String("key", "", "可选：指定 Admin Key（缺省自动生成高熵密钥）")
	force := fs.Bool("force", false, "已初始化时强制重置 Admin Key")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	store, svc, err := openLocalAuth()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	initialized, err := svc.IsAdminInitialized(ctx)
	if err != nil {
		return fail(err)
	}
	if initialized && !*force {
		return fail(errors.New("admin key already initialized; rerun with --force to reset"))
	}
	raw := strings.TrimSpace(*key)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("TASKHUB_ADMIN_KEY"))
	}
	generated, err := svc.InitAdminKey(ctx, raw)
	if err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":          true,
		"admin_id":    clusterauth.DefaultAdminID,
		"admin_key":   generated,
		"initialized": true,
		"reset":       initialized,
		"hint":        "store this admin_key safely; only its salted hash is kept in taskhub.db",
	})
}

// cmdAuthSession 管理本机 Admin Session（离线直连数据库）。
func cmdAuthSession(args []string) int {
	if len(args) == 0 {
		return fail(errors.New("usage: taskhub auth session <list|revoke> ..."))
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	store, svc, err := openLocalAuth()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	switch sub {
	case "list":
		sessions, err := svc.ListActiveSessions(ctx)
		if err != nil {
			return fail(err)
		}
		views := make([]map[string]any, 0, len(sessions))
		for _, sess := range sessions {
			views = append(views, map[string]any{
				"session_id":   sess.SessionID,
				"admin_id":     sess.AdminID,
				"created_at":   sess.CreatedAt,
				"expires_at":   sess.ExpiresAt,
				"last_seen_at": sess.LastSeenAt,
			})
		}
		return printJSON(map[string]any{
			"ok":       true,
			"sessions": views,
			"count":    len(views),
		})
	case "revoke":
		fs := newCommand("auth session revoke")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return fail(err)
		}
		if err := requirePositional(pos, 1, "taskhub auth session revoke <session-id>"); err != nil {
			return fail(err)
		}
		if err := svc.RevokeSession(ctx, pos[0]); err != nil {
			return fail(err)
		}
		return printJSON(map[string]any{
			"ok":         true,
			"session_id": pos[0],
			"revoked":    true,
		})
	default:
		return fail(fmt.Errorf("unknown auth session subcommand %q", sub))
	}
}

// cmdAuthNode 管理节点授权（优先走在线服务以触发通道 A 推送，离线回退数据库）。
func cmdAuthNode(args []string) int {
	if len(args) == 0 {
		return fail(errors.New("usage: taskhub auth node <list|approve|pairing-code|rotate|revoke> ..."))
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "list":
		return cmdAuthNodeList(rest)
	case "approve":
		return cmdAuthNodeApprove(rest)
	case "pairing-code":
		return cmdAuthNodePairingCode(rest)
	case "rotate":
		return cmdAuthNodeRotate(rest)
	case "revoke":
		return cmdAuthNodeRevoke(rest)
	default:
		return fail(fmt.Errorf("unknown auth node subcommand %q", sub))
	}
}

// cmdAuthNodeList 列出节点（支持 status/role/online/q 筛选）。
func cmdAuthNodeList(args []string) int {
	fs := newCommand("auth node list")
	status := fs.String("status", "", "节点状态筛选")
	role := fs.String("role", "", "角色筛选：architect|executor")
	online := fs.String("online", "", "在线筛选：true|false")
	query := fs.String("q", "", "按 node_id/hostname/host_app/agent_id 模糊搜索")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	if e, reachable := probeEnv(); reachable {
		params := make([]string, 0, 4)
		if v := strings.TrimSpace(*status); v != "" {
			params = append(params, "status="+escapePath(v))
		}
		if v := strings.TrimSpace(*role); v != "" {
			params = append(params, "role="+escapePath(v))
		}
		if v := strings.TrimSpace(*online); v != "" {
			params = append(params, "online="+escapePath(v))
		}
		if v := strings.TrimSpace(*query); v != "" {
			params = append(params, "q="+escapePath(v))
		}
		path := "/api/v1/auth/nodes"
		if len(params) > 0 {
			path += "?" + strings.Join(params, "&")
		}
		return callAndPrintNoStart(e, roleArchitect, http.MethodGet, path, nil)
	}
	filter := db.NodeFilter{
		Status: strings.TrimSpace(*status),
		Role:   strings.TrimSpace(*role),
		Query:  strings.TrimSpace(*query),
	}
	if raw := strings.ToLower(strings.TrimSpace(*online)); raw != "" {
		switch raw {
		case "1", "true", "yes":
			value := true
			filter.Online = &value
		case "0", "false", "no":
			value := false
			filter.Online = &value
		default:
			return fail(errors.New("--online must be true or false"))
		}
	}
	store, _, err := openLocalAuth()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = store.Close() }()
	nodes, err := store.ListAgentNodes(context.Background(), filter)
	if err != nil {
		return fail(err)
	}
	if nodes == nil {
		nodes = []db.AgentNode{}
	}
	return printJSON(map[string]any{
		"ok":    true,
		"nodes": nodes,
		"count": len(nodes),
	})
}

// nodeTTLFlag 解析 --ttl（秒）并转换为 time.Duration。
func nodeTTLFlag(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// cmdAuthNodeApprove 一键授权节点并签发/推送 Node Token。
func cmdAuthNodeApprove(args []string) int {
	fs := newCommand("auth node approve")
	ttl := fs.Int("ttl", 0, "令牌有效期（秒，0 为长期有效）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub auth node approve <node-id>"); err != nil {
		return fail(err)
	}
	nodeID := pos[0]
	body := map[string]any{}
	if *ttl > 0 {
		body["ttl_seconds"] = *ttl
	}
	if e, reachable := probeEnv(); reachable {
		return callAndPrintNoStart(e, roleArchitect, http.MethodPost, "/api/v1/auth/nodes/"+escapePath(nodeID)+"/approve", body)
	}
	store, svc, err := openLocalAuth()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = store.Close() }()
	token, cred, err := svc.ApproveNode(context.Background(), nodeID, clusterauth.DefaultAdminID, nodeTTLFlag(*ttl))
	if err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":            true,
		"node_id":       nodeID,
		"role":          cred.Role,
		"node_token":    token,
		"credential_id": cred.CredentialID,
		"fingerprint":   cred.Fingerprint,
		"status":        "authorized",
		"pushed":        false,
		"offline":       true,
	})
}

// cmdAuthNodePairingCode 生成一次性 Pairing Code。
func cmdAuthNodePairingCode(args []string) int {
	fs := newCommand("auth node pairing-code")
	role := fs.String("role", "", "可选：覆盖节点角色")
	ttl := fs.Int("ttl", 0, "配对码有效期（秒，0 为默认）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub auth node pairing-code <node-id>"); err != nil {
		return fail(err)
	}
	nodeID := pos[0]
	body := map[string]any{}
	if v := strings.TrimSpace(*role); v != "" {
		body["role"] = v
	}
	if *ttl > 0 {
		body["ttl_seconds"] = *ttl
	}
	if e, reachable := probeEnv(); reachable {
		return callAndPrintNoStart(e, roleArchitect, http.MethodPost, "/api/v1/auth/nodes/"+escapePath(nodeID)+"/pairing-code", body)
	}
	store, svc, err := openLocalAuth()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	node, err := store.GetAgentNode(ctx, nodeID)
	if err != nil {
		return fail(err)
	}
	effectiveRole := strings.TrimSpace(*role)
	if effectiveRole == "" {
		effectiveRole = node.Role
	}
	code, rec, err := svc.CreatePairingCode(ctx, nodeID, effectiveRole, clusterauth.DefaultAdminID, nodeTTLFlag(*ttl))
	if err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":           true,
		"node_id":      rec.NodeID,
		"role":         rec.Role,
		"pairing_code": code,
		"code_id":      rec.CodeID,
		"created_at":   rec.CreatedAt,
		"expires_at":   rec.ExpiresAt,
		"offline":      true,
	})
}

// cmdAuthNodeRotate 轮换节点令牌。
func cmdAuthNodeRotate(args []string) int {
	fs := newCommand("auth node rotate")
	ttl := fs.Int("ttl", 0, "新令牌有效期（秒，0 为长期有效）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub auth node rotate <node-id>"); err != nil {
		return fail(err)
	}
	nodeID := pos[0]
	body := map[string]any{}
	if *ttl > 0 {
		body["ttl_seconds"] = *ttl
	}
	if e, reachable := probeEnv(); reachable {
		return callAndPrintNoStart(e, roleArchitect, http.MethodPost, "/api/v1/auth/nodes/"+escapePath(nodeID)+"/rotate", body)
	}
	store, svc, err := openLocalAuth()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = store.Close() }()
	token, cred, err := svc.RotateNodeToken(context.Background(), nodeID, clusterauth.DefaultAdminID, nodeTTLFlag(*ttl))
	if err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":            true,
		"node_id":       nodeID,
		"role":          cred.Role,
		"node_token":    token,
		"credential_id": cred.CredentialID,
		"fingerprint":   cred.Fingerprint,
		"status":        "authorized",
		"rotated":       true,
		"offline":       true,
	})
}

// cmdAuthNodeRevoke 吊销节点令牌。
func cmdAuthNodeRevoke(args []string) int {
	fs := newCommand("auth node revoke")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub auth node revoke <node-id>"); err != nil {
		return fail(err)
	}
	nodeID := pos[0]
	if e, reachable := probeEnv(); reachable {
		return callAndPrintNoStart(e, roleArchitect, http.MethodPost, "/api/v1/auth/nodes/"+escapePath(nodeID)+"/revoke", map[string]any{})
	}
	store, svc, err := openLocalAuth()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = store.Close() }()
	if err := svc.RevokeNode(context.Background(), nodeID, clusterauth.DefaultAdminID); err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":      true,
		"node_id": nodeID,
		"status":  "revoked",
		"revoked": true,
		"offline": true,
	})
}
