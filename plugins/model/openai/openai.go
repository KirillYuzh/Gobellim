// Package openai implements a gobellim.Model adapter for OpenAI-compatible
// chat completions APIs.
//
// The adapter uses net/http directly: the core module has no dependencies and
// this plugin adds none. It maps gobellim messages, tools and JSON schemas to
// OpenAI chat completions without rewriting their meaning. OpenAI strict
// structured outputs require every object property to be required and
// additionalProperties to be false; the adapter enables strict mode only when
// the supplied schema already satisfies that subset and leaves the schema
// unchanged otherwise.
//
// Provider error bodies may echo the prompt or other data, so an error carries
// only the HTTP status code. The adapter does not retry: retry policy belongs
// to the task configuration. Model also implements gobellim.StreamingModel by
// parsing the OpenAI chat completions SSE stream.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

const (
	defaultBaseURL = "https://api.openai.com/v1"
	defaultTimeout = 60 * time.Second
	// maxResponseBytes bounds the provider body read so a broken or hostile
	// response cannot exhaust memory. The response is decoded after the limit.
	maxResponseBytes = 1 << 20
	// maxErrorDrain lets the connection be reused on a non-2xx response without
	// ever reading the body into an error or allowing it to be unbounded.
	maxErrorDrain = 1 << 16
)

// Config configures the adapter. The application supplies every value; the
// adapter never reads the environment.
type Config struct {
	// APIKey is sent as a Bearer token. It is required unless AllowNoAuth is
	// set for a local or compatible server that does not authenticate.
	APIKey string
	// AllowNoAuth permits an empty APIKey and sends no Authorization header.
	AllowNoAuth bool
	// BaseURL is the API root; the adapter appends /chat/completions.
	BaseURL string
	// Model is the provider model name. It is required.
	Model string
	// HTTPClient overrides the HTTP client. If nil, a client with Timeout is
	// built.
	HTTPClient *http.Client
	// Timeout bounds one Chat or Stream call when the caller's context has no
	// earlier deadline. Zero uses the 60s default.
	Timeout time.Duration
	// DisableStreamUsage omits stream_options.include_usage from Stream requests
	// for compatible servers that reject the field. Usage is still parsed when a
	// server sends usage chunks unsolicited.
	DisableStreamUsage bool
}

// Model implements gobellim.Model.
type Model struct {
	cfg    Config
	client *http.Client
}

var _ gobellim.Model = (*Model)(nil)

// New builds an OpenAI-compatible model. It fails closed on a missing API key
// or model, rejects an invalid base URL and negative timeout, and trims the
// base URL.
func New(cfg Config) (*Model, error) {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" && !cfg.AllowNoAuth {
		return nil, errors.New("openai: api key is required (set AllowNoAuth for an unauthenticated server)")
	}
	cfg.Model = strings.TrimSpace(cfg.Model)
	if cfg.Model == "" {
		return nil, errors.New("openai: model is required")
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("openai: base URL must be an absolute http(s) URL")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, errors.New("openai: base URL must use https outside loopback")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("openai: base URL must not contain credentials, query or fragment")
	}
	if cfg.Timeout < 0 {
		return nil, errors.New("openai: timeout must not be negative")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}
	return &Model{cfg: cfg, client: client}, nil
}

// Chat sends one chat completions request and maps the first choice back to
// gobellim.Response. It performs exactly one HTTP request: retries are not
// part of the adapter.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (m *Model) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	if ctx == nil {
		return gobellim.Response{}, errors.New("openai: nil context")
	}
	if err := ctx.Err(); err != nil {
		return gobellim.Response{}, err
	}
	if len(req.Messages) == 0 {
		return gobellim.Response{}, errors.New("openai: request has no messages")
	}
	body, err := m.encode(req)
	if err != nil {
		return gobellim.Response{}, err
	}

	rctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(rctx, http.MethodPost, m.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return gobellim.Response{}, fmt.Errorf("openai: build request: %w", err)
	}
	if m.cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+m.cfg.APIKey)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := m.client.Do(httpReq)
	if err != nil {
		if ctxErr := rctx.Err(); ctxErr != nil {
			return gobellim.Response{}, fmt.Errorf("openai: chat: %w", ctxErr)
		}
		return gobellim.Response{}, fmt.Errorf("openai: chat: %w", err)
	}
	return m.decode(rctx, resp)
}

func (m *Model) encode(req gobellim.Request) ([]byte, error) {
	return m.encodeRequest(req, false)
}

func (m *Model) encodeStream(req gobellim.Request) ([]byte, error) {
	return m.encodeRequest(req, true)
}

