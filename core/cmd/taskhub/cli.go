package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
)

// 退出码：与 watch 契约严格对齐，脚本可据此二分「收到裁决 / 等待超时 / 服务不可达」。
const (
	exitOK          = 0
	exitError       = 1
	exitUsage       = 2
	exitTimeout     = 124
	exitUnreachable = 125
)

// 角色名：决定 CLI 使用哪一份 Token。
const (
	roleArchitect = "architect"
	roleExecutor  = "executor"
)

// apiTimeout 是单次 CLI 请求的上限（合并等操作可能涉及 git 子进程）。
const apiTimeout = 60 * time.Second

// env 是 CLI 的运行期配置。
type env struct {
	home           string
	addr           string
	baseURL        string
	architectToken string
	executorToken  string
	architectID    string
}

// architectOverride 是本次 CLI 进程内 --architect 的覆盖值；run 每轮都会重置。
var architectOverride string

// effectiveArchitectID 返回 --architect 覆盖值，否则回退 TASKHUB_ARCHITECT_ID。
func effectiveArchitectID() string {
	if trimmed := strings.TrimSpace(architectOverride); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(os.Getenv("TASKHUB_ARCHITECT_ID"))
}

// extractArchitectFlag 从任意位置抽取全局 --architect，保证所有子命令统一支持身份覆盖。
func extractArchitectFlag(args []string) ([]string, string, error) {
	cleaned := make([]string, 0, len(args))
	architect := ""
	for i := 0; i < len(args); i++ {
		current := args[i]
		switch {
		case current == "--architect":
			if i+1 >= len(args) {
				return nil, "", errors.New("--architect requires a value")
			}
			architect = args[i+1]
			i++
		case strings.HasPrefix(current, "--architect="):
			architect = strings.TrimPrefix(current, "--architect=")
		default:
			cleaned = append(cleaned, current)
		}
	}
	return cleaned, strings.TrimSpace(architect), nil
}

// loadEnv 解析环境变量并确保双 Token 存在（不存在则按契约生成）。
func loadEnv() (*env, error) {
	home := daemon.HomeDir()
	architect, executor, err := daemon.EnsureTokens(home)
	if err != nil {
		return nil, err
	}
	return &env{
		home:           home,
		addr:           daemon.Addr(),
		baseURL:        daemon.BaseURL(),
		architectToken: architect,
		executorToken:  executor,
		architectID:    effectiveArchitectID(),
	}, nil
}

// client 按角色返回携带对应 Token 的 HTTP 客户端。
func (e *env) client(role string) *daemon.Client {
	var client *daemon.Client
	if role == roleArchitect {
		client = daemon.NewClient(e.baseURL, e.architectToken)
	} else {
		client = daemon.NewClient(e.baseURL, e.executorToken)
	}
	return withArchitectHeader(client, e.architectID)
}

// architectHeaderTransport 为 CLI 的每次后端请求附加 X-Taskhub-Architect 头。
// 通过包装 Transport 实现，避免修改 core/internal/daemon 的公共客户端。
type architectHeaderTransport struct {
	base      http.RoundTripper
	architect string
}

