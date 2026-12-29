// Command taskhub-agent is the single lightweight client binary installed on
// architect and executor hosts. It manages Hub bindings, host identities,
// node credentials, the local settings page, the persistent connection, the
// host MCP entry and task/Git client commands.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/744855705/agent-taskhub/core/internal/agentcli"
)

const (
	binaryName      = "taskhub-agent"
	clientVersion   = "2.0.0"
	protocolVersion = "v1"
)

var capabilities = []string{
	"install",
	"uninstall",
	"ui",
	"connect",
	"mcp",
	"task",
	"register",
	"unregister",
	"agents",
	"hub",
	"workspace",
	"git",
}

const usage = `taskhub-agent — TaskHub 节点客户端（每台架构师/执行器主机安装一份）

安装与版本:
  install [--plugin <dir>] [--role <architect|executor>]
  uninstall [--host <host>]
  version

本机设置页与连接:
  ui [--port <port>] [--no-open]
  connect --agent <agent-id> [--hub <alias>]

宿主 MCP 与任务客户端:
  mcp --hub <alias> --agent <agent-id>
  task <subcommand> --hub <alias> --agent <agent-id> [选项]

身份注册（同机多角色，令牌严格隔离）:
  register --host <antigravity|dsh|codex> --role <architect|executor> [--host-config <dir>]
  unregister --agent <agent-id>
  agents

多 Hub 绑定与授权管理:
  hub add <url> [--name <alias>]
  hub pair <alias> --agent <agent-id> --code <pairing-code>
  hub wait-auth <alias> --agent <agent-id>
  hub list
  hub test <alias> --agent <agent-id>
  hub use <alias>
  hub remove <alias>

工作区:
  workspace init [--remote <git-url> | --use-taskhub-git] [--dir <path>]
  workspace sync --hub <alias> --group <gid> [--dir <path>]
  workspace inspect [--dir <path>]
  workspace preflight --hub <alias> --group <gid> [--task <tid>] [--dir <path>]

任务 Git、Worktree 与合并闭环:
  git worktree create --task <tid> --base-branch <branch> --base-commit <sha> [--dir <path>]
  git worktree clean --task <tid> [--dir <path>]
  git push --hub <alias> --task <tid> [--dir <path>]
  git merge-context --hub <alias> --merge-task <mid>
  git merge-report --hub <alias> --merge-task <mid> --status <merged|conflict|failed> [--commit <sha>]
  git branch delete --task <tid> [--local]

环境变量:
  TASKHUB_AGENT_STATE_DIR  覆盖本机状态目录（默认 ~/.taskhub-agent）
`

type env struct {
	stdout   io.Writer
	stderr   io.Writer
	client   *http.Client
	store    *agentcli.Store
	version  string
	protocol string
}

func newEnv(stdout, stderr io.Writer) *env {
	return &env{
		stdout:   stdout,
		stderr:   stderr,
		client:   &http.Client{},
		version:  clientVersion,
		protocol: protocolVersion,
	}
}

func (e *env) stateStore() (*agentcli.Store, error) {
	if e.store != nil {
		return e.store, nil
	}
	store, err := agentcli.NewStore("")
	if err != nil {
		return nil, err
	}
	e.store = store
	return store, nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the testable command dispatcher.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	e := newEnv(stdout, stderr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch args[0] {
	case "version", "--version", "-v":
		err = cmdVersion(e, args[1:])
	case "install":
		err = cmdInstall(ctx, e, args[1:])
	case "uninstall":
		err = cmdUninstall(ctx, e, args[1:])
	case "ui":
		err = cmdUI(ctx, e, args[1:])
	case "connect":
		err = cmdConnect(ctx, e, args[1:])
	case "mcp":
		err = cmdMCP(ctx, e, args[1:])
	case "task":
		err = cmdTask(ctx, e, args[1:])
	case "register":
		err = cmdRegister(ctx, e, args[1:])
	case "unregister":
		err = cmdUnregister(ctx, e, args[1:])
	case "agents":
		err = cmdAgents(ctx, e, args[1:])
	case "hub":
		err = cmdHub(ctx, e, args[1:])
	case "workspace":
		err = cmdWorkspace(ctx, e, args[1:])
	case "git":
		err = cmdGit(ctx, e, args[1:])
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", args[0])
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		printError(e.stderr, err)
		return 1
	}
	return 0
}

func printJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func printJSONLine(w io.Writer, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(raw))
	return err
}

func printError(w io.Writer, err error) {
	raw, marshalErr := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
	if marshalErr != nil {
		fmt.Fprintln(w, binaryName+": "+err.Error())
		return
	}
	fmt.Fprintln(w, string(raw))
}

func newCommand(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// splitArgs separates flags from positional arguments so `hub add <url>
// --name x` works with the standard flag package.
func splitArgs(fs *flag.FlagSet, args []string) ([]string, []string, error) {
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		trimmed := strings.TrimLeft(arg, "-")
		if trimmed == "" || strings.HasPrefix(trimmed, "-") {
			return nil, nil, fmt.Errorf("invalid flag %q", arg)
		}
		name := trimmed
		if idx := strings.IndexByte(trimmed, '='); idx >= 0 {
			name = trimmed[:idx]
		}
		found := fs.Lookup(name)
		if found == nil {
			return nil, nil, fmt.Errorf("flag provided but not defined: -%s", name)
		}
		flags = append(flags, arg)
		if strings.Contains(trimmed, "=") {
			continue
		}
		boolFlag := false
		if isBool, ok := found.Value.(interface{ IsBoolFlag() bool }); ok && isBool.IsBoolFlag() {
			boolFlag = true
		}
		if !boolFlag {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("flag needs an argument: -%s", name)
			}
			i++
			flags = append(flags, args[i])
		}
	}
	return flags, positional, nil
}

func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	flags, positional, err := splitArgs(fs, args)
	if err != nil {
		return nil, err
	}
	if err := fs.Parse(flags); err != nil {
		return nil, err
	}
	return positional, nil
}

func requirePositional(pos []string, count int, form string) error {
	if len(pos) < count {
		return fmt.Errorf("usage: %s", form)
	}
	return nil
}

func requireString(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("--%s is required", name)
	}
	return nil
}
