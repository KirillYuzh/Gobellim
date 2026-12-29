// Package mcp implements a minimal Model Context Protocol client over the
// Streamable HTTP transport and wraps discovered tools as gobellim tools.
//
// The server is untrusted: tool descriptions, annotations and results are data.
// Annotations never decide policy, and the client never logs headers, tokens,
// arguments or response bodies. Errors carry only the method, HTTP status, RPC
// error code or a size limit.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrInvalidConfig signals a missing or unusable configuration.
	ErrInvalidConfig = errors.New("mcp: invalid configuration")
	// ErrInvalidResponse signals a malformed or inconsistent response payload.
	ErrInvalidResponse = errors.New("mcp: invalid response")
	// ErrBudget signals an exceeded response, schema, tool, page or argument limit.
	ErrBudget = errors.New("mcp: budget exceeded")
	// ErrProtocol signals a JSON-RPC, HTTP status or session error.
	ErrProtocol = errors.New("mcp: protocol error")
	// ErrInvalidArgs signals arguments that are not a JSON object.
	ErrInvalidArgs = errors.New("mcp: invalid arguments")
)

const (
	defaultProtocolVersion        = "2025-06-18"
	defaultTimeout                = 30 * time.Second
	defaultMaxResponseBytes int64 = 1 << 20
	defaultMaxSchemaBytes   int64 = 64 << 10
	defaultMaxArgsBytes     int64 = 256 << 10
	defaultMaxTools               = 256
	defaultMaxPages               = 16
	clientName                    = "gobellim-mcp-client"
	clientVersion                 = "0.1"
)

// Config configures the MCP client. The application supplies every value; the
// client never reads the environment and never logs.
type Config struct {
	// Endpoint is the MCP Streamable HTTP endpoint. It is required and must be
	// https unless AllowInsecureHTTP is set for a local test server.
	Endpoint string
	// AllowInsecureHTTP permits an http:// endpoint. Do not use it in production.
	AllowInsecureHTTP bool
	// Headers are sent on every request. They are copied at construction.
	Headers map[string]string
	// Token is sent as "Authorization: Bearer <Token>" unless Headers already
	// carries an Authorization header.
	Token string
	// ProtocolVersion is sent in initialize. Zero uses the current version.
	ProtocolVersion string
	// HTTPClient overrides the HTTP client. It is cloned, never mutated, and its
	// timeout is set to Timeout when zero.
	HTTPClient *http.Client
	// Timeout bounds one request when the caller's context has no earlier
	// deadline. Zero uses 30s.
	Timeout time.Duration
	// MaxResponseBytes bounds one HTTP response body. Zero uses 1 MiB.
	MaxResponseBytes int64
	// MaxSchemaBytes bounds one tool input/output schema. Zero uses 64 KiB.
	MaxSchemaBytes int64
	// MaxTools bounds the number of tools returned across pages. Zero uses 256.
	MaxTools int
	// MaxPages bounds tools/list pages. Zero uses 16.
	MaxPages int
	// MaxArgsBytes bounds tools/call arguments. Zero uses 256 KiB.
	MaxArgsBytes int64
}

// Client is a Streamable HTTP MCP client.
type Client struct {
	cfg     Config
	client  *http.Client
	headers http.Header
	nextID  atomic.Int64

	initMu sync.Mutex
	mu     sync.Mutex
	// The fields below are guarded by mu.
	initialized     bool
	sessionID       string
	protocolVersion string
}

// Tool is one tool from tools/list. Description and Annotations are untrusted
// server data: Annotations are kept only as a raw hint and never read for
// policy.
type Tool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  json.RawMessage `json:"annotations,omitempty"`
}

