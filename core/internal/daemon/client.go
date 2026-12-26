package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// apiTimeout 是 CLI/MCP 调用的单次超时：任务组操作可能涉及 git 合并，留足余量。
const apiTimeout = 60 * time.Second

// maxResponseBytes 限制单次响应体，避免异常服务把客户端内存吃满。
const maxResponseBytes = 8 << 20

// Client 是 CLI 与 MCP Server 共用的 HTTP 客户端（双 Token 之一随请求下发）。
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// NewClient 构造客户端；baseURL 允许带尾部斜杠。
func NewClient(baseURL, token string) *Client {
	return &Client{
		BaseURL: strings.TrimSuffix(strings.TrimSpace(baseURL), "/"),
		Token:   strings.TrimSpace(token),
		HTTP:    &http.Client{Timeout: apiTimeout},
	}
}

// WithTimeout 克隆一个使用指定超时的客户端副本（保留 BaseURL/Token/Transport），用于长阻塞同步调用。
func (c *Client) WithTimeout(timeout time.Duration) *Client {
	if c == nil {
		return nil
	}
	clone := &Client{
		BaseURL: c.BaseURL,
		Token:   c.Token,
		HTTP:    &http.Client{Timeout: timeout},
	}
	if c.HTTP != nil {
		clone.HTTP.Transport = c.HTTP.Transport
		clone.HTTP.CheckRedirect = c.HTTP.CheckRedirect
		clone.HTTP.Jar = c.HTTP.Jar
	}
	return clone
}

// APIError 是服务端返回的非 2xx 结果，Status 供调用方做 403/409 分支。
type APIError struct {
	Status int
	Body   string
}

// Error 实现 error，输出附带服务端原始报文便于排障。
func (e *APIError) Error() string {
	return fmt.Sprintf("taskhub api: http %d: %s", e.Status, strings.TrimSpace(e.Body))
}

// Do 发起一次请求并返回状态码与原始响应体。
func (c *Client) Do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("taskhub client: encode request: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("taskhub client: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("taskhub client: read response: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// Call 发起请求并在 2xx 时把响应体反序列化进 out。
func (c *Client) Call(ctx context.Context, method, path string, body, out any) error {
	status, raw, err := c.Do(ctx, method, path, body)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return &APIError{Status: status, Body: string(raw)}
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("taskhub client: decode response: %w", err)
	}
	return nil
}
