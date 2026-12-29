package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
	"github.com/744855705/agent-taskhub/core/internal/agentui"
	"github.com/744855705/agent-taskhub/core/internal/mcp"
	"github.com/744855705/agent-taskhub/core/internal/mgit"
)

// ---- version ----

func cmdVersion(e *env, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("version does not accept arguments")
	}
	return printJSON(e.stdout, map[string]any{
		"ok":               true,
		"binary":           binaryName,
		"version":          e.version,
		"protocol_version": e.protocol,
		"capabilities":     capabilities,
	})
}

// ---- register / unregister / agents ----

func cmdRegister(ctx context.Context, e *env, args []string) error {
	fs := newCommand("register")
	host := fs.String("host", "", "宿主标识")
	role := fs.String("role", "", "architect 或 executor")
	hostConfig := fs.String("host-config", "", "宿主配置目录")
	workspaces := fs.String("workspaces", "", "以逗号分隔的工作区路径")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("register does not accept positional arguments")
	}
	if err := requireString("host", *host); err != nil {
		return err
	}
	if err := requireString("role", *role); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	agent, err := store.RegisterAgent(agentcli.AgentIdentity{
		Host:          strings.TrimSpace(*host),
		Role:          strings.ToLower(strings.TrimSpace(*role)),
		HostConfigDir: strings.TrimSpace(*hostConfig),
		Workspaces:    splitCSV(*workspaces),
	})
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "agent": agent})
}

func cmdUnregister(ctx context.Context, e *env, args []string) error {
	fs := newCommand("unregister")
	agentID := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("unregister does not accept positional arguments")
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	if err := store.UnregisterAgent(strings.TrimSpace(*agentID)); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "unregistered": strings.TrimSpace(*agentID)})
}

func cmdAgents(ctx context.Context, e *env, args []string) error {
	fs := newCommand("agents")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("agents does not accept positional arguments")
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	agents, err := store.ListAgents()
	if err != nil {
		return err
	}
	hubs, err := store.ListHubs()
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(agents))
	for _, agent := range agents {
		states := make([]map[string]any, 0, len(hubs))
		for _, hub := range hubs {
			state := map[string]any{"hub_id": hub.HubID, "alias": hub.Alias, "authorized": false}
			if _, err := store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
				state["authorized"] = true
			}
			states = append(states, state)
		}
		out = append(out, map[string]any{
			"agent_id":        agent.AgentID,
			"host":            agent.Host,
			"role":            agent.Role,
			"host_config_dir": agent.HostConfigDir,
			"workspaces":      agent.Workspaces,
			"hubs":            states,
		})
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "agents": out})
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// ---- hub ----

func cmdHub(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: taskhub-agent hub add|pair|wait-auth|list|test|use|remove ...")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "add":
		return cmdHubAdd(e, rest)
	case "list":
		return cmdHubList(e, rest)
	case "use":
		return cmdHubUse(e, rest)
	case "remove":
		return cmdHubRemove(e, rest)
	case "pair":
		return cmdHubPair(ctx, e, rest)
	case "wait-auth":
		return cmdHubWaitAuth(ctx, e, rest)
	case "test":
		return cmdHubTest(ctx, e, rest)
	default:
		return fmt.Errorf("unknown hub subcommand %q", sub)
	}
}

func cmdHubAdd(e *env, args []string) error {
	fs := newCommand("hub add")
	name := fs.String("name", "", "Hub 别名")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "taskhub-agent hub add <url> [--name <alias>]"); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.AddHub(pos[0], strings.TrimSpace(*name))
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": hub})
}

func cmdHubList(e *env, args []string) error {
	fs := newCommand("hub list")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hubs, err := store.ListHubs()
	if err != nil {
		return err
	}
	agents, err := store.ListAgents()
	if err != nil {
		return err
	}
	defaultAlias := ""
	if def, err := store.DefaultHub(); err == nil && def != nil {
		defaultAlias = def.Alias
	} else if err != nil && !errors.Is(err, agentcli.ErrNoDefaultHub) && !errors.Is(err, agentcli.ErrHubNotFound) {
		return err
	}
	out := make([]map[string]any, 0, len(hubs))
	for _, hub := range hubs {
		states := make([]map[string]any, 0, len(agents))
		for _, agent := range agents {
			state := map[string]any{"agent_id": agent.AgentID, "role": agent.Role, "authorized": false}
			if _, err := store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
				state["authorized"] = true
			}
			states = append(states, state)
		}
		out = append(out, map[string]any{
			"hub_id":     hub.HubID,
			"alias":      hub.Alias,
			"url":        hub.URL,
			"status":     hub.Status,
			"is_default": hub.Alias == defaultAlias,
			"agents":     states,
		})
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "default_hub": defaultAlias, "hubs": out})
}

func cmdHubUse(e *env, args []string) error {
	fs := newCommand("hub use")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "taskhub-agent hub use <alias>"); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.SetDefaultHub(pos[0])
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "default_hub": hub.Alias})
}

func cmdHubRemove(e *env, args []string) error {
	fs := newCommand("hub remove")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "taskhub-agent hub remove <alias>"); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	if err := store.RemoveHub(pos[0]); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "removed": pos[0]})
}

func cmdHubPair(ctx context.Context, e *env, args []string) error {
	fs := newCommand("hub pair")
	agentID := fs.String("agent", "", "身份 ID")
	code := fs.String("code", "", "Pairing Code")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "taskhub-agent hub pair <alias> --agent <agent-id> --code <pairing-code>"); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	if err := requireString("code", *code); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.GetHub(pos[0])
	if err != nil {
		return err
	}
	agent, err := store.GetAgent(strings.TrimSpace(*agentID))
	if err != nil {
		return err
	}
	hubTarget := &hubTarget{Hub: hub, Agent: agent}
	token, err := e.exchangePairingCode(ctx, hub, agent, strings.TrimSpace(*code))
	if err != nil {
		return err
	}
	if err := e.saveNodeToken(hub, agent, token); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": hubTarget.Hub.Alias, "agent_id": agent.AgentID, "authorized": true})
}

func cmdHubWaitAuth(ctx context.Context, e *env, args []string) error {
	fs := newCommand("hub wait-auth")
	agentID := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "taskhub-agent hub wait-auth <alias> --agent <agent-id>"); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.GetHub(pos[0])
	if err != nil {
		return err
	}
	agent, err := store.GetAgent(strings.TrimSpace(*agentID))
	if err != nil {
		return err
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	nodeID, token, err := e.waitForNodeToken(waitCtx, hub, agent, nil)
	if err != nil {
		return err
	}
	if err := e.saveNodeToken(hub, agent, token); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": hub.Alias, "agent_id": agent.AgentID, "node_id": nodeID, "authorized": true})
}

func cmdHubTest(ctx context.Context, e *env, args []string) error {
	fs := newCommand("hub test")
	agentID := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "taskhub-agent hub test <alias> --agent <agent-id>"); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hub, err := store.GetHub(pos[0])
	if err != nil {
		return err
	}
	agent, err := store.GetAgent(strings.TrimSpace(*agentID))
	if err != nil {
		return err
	}
	var credential *agentcli.NodeCredential
	if loaded, err := store.LoadCredential(hub.HubID, agent.AgentID); err == nil {
		credential = loaded
	} else if !errors.Is(err, agentcli.ErrCredentialNotFound) {
		return err
	}
	result, err := e.testHubConnection(ctx, hub, credential)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---- ui ----