// Content is one content block of a tools/call result.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// CallResult is the result of tools/call.
type CallResult struct {
	Content           []Content       `json:"content,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

// New validates cfg and builds a Client.
func New(cfg Config) (*Client, error) {
	cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("%w: endpoint is required", ErrInvalidConfig)
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || !u.IsAbs() || u.Host == "" || u.Opaque != "" || u.User != nil || u.Fragment != "" || strings.Contains(cfg.Endpoint, "#") {
		return nil, fmt.Errorf("%w: endpoint must be an absolute URL without credentials or fragment", ErrInvalidConfig)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !cfg.AllowInsecureHTTP {
			return nil, fmt.Errorf("%w: endpoint must use https (set AllowInsecureHTTP for local tests)", ErrInvalidConfig)
		}
	default:
		return nil, fmt.Errorf("%w: endpoint must use https", ErrInvalidConfig)
	}

	headers := make(http.Header, len(cfg.Headers)+1)
	for k, v := range cfg.Headers {
		if k == "" || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: invalid request header", ErrInvalidConfig)
		}
		headers.Set(k, v)
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		if strings.ContainsAny(token, "\r\n") {
			return nil, fmt.Errorf("%w: invalid request header", ErrInvalidConfig)
		}
		if headers.Get("Authorization") == "" {
			headers.Set("Authorization", "Bearer "+token)
		}
	}

	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("%w: timeout must not be negative", ErrInvalidConfig)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.ProtocolVersion == "" {
		cfg.ProtocolVersion = defaultProtocolVersion
	}
	if !validHeaderToken(cfg.ProtocolVersion) {
		return nil, fmt.Errorf("%w: invalid protocol version", ErrInvalidConfig)
	}
	if cfg.MaxResponseBytes, err = byteLimit("MaxResponseBytes", cfg.MaxResponseBytes, defaultMaxResponseBytes); err != nil {
		return nil, err
	}
	if cfg.MaxSchemaBytes, err = byteLimit("MaxSchemaBytes", cfg.MaxSchemaBytes, defaultMaxSchemaBytes); err != nil {
		return nil, err
	}
	if cfg.MaxArgsBytes, err = byteLimit("MaxArgsBytes", cfg.MaxArgsBytes, defaultMaxArgsBytes); err != nil {
		return nil, err
	}
	if cfg.MaxTools, err = countLimit("MaxTools", cfg.MaxTools, defaultMaxTools); err != nil {
		return nil, err
	}
	if cfg.MaxPages, err = countLimit("MaxPages", cfg.MaxPages, defaultMaxPages); err != nil {
		return nil, err
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	} else {
		clone := *client
		client = &clone
	}
	if client.Timeout == 0 {
		client.Timeout = cfg.Timeout
	}
	client.CheckRedirect = redirectPolicy(client.CheckRedirect)

	return &Client{cfg: cfg, client: client, headers: headers}, nil
}

func byteLimit(name string, v, def int64) (int64, error) {
	if v < 0 {
		return 0, fmt.Errorf("%w: %s must not be negative", ErrInvalidConfig, name)
	}
	if v == 0 {
		return def, nil
	}
	return v, nil
}

func countLimit(name string, v, def int) (int, error) {
	if v < 0 {
		return 0, fmt.Errorf("%w: %s must not be negative", ErrInvalidConfig, name)
	}
	if v == 0 {
		return def, nil
	}
	return v, nil
}

// redirectPolicy blocks redirects by default and never lets a custom
// CheckRedirect follow a redirect to another origin, where request headers
// such as Authorization would leave the configured endpoint.
func redirectPolicy(next func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	if next == nil {
		return func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameOrigin(via[len(via)-1].URL, req.URL) {
			return errors.New("mcp: cross-origin redirect refused")
		}
		return next(req, via)
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// Initialize performs the initialize handshake and sends
// notifications/initialized. It is idempotent and safe for concurrent callers.
func (c *Client) Initialize(ctx context.Context) error {
	if ctx == nil {
		return errors.New("mcp: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.initMu.Lock()
	defer c.initMu.Unlock()

	c.mu.Lock()
	if c.initialized {
		c.mu.Unlock()
		return nil
	}
	version := c.cfg.ProtocolVersion
	c.mu.Unlock()

	params := initializeParams{
		ProtocolVersion: version,
		Capabilities:    struct{}{},
		ClientInfo:      clientInfo{Name: clientName, Version: clientVersion},
	}
	raw, header, err := c.roundTrip(ctx, "initialize", params, false)
	if err != nil {
		return err
	}
	var result initializeResult
	if err := decodeResult("initialize", raw, &result); err != nil {
		return err
	}
	negotiated := result.ProtocolVersion
	if negotiated == "" {
		negotiated = version
	}
	sid := header.Get("Mcp-Session-Id")
	if sid != "" && !validHeaderToken(sid) {
		return fmt.Errorf("%w: initialize: invalid session id", ErrProtocol)
	}
	if !validHeaderToken(negotiated) {
		return fmt.Errorf("%w: initialize: invalid protocol version", ErrProtocol)
	}
	c.mu.Lock()
	if sid != "" {
		c.sessionID = sid
	}
	c.protocolVersion = negotiated
	c.mu.Unlock()

	if err := c.notify(ctx, "notifications/initialized"); err != nil {
		c.mu.Lock()
		c.sessionID = ""
		c.protocolVersion = ""
		c.mu.Unlock()
		return err
	}

	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()
	return nil
}

// validHeaderToken keeps a server-provided session id or protocol version to
// a bounded visible ASCII token before it is stored and sent as a header on
// later requests.
func validHeaderToken(s string) bool {
	if len(s) == 0 || len(s) > 1024 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func schemaObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	return trimmed[0] == '{' && json.Valid(trimmed)
}

func (c *Client) ensureInitialized(ctx context.Context) error {
	c.mu.Lock()
	done := c.initialized
	c.mu.Unlock()
	if done {
		return nil
	}
	return c.Initialize(ctx)
}

func (c *Client) notify(ctx context.Context, method string) error {
	_, _, err := c.roundTrip(ctx, method, nil, true)
	return err
}

// ListTools lists every tool from tools/list, following nextCursor pages within
// MaxPages and MaxTools. Duplicate tool names and repeated cursors are errors.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	if err := c.ensureInitialized(ctx); err != nil {
		return nil, err
	}
	var out []Tool
	seenNames := make(map[string]struct{})
	seenCursors := make(map[string]struct{})
	cursor := ""
	for page := 1; ; page++ {
		if page > c.cfg.MaxPages {
			return nil, fmt.Errorf("%w: tools/list exceeded %d pages", ErrBudget, c.cfg.MaxPages)
		}
		var params any
		if cursor != "" {
			params = listToolsParams{Cursor: cursor}
		}
		raw, _, err := c.roundTrip(ctx, "tools/list", params, false)
		if err != nil {
			return nil, err
		}
		var result listToolsResult
		if err := decodeResult("tools/list", raw, &result); err != nil {
			return nil, err
		}
		if result.Tools == nil {
			return nil, fmt.Errorf("%w: tools/list: missing tools", ErrInvalidResponse)
		}
		for _, wt := range result.Tools {
			if len(out) >= c.cfg.MaxTools {
				return nil, fmt.Errorf("%w: tools/list exceeds %d tools", ErrBudget, c.cfg.MaxTools)
			}
			tool, err := validateTool(wt, c.cfg.MaxSchemaBytes)
			if err != nil {
				return nil, err
			}
			if _, dup := seenNames[tool.Name]; dup {
				return nil, fmt.Errorf("%w: tools/list returned a duplicate tool name", ErrInvalidResponse)
			}
			seenNames[tool.Name] = struct{}{}
			out = append(out, tool)
		}
		if result.NextCursor == "" {
			return out, nil
		}
		if _, dup := seenCursors[result.NextCursor]; dup {
			return nil, fmt.Errorf("%w: tools/list repeated a cursor", ErrProtocol)
		}
		seenCursors[result.NextCursor] = struct{}{}
		cursor = result.NextCursor
	}
}

const (
	maxToolNameLen        = 128
	maxToolDescriptionLen = 4096
)

// validateToolText bounds the untrusted fields that reach a model prompt as
// tool metadata. A server may send an arbitrarily large or control-laden
// description; only a bounded, printable one is kept.
func validateToolText(name, description string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: tool name is required", ErrInvalidConfig)
	}
	if len(name) > maxToolNameLen {
		return fmt.Errorf("%w: tool name exceeds %d bytes", ErrBudget, maxToolNameLen)
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' {
			continue
		}
		return fmt.Errorf("%w: tool name contains an unsupported character", ErrInvalidConfig)
	}
	if len(description) > maxToolDescriptionLen {
		return fmt.Errorf("%w: tool description exceeds %d bytes", ErrBudget, maxToolDescriptionLen)
	}
	for _, r := range description {
		if r == '\n' || r == '\t' {
			continue
		}
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: tool description contains a control character", ErrInvalidConfig)
		}
	}
	return nil
}

func validateTool(wt wireTool, maxSchema int64) (Tool, error) {
	if err := validateToolText(wt.Name, wt.Description); err != nil {
		return Tool{}, fmt.Errorf("%w: tools/list: %w", ErrInvalidResponse, err)
	}
	schema := bytes.TrimSpace(wt.InputSchema)
	if len(schema) == 0 || bytes.Equal(schema, []byte("null")) {
		return Tool{}, fmt.Errorf("%w: tools/list returned a tool without an input schema", ErrInvalidResponse)
	}
	if int64(len(schema)) > maxSchema {
		return Tool{}, fmt.Errorf("%w: tool input schema exceeds %d bytes", ErrBudget, maxSchema)
	}
	if !schemaObject(schema) {
		return Tool{}, fmt.Errorf("%w: tools/list returned a non-object input schema", ErrInvalidResponse)
	}
	if out := bytes.TrimSpace(wt.OutputSchema); len(out) > 0 && !bytes.Equal(out, []byte("null")) {
		if int64(len(out)) > maxSchema {
			return Tool{}, fmt.Errorf("%w: tool output schema exceeds %d bytes", ErrBudget, maxSchema)
		}
		if !schemaObject(out) {
			return Tool{}, fmt.Errorf("%w: tools/list returned a non-object output schema", ErrInvalidResponse)
		}
	}
	return Tool{
		Name:         wt.Name,
		Title:        wt.Title,
		Description:  wt.Description,
		InputSchema:  cloneRaw(wt.InputSchema),
		OutputSchema: cloneRaw(wt.OutputSchema),
		Annotations:  cloneRaw(wt.Annotations),
	}, nil
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// CallTool calls one MCP tool. args must be a JSON object (nil/empty becomes
// {}). A server-reported isError is returned in CallResult.IsError, not as a Go
// error, so callers can decide how to surface it.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (CallResult, error) {
	if err := c.ensureInitialized(ctx); err != nil {
		return CallResult{}, err
	}
	if strings.TrimSpace(name) == "" {
		return CallResult{}, fmt.Errorf("%w: tool name is required", ErrInvalidConfig)
	}
	if int64(len(args)) > c.cfg.MaxArgsBytes {
		return CallResult{}, fmt.Errorf("%w: arguments exceed %d bytes", ErrBudget, c.cfg.MaxArgsBytes)
	}
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	if !json.Valid(trimmed) || trimmed[0] != '{' {
		return CallResult{}, fmt.Errorf("%w: arguments must be a JSON object", ErrInvalidArgs)
	}
	params := callToolParams{Name: name, Arguments: json.RawMessage(trimmed)}
	raw, _, err := c.roundTrip(ctx, "tools/call", params, false)
	if err != nil {
		return CallResult{}, err
	}
	var result CallResult
	if err := decodeResult("tools/call", raw, &result); err != nil {
		return CallResult{}, err
	}
	return result, nil
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// rpcError keeps only the numeric code: the server message is untrusted and
// may echo tokens or arguments, so it is neither stored nor surfaced.
type rpcError struct {
	Code int `json:"code"`
}

type initializeParams struct {
	ProtocolVersion string     `json:"protocolVersion"`
	Capabilities    struct{}   `json:"capabilities"`
	ClientInfo      clientInfo `json:"clientInfo"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeResult struct {
	ProtocolVersion string          `json:"protocolVersion"`
	Capabilities    json.RawMessage `json:"capabilities,omitempty"`
	ServerInfo      json.RawMessage `json:"serverInfo,omitempty"`
}

type listToolsParams struct {
	Cursor string `json:"cursor,omitempty"`
}

type listToolsResult struct {
	Tools      []wireTool `json:"tools"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

type wireTool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  json.RawMessage `json:"annotations,omitempty"`
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func drain(r io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r, 4096))
}

func (c *Client) roundTrip(ctx context.Context, method string, params any, notification bool) (json.RawMessage, http.Header, error) {
	if ctx == nil {
		return nil, nil, errors.New("mcp: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	msg := rpcRequest{JSONRPC: "2.0", Method: method, Params: params}
	var id int64
	if !notification {
		id = c.nextID.Add(1)
		msg.ID = &id
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s: encode request", ErrProtocol, method)
	}

	rctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(rctx, http.MethodPost, c.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s: build request", ErrProtocol, method)
	}
	for key, values := range c.headers {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")

	c.mu.Lock()
	sessionID := c.sessionID
	protocolVersion := c.protocolVersion
	c.mu.Unlock()
	if sessionID != "" {
		httpReq.Header.Set("Mcp-Session-Id", sessionID)
	}
	if protocolVersion != "" && method != "initialize" {
		httpReq.Header.Set("MCP-Protocol-Version", protocolVersion)
	}

	resp, err := c.client.Do(httpReq)
	if err != nil {
		if ctxErr := rctx.Err(); ctxErr != nil {
			return nil, nil, fmt.Errorf("mcp: %s: %w", method, ctxErr)
		}
		return nil, nil, fmt.Errorf("%w: %s request failed", ErrProtocol, method)
	}
	defer func() { _ = resp.Body.Close() }()
	header := resp.Header.Clone()

	if notification {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			drain(resp.Body)
			return nil, nil, fmt.Errorf("%w: %s: HTTP %d", ErrProtocol, method, resp.StatusCode)
		}
		drain(resp.Body)
		return nil, header, nil
	}
	if resp.StatusCode != http.StatusOK {
		drain(resp.Body)
		return nil, nil, fmt.Errorf("%w: %s: HTTP %d", ErrProtocol, method, resp.StatusCode)
	}

	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s: missing content type", ErrInvalidResponse, method)
	}
	switch mediaType {
	case "application/json":
		data, err := readLimited(method, resp.Body, c.cfg.MaxResponseBytes)
		if err != nil {
			if ctxErr := rctx.Err(); ctxErr != nil {
				return nil, nil, fmt.Errorf("mcp: %s: %w", method, ctxErr)
			}
			if errors.Is(err, ErrBudget) {
				return nil, nil, err
			}
			return nil, nil, fmt.Errorf("%w: %s: read response", ErrProtocol, method)
		}
		raw, err := parseResponse(method, data, id)
		if err != nil {
			return nil, nil, err
		}
		return raw, header, nil
	case "text/event-stream":
		raw, err := readSSEResponse(rctx, method, resp.Body, c.cfg.MaxResponseBytes, id)
		if err != nil {
			return nil, nil, err
		}
		return raw, header, nil
	default:
		drain(resp.Body)
		return nil, nil, fmt.Errorf("%w: %s: unsupported content type", ErrInvalidResponse, method)
	}
}

func readLimited(method string, r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: %s: response exceeds %d bytes", ErrBudget, method, limit)
	}
	return data, nil
}

func parseResponse(method string, data []byte, id int64) (json.RawMessage, error) {
	var resp rpcResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("%w: %s: malformed JSON", ErrInvalidResponse, method)
	}
	if resp.JSONRPC != "2.0" {
		return nil, fmt.Errorf("%w: %s: invalid jsonrpc version", ErrInvalidResponse, method)
	}
	if resp.Method != "" || !idMatches(resp.ID, id) {
		return nil, fmt.Errorf("%w: %s: response id mismatch", ErrProtocol, method)
	}
	return resultFromResponse(method, resp)
}

func resultFromResponse(method string, resp rpcResponse) (json.RawMessage, error) {
	if resp.Error != nil {
		return nil, fmt.Errorf("%w: %s: rpc error %d", ErrProtocol, method, resp.Error.Code)
	}
	if len(bytes.TrimSpace(resp.Result)) == 0 {
		return nil, fmt.Errorf("%w: %s: missing result", ErrInvalidResponse, method)
	}
	return resp.Result, nil
}

func idMatches(raw json.RawMessage, want int64) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	return string(trimmed) == strconv.FormatInt(want, 10)
}

func decodeResult(method string, raw json.RawMessage, v any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("%w: %s: missing result", ErrInvalidResponse, method)
	}
	if err := json.Unmarshal(trimmed, v); err != nil {
		return fmt.Errorf("%w: %s: invalid result", ErrInvalidResponse, method)
	}
	return nil
}

func readSSEResponse(ctx context.Context, method string, body io.Reader, limit int64, id int64) (json.RawMessage, error) {
	r := bufio.NewReaderSize(io.LimitReader(body, limit+1), 4096)
	var total int64
	var data []string
	dispatch := func() (json.RawMessage, bool, error) {
		if len(data) == 0 {
			return nil, false, nil
		}
		payload := strings.Join(data, "\n")
		data = nil
		if strings.TrimSpace(payload) == "" {
			return nil, false, nil
		}
		return handleSSEEvent(method, payload, id)
	}
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("mcp: %s: %w", method, ctxErr)
		}
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			total += int64(len(line))
			if total > limit {
				return nil, fmt.Errorf("%w: %s: response exceeds %d bytes", ErrBudget, method, limit)
			}
			line = strings.TrimPrefix(line, "\ufeff")
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")
			if line == "" {
				raw, found, derr := dispatch()
				if derr != nil {
					return nil, derr
				}
				if found {
					return raw, nil
				}
			} else if !strings.HasPrefix(line, ":") {
				field, value, hasValue := strings.Cut(line, ":")
				if !hasValue {
					field, value = line, ""
				}
				if field == "data" {
					value = strings.TrimPrefix(value, " ")
					data = append(data, value)
				}
			}
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("mcp: %s: %w", method, ctxErr)
			}
			if !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("%w: %s: read stream", ErrProtocol, method)
			}
			raw, found, derr := dispatch()
			if derr != nil {
				return nil, derr
			}
			if found {
				return raw, nil
			}
			return nil, fmt.Errorf("%w: %s: stream ended without a response", ErrProtocol, method)
		}
	}
}

func handleSSEEvent(method, payload string, id int64) (json.RawMessage, bool, error) {
	var resp rpcResponse
	if err := json.Unmarshal([]byte(payload), &resp); err != nil {
		return nil, false, fmt.Errorf("%w: %s: malformed event JSON", ErrInvalidResponse, method)
	}
	if resp.JSONRPC != "2.0" {
		return nil, false, fmt.Errorf("%w: %s: invalid jsonrpc version", ErrInvalidResponse, method)
	}
	// Notifications and server-initiated requests have no matching response id.
	trimmedID := bytes.TrimSpace(resp.ID)
	if resp.Method != "" || len(trimmedID) == 0 || bytes.Equal(trimmedID, []byte("null")) || !idMatches(resp.ID, id) {
		return nil, false, nil
	}
	raw, err := resultFromResponse(method, resp)
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}