func (m *Model) encodeRequest(req gobellim.Request, stream bool) ([]byte, error) {
	messages := make([]chatMessage, 0, len(req.Messages))
	for _, msg := range req.Messages {
		cm, err := encodeMessage(msg)
		if err != nil {
			return nil, err
		}
		messages = append(messages, cm)
	}
	out := chatRequest{
		Model:    m.cfg.Model,
		Messages: messages,
	}
	if req.MaxTokens > 0 {
		out.MaxTokens = req.MaxTokens
	}
	for _, tool := range req.Tools {
		params, err := toolParameters(tool.Schema)
		if err != nil {
			return nil, err
		}
		out.Tools = append(out.Tools, chatTool{
			Type: "function",
			Function: chatToolFunction{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  params,
			},
		})
	}
	if len(req.JSONSchema) > 0 {
		schema := bytes.TrimSpace(req.JSONSchema)
		if len(schema) == 0 || !json.Valid(schema) {
			return nil, errors.New("openai: JSON schema is not valid JSON")
		}
		if !isJSONObject(schema) {
			return nil, errors.New("openai: JSON schema must be a JSON object")
		}
		out.ResponseFormat = &responseFormat{
			Type: "json_schema",
			JSONSchema: responseSchema{
				Name:   "response",
				Schema: append(json.RawMessage(nil), schema...),
				Strict: strictCompatible(schema),
			},
		}
	}
	if stream {
		out.Stream = true
		if !m.cfg.DisableStreamUsage {
			out.StreamOptions = &streamOptions{IncludeUsage: true}
		}
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("openai: encode request: %w", err)
	}
	return body, nil
}

func encodeMessage(msg gobellim.Message) (chatMessage, error) {
	switch msg.Role {
	case gobellim.RoleSystem, gobellim.RoleUser, gobellim.RoleAssistant:
		cm := chatMessage{
			Role:    string(msg.Role),
			Content: messageContent(msg),
			Name:    msg.Name,
		}
		if msg.Role == gobellim.RoleAssistant && len(msg.ToolCalls) > 0 {
			cm.ToolCalls = make([]chatToolCall, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				cm.ToolCalls = append(cm.ToolCalls, chatToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: chatFunctionCall{
						Name:      tc.Name,
						Arguments: tc.Args,
					},
				})
			}
		}
		return cm, nil
	case gobellim.RoleTool:
		// A tool message requires content even when the tool result is empty;
		// the OpenAI tool message has no name field, the call is identified by
		// tool_call_id.
		content := msg.Content
		return chatMessage{
			Role:       "tool",
			ToolCallID: msg.ToolCallID,
			Content:    &content,
		}, nil
	default:
		return chatMessage{}, fmt.Errorf("openai: unsupported message role %q", msg.Role)
	}
}

// messageContent keeps content present for system and user messages even when
// it is empty. An assistant message that only carries tool calls omits content;
// every other assistant message sends an explicit string.
func messageContent(msg gobellim.Message) *string {
	if msg.Content != "" {
		content := msg.Content
		return &content
	}
	if msg.Role == gobellim.RoleAssistant && len(msg.ToolCalls) > 0 {
		return nil
	}
	empty := ""
	return &empty
}

// toolParameters keeps the gobellim schema as-is. Only a missing schema (a
// tool with no arguments) is replaced with an empty object schema, because
// OpenAI expects function parameters to be a schema object.
func toolParameters(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("openai: tool schema is not valid JSON")
	}
	if !isJSONObject(trimmed) {
		return nil, errors.New("openai: tool schema must be a JSON object")
	}
	return append(json.RawMessage(nil), trimmed...), nil
}

func isJSONObject(raw json.RawMessage) bool {
	var obj map[string]json.RawMessage
	return json.Unmarshal(raw, &obj) == nil && obj != nil
}

// strictCompatible reports whether a schema already satisfies the structural
// rules of OpenAI strict structured outputs: every object disallows additional
// properties and requires all of its declared properties. The schema is never
// rewritten to satisfy strict mode, because making an optional field required
// would change validation semantics.
func strictCompatible(raw json.RawMessage) bool {
	var node map[string]json.RawMessage
	if err := json.Unmarshal(raw, &node); err != nil {
		return false
	}
	for _, key := range []string{"$ref", "$defs", "definitions", "anyOf", "oneOf", "allOf", "not", "if", "then", "else"} {
		if _, ok := node[key]; ok {
			return false
		}
	}
	typ := ""
	if rawType, ok := node["type"]; ok {
		if err := json.Unmarshal(rawType, &typ); err != nil {
			return false
		}
	}
	var props map[string]json.RawMessage
	if rawProps, ok := node["properties"]; ok {
		if err := json.Unmarshal(rawProps, &props); err != nil {
			return false
		}
	}
	if typ == "object" || len(props) > 0 {
		rawAdditional, ok := node["additionalProperties"]
		if !ok {
			return false
		}
		var additional bool
		if err := json.Unmarshal(rawAdditional, &additional); err != nil || additional {
			return false
		}
		var required []string
		if rawRequired, ok := node["required"]; ok {
			if err := json.Unmarshal(rawRequired, &required); err != nil {
				return false
			}
		}
		missing := make(map[string]struct{}, len(props))
		for name := range props {
			missing[name] = struct{}{}
		}
		for _, name := range required {
			delete(missing, name)
		}
		if len(missing) > 0 {
			return false
		}
		for _, prop := range props {
			if !strictCompatible(prop) {
				return false
			}
		}
	}
	if typ == "array" {
		items, ok := node["items"]
		if !ok || !strictCompatible(items) {
			return false
		}
	}
	return true
}

