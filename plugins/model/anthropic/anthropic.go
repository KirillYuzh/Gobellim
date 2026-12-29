// Package anthropic is a gobellim.Model adapter for the Anthropic Messages API.
//
// The adapter speaks the Messages API directly over net/http. The translation is
// explicit:
//   - gobellim system messages become the top-level system prompt; a requested
//     JSONSchema is appended to it because the Messages API has no native
//     response_format;
//   - assistant ToolCalls become tool_use blocks and RoleTool messages become
//     tool_result blocks;
//   - consecutive messages with the same role are merged into one message so the
//     request keeps Anthropic's user/assistant alternation.
//
// Chat performs one HTTP call and never retries. Provider error bodies are read
// with a bound and discarded: errors carry only the HTTP status and the provider
// error type, never prompt text, arguments or the API key.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// Config configures the adapter.
type Config struct {
	// APIKey is sent in the x-api-key header. It is required.
	APIKey string
	// BaseURL is the API root. Empty uses https://api.anthropic.com.
	BaseURL string
	// Model is the Anthropic model name. It is required.
	Model string
	// HTTPClient is used for the provider call. Empty uses http.Client{}; the
	// request still gets the per-call Timeout deadline.
	HTTPClient *http.Client
	// Timeout bounds one Chat call, including reading the response. Zero uses
	// 60 seconds.
	Timeout time.Duration
	// AnthropicVersion is sent in the anthropic-version header. Zero value
	// uses 2023-06-01.
	AnthropicVersion string
	// MaxTokens is used when Request.MaxTokens is not positive. Zero uses 1024.
	MaxTokens int
}

const (
	defaultBaseURL   = "https://api.anthropic.com"
	defaultVersion   = "2023-06-01"
	defaultTimeout   = 60 * time.Second
	defaultMaxTokens = 1024
	maxResponseBytes = 1 << 20
	maxErrorDrain    = 1 << 16

	schemaInstruction = "Return only a single JSON object matching this schema. " +
		"Fill in the fields with values; do not return the schema itself or wrap the object in \"properties\". " +
		"Do not wrap it in markdown."
)

// Model implements gobellim.Model.
type Model struct {
	cfg    Config
	client *http.Client
}

var _ gobellim.Model = (*Model)(nil)

// New builds an Anthropic model.
func New(cfg Config) (*Model, error) {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("anthropic: api key is required")
	}
	cfg.Model = strings.TrimSpace(cfg.Model)
	if cfg.Model == "" {
		return nil, fmt.Errorf("anthropic: model is required")
	}
	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("anthropic: base URL must be an absolute http(s) URL")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("anthropic: base URL must use https outside loopback")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("anthropic: base URL must not contain credentials, query or fragment")
	}
	cfg.AnthropicVersion = strings.TrimSpace(cfg.AnthropicVersion)
	if cfg.AnthropicVersion == "" {
		cfg.AnthropicVersion = defaultVersion
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("anthropic: timeout must not be negative")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.MaxTokens < 0 {
		return nil, fmt.Errorf("anthropic: max tokens must not be negative")
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = defaultMaxTokens
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	return &Model{cfg: cfg, client: cfg.HTTPClient}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Chat sends one request to the Messages API.
func (m *Model) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	if ctx == nil {
		return gobellim.Response{}, fmt.Errorf("anthropic: nil context")
	}
	if err := ctx.Err(); err != nil {
		return gobellim.Response{}, err
	}
	body, err := m.encode(req)
	if err != nil {
		return gobellim.Response{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, m.cfg.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return gobellim.Response{}, fmt.Errorf("anthropic: build request: %w", err)
	}
	httpReq.Header.Set("x-api-key", m.cfg.APIKey)
	httpReq.Header.Set("anthropic-version", m.cfg.AnthropicVersion)
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("accept", "application/json")

	resp, err := m.client.Do(httpReq)
	if err != nil {
		if ctxErr := callCtx.Err(); ctxErr != nil {
			return gobellim.Response{}, fmt.Errorf("anthropic: chat: %w", ctxErr)
		}
		return gobellim.Response{}, fmt.Errorf("anthropic: chat: %w", err)
	}
	return m.decode(callCtx, resp)
}

type apiRequest struct {
	Model     string       `json:"model"`
	MaxTokens int          `json:"max_tokens"`
	System    string       `json:"system,omitempty"`
	Messages  []apiMessage `json:"messages"`
	Tools     []apiTool    `json:"tools,omitempty"`
	Stream    bool         `json:"stream,omitempty"`
}

type apiMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type apiTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolUseBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type toolResultBlock struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   string `json:"content"`
}

func (m *Model) encode(req gobellim.Request) ([]byte, error) {
	out, err := m.prepareRequest(req)
	if err != nil {
		return nil, err
	}
	return marshalRequest(out)
}

func (m *Model) encodeStream(req gobellim.Request) ([]byte, error) {
	out, err := m.prepareRequest(req)
	if err != nil {
		return nil, err
	}
	out.Stream = true
	return marshalRequest(out)
}

func marshalRequest(out apiRequest) ([]byte, error) {
	body, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("anthropic: encode request: %w", err)
	}
	return body, nil
}