func (t *architectHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if strings.TrimSpace(t.architect) != "" {
		clone.Header.Set("X-Taskhub-Architect", t.architect)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// withArchitectHeader 在 architectID 非空时包装客户端 Transport。
func withArchitectHeader(client *daemon.Client, architectID string) *daemon.Client {
	if client == nil || strings.TrimSpace(architectID) == "" {
		return client
	}
	base := http.DefaultTransport
	if client.HTTP == nil {
		client.HTTP = &http.Client{Timeout: apiTimeout}
	} else if client.HTTP.Transport != nil {
		base = client.HTTP.Transport
	}
	client.HTTP.Transport = &architectHeaderTransport{base: base, architect: strings.TrimSpace(architectID)}
	return client
}

// token 按角色返回 Token 原文（SSE 等需要自行拼 Authorization 的场景）。
func (e *env) token(role string) string {
	if role == roleArchitect {
		return e.architectToken
	}
	return e.executorToken
}

// ensureServer 在服务未存活时自拉起守护进程（可用 TASKHUB_NO_AUTOSTART=1 关闭）。
func (e *env) ensureServer(ctx context.Context) error {
	if daemon.ProbeHealth(ctx, e.baseURL) {
		return nil
	}
	if daemon.AutoStartDisabled() {
		return fmt.Errorf("taskhub server is not reachable at %s (autostart disabled)", e.baseURL)
	}
	// TASKHUB_URL 与 TASKHUB_ADDR 指向不同实例时绝不擅自拉起，避免把请求打到另一个进程。
	if strings.TrimSuffix(e.baseURL, "/") != "http://"+e.addr {
		return fmt.Errorf("taskhub server is not reachable at %s (TASKHUB_URL differs from TASKHUB_ADDR, refusing to autostart)", e.baseURL)
	}
	if err := daemon.EnsureDaemon(ctx, e.home, e.addr); err != nil {
		return err
	}
	return nil
}

// printJSON 输出缩进 JSON（成功路径的唯一 stdout 内容）。
func printJSON(value any) int {
	if format := effectiveFormat(); format != "json" {
		return printFormatted(value, format)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fail(fmt.Errorf("encode output: %w", err))
	}
	return exitOK
}

// printJSONLine 输出单行 JSON（watch 系列按行输出，便于管道消费）。
func printJSONLine(value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode output: %w", err)
	}
	_, err = fmt.Fprintln(os.Stdout, string(raw))
	return err
}

// fail 把错误以 JSON 打到 stderr，保持 stdout 始终是纯 JSON 结果。
func fail(err error) int {
	payload := map[string]any{"ok": false, "error": err.Error()}
	raw, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		fmt.Fprintln(os.Stderr, "taskhub: "+err.Error())
		return exitError
	}
	fmt.Fprintln(os.Stderr, string(raw))
	return exitError
}

// newCommand 创建静默的 FlagSet（用法错误由本包统一输出 JSON）。
func newCommand(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// parseArgs 把位置参数与 flag 分离，允许 `taskhub claim T01 --session x` 这种混排。
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	positional := make([]string, 0, len(args))
	flags := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		current := args[i]
		if !strings.HasPrefix(current, "-") || current == "-" {
			positional = append(positional, current)
			continue
		}
		flags = append(flags, current)
		if strings.Contains(current, "=") {
			continue
		}
		definition := fs.Lookup(strings.TrimLeft(current, "-"))
		if definition == nil {
			// 未知 flag 交给 Parse 统一报错，这里不猜它是否带值。
			continue
		}
		if boolFlag, ok := definition.Value.(interface{ IsBoolFlag() bool }); ok && boolFlag.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	if err := fs.Parse(flags); err != nil {
		return nil, fmt.Errorf("parse flags: %w", err)
	}
	return positional, nil
}

// requirePositional 校验位置参数个数。
func requirePositional(pos []string, count int, usage string) error {
	if len(pos) != count {
		return fmt.Errorf("usage: %s", usage)
	}
	return nil
}

// splitCSV 把逗号分隔的 flag 拆成数组，并丢弃空项。
func splitCSV(raw string) []string {
	out := make([]string, 0, 4)
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// escapePath 对 URL 路径段做转义。
func escapePath(value string) string { return url.PathEscape(strings.TrimSpace(value)) }

// withTimeout 构造一次请求上下文。
func withTimeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), apiTimeout)
}

// readPipedStdin 在 stdin 被管道接入时读取 JSON，避免终端场景阻塞。
func readPipedStdin() ([]byte, bool) {
	info, err := os.Stdin.Stat()
	if err != nil {
		return nil, false
	}
	if info.Mode()&os.ModeCharDevice != 0 {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	return trimmed, true
}

// mustString 校验必填 flag。
func mustString(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("missing required flag --" + name)
	}
	return nil
}