func cmdUI(ctx context.Context, e *env, args []string) error {
	fs := newCommand("ui")
	port := fs.Int("port", 0, "监听端口（0 表示随机端口）")
	noOpen := fs.Bool("no-open", false, "不自动打开浏览器")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if *port < 0 || *port > 65535 {
		return fmt.Errorf("--port %d is out of range", *port)
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	ui, err := agentui.New(store)
	if err != nil {
		return err
	}
	ui.SetVersion(e.version)
	listener, baseURL, err := ui.Listen(*port)
	if err != nil {
		return err
	}
	if err := printJSONLine(e.stdout, map[string]any{
		"ok":      true,
		"url":     baseURL,
		"bind":    agentui.LoopbackHost,
		"service": binaryName + " ui",
	}); err != nil {
		_ = listener.Close()
		return err
	}
	if !*noOpen {
		openBrowser(baseURL)
	}
	httpServer := &http.Server{
		Handler:           ui.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		<-errCh
		return nil
	case err := <-errCh:
		return err
	}
}

func openBrowser(target string) {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", target)
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		command = exec.Command("xdg-open", target)
	}
	_ = command.Start()
}

// ---- connect ----

func cmdConnect(ctx context.Context, e *env, args []string) error {
	fs := newCommand("connect")
	agentID := fs.String("agent", "", "身份 ID")
	hubAlias := fs.String("hub", "", "Hub 别名（默认使用默认 Hub）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), strings.TrimSpace(*agentID), false)
	if err != nil {
		return err
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	credential, loadErr := store.LoadCredential(target.Hub.HubID, target.Agent.AgentID)
	if loadErr != nil {
		if !errors.Is(loadErr, agentcli.ErrCredentialNotFound) {
			return loadErr
		}
		nodeID, token, err := e.waitForNodeToken(ctx, target.Hub, target.Agent, func(event map[string]any) error {
			return printJSONLine(e.stdout, map[string]any{
				"event":    "authorization",
				"hub":      target.Hub.Alias,
				"agent_id": target.Agent.AgentID,
				"data":     event,
			})
		})
		if err != nil {
			return err
		}
		if err := e.saveNodeToken(target.Hub, target.Agent, token); err != nil {
			return err
		}
		if err := printJSONLine(e.stdout, map[string]any{
			"event":    "authorized",
			"hub":      target.Hub.Alias,
			"agent_id": target.Agent.AgentID,
			"node_id":  nodeID,
		}); err != nil {
			return err
		}
		credential, err = store.LoadCredential(target.Hub.HubID, target.Agent.AgentID)
		if err != nil {
			return err
		}
	}
	return e.connectLoop(ctx, target, credential, 20*time.Second)
}

func (e *env) connectLoop(ctx context.Context, target *hubTarget, credential *agentcli.NodeCredential, interval time.Duration) error {
	emit := func(event map[string]any) error {
		return printJSONLine(e.stdout, event)
	}
	if err := emit(map[string]any{
		"event":    "connected",
		"hub":      target.Hub.Alias,
		"agent_id": target.Agent.AgentID,
		"role":     target.Agent.Role,
	}); err != nil {
		return err
	}
	heartbeat := func() {
		raw, err := e.apiJSONWithContext(ctx, http.MethodPost, target.Hub.URL, credential.Token, "/api/v1/nodes/hello", helloPayload(target.Agent, e.version))
		if err != nil {
			if ctx.Err() == nil {
				_ = emit(map[string]any{"event": "error", "hub": target.Hub.Alias, "agent_id": target.Agent.AgentID, "error": err.Error()})
			}
			return
		}
		payload, _ := raw.(map[string]any)
		_ = emit(map[string]any{
			"event":    "heartbeat",
			"hub":      target.Hub.Alias,
			"agent_id": target.Agent.AgentID,
			"node_id":  stringField(payload, "node_id"),
			"status":   stringField(payload, "status"),
		})
	}
	heartbeat()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			heartbeat()
		}
	}
}

// ---- mcp ----

func cmdMCP(ctx context.Context, e *env, args []string) error {
	fs := newCommand("mcp")
	agentID := fs.String("agent", "", "身份 ID")
	hubAlias := fs.String("hub", "", "Hub 别名")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if err := requireString("agent", *agentID); err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), strings.TrimSpace(*agentID), true)
	if err != nil {
		return err
	}
	architectID := ""
	if target.Agent.Role == agentcli.RoleArchitect {
		architectID = target.Agent.AgentID
	}
	server, err := mcp.NewWithArchitect(mcp.Role(target.Agent.Role), target.Hub.URL, target.Credential.Token, architectID, os.Stdin, os.Stdout)
	if err != nil {
		return err
	}
	return server.Serve(ctx)
}

// ---- install / uninstall ----

type installMarker struct {
	Version       string   `json:"version"`
	Host          string   `json:"host"`
	Role          string   `json:"role"`
	Files         []string `json:"files,omitempty"`
	DeployedPaths []string `json:"deployed_paths,omitempty"`
	MCPConfig     string   `json:"mcp_config,omitempty"`
	MCPFormat     string   `json:"mcp_format,omitempty"`
	MCPServer     string   `json:"mcp_server,omitempty"`
	DSHProfiles   []string `json:"dsh_profiles,omitempty"`
}

func standardBinaryPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv("TASKHUB_AGENT_INSTALL_DIR")); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		name := binaryName
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		return filepath.Join(abs, name), nil
	}
	if runtime.GOOS == "windows" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(base, binaryName, "bin", binaryName+".exe"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin", binaryName), nil
}

func standardHostPluginDir(host string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "."+host, "taskhub"), nil
}