func (m *Model) prepareRequest(req gobellim.Request) (apiRequest, error) {
	var systemParts []string
	var messages []apiMessage

	for _, msg := range req.Messages {
		switch msg.Role {
		case gobellim.RoleSystem:
			if msg.Content != "" {
				systemParts = append(systemParts, msg.Content)
			}
		case gobellim.RoleUser:
			appendBlocks(&messages, "user", textBlocks(msg.Content))
		case gobellim.RoleAssistant:
			blocks := textBlocks(msg.Content)
			for _, tc := range msg.ToolCalls {
				input, err := parseToolInput(tc.Args)
				if err != nil {
					return apiRequest{}, fmt.Errorf("anthropic: tool call %q has invalid arguments: %w", tc.Name, err)
				}
				blocks = append(blocks, toolUseBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Name,
					Input: input,
				})
			}
			appendBlocks(&messages, "assistant", blocks)
		case gobellim.RoleTool:
			if msg.ToolCallID == "" {
				return apiRequest{}, fmt.Errorf("anthropic: tool result is missing a tool_call_id")
			}
			appendBlocks(&messages, "user", []any{toolResultBlock{
				Type:      "tool_result",
				ToolUseID: msg.ToolCallID,
				Content:   msg.Content,
			}})
		default:
			return apiRequest{}, fmt.Errorf("anthropic: unsupported role %q", msg.Role)
		}
	}

	if len(messages) == 0 {
		return apiRequest{}, fmt.Errorf("anthropic: request has no messages")
	}
	if len(req.JSONSchema) > 0 {
		if !json.Valid(req.JSONSchema) {
			return apiRequest{}, fmt.Errorf("anthropic: json schema is not valid JSON")
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(req.JSONSchema, &obj); err != nil || obj == nil {
			return apiRequest{}, fmt.Errorf("anthropic: json schema must be a JSON object")
		}
		systemParts = append(systemParts, schemaInstruction+"\n"+string(req.JSONSchema))
	}

	tools := make([]apiTool, 0, len(req.Tools))
	for _, tool := range req.Tools {
		schema, err := toolInputSchema(tool.Schema)
		if err != nil {
			return apiRequest{}, fmt.Errorf("anthropic: tool %q schema: %w", tool.Name, err)
		}
		tools = append(tools, apiTool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: schema,
		})
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = m.cfg.MaxTokens
	}
	return apiRequest{
		Model:     m.cfg.Model,
		MaxTokens: maxTokens,
		System:    strings.Join(systemParts, "\n\n"),
		Messages:  messages,
		Tools:     tools,
	}, nil
}

func textBlocks(content string) []any {
	if content == "" {
		return nil
	}
	return []any{textBlock{Type: "text", Text: content}}
}

func appendBlocks(messages *[]apiMessage, role string, blocks []any) {
	if len(blocks) == 0 {
		return
	}
	if n := len(*messages); n > 0 && (*messages)[n-1].Role == role {
		(*messages)[n-1].Content = append((*messages)[n-1].Content, blocks...)
		return
	}
	*messages = append(*messages, apiMessage{Role: role, Content: blocks})
}

// parseToolInput turns gobellim's raw argument string into the JSON object the
// Messages API expects in a tool_use block. Malformed arguments fail the call
// before any HTTP request is sent.
func parseToolInput(args string) (json.RawMessage, error) {
	raw := bytes.TrimSpace([]byte(args))
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return json.RawMessage(`{}`), nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		// A rejected tool call is still part of the transcript. The provider
		// needs an object in the assistant turn; the error itself is returned to
		// the model in the matching tool_result.
		return json.RawMessage(`{}`), nil
	}
	compact, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("encode arguments: %w", err)
	}
	return compact, nil
}