func (m *Model) decode(ctx context.Context, resp *http.Response) (gobellim.Response, error) {
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The body may echo the prompt or a secret; the status code alone
		// classifies the failure without transmitting provider text.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
		return gobellim.Response{}, fmt.Errorf("openai: chat returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return gobellim.Response{}, fmt.Errorf("openai: read response: %w", ctxErr)
		}
		return gobellim.Response{}, fmt.Errorf("openai: read response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return gobellim.Response{}, fmt.Errorf("openai: response exceeds %d bytes", maxResponseBytes)
	}

	var cr chatResponse
	if err := json.Unmarshal(data, &cr); err != nil {
		return gobellim.Response{}, fmt.Errorf("openai: decode response: %w", err)
	}
	if len(cr.Choices) == 0 {
		return gobellim.Response{}, errors.New("openai: response has no choices")
	}
	choice := cr.Choices[0]

	content, err := rawString(choice.Message.Content)
	if err != nil {
		return gobellim.Response{}, errors.New("openai: message content is not a JSON string")
	}
	msg := gobellim.Message{Role: gobellim.RoleAssistant, Content: content}
	seenIDs := make(map[string]struct{}, len(choice.Message.ToolCalls))
	for _, tc := range choice.Message.ToolCalls {
		if tc.ID == "" || tc.Function.Name == "" {
			return gobellim.Response{}, errors.New("openai: tool call is missing id or name")
		}
		if _, dup := seenIDs[tc.ID]; dup {
			return gobellim.Response{}, errors.New("openai: duplicate tool call id")
		}
		seenIDs[tc.ID] = struct{}{}
		args, err := rawString(tc.Function.Arguments)
		if err != nil {
			return gobellim.Response{}, errors.New("openai: tool call arguments are not a JSON string")
		}
		if len(bytes.TrimSpace([]byte(args))) == 0 {
			args = "{}"
		}
		msg.ToolCalls = append(msg.ToolCalls, gobellim.ToolCall{
			ID:   tc.ID,
			Name: tc.Function.Name,
			Args: args,
		})
	}

	finish := mapFinish(choice.FinishReason)
	if len(msg.ToolCalls) > 0 {
		if finish != gobellim.FinishLength {
			finish = gobellim.FinishToolCalls
		}
	} else if finish == gobellim.FinishToolCalls {
		// The contract forbids tool_calls without a tool call; an inconsistent
		// provider answer becomes Other rather than a false tool-call state.
		finish = gobellim.FinishOther
	}
	usage, err := normalizeUsage(cr.Usage)
	if err != nil {
		return gobellim.Response{}, err
	}
	model := cr.Model
	if model == "" {
		model = m.cfg.Model
	}
	return gobellim.Response{
		Message:      msg,
		Usage:        usage,
		Model:        model,
		FinishReason: finish,
	}, nil
}

// rawString decodes a JSON string field and treats absent or null as empty. A
// non-string value is an error that deliberately carries no provider data.
func rawString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", err
	}
	return s, nil
}

func normalizeUsage(u chatUsage) (gobellim.Usage, error) {
	prompt := max(0, u.PromptTokens)
	completion := max(0, u.CompletionTokens)
	total := max(0, u.TotalTokens)
	if prompt > math.MaxInt-completion {
		return gobellim.Usage{}, errors.New("openai: usage overflows int")
	}
	if sum := prompt + completion; total < sum {
		total = sum
	}
	return gobellim.Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
	}, nil
}

func mapFinish(reason string) gobellim.FinishReason {
	switch strings.ToLower(reason) {
	case "stop":
		return gobellim.FinishStop
	case "tool_calls":
		return gobellim.FinishToolCalls
	case "length":
		return gobellim.FinishLength
	default:
		return gobellim.FinishOther
	}
}

type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	Tools          []chatTool      `json:"tools,omitempty"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
	MaxTokens      int             `json:"max_tokens,omitempty"`
	Stream         bool            `json:"stream,omitempty"`
	StreamOptions  *streamOptions  `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    *string        `json:"content,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatTool struct {
	Type     string           `json:"type"`
	Function chatToolFunction `json:"function"`
}

type chatToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type responseFormat struct {
	Type       string         `json:"type"`
	JSONSchema responseSchema `json:"json_schema"`
}

type responseSchema struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
	Strict bool            `json:"strict"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content   json.RawMessage `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage chatUsage `json:"usage"`
	Model string    `json:"model"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}