func cmdInstall(ctx context.Context, e *env, args []string) error {
	fs := newCommand("install")
	pluginDir := fs.String("plugin", "", "插件包解压目录（含 manifest.json）")
	roleFlag := fs.String("role", "", "architect 或 executor")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("install does not accept positional arguments")
	}
	newVersion := e.version
	var manifest *agentcli.Manifest
	if strings.TrimSpace(*pluginDir) != "" {
		absPlugin, err := filepath.Abs(strings.TrimSpace(*pluginDir))
		if err != nil {
			return err
		}
		manifest, err = agentcli.LoadManifest(filepath.Join(absPlugin, "manifest.json"))
		if err != nil {
			return err
		}
		if manifest.PackageType != agentcli.PackageTypePlugin {
			return fmt.Errorf("install --plugin requires a plugin package, got %q", manifest.PackageType)
		}
		if manifest.Host == "" {
			return fmt.Errorf("plugin manifest is missing host")
		}
		newVersion = manifest.Version
		*pluginDir = absPlugin
	} else if strings.TrimSpace(*roleFlag) != "" {
		return fmt.Errorf("--role requires --plugin")
	}

	sourceBinary, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(sourceBinary); err == nil {
		sourceBinary = resolved
	}
	targetBinary, err := standardBinaryPath()
	if err != nil {
		return err
	}
	result := agentcli.InstallResult{
		TargetPath:    targetBinary,
		SourcePath:    sourceBinary,
		SourceVersion: newVersion,
	}
	sourceInfo, sourceErr := os.Stat(sourceBinary)
	targetInfo, targetErr := os.Stat(targetBinary)
	switch {
	case targetErr == nil && sourceErr == nil && os.SameFile(sourceInfo, targetInfo):
		result.Action = agentcli.InstallActionSkipped
		result.InstalledVersion = newVersion
	default:
		installed, err := agentcli.InstallBinaryIdempotent(sourceBinary, targetBinary, newVersion)
		if err != nil {
			return err
		}
		result = installed
	}

	output := map[string]any{"ok": true, "binary": result, "version": newVersion}
	if manifest == nil {
		return printJSON(e.stdout, output)
	}

	role := strings.ToLower(strings.TrimSpace(*roleFlag))
	if role == "" {
		role = strings.ToLower(strings.TrimSpace(manifest.DefaultRole))
	}
	if role != agentcli.RoleArchitect && role != agentcli.RoleExecutor {
		return fmt.Errorf("plugin install requires --role architect or --role executor")
	}
	hostConfigDir, err := standardHostPluginDir(manifest.Host)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(hostConfigDir, 0o700); err != nil {
		return err
	}
	marker := installMarker{Version: newVersion, Host: manifest.Host, Role: role}
	installedFiles := make([]string, 0, len(manifest.Files))
	deployedPaths := make([]string, 0, len(manifest.Files)+1)
	for _, file := range manifest.Files {
		if strings.TrimSpace(file.Host) != "" && strings.ToLower(strings.TrimSpace(file.Host)) != manifest.Host {
			continue
		}
		if strings.TrimSpace(file.Role) != "" && strings.ToLower(strings.TrimSpace(file.Role)) != role {
			continue
		}
		sourceRel := strings.TrimSpace(file.Source)
		if sourceRel == "" {
			sourceRel = strings.TrimSpace(file.Target)
		}
		targetSpec := strings.TrimSpace(file.Target)
		if targetSpec == "" {
			targetSpec = sourceRel
		}
		if sourceRel == "" || targetSpec == "" {
			continue
		}
		base := filepath.Base(targetSpec)
		if base == binaryName || base == binaryName+".exe" {
			continue
		}
		src, err := joinUnder(*pluginDir, sourceRel)
		if err != nil {
			return err
		}
		dst, isHomeTarget, err := resolvePluginTargetPath(hostConfigDir, targetSpec)
		if err != nil {
			return err
		}
		if err := deployPluginEntry(src, dst, file.Executable); err != nil {
			return err
		}
		installedFiles = append(installedFiles, targetSpec)
		if isHomeTarget {
			deployedPaths = append(deployedPaths, dst)
		}
	}
	if manifest.Host == "codex" {
		if bridgeBinPath, err := installCodexBridgeLauncher(hostConfigDir); err == nil && bridgeBinPath != "" {
			deployedPaths = append(deployedPaths, bridgeBinPath)
			output["codex_bridge_bin"] = bridgeBinPath
		}
	}
	if manifest.Host == "dsh" {
		updatedProfiles, err := registerDSHBridgeInProfiles(filepath.Join(hostConfigDir, "dsh-taskhub-bridge"))
		if err != nil {
			return err
		}
		marker.DSHProfiles = updatedProfiles
		output["dsh_profiles"] = updatedProfiles
	}
	marker.Files = installedFiles
	marker.DeployedPaths = deployedPaths

	store, err := e.stateStore()
	if err != nil {
		return err
	}
	agent, err := store.RegisterAgent(agentcli.AgentIdentity{
		Host:          manifest.Host,
		Role:          role,
		HostConfigDir: hostConfigDir,
	})
	if err != nil {
		return err
	}
	output["agent"] = agent

	if manifest.MCPConfig != nil {
		entry := make(map[string]any, len(manifest.MCPConfig.Entry)+2)
		for key, value := range manifest.MCPConfig.Entry {
			entry[key] = value
		}
		command, _ := entry["command"].(string)
		if strings.TrimSpace(command) == "" || strings.TrimSpace(command) == binaryName {
			entry["command"] = targetBinary
		}
		if _, ok := entry["args"]; !ok {
			argsList := []any{"mcp"}
			if defaultHub, err := store.DefaultHub(); err == nil && defaultHub != nil {
				argsList = append(argsList, "--hub", defaultHub.Alias)
			}
			argsList = append(argsList, "--agent", agent.AgentID)
			entry["args"] = argsList
		}
		serverName := manifest.MCPConfig.ServerName
		if strings.TrimSpace(serverName) == "" {
			serverName = "taskhub"
		}
		mcpFormat := strings.ToLower(strings.TrimSpace(manifest.MCPConfig.Format))
		if mcpFormat == "" {
			mcpFormat = "json"
		}
		mcpPath := filepath.Join(hostConfigDir, "mcp.json")
		if strings.TrimSpace(manifest.MCPConfig.ConfigPath) != "" {
			resolved, _, err := resolvePluginTargetPath(hostConfigDir, manifest.MCPConfig.ConfigPath)
			if err != nil {
				return err
			}
			mcpPath = resolved
		}
		switch mcpFormat {
		case "toml":
			if err := safeMergeTOMLMCPConfig(mcpPath, serverName, entry); err != nil {
				return err
			}
		default:
			if err := agentcli.SafeMergeJSONMCPConfig(mcpPath, serverName, entry); err != nil {
				return err
			}
		}
		marker.MCPConfig = mcpPath
		marker.MCPFormat = mcpFormat
		marker.MCPServer = serverName
		output["mcp_config"] = map[string]any{"path": mcpPath, "format": mcpFormat, "server_name": serverName}
	}
	markerPath := filepath.Join(hostConfigDir, "taskhub-agent-install.json")
	if err := writeInstallMarker(markerPath, marker); err != nil {
		return err
	}
	output["manifest"] = map[string]any{
		"package_type":   manifest.PackageType,
		"version":        manifest.Version,
		"host":           manifest.Host,
		"default_role":   manifest.DefaultRole,
		"files":          installedFiles,
		"deployed_paths": deployedPaths,
	}
	return printJSON(e.stdout, output)
}

func cmdUninstall(ctx context.Context, e *env, args []string) error {
	fs := newCommand("uninstall")
	host := fs.String("host", "", "卸载指定宿主的插件与注册项")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("uninstall does not accept positional arguments")
	}
	store, err := e.stateStore()
	if err != nil {
		return err
	}
	hostName := strings.ToLower(strings.TrimSpace(*host))
	if hostName == "" {
		agents, err := store.ListAgents()
		if err != nil {
			return err
		}
		if len(agents) > 0 {
			return fmt.Errorf("still %d registered agent(s); pass --host <host> or unregister them first", len(agents))
		}
		targetBinary, err := standardBinaryPath()
		if err != nil {
			return err
		}
		removed, err := agentcli.UninstallBinaryIdempotent(targetBinary)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, map[string]any{"ok": true, "binary_removed": removed, "target_path": targetBinary})
	}
	agents, err := store.ListAgents()
	if err != nil {
		return err
	}
	removedAgents := make([]string, 0)
	hostConfigDirs := make(map[string]bool)
	for _, agent := range agents {
		if agent.Host != hostName {
			continue
		}
		if strings.TrimSpace(agent.HostConfigDir) != "" {
			hostConfigDirs[agent.HostConfigDir] = true
		}
		if err := store.UnregisterAgent(agent.AgentID); err != nil {
			return err
		}
		removedAgents = append(removedAgents, agent.AgentID)
	}
	if len(removedAgents) == 0 {
		return fmt.Errorf("no registered identity found for host %q", hostName)
	}
	cleanupErrors := make([]string, 0)
	for dir := range hostConfigDirs {
		if err := cleanupHostInstall(dir); err != nil {
			cleanupErrors = append(cleanupErrors, err.Error())
		}
	}
	remaining, err := store.ListAgents()
	if err != nil {
		return err
	}
	binaryRemoved := false
	if len(remaining) == 0 {
		targetBinary, err := standardBinaryPath()
		if err == nil {
			removed, removeErr := agentcli.UninstallBinaryIdempotent(targetBinary)
			if removeErr != nil {
				cleanupErrors = append(cleanupErrors, removeErr.Error())
			} else {
				binaryRemoved = removed
			}
		}
	}
	output := map[string]any{
		"ok":             true,
		"host":           hostName,
		"agents_removed": removedAgents,
		"binary_removed": binaryRemoved,
	}
	if len(cleanupErrors) > 0 {
		output["cleanup_errors"] = cleanupErrors
	}
	return printJSON(e.stdout, output)
}