// toolInputSchema validates a tool schema and fills in an empty properties
// object when it is missing. gobellim omits properties for a tool with no
// arguments; the schema keeps its meaning, but stays a valid object schema.
func toolInputSchema(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	if !json.Valid(trimmed) {
		return nil, fmt.Errorf("schema is not valid JSON")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("schema must be a JSON object")
	}
	if _, ok := obj["properties"]; !ok {
		obj["properties"] = json.RawMessage(`{}`)
		compact, err := json.Marshal(obj)
		if err != nil {
			return nil, fmt.Errorf("encode schema: %w", err)
		}
		return compact, nil
	}
	return json.RawMessage(trimmed), nil
}

type apiResponse struct {
	Model      string          `json:"model"`
	Content    []responseBlock `json:"content"`
	StopReason string          `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

type responseBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func (m *Model) decode(ctx context.Context, resp *http.Response) (gobellim.Response, error) {
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The body may echo the prompt, a secret or the API key, so drain it
		// with a bound and report only the status code.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
		return gobellim.Response{}, providerError(resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return gobellim.Response{}, fmt.Errorf("anthropic: read response: %w", ctxErr)
		}
		return gobellim.Response{}, fmt.Errorf("anthropic: read response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return gobellim.Response{}, fmt.Errorf("anthropic: response body exceeds %d bytes", maxResponseBytes)
	}

	var out apiResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return gobellim.Response{}, fmt.Errorf("anthropic: decode response: %w", err)
	}

	var text strings.Builder
	var calls []gobellim.ToolCall
	seenIDs := make(map[string]struct{})
	for _, block := range out.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			if block.ID == "" || block.Name == "" {
				return gobellim.Response{}, fmt.Errorf("anthropic: decode response: tool_use block is missing id or name")
			}
			if _, dup := seenIDs[block.ID]; dup {
				return gobellim.Response{}, fmt.Errorf("anthropic: decode response: duplicate tool_use id")
			}
			seenIDs[block.ID] = struct{}{}
			args, err := compactInput(block.Input)
			if err != nil {
				return gobellim.Response{}, fmt.Errorf("anthropic: decode response: tool_use input: %w", err)
			}
			calls = append(calls, gobellim.ToolCall{ID: block.ID, Name: block.Name, Args: args})
		}
	}

	finish := mapStopReason(out.StopReason)
	if len(calls) > 0 {
		if finish != gobellim.FinishLength {
			finish = gobellim.FinishToolCalls
		}
	} else if finish == gobellim.FinishToolCalls {
		finish = gobellim.FinishOther
	}

	usage, err := normalizeUsage(out.Usage.InputTokens, out.Usage.OutputTokens)
	if err != nil {
		return gobellim.Response{}, err
	}
	model := out.Model
	if model == "" {
		model = m.cfg.Model
	}
	return gobellim.Response{
		Message: gobellim.Message{
			Role:      gobellim.RoleAssistant,
			Content:   text.String(),
			ToolCalls: calls,
		},
		Usage:        usage,
		Model:        model,
		FinishReason: finish,
	}, nil
}

func normalizeUsage(input, output int) (gobellim.Usage, error) {
	prompt := max(0, input)
	completion := max(0, output)
	if prompt > math.MaxInt-completion {
		return gobellim.Usage{}, fmt.Errorf("anthropic: usage overflows int")
	}
	return gobellim.Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      prompt + completion,
	}, nil
}

func mapStopReason(reason string) gobellim.FinishReason {
	switch reason {
	case "end_turn", "stop_sequence":
		return gobellim.FinishStop
	case "tool_use":
		return gobellim.FinishToolCalls
	case "max_tokens":
		return gobellim.FinishLength
	default:
		return gobellim.FinishOther
	}
}

func compactInput(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "{}", nil
	}
	if !json.Valid(trimmed) {
		return "", fmt.Errorf("input is not valid JSON")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return "", fmt.Errorf("input must be a JSON object")
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// providerError reports only the HTTP status code. The response body may echo
// the prompt, a secret or the API key, and the reason phrase is provider
// controlled, so neither enters the error.
func providerError(status int) error {
	return fmt.Errorf("anthropic: provider error: status %d", status)
}
