// Package mcp 实现分角色的 stdio JSON-RPC 2.0 MCP Server。
//
// 协议面只做薄封装：MCP 工具一一映射到 127.0.0.1 的 HTTP API，鉴权仍由
// architect.token / executor.token 决定。因此「执行器看不到审批工具」是双保险：
// 工具集根本不暴露，即使被手工构造调用也会被服务端 403 拦下。
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
)

// Role 决定暴露哪一套工具集。
type Role string

const (
	RoleArchitect Role = "architect"
	RoleExecutor  Role = "executor"

	protocolVersion = "2024-11-05"
	serverName      = "taskhub-mcp"

	jsonrpcParseError     = -32700
	jsonrpcMethodNotFound = -32601
	jsonrpcInvalidParams  = -32602
)

// tool 是一个 MCP 工具的完整定义。
type tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	handler     func(ctx context.Context, args json.RawMessage) (any, error)
}

// toolSpec 是 tools/list 的返回结构。
type toolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Server 是 stdio MCP 服务端。
type Server struct {
	role   Role
	client *daemon.Client
	in     io.Reader
	out    io.Writer
	tools  []tool
}

// New 构造分角色 MCP Server；token 由调用方按角色选择。
func New(role Role, baseURL, token string, in io.Reader, out io.Writer) (*Server, error) {
	return NewWithArchitect(role, baseURL, token, "", in, out)
}

// NewWithArchitect 构造分角色 MCP Server，并把架构师身份透传到每次后端 HTTP 调用。
func NewWithArchitect(role Role, baseURL, token, architect string, in io.Reader, out io.Writer) (*Server, error) {
	switch role {
	case RoleArchitect, RoleExecutor:
	default:
		return nil, fmt.Errorf("mcp: unsupported role %q (want architect or executor)", role)
	}
	client := daemon.NewClient(baseURL, token)
	if trimmed := strings.TrimSpace(architect); trimmed != "" {
		base := http.DefaultTransport
		if client.HTTP == nil {
			client.HTTP = &http.Client{}
		} else if client.HTTP.Transport != nil {
			base = client.HTTP.Transport
		}
		client.HTTP.Transport = &architectTransport{base: base, architect: trimmed}
	}
	server := &Server{
		role:   role,
		client: client,
		in:     in,
		out:    out,
	}
	server.tools = append(server.tools, server.architectTools()...)
	if role == RoleExecutor {
		server.tools = server.executorTools()
	}
	return server, nil
}

// architectTransport 为 MCP 后端调用附加 X-Taskhub-Architect 头。
type architectTransport struct {
	base      http.RoundTripper
	architect string
}

func (t *architectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("X-Taskhub-Architect", t.architect)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// Tools 返回当前角色暴露的工具名（供 CLI 自检与测试断言）。
func (s *Server) Tools() []string {
	names := make([]string, 0, len(s.tools))
	for _, t := range s.tools {
		names = append(names, t.Name)
	}
	return names
}

// rpcRequest / rpcResponse 是 JSON-RPC 2.0 的最小实现。
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve 逐行读取 stdin，处理请求直到 EOF。
func (s *Server) Serve(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	scanner := bufio.NewScanner(s.in)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	encoder := json.NewEncoder(s.out)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if writeErr := encoder.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: jsonrpcParseError, Message: "parse error: " + err.Error()},
			}); writeErr != nil {
				return writeErr
			}
			continue
		}
		response, respond := s.handle(ctx, req)
		if !respond {
			continue
		}
		if err := encoder.Encode(response); err != nil {
			return fmt.Errorf("mcp: write response: %w", err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("mcp: read stdin: %w", err)
	}
	return nil
}

// handle 分派单个 JSON-RPC 请求；通知类消息不产生响应。
func (s *Server) handle(ctx context.Context, req rpcRequest) (rpcResponse, bool) {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	respond := func(result any, rpcErr *rpcError) (rpcResponse, bool) {
		if isNotification {
			return rpcResponse{}, false
		}
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}, true
	}

	switch req.Method {
	case "initialize":
		return respond(map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": serverName, "version": daemon.Version},
			"role":            string(s.role),
		}, nil)
	case "notifications/initialized", "initialized", "notifications/cancelled":
		return rpcResponse{}, false
	case "ping":
		return respond(map[string]any{}, nil)
	case "tools/list":
		return respond(map[string]any{"tools": s.toolSpecs()}, nil)
	case "tools/call":
		return respond(s.callTool(ctx, req.Params))
	}
	return respond(nil, &rpcError{Code: jsonrpcMethodNotFound, Message: "method not found: " + req.Method})
}

// toolSpecs 返回当前角色的工具清单。
func (s *Server) toolSpecs() []toolSpec {
	specs := make([]toolSpec, 0, len(s.tools))
	for _, t := range s.tools {
		specs = append(specs, toolSpec{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	return specs
}

// callTool 执行 tools/call。
func (s *Server) callTool(ctx context.Context, rawParams json.RawMessage) (any, *rpcError) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, &rpcError{Code: jsonrpcInvalidParams, Message: "invalid params: " + err.Error()}
	}
	for _, t := range s.tools {
		if t.Name != params.Name {
			continue
		}
		value, err := t.handler(ctx, params.Arguments)
		if err != nil {
			return toolErrorContent(err), nil
		}
		return toolTextContent(value), nil
	}
	return nil, &rpcError{Code: jsonrpcMethodNotFound, Message: "unknown tool: " + params.Name}
}

// toolTextContent 把工具结果包成 MCP 文本内容（JSON 文本，便于 Agent 直读）。
func toolTextContent(value any) map[string]any {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("marshal result: %v", err)}},
			"isError": true,
		}
	}
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(raw)}},
	}
}

// toolErrorContent 把调用失败如实回给 MCP 客户端（isError=true），绝不静默吞错。
func toolErrorContent(err error) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": err.Error()}},
		"isError": true,
	}
}

// jsonObject 构造 object 类型的 inputSchema。
func jsonObject(properties map[string]any, required ...string) json.RawMessage {
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return json.RawMessage("{\"type\":\"object\"}")
	}
	return raw
}

// strProp / arrayProp 是 inputSchema 的属性构造助手。
func strProp(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func arrayProp(description string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": description,
		"items":       map[string]any{"type": "string"},
	}
}

// numProp 是数值属性的构造助手（上限阈值等整型入参）。
func numProp(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

// decodeArgs 把工具参数解成结构体；空参数视为零值。
func decodeArgs(raw json.RawMessage, out any) error {
	if len(strings.TrimSpace(string(raw))) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// requiredString 校验必填字符串参数。
func (s *Server) requiredString(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("missing required argument %q", name)
	}
	return nil
}

// pathEscape 对 URL 路径段做最小必要转义（ID 只含字母数字与连字符，但仍统一走此函数）。
func pathEscape(value string) string {
	return strings.ReplaceAll(strings.TrimSpace(value), " ", "%20")
}