func writeInstallMarker(path string, marker installMarker) error {
	data, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

func cleanupHostInstall(hostConfigDir string) error {
	markerPath := filepath.Join(hostConfigDir, "taskhub-agent-install.json")
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var marker installMarker
	if err := json.Unmarshal(raw, &marker); err != nil {
		return fmt.Errorf("parse install marker: %w", err)
	}
	for _, rel := range marker.Files {
		if strings.HasPrefix(strings.ReplaceAll(strings.TrimSpace(rel), `\`, "/"), "~/") {
			continue
		}
		path, err := joinUnder(hostConfigDir, rel)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, absPath := range marker.DeployedPaths {
		if strings.TrimSpace(absPath) == "" {
			continue
		}
		if err := os.RemoveAll(absPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if len(marker.DSHProfiles) > 0 {
		if err := unregisterDSHBridgeFromProfiles(marker.DSHProfiles); err != nil {
			return err
		}
	}
	if marker.MCPConfig != "" && marker.MCPServer != "" {
		if marker.MCPFormat == "toml" {
			if err := removeTOMLMCPEntry(marker.MCPConfig, marker.MCPServer); err != nil {
				return err
			}
		} else {
			if err := removeMCPEntry(marker.MCPConfig, marker.MCPServer); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(markerPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(hostConfigDir) // only succeeds when empty
	return nil
}

func resolvePluginTargetPath(hostConfigDir, targetSpec string) (string, bool, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(targetSpec), `\`, "/")
	if strings.HasPrefix(normalized, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false, err
		}
		rel := strings.TrimPrefix(normalized, "~/")
		dst, err := joinUnder(home, filepath.FromSlash(rel))
		if err != nil {
			return "", false, err
		}
		return dst, true, nil
	}
	dst, err := joinUnder(hostConfigDir, filepath.FromSlash(normalized))
	if err != nil {
		return "", false, err
	}
	return dst, false, nil
}

func deployPluginEntry(src, dst string, forceExec bool) error {
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("stat plugin source %q: %w", src, err)
	}
	if !info.IsDir() {
		return copySinglePluginFile(src, dst, info.Mode().Perm(), forceExec)
	}
	// Replace an existing symlink/file at dst before copying a directory tree.
	if existing, err := os.Lstat(dst); err == nil {
		if existing.Mode()&os.ModeSymlink != 0 || !existing.IsDir() {
			if err := os.Remove(dst); err != nil {
				return err
			}
		}
	}
	return filepath.Walk(src, func(path string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := dst
		if rel != "." {
			target = filepath.Join(dst, rel)
		}
		if fi.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copySinglePluginFile(path, target, fi.Mode().Perm(), forceExec)
	})
}

func copySinglePluginFile(src, dst string, mode os.FileMode, forceExec bool) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read plugin file %q: %w", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if forceExec || mode&0o111 != 0 {
		mode = 0o755
	} else if mode == 0 {
		mode = 0o644
	}
	return os.WriteFile(dst, data, mode)
}

func installCodexBridgeLauncher(hostConfigDir string) (string, error) {
	bridgeScript := filepath.Join(hostConfigDir, "codex-taskhub-bridge", "bin", "codex-taskhub-bridge.mjs")
	if _, err := os.Stat(bridgeScript); err != nil {
		return "", nil
	}
	_ = os.Chmod(bridgeScript, 0o755)
	targetBin, err := standardBinaryPath()
	if err != nil {
		return "", err
	}
	binDir := filepath.Dir(targetBin)
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		cmdPath := filepath.Join(binDir, "codex-taskhub-bridge.cmd")
		content := fmt.Sprintf("@echo off\r\nnode \"%s\" %%*\r\n", bridgeScript)
		if err := os.WriteFile(cmdPath, []byte(content), 0o755); err != nil {
			return "", err
		}
		return cmdPath, nil
	}
	linkPath := filepath.Join(binDir, "codex-taskhub-bridge")
	_ = os.Remove(linkPath)
	if err := os.Symlink(bridgeScript, linkPath); err != nil {
		return "", err
	}
	return linkPath, nil
}

func registerDSHBridgeInProfiles(bridgeDir string) ([]string, error) {
	if _, err := os.Stat(bridgeDir); err != nil {
		return nil, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	profilesRoot := filepath.Join(home, ".dsh", "profiles")
	entries, err := os.ReadDir(profilesRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	updated := make([]string, 0)
	fileDep := "file:" + filepath.ToSlash(bridgeDir)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pkgPath := filepath.Join(profilesRoot, entry.Name(), "package.json")
		raw, err := os.ReadFile(pkgPath)
		if err != nil {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		deps, _ := doc["dependencies"].(map[string]any)
		if deps == nil {
			deps = map[string]any{}
			doc["dependencies"] = deps
		}
		deps["dsh-taskhub-bridge"] = fileDep

		dshObj, _ := doc["dsh"].(map[string]any)
		if dshObj == nil {
			dshObj = map[string]any{}
			doc["dsh"] = dshObj
		}
		profObj, _ := dshObj["profile"].(map[string]any)
		if profObj == nil {
			profObj = map[string]any{}
			dshObj["profile"] = profObj
		}
		rawBundles, _ := profObj["bundles"].([]any)
		hasBundle := false
		for _, b := range rawBundles {
			if s, ok := b.(string); ok && s == "dsh-taskhub-bridge" {
				hasBundle = true
				break
			}
		}
		if !hasBundle {
			profObj["bundles"] = append(rawBundles, "dsh-taskhub-bridge")
		}
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return updated, err
		}
		out = append(out, '\n')
		if err := os.WriteFile(pkgPath, out, 0o644); err != nil {
			return updated, err
		}
		// 直接建立 profile/node_modules/dsh-taskhub-bridge 本地软链（离线生效，不依赖 pnpm 联网校验）。
		nodeModulesDir := filepath.Join(profilesRoot, entry.Name(), "node_modules")
		if err := os.MkdirAll(nodeModulesDir, 0o755); err != nil {
			return updated, err
		}
		linkPath := filepath.Join(nodeModulesDir, "dsh-taskhub-bridge")
		_ = os.RemoveAll(linkPath)
		if err := os.Symlink(bridgeDir, linkPath); err != nil {
			// Windows 无符号链接权限时回退为目录副本，保证 DSH profile 离线可直接加载。
			if copyErr := deployPluginEntry(bridgeDir, linkPath, false); copyErr != nil {
				return updated, fmt.Errorf("link or copy dsh-taskhub-bridge into %s: %w (copy fallback: %v)", linkPath, err, copyErr)
			}
		}
		updated = append(updated, pkgPath)
	}
	return updated, nil
}

func unregisterDSHBridgeFromProfiles(profilePkgPaths []string) error {
	for _, pkgPath := range profilePkgPaths {
		raw, err := os.ReadFile(pkgPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		if deps, ok := doc["dependencies"].(map[string]any); ok {
			delete(deps, "dsh-taskhub-bridge")
		}
		if dshObj, ok := doc["dsh"].(map[string]any); ok {
			if profObj, ok := dshObj["profile"].(map[string]any); ok {
				if rawBundles, ok := profObj["bundles"].([]any); ok {
					filtered := make([]any, 0, len(rawBundles))
					for _, b := range rawBundles {
						if s, ok := b.(string); ok && s == "dsh-taskhub-bridge" {
							continue
						}
						filtered = append(filtered, b)
					}
					profObj["bundles"] = filtered
				}
			}
		}
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		out = append(out, '\n')
		if err := os.WriteFile(pkgPath, out, 0o644); err != nil {
			return err
		}
		_ = os.RemoveAll(filepath.Join(filepath.Dir(pkgPath), "node_modules", "dsh-taskhub-bridge"))
	}
	return nil
}

func safeMergeTOMLMCPConfig(path, serverName string, entry map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	existing := ""
	if raw, err := os.ReadFile(path); err == nil {
		existing = string(raw)
	} else if !os.IsNotExist(err) {
		return err
	}
	sectionHeader := fmt.Sprintf("[mcp_servers.%s]", serverName)
	cleaned := removeTOMLSection(existing, sectionHeader)

	var b strings.Builder
	trimmed := strings.TrimRight(cleaned, "\r\n")
	if trimmed != "" {
		b.WriteString(trimmed)
		b.WriteString("\n\n")
	}
	b.WriteString(sectionHeader)
	b.WriteString("\n")
	if cmd, _ := entry["command"].(string); cmd != "" {
		b.WriteString(fmt.Sprintf("command = %q\n", cmd))
	}
	if rawArgs, ok := entry["args"].([]any); ok && len(rawArgs) > 0 {
		quoted := make([]string, 0, len(rawArgs))
		for _, a := range rawArgs {
			quoted = append(quoted, fmt.Sprintf("%q", fmt.Sprint(a)))
		}
		b.WriteString("args = [" + strings.Join(quoted, ", ") + "]\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0o600)
}

func removeTOMLMCPEntry(path, serverName string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cleaned := removeTOMLSection(string(raw), fmt.Sprintf("[mcp_servers.%s]", serverName))
	if strings.TrimSpace(cleaned) == "" {
		return os.Remove(path)
	}
	return os.WriteFile(path, []byte(strings.TrimRight(cleaned, "\r\n")+"\n"), 0o600)
}

func removeTOMLSection(doc, header string) string {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	skip := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "[") && strings.HasSuffix(trim, "]") {
			if trim == header {
				skip = true
				continue
			}
			skip = false
		}
		if !skip {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func removeMCPEntry(path, serverName string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		return err
	}
	servers, ok := document["mcpServers"].(map[string]any)
	if !ok {
		return nil
	}
	delete(servers, serverName)
	if len(servers) == 0 {
		delete(document, "mcpServers")
	}
	if len(document) == 0 {
		return os.Remove(path)
	}
	updated, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	updated = append(updated, '\n')
	info, err := os.Stat(path)
	mode := os.FileMode(0o600)
	if err == nil {
		mode = info.Mode().Perm()
	}
	return os.WriteFile(path, updated, mode)
}

func joinUnder(base, rel string) (string, error) {
	clean := filepath.Clean(rel)
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe relative path %q", rel)
	}
	joined := filepath.Join(base, clean)
	relative, err := filepath.Rel(base, joined)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes %q", rel, base)
	}
	return joined, nil
}

// ---- task ----

func cmdTask(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: taskhub-agent task <subcommand> --hub <alias> --agent <agent-id> ...")
	}
	sub := args[0]
	rest := args[1:]
	resolve := func(hub, agent *string, pos []string) (*hubTarget, error) {
		if err := requireString("hub", *hub); err != nil {
			return nil, err
		}
		if err := requireString("agent", *agent); err != nil {
			return nil, err
		}
		return e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	}
	switch sub {
	case "create-group":
		fs := newCommand("task create-group")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		file := fs.String("file", "", "任务组 JSON 文件")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return fmt.Errorf("create-group does not accept positional arguments")
		}
		if err := requireString("file", *file); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		payload, err := readJSONFile(*file)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/groups", payload)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "list-groups":
		fs := newCommand("task list-groups")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		status := fs.String("status", "", "状态筛选")
		repo := fs.String("repo", "", "工作区筛选")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		query := url.Values{}
		if trimmed := strings.TrimSpace(*status); trimmed != "" {
			query.Set("status", trimmed)
		}
		if trimmed := strings.TrimSpace(*repo); trimmed != "" {
			query.Set("repo", trimmed)
		}
		path := "/api/v1/groups"
		if encoded := query.Encode(); encoded != "" {
			path += "?" + encoded
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "group-info":
		fs := newCommand("task group-info")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		detail := fs.Bool("detail", false, "输出完整详情")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task group-info <group-id> --hub <alias> --agent <agent-id>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		path := "/api/v1/groups/" + url.PathEscape(pos[0])
		if *detail {
			path += "/detail"
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "claim":
		fs := newCommand("task claim")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		executor := fs.String("executor", "", "执行器名称")
		session := fs.String("session", "", "会话 ID")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task claim <task-id> --hub <alias> --agent <agent-id> [--executor <name>] [--session <id>]"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		name := strings.TrimSpace(*executor)
		if name == "" {
			name = target.Agent.AgentID
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/claim", map[string]any{
			"executor":   name,
			"session_id": strings.TrimSpace(*session),
		})
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "submit-plan":
		return cmdTaskSubmitPlan(ctx, e, rest)
	case "approve-plan", "reject-plan":
		fs := newCommand("task " + sub)
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		reason := fs.String("reason", "", "理由")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task "+sub+" <task-id> --hub <alias> --agent <agent-id> --reason <text>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/"+sub, map[string]any{"reason": *reason})
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "start-execution":
		fs := newCommand("task start-execution")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		approvalID := fs.String("approval-id", "", "一次性授权号")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task start-execution <task-id> --hub <alias> --agent <agent-id> --approval-id <id>"); err != nil {
			return err
		}
		if err := requireString("approval-id", *approvalID); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/start-execution", map[string]any{"approval_id": strings.TrimSpace(*approvalID)})
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "submit-verify":
		fs := newCommand("task submit-verify")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		report := fs.String("report", "", "交付报告路径")
		summary := fs.String("summary", "", "验证与改动摘要")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task submit-verify <task-id> --hub <alias> --agent <agent-id> --report <path> --summary <text>"); err != nil {
			return err
		}
		if err := requireString("report", *report); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/submit-verify", map[string]any{
			"delivery_report_path": strings.TrimSpace(*report),
			"summary":              *summary,
		})
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "request-rework":
		fs := newCommand("task request-rework")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		patch := fs.String("patch", "", "补丁文件路径")
		reason := fs.String("reason", "", "返工原因")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task request-rework <task-id> --hub <alias> --agent <agent-id> --patch <path> --reason <text>"); err != nil {
			return err
		}
		if err := requireString("patch", *patch); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/request-rework", map[string]any{
			"patch_path": strings.TrimSpace(*patch),
			"reason":     *reason,
		})
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "approve-delivery":
		fs := newCommand("task approve-delivery")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		summary := fs.String("summary", "", "终验摘要")
		gitUserName := fs.String("git-user-name", "", "Git 提交用户名")
		gitUserEmail := fs.String("git-user-email", "", "Git 提交邮箱")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task approve-delivery <task-id> --hub <alias> --agent <agent-id> --summary <text>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		payload := map[string]any{"summary": *summary}
		if trimmed := strings.TrimSpace(*gitUserName); trimmed != "" {
			payload["git_user_name"] = trimmed
		}
		if trimmed := strings.TrimSpace(*gitUserEmail); trimmed != "" {
			payload["git_user_email"] = trimmed
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/approve-delivery", payload)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "task-info":
		fs := newCommand("task task-info")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task task-info <task-id> --hub <alias> --agent <agent-id>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/detail", nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "dispatch":
		fs := newCommand("task dispatch")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		task := fs.String("task", "", "仅派发指定任务")
		model := fs.String("model", "", "执行模型")
		modelProvider := fs.String("model-provider", "", "模型提供方")
		effort := fs.String("reasoning-effort", "", "推理强度")
		gitUserName := fs.String("git-user-name", "", "Git 提交用户名")
		gitUserEmail := fs.String("git-user-email", "", "Git 提交邮箱")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		payload := map[string]any{}
		if trimmed := strings.TrimSpace(*model); trimmed != "" {
			payload["model"] = trimmed
		}
		if trimmed := strings.TrimSpace(*modelProvider); trimmed != "" {
			payload["model_provider"] = trimmed
		}
		if trimmed := strings.TrimSpace(*effort); trimmed != "" {
			payload["reasoning_effort"] = trimmed
		}
		if trimmed := strings.TrimSpace(*gitUserName); trimmed != "" {
			payload["git_user_name"] = trimmed
		}
		if trimmed := strings.TrimSpace(*gitUserEmail); trimmed != "" {
			payload["git_user_email"] = trimmed
		}
		path := ""
		if trimmed := strings.TrimSpace(*task); trimmed != "" {
			path = "/api/v1/tasks/" + url.PathEscape(trimmed) + "/dispatch"
		} else {
			if err := requirePositional(pos, 1, "taskhub-agent task dispatch <group-id> --hub <alias> --agent <agent-id> [--task <tid>]"); err != nil {
				return err
			}
			path = "/api/v1/groups/" + url.PathEscape(pos[0]) + "/dispatch"
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, path, payload)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "report":
		fs := newCommand("task report")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task report <task-id> --hub <alias> --agent <agent-id>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/report", nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "progress":
		fs := newCommand("task progress")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		message := fs.String("message", "", "进度消息")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task progress <task-id> --hub <alias> --agent <agent-id> --message <text>"); err != nil {
			return err
		}
		if err := requireString("message", *message); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/progress", map[string]any{"message": *message, "role": target.Agent.Role})
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "questions":
		fs := newCommand("task questions")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		status := fs.String("status", "", "状态筛选")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task questions <task-id> --hub <alias> --agent <agent-id>"); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		query := url.Values{}
		if trimmed := strings.TrimSpace(*status); trimmed != "" {
			query.Set("status", trimmed)
		}
		path := "/api/v1/tasks/" + url.PathEscape(pos[0]) + "/questions"
		if encoded := query.Encode(); encoded != "" {
			path += "?" + encoded
		}
		result, err := e.targetJSON(ctx, target, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "send":
		fs := newCommand("task send")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		message := fs.String("message", "", "消息正文")
		file := fs.String("file", "", "从文件读取正文")
		mode := fs.String("mode", "", "投递模式")
		interrupt := fs.Bool("interrupt", false, "先强制中止当前回合")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task send <task-id> --hub <alias> --agent <agent-id> --message <text>"); err != nil {
			return err
		}
		body := strings.TrimSpace(*message)
		if trimmed := strings.TrimSpace(*file); trimmed != "" {
			raw, err := os.ReadFile(trimmed)
			if err != nil {
				return err
			}
			body = string(raw)
		}
		if body == "" {
			return fmt.Errorf("--message or --file is required")
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		payload := map[string]any{"message": body, "interrupt": *interrupt}
		if trimmed := strings.TrimSpace(*mode); trimmed != "" {
			payload["mode"] = trimmed
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/message", payload)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	case "intervene":
		fs := newCommand("task intervene")
		hub := fs.String("hub", "", "Hub 别名")
		agent := fs.String("agent", "", "身份 ID")
		action := fs.String("action", "", "必选：resume|reset|reassign|hard_block|cancel")
		reason := fs.String("reason", "", "介入原因")
		interruptFirst := fs.Bool("interrupt-first", false, "resume 时先强停当前回合")
		keepSession := fs.Bool("keep-session", false, "reassign 保留原会话与 worktree")
		preserveWorktree := fs.Bool("preserve-worktree", false, "reassign 保留未合入 worktree")
		executor := fs.String("executor", "", "目标执行器")
		modelName := fs.String("model", "", "目标模型")
		provider := fs.String("provider", "", "目标 Provider")
		effort := fs.String("effort", "", "目标推理强度")
		noDispatch := fs.Bool("no-dispatch", false, "不自动派发")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if err := requirePositional(pos, 1, "taskhub-agent task intervene <task-id> --hub <alias> --agent <agent-id> --action <resume|reset|reassign|hard_block|cancel>"); err != nil {
			return err
		}
		if err := requireString("action", *action); err != nil {
			return err
		}
		target, err := resolve(hub, agent, pos)
		if err != nil {
			return err
		}
		payload := map[string]any{
			"action":            strings.TrimSpace(*action),
			"reason":            strings.TrimSpace(*reason),
			"interrupt_first":   *interruptFirst,
			"keep_session":      *keepSession,
			"preserve_worktree": *preserveWorktree,
			"auto_dispatch":     !*noDispatch,
		}
		if trimmed := strings.TrimSpace(*executor); trimmed != "" {
			payload["executor"] = trimmed
		}
		if trimmed := strings.TrimSpace(*modelName); trimmed != "" {
			payload["model"] = trimmed
		}
		if trimmed := strings.TrimSpace(*provider); trimmed != "" {
			payload["provider"] = trimmed
		}
		if trimmed := strings.TrimSpace(*effort); trimmed != "" {
			payload["reasoning_effort"] = trimmed
		}
		result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/intervene", payload)
		if err != nil {
			return err
		}
		return printJSON(e.stdout, result)
	default:
		return fmt.Errorf("unknown task subcommand %q", sub)
	}
}

func cmdTaskSubmitPlan(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task submit-plan")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "身份 ID")
	file := fs.String("file", "", "计划 JSON 文件")
	filesFlag := fs.String("files", "", "改动文件 CSV")
	commandsFlag := fs.String("commands", "", "验证命令 CSV")
	summary := fs.String("summary", "", "计划摘要")
	rollback := fs.String("rollback", "", "回滚方式")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := requirePositional(pos, 1, "taskhub-agent task submit-plan <task-id> --hub <alias> --agent <agent-id> ..."); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(*file); trimmed != "" {
		raw, err := os.ReadFile(trimmed)
		if err != nil {
			return err
		}
		var doc struct {
			Files    []string `json:"files"`
			Commands []string `json:"commands"`
			Summary  string   `json:"summary"`
			Rollback string   `json:"rollback"`
			Plan     struct {
				Files    []string `json:"files"`
				Commands []string `json:"commands"`
				Summary  string   `json:"summary"`
				Rollback string   `json:"rollback"`
			} `json:"plan"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("parse plan file: %w", err)
		}
		files := doc.Files
		commands := doc.Commands
		planSummary := doc.Summary
		planRollback := doc.Rollback
		if len(files) == 0 {
			files = doc.Plan.Files
		}
		if len(commands) == 0 {
			commands = doc.Plan.Commands
		}
		if planSummary == "" {
			planSummary = doc.Plan.Summary
		}
		if planRollback == "" {
			planRollback = doc.Plan.Rollback
		}
		if len(files) > 0 {
			payload["files"] = files
		}
		if len(commands) > 0 {
			payload["commands"] = commands
		}
		if planSummary != "" {
			payload["summary"] = planSummary
		}
		if planRollback != "" {
			payload["rollback"] = planRollback
		}
	}
	if csv := splitCSV(*filesFlag); len(csv) > 0 {
		payload["files"] = csv
	}
	if csv := splitCSV(*commandsFlag); len(csv) > 0 {
		payload["commands"] = csv
	}
	if trimmed := strings.TrimSpace(*summary); trimmed != "" {
		payload["summary"] = trimmed
	}
	if trimmed := strings.TrimSpace(*rollback); trimmed != "" {
		payload["rollback"] = trimmed
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/tasks/"+url.PathEscape(pos[0])+"/submit-plan", payload)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---- workspace ----

func cmdWorkspace(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: taskhub-agent workspace init|sync|inspect|preflight ...")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "inspect":
		return cmdWorkspaceInspect(e, rest)
	case "init":
		return cmdWorkspaceInit(ctx, e, rest)
	case "sync":
		return cmdWorkspaceSync(ctx, e, rest)
	case "preflight":
		return cmdWorkspacePreflight(ctx, e, rest)
	default:
		return fmt.Errorf("unknown workspace subcommand %q", sub)
	}
}

func cmdWorkspaceInspect(e *env, args []string) error {
	fs := newCommand("workspace inspect")
	dir := fs.String("dir", ".", "工作区目录")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	info, err := agentcli.InspectWorkspace(strings.TrimSpace(*dir))
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "workspace": info})
}

func (e *env) defaultAgentID(agentID string) (string, error) {
	if trimmed := strings.TrimSpace(agentID); trimmed != "" {
		return trimmed, nil
	}
	store, err := e.stateStore()
	if err != nil {
		return "", err
	}
	agents, err := store.ListAgents()
	if err != nil {
		return "", err
	}
	switch len(agents) {
	case 0:
		return "", fmt.Errorf("no registered agent; run taskhub-agent register first")
	case 1:
		return agents[0].AgentID, nil
	default:
		return "", fmt.Errorf("multiple agents registered; pass --agent <agent-id>")
	}
}

func cmdWorkspaceInit(ctx context.Context, e *env, args []string) error {
	fs := newCommand("workspace init")
	dir := fs.String("dir", ".", "工作区目录")
	remote := fs.String("remote", "", "真实 Git 远端 URL")
	useManaged := fs.Bool("use-taskhub-git", false, "使用 TaskHub Managed Git 兜底")
	hubAlias := fs.String("hub", "", "Hub 别名（Managed Git 必填）")
	agentID := fs.String("agent", "", "身份 ID（Managed Git 必填）")
	repoID := fs.String("repo-id", "", "Managed Git 仓库 ID（默认取文件夹名）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	absDir, err := filepath.Abs(strings.TrimSpace(*dir))
	if err != nil {
		return err
	}
	if *useManaged && strings.TrimSpace(*remote) != "" {
		return fmt.Errorf("--remote and --use-taskhub-git are mutually exclusive")
	}
	if !*useManaged && strings.TrimSpace(*remote) == "" {
		return fmt.Errorf("either --remote <git-url> or --use-taskhub-git is required")
	}
	if *useManaged {
		if err := requireString("hub", *hubAlias); err != nil {
			return err
		}
		resolvedAgent, err := e.defaultAgentID(*agentID)
		if err != nil {
			return err
		}
		id := strings.TrimSpace(*repoID)
		if id == "" {
			id = filepath.Base(absDir)
		}
		if err := mgit.ValidateRepoID(id); err != nil {
			return err
		}
		target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
		if err != nil {
			return err
		}
		managedURL := strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(id) + ".git"
		if err := agentcli.InitWorkspace(ctx, absDir, "", true, managedURL, target.Credential.Token); err != nil {
			return err
		}
		return printJSON(e.stdout, map[string]any{"ok": true, "dir": absDir, "managed_git": true, "remote": managedURL, "repo_id": id})
	}
	if err := agentcli.InitWorkspace(ctx, absDir, strings.TrimSpace(*remote), false, "", ""); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "dir": absDir, "managed_git": false, "remote": strings.TrimSpace(*remote)})
}

func cmdWorkspaceSync(ctx context.Context, e *env, args []string) error {
	fs := newCommand("workspace sync")
	hubAlias := fs.String("hub", "", "Hub 别名")
	group := fs.String("group", "", "任务组 ID")
	dir := fs.String("dir", ".", "工作区目录")
	agentID := fs.String("agent", "", "身份 ID")
	baseRef := fs.String("base-ref", "", "基线分支 ref（默认 taskhub/<group>/base）")
	repoID := fs.String("repo-id", "", "Managed Git 仓库 ID（默认任务组 ID）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("workspace sync does not accept positional arguments")
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if err := requireString("group", *group); err != nil {
		return err
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(*repoID)
	if id == "" {
		id = strings.TrimSpace(*group)
	}
	if err := mgit.ValidateRepoID(id); err != nil {
		return err
	}
	ref := strings.TrimSpace(*baseRef)
	if ref == "" {
		ref = "taskhub/" + strings.TrimSpace(*group) + "/base"
	}
	managedURL := strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(id) + ".git"
	if err := agentcli.SyncWorkspaceBaseline(ctx, strings.TrimSpace(*dir), managedURL, target.Credential.Token, ref); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": target.Hub.Alias, "group": strings.TrimSpace(*group), "dir": strings.TrimSpace(*dir), "base_ref": ref})
}

func cmdWorkspacePreflight(ctx context.Context, e *env, args []string) error {
	fs := newCommand("workspace preflight")
	hubAlias := fs.String("hub", "", "Hub 别名")
	group := fs.String("group", "", "任务组 ID")
	task := fs.String("task", "", "任务 ID")
	dir := fs.String("dir", ".", "工作区目录")
	agentID := fs.String("agent", "", "身份 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("workspace preflight does not accept positional arguments")
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if err := requireString("group", *group); err != nil {
		return err
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	info, err := agentcli.InspectWorkspace(strings.TrimSpace(*dir))
	if err != nil {
		return err
	}
	payload := map[string]any{
		"group_id":          strings.TrimSpace(*group),
		"task_id":           strings.TrimSpace(*task),
		"agent_id":          target.Agent.AgentID,
		"role":              target.Agent.Role,
		"folder_exists":     info.Exists,
		"exists":            info.Exists,
		"folder_name":       info.FolderName,
		"workspace_path":    info.Path,
		"is_git_repo":       info.IsGitRepo,
		"repo_fingerprint":  info.RepoFingerprint,
		"current_branch":    info.CurrentBranch,
		"head_commit":       info.HeadCommit,
		"is_dirty":          info.IsDirty,
		"git_identity":      info.GitIdentity,
		"git_version":       info.GitVersion,
		"agent_cli_version": e.version,
		"protocol_version":  e.protocol,
		"capabilities":      capabilities,
	}
	result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/workspaces/preflight", payload)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

// ---- git ----

func cmdGit(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: taskhub-agent git worktree|push|merge-context|merge-report|branch ...")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "worktree":
		if len(rest) == 0 {
			return fmt.Errorf("usage: taskhub-agent git worktree create|clean ...")
		}
		switch rest[0] {
		case "create":
			return cmdGitWorktreeCreate(ctx, e, rest[1:])
		case "clean":
			return cmdGitWorktreeClean(ctx, e, rest[1:])
		default:
			return fmt.Errorf("unknown git worktree subcommand %q", rest[0])
		}
	case "push":
		return cmdGitPush(ctx, e, rest)
	case "merge-context":
		return cmdGitMergeContext(ctx, e, rest)
	case "merge-report":
		return cmdGitMergeReport(ctx, e, rest)
	case "branch":
		if len(rest) == 0 {
			return fmt.Errorf("usage: taskhub-agent git branch delete --task <tid> [--local]")
		}
		if rest[0] != "delete" {
			return fmt.Errorf("unknown git branch subcommand %q", rest[0])
		}
		return cmdGitBranchDelete(ctx, e, rest[1:])
	default:
		return fmt.Errorf("unknown git subcommand %q", sub)
	}
}

func cmdGitWorktreeCreate(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git worktree create")
	task := fs.String("task", "", "任务 ID")
	baseBranch := fs.String("base-branch", "", "基线分支")
	baseCommit := fs.String("base-commit", "", "基线 commit")
	dir := fs.String("dir", ".", "工作区目录")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("task", *task); err != nil {
		return err
	}
	if err := requireString("base-branch", *baseBranch); err != nil {
		return err
	}
	if err := requireString("base-commit", *baseCommit); err != nil {
		return err
	}
	path, err := agentcli.CreateTaskWorktree(ctx, strings.TrimSpace(*dir), strings.TrimSpace(*task), strings.TrimSpace(*baseBranch), strings.TrimSpace(*baseCommit))
	if err != nil {
		return err
	}
	branch, err := agentcli.TaskBranchName(strings.TrimSpace(*baseBranch), strings.TrimSpace(*task))
	if err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "task": strings.TrimSpace(*task), "path": path, "branch": branch})
}

func cmdGitWorktreeClean(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git worktree clean")
	task := fs.String("task", "", "任务 ID")
	dir := fs.String("dir", ".", "工作区目录")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("task", *task); err != nil {
		return err
	}
	if err := agentcli.CleanWorktree(ctx, strings.TrimSpace(*dir), strings.TrimSpace(*task)); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "task": strings.TrimSpace(*task), "cleaned": true})
}

func cmdGitPush(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git push")
	hubAlias := fs.String("hub", "", "Hub 别名")
	task := fs.String("task", "", "任务 ID")
	agentID := fs.String("agent", "", "身份 ID")
	dir := fs.String("dir", ".", "工作区目录")
	group := fs.String("group", "", "任务组 ID（默认从任务 ID 推导）")
	baseBranch := fs.String("base-branch", "", "基线分支（默认 taskhub/<group>/base）")
	repoID := fs.String("repo-id", "", "Managed Git 仓库 ID（默认任务组 ID）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if err := requireString("task", *task); err != nil {
		return err
	}
	taskID := strings.TrimSpace(*task)
	resolvedGroup := strings.TrimSpace(*group)
	if resolvedGroup == "" {
		resolvedGroup = groupFromTaskID(taskID)
	}
	if resolvedGroup == "" {
		return fmt.Errorf("unable to derive group from task %q; pass --group", taskID)
	}
	resolvedBase := strings.TrimSpace(*baseBranch)
	if resolvedBase == "" {
		resolvedBase = "taskhub/" + resolvedGroup + "/base"
	}
	branch, err := agentcli.TaskBranchName(resolvedBase, taskID)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(*repoID)
	if id == "" {
		id = resolvedGroup
	}
	if err := mgit.ValidateRepoID(id); err != nil {
		return err
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	managedURL := strings.TrimRight(target.Hub.URL, "/") + "/git/" + url.PathEscape(id) + ".git"
	localRef := "refs/heads/" + branch
	if err := agentcli.PushExplicitRef(ctx, strings.TrimSpace(*dir), managedURL, target.Credential.Token, localRef, localRef); err != nil {
		return err
	}
	return printJSON(e.stdout, map[string]any{"ok": true, "hub": target.Hub.Alias, "task": taskID, "branch": branch, "remote_url": managedURL})
}

func cmdGitMergeContext(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git merge-context")
	hubAlias := fs.String("hub", "", "Hub 别名")
	mergeTask := fs.String("merge-task", "", "合并任务 ID")
	agentID := fs.String("agent", "", "身份 ID")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if err := requireString("merge-task", *mergeTask); err != nil {
		return err
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	result, err := e.targetJSON(ctx, target, http.MethodGet, "/api/v1/merge-tasks/"+url.PathEscape(strings.TrimSpace(*mergeTask))+"/context", nil)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func cmdGitMergeReport(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git merge-report")
	hubAlias := fs.String("hub", "", "Hub 别名")
	mergeTask := fs.String("merge-task", "", "合并任务 ID")
	status := fs.String("status", "", "merged|conflict|failed")
	commit := fs.String("commit", "", "合并提交 SHA")
	conflictFiles := fs.String("conflict-files", "", "冲突文件 CSV")
	errMsg := fs.String("error", "", "失败说明")
	task := fs.String("task", "", "源任务 ID（默认取合并上下文）")
	dir := fs.String("dir", ".", "工作区目录")
	agentID := fs.String("agent", "", "身份 ID")
	grant := fs.String("grant", "", "一次性 merge_grant（默认从合并上下文自动获取）")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if err := requireString("merge-task", *mergeTask); err != nil {
		return err
	}
	statusValue := strings.ToLower(strings.TrimSpace(*status))
	switch statusValue {
	case "merged", "conflict", "failed":
	default:
		return fmt.Errorf("--status must be merged, conflict or failed")
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	mergeTaskID := strings.TrimSpace(*mergeTask)
	contextPayload := map[string]any(nil)
	mergeGrant := strings.TrimSpace(*grant)
	sourceTask := strings.TrimSpace(*task)
	if mergeGrant == "" || (statusValue == "merged" && sourceTask == "") {
		raw, err := e.targetJSON(ctx, target, http.MethodGet, "/api/v1/merge-tasks/"+url.PathEscape(mergeTaskID)+"/context", nil)
		if err != nil {
			return err
		}
		contextPayload, _ = raw.(map[string]any)
		if mergeGrant == "" {
			mergeGrant = stringField(contextPayload, "merge_grant")
		}
		if sourceTask == "" {
			sourceTask = stringField(contextPayload, "source_task_id")
		}
	}
	payload := map[string]any{
		"status":         statusValue,
		"merge_commit":   strings.TrimSpace(*commit),
		"commit":         strings.TrimSpace(*commit),
		"conflict_files": splitCSV(*conflictFiles),
		"error":          strings.TrimSpace(*errMsg),
	}
	if mergeGrant != "" {
		payload["merge_grant"] = mergeGrant
	}
	result, err := e.targetJSON(ctx, target, http.MethodPost, "/api/v1/merge-tasks/"+url.PathEscape(mergeTaskID)+"/report", payload)
	if err != nil {
		return err
	}
	output := map[string]any{"ok": true, "merge_task": mergeTaskID, "status": statusValue, "hub_response": result}
	if statusValue == "merged" && sourceTask != "" {
		if err := agentcli.CleanWorktreesAfterMerge(ctx, strings.TrimSpace(*dir), sourceTask, mergeTaskID); err != nil {
			output["cleanup_error"] = err.Error()
		} else {
			output["worktrees_cleaned"] = true
		}
	}
	return printJSON(e.stdout, output)
}

func cmdGitBranchDelete(ctx context.Context, e *env, args []string) error {
	fs := newCommand("git branch delete")
	hubAlias := fs.String("hub", "", "Hub 别名")
	task := fs.String("task", "", "任务 ID")
	local := fs.Bool("local", false, "仅删除本地分支 ref")
	group := fs.String("group", "", "任务组 ID（默认从任务 ID 推导）")
	baseBranch := fs.String("base-branch", "", "基线分支（默认 taskhub/<group>/base）")
	dir := fs.String("dir", ".", "工作区目录")
	agentID := fs.String("agent", "", "身份 ID")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := requireString("task", *task); err != nil {
		return err
	}
	taskID := strings.TrimSpace(*task)
	resolvedGroup := strings.TrimSpace(*group)
	if resolvedGroup == "" {
		resolvedGroup = groupFromTaskID(taskID)
	}
	resolvedBase := strings.TrimSpace(*baseBranch)
	if resolvedBase == "" && resolvedGroup != "" {
		resolvedBase = "taskhub/" + resolvedGroup + "/base"
	}
	if *local {
		if resolvedBase == "" {
			return fmt.Errorf("--base-branch is required to derive the branch name")
		}
		branch, err := agentcli.TaskBranchName(resolvedBase, taskID)
		if err != nil {
			return err
		}
		command := exec.CommandContext(ctx, "git", "branch", "-D", branch)
		command.Dir = strings.TrimSpace(*dir)
		output, err := command.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git branch -D %s: %w: %s", branch, err, strings.TrimSpace(string(output)))
		}
		return printJSON(e.stdout, map[string]any{"ok": true, "task": taskID, "branch": branch, "deleted": true, "local": true})
	}
	if err := requireString("hub", *hubAlias); err != nil {
		return err
	}
	if resolvedGroup == "" {
		return fmt.Errorf("unable to derive group from task %q; pass --group", taskID)
	}
	resolvedAgent, err := e.defaultAgentID(*agentID)
	if err != nil {
		return err
	}
	target, err := e.resolveTarget(strings.TrimSpace(*hubAlias), resolvedAgent, true)
	if err != nil {
		return err
	}
	result, err := e.targetJSON(ctx, target, http.MethodDelete, "/api/v1/groups/"+url.PathEscape(resolvedGroup)+"/git/branches/"+url.PathEscape(taskID), nil)
	if err != nil {
		return err
	}
	return printJSON(e.stdout, result)
}

func groupFromTaskID(taskID string) string {
	idx := strings.LastIndex(taskID, "-T")
	if idx <= 0 {
		return ""
	}
	for _, char := range taskID[idx+2:] {
		if char < '0' || char > '9' {
			return ""
		}
	}
	if idx+2 >= len(taskID) {
		return ""
	}
	return taskID[:idx]
}

func readJSONFile(path string) (any, error) {
	raw, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("parse %q: %w", path, err)
	}
	return decoded, nil
}
