package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit/contract"
)

const successBody = `{
	"choices":[{"message":{"role":"assistant","content":"{}"},"finish_reason":"stop"}],
	"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2},
	"model":"gpt-test"
}`

func newTestModel(t *testing.T, handler http.HandlerFunc) *Model {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	m, err := New(Config{
		APIKey:  "test-key",
		BaseURL: server.URL + "/v1",
		Model:   "gpt-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestModelContract(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	})
	contract.CheckModel(t, m)
}

func TestConfigValidation(t *testing.T) {
	t.Run("requires api key", func(t *testing.T) {
		if _, err := New(Config{Model: "m"}); err == nil {
			t.Fatal("want an error for a missing api key")
		}
	})
	t.Run("requires model", func(t *testing.T) {
		if _, err := New(Config{APIKey: "k"}); err == nil {
			t.Fatal("want an error for a missing model")
		}
	})
	t.Run("rejects invalid base url", func(t *testing.T) {
		if _, err := New(Config{APIKey: "k", Model: "m", BaseURL: "://bad"}); err == nil {
			t.Fatal("want an error for an invalid base URL")
		}
	})
	t.Run("rejects non-http base url", func(t *testing.T) {
		if _, err := New(Config{APIKey: "k", Model: "m", BaseURL: "ftp://example.test"}); err == nil {
			t.Fatal("want an error for a non-http base URL")
		}
	})
	t.Run("rejects negative timeout", func(t *testing.T) {
		if _, err := New(Config{APIKey: "k", Model: "m", Timeout: -time.Second}); err == nil {
			t.Fatal("want an error for a negative timeout")
		}
	})
	t.Run("defaults and trim", func(t *testing.T) {
		m, err := New(Config{APIKey: "  k  ", Model: "  m  ", BaseURL: " https://example.test/v1/ "})
		if err != nil {
			t.Fatal(err)
		}
		if m.cfg.APIKey != "k" || m.cfg.Model != "m" {
			t.Fatalf("trimmed values = %q/%q", m.cfg.APIKey, m.cfg.Model)
		}
		if m.cfg.BaseURL != "https://example.test/v1" {
			t.Fatalf("base URL = %q", m.cfg.BaseURL)
		}
		if m.cfg.Timeout != defaultTimeout {
			t.Fatalf("timeout = %s, want %s", m.cfg.Timeout, defaultTimeout)
		}
	})
	t.Run("default base url", func(t *testing.T) {
		m, err := New(Config{APIKey: "k", Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		if m.cfg.BaseURL != defaultBaseURL {
			t.Fatalf("base URL = %q, want %q", m.cfg.BaseURL, defaultBaseURL)
		}
	})
	t.Run("allow no auth", func(t *testing.T) {
		if _, err := New(Config{AllowNoAuth: true, Model: "m"}); err != nil {
			t.Fatalf("AllowNoAuth with empty key: %v", err)
		}
	})
}

func TestAllowNoAuthSendsNoAuthorizationHeader(t *testing.T) {
	var auth atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	}))
	t.Cleanup(server.Close)
	m, err := New(Config{AllowNoAuth: true, BaseURL: server.URL, Model: "local-model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Chat(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := auth.Load().(string); got != "" {
		t.Fatalf("Authorization = %q, want empty", got)
	}
}

type capturedRequest struct {
	method      string
	path        string
	auth        string
	contentType string
	body        []byte
}

func TestRequestMapping(t *testing.T) {
	got := make(chan capturedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		got <- capturedRequest{
			method:      r.Method,
			path:        r.URL.Path,
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			body:        body,
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	}))
	t.Cleanup(server.Close)
	m, err := New(Config{
		APIKey:  "secret-key",
		BaseURL: server.URL + "/v1/",
		Model:   "gpt-test",
	})
	if err != nil {
		t.Fatal(err)
	}

	responseSchemaRaw := `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`
	toolSchemaRaw := `{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`
	_, err = m.Chat(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{
			{Role: gobellim.RoleSystem, Content: "system prompt"},
			{Role: gobellim.RoleUser, Content: "hello"},
			{
				Role: gobellim.RoleAssistant,
				ToolCalls: []gobellim.ToolCall{{
					ID:   "call_1",
					Name: "orders.read",
					Args: `{"id":"A-1"}`,
				}},
			},
			{Role: gobellim.RoleTool, ToolCallID: "call_1", Name: "orders.read", Content: `{"ok":true}`},
		},
		Tools: []gobellim.ToolSpec{
			{Name: "orders.read", Description: "read an order", Schema: json.RawMessage(toolSchemaRaw)},
			{Name: "ping", Description: "no arguments"},
		},
		JSONSchema: json.RawMessage(responseSchemaRaw),
		MaxTokens:  321,
	})
	if err != nil {
		t.Fatal(err)
	}

	req := <-got
	if req.method != http.MethodPost {
		t.Fatalf("method = %q", req.method)
	}
	if req.path != "/v1/chat/completions" {
		t.Fatalf("path = %q", req.path)
	}
	if req.auth != "Bearer secret-key" {
		t.Fatalf("Authorization = %q", req.auth)
	}
	if !strings.HasPrefix(req.contentType, "application/json") {
		t.Fatalf("Content-Type = %q", req.contentType)
	}

	var payload struct {
		Model    string `json:"model"`
		Messages []struct {
			Role       string  `json:"role"`
			Content    *string `json:"content"`
			ToolCallID string  `json:"tool_call_id"`
			Name       string  `json:"name"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
		ResponseFormat struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Name   string          `json:"name"`
				Schema json.RawMessage `json:"schema"`
				Strict bool            `json:"strict"`
			} `json:"json_schema"`
		} `json:"response_format"`
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal(req.body, &payload); err != nil {
		t.Fatalf("decode request: %v (body=%s)", err, req.body)
	}
	if payload.Model != "gpt-test" {
		t.Fatalf("model = %q", payload.Model)
	}
	if payload.MaxTokens != 321 {
		t.Fatalf("max_tokens = %d", payload.MaxTokens)
	}
	if len(payload.Messages) != 4 {
		t.Fatalf("messages len = %d", len(payload.Messages))
	}
	wantRoles := []string{"system", "user", "assistant", "tool"}
	for i, want := range wantRoles {
		if payload.Messages[i].Role != want {
			t.Fatalf("message[%d].role = %q, want %q", i, payload.Messages[i].Role, want)
		}
	}
	if payload.Messages[0].Content == nil || *payload.Messages[0].Content != "system prompt" {
		t.Fatalf("system content = %v", payload.Messages[0].Content)
	}
	if payload.Messages[1].Content == nil || *payload.Messages[1].Content != "hello" {
		t.Fatalf("user content = %v", payload.Messages[1].Content)
	}
	if payload.Messages[2].Content != nil {
		t.Fatalf("empty assistant content should be omitted, got %q", *payload.Messages[2].Content)
	}
	assistantCalls := payload.Messages[2].ToolCalls
	if len(assistantCalls) != 1 {
		t.Fatalf("assistant tool_calls = %+v", assistantCalls)
	}
	if assistantCalls[0].ID != "call_1" || assistantCalls[0].Type != "function" ||
		assistantCalls[0].Function.Name != "orders.read" || assistantCalls[0].Function.Arguments != `{"id":"A-1"}` {
		t.Fatalf("assistant tool call = %+v", assistantCalls[0])
	}
	toolMsg := payload.Messages[3]
	if toolMsg.ToolCallID != "call_1" {
		t.Fatalf("tool_call_id = %q", toolMsg.ToolCallID)
	}
	if toolMsg.Content == nil || *toolMsg.Content != `{"ok":true}` {
		t.Fatalf("tool content = %v", toolMsg.Content)
	}
	if toolMsg.Name != "" {
		t.Fatalf("tool message should not carry name, got %q", toolMsg.Name)
	}

	if len(payload.Tools) != 2 {
		t.Fatalf("tools len = %d", len(payload.Tools))
	}
	if payload.Tools[0].Type != "function" || payload.Tools[0].Function.Name != "orders.read" ||
		payload.Tools[0].Function.Description != "read an order" {
		t.Fatalf("tool[0] = %+v", payload.Tools[0])
	}
	assertJSONEqual(t, payload.Tools[0].Function.Parameters, json.RawMessage(toolSchemaRaw))
	var emptyParams map[string]any
	if err := json.Unmarshal(payload.Tools[1].Function.Parameters, &emptyParams); err != nil {
		t.Fatalf("empty tool schema: %v", err)
	}
	if emptyParams["type"] != "object" {
		t.Fatalf("empty tool schema type = %v", emptyParams["type"])
	}
	if _, ok := emptyParams["properties"]; !ok {
		t.Fatalf("empty tool schema has no properties: %s", payload.Tools[1].Function.Parameters)
	}

	if payload.ResponseFormat.Type != "json_schema" {
		t.Fatalf("response_format.type = %q", payload.ResponseFormat.Type)
	}
	if payload.ResponseFormat.JSONSchema.Name != "response" {
		t.Fatalf("json_schema.name = %q", payload.ResponseFormat.JSONSchema.Name)
	}
	if !payload.ResponseFormat.JSONSchema.Strict {
		t.Fatal("strict-compatible schema must set strict=true")
	}
	assertJSONEqual(t, payload.ResponseFormat.JSONSchema.Schema, json.RawMessage(responseSchemaRaw))
}

func TestStrictModeDecisionPreservesSchema(t *testing.T) {
	cases := []struct {
		name   string
		schema string
		strict bool
	}{
		{
			name:   "strict compatible",
			schema: `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`,
			strict: true,
		},
		{
			name:   "optional property",
			schema: `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["a"],"additionalProperties":false}`,
			strict: false,
		},
		{
			name:   "additional properties allowed",
			schema: `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":true}`,
			strict: false,
		},
		{
			name:   "nested optional",
			schema: `{"type":"object","properties":{"nested":{"type":"object","properties":{"x":{"type":"string"}},"additionalProperties":false}},"required":["nested"],"additionalProperties":false}`,
			strict: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				got <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(successBody))
			}))
			t.Cleanup(server.Close)
			m, err := New(Config{APIKey: "k", BaseURL: server.URL, Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Chat(context.Background(), gobellim.Request{
				Messages:   []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
				JSONSchema: json.RawMessage(tc.schema),
			}); err != nil {
				t.Fatal(err)
			}
			var payload struct {
				ResponseFormat struct {
					JSONSchema struct {
						Schema json.RawMessage `json:"schema"`
						Strict bool            `json:"strict"`
					} `json:"json_schema"`
				} `json:"response_format"`
			}
			if err := json.Unmarshal(<-got, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.ResponseFormat.JSONSchema.Strict != tc.strict {
				t.Fatalf("strict = %v, want %v", payload.ResponseFormat.JSONSchema.Strict, tc.strict)
			}
			assertJSONEqual(t, payload.ResponseFormat.JSONSchema.Schema, json.RawMessage(tc.schema))
		})
	}
}

func TestResponseMapping(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr bool
		check   func(t *testing.T, resp gobellim.Response)
	}{
		{
			name: "text with usage",
			body: `{
				"choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15},
				"model":"provider-model"
			}`,
			check: func(t *testing.T, resp gobellim.Response) {
				if resp.Message.Role != gobellim.RoleAssistant || resp.Message.Content != "hello" {
					t.Fatalf("message = %+v", resp.Message)
				}
				if resp.FinishReason != gobellim.FinishStop {
					t.Fatalf("finish = %q", resp.FinishReason)
				}
				if resp.Model != "provider-model" {
					t.Fatalf("model = %q", resp.Model)
				}
				want := gobellim.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
				if resp.Usage != want {
					t.Fatalf("usage = %+v, want %+v", resp.Usage, want)
				}
			},
		},
		{
			name: "tool calls and model fallback",
			body: `{
				"choices":[{
					"message":{
						"role":"assistant",
						"content":null,
						"tool_calls":[
							{"id":"call_1","type":"function","function":{"name":"orders.read","arguments":"{\"id\":\"A-1\"}"}},
							{"id":"call_2","type":"function","function":{"name":"orders.list","arguments":"{}"}}
						]
					},
					"finish_reason":"tool_calls"
				}]
			}`,
			check: func(t *testing.T, resp gobellim.Response) {
				if resp.FinishReason != gobellim.FinishToolCalls {
					t.Fatalf("finish = %q", resp.FinishReason)
				}
				if resp.Message.Content != "" {
					t.Fatalf("content = %q", resp.Message.Content)
				}
				want := []gobellim.ToolCall{
					{ID: "call_1", Name: "orders.read", Args: `{"id":"A-1"}`},
					{ID: "call_2", Name: "orders.list", Args: `{}`},
				}
				if !reflect.DeepEqual(resp.Message.ToolCalls, want) {
					t.Fatalf("tool calls = %+v, want %+v", resp.Message.ToolCalls, want)
				}
				if resp.Model != "gpt-test" {
					t.Fatalf("model = %q, want config fallback", resp.Model)
				}
			},
		},
		{
			name: "tool calls force finish tool calls",
			body: `{
				"choices":[{
					"message":{
						"content":"",
						"tool_calls":[{"id":"call_1","type":"function","function":{"name":"t","arguments":"{}"}}]
					},
					"finish_reason":"stop"
				}]
			}`,
			check: func(t *testing.T, resp gobellim.Response) {
				if resp.FinishReason != gobellim.FinishToolCalls {
					t.Fatalf("finish = %q", resp.FinishReason)
				}
				if len(resp.Message.ToolCalls) != 1 {
					t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
				}
			},
		},
		{
			name: "length",
			body: `{"choices":[{"message":{"content":"partial"},"finish_reason":"length"}]}`,
			check: func(t *testing.T, resp gobellim.Response) {
				if resp.FinishReason != gobellim.FinishLength {
					t.Fatalf("finish = %q", resp.FinishReason)
				}
			},
		},
		{
			name: "unknown finish reason",
			body: `{"choices":[{"message":{"content":"x"},"finish_reason":"content_filter"}]}`,
			check: func(t *testing.T, resp gobellim.Response) {
				if resp.FinishReason != gobellim.FinishOther {
					t.Fatalf("finish = %q", resp.FinishReason)
				}
			},
		},
		{
			name: "tool_calls finish without calls",
			body: `{"choices":[{"message":{"content":""},"finish_reason":"tool_calls"}]}`,
			check: func(t *testing.T, resp gobellim.Response) {
				if resp.FinishReason != gobellim.FinishOther {
					t.Fatalf("finish = %q, want other", resp.FinishReason)
				}
			},
		},
		{
			name: "missing total computed",
			body: `{
				"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":7,"completion_tokens":3}
			}`,
			check: func(t *testing.T, resp gobellim.Response) {
				want := gobellim.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}
				if resp.Usage != want {
					t.Fatalf("usage = %+v, want %+v", resp.Usage, want)
				}
			},
		},
		{
			name: "negative usage clamped",
			body: `{
				"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":-1,"completion_tokens":4,"total_tokens":0}
			}`,
			check: func(t *testing.T, resp gobellim.Response) {
				want := gobellim.Usage{PromptTokens: 0, CompletionTokens: 4, TotalTokens: 4}
				if resp.Usage != want {
					t.Fatalf("usage = %+v, want %+v", resp.Usage, want)
				}
			},
		},
		{
			name: "non-string arguments error",
			body: `{
				"choices":[{
					"message":{
						"content":"",
						"tool_calls":[{"id":"call_1","type":"function","function":{"name":"t","arguments":{"secret":"arg-secret"}}}]
					},
					"finish_reason":"tool_calls"
				}]
			}`,
			wantErr: true,
		},
		{
			name:    "non-string content error",
			body:    `{"choices":[{"message":{"content":{"secret":"content-secret"}},"finish_reason":"stop"}]}`,
			wantErr: true,
		},
		{
			name:    "tool call missing id",
			body:    `{"choices":[{"message":{"content":"","tool_calls":[{"type":"function","function":{"name":"t","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
			wantErr: true,
		},
		{
			name:    "tool call missing name",
			body:    `{"choices":[{"message":{"content":"","tool_calls":[{"id":"call_1","type":"function","function":{"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
			wantErr: true,
		},
		{
			name:    "duplicate tool call id",
			body:    `{"choices":[{"message":{"content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"a","arguments":"{}"}},{"id":"call_1","type":"function","function":{"name":"b","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
			wantErr: true,
		},
		{
			name:    "no choices",
			body:    `{"choices":[]}`,
			wantErr: true,
		},
		{
			name:    "invalid json",
			body:    `{"choices":`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			resp, err := m.Chat(context.Background(), gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error, got %+v", resp)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Fatalf("error leaks provider data: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.check != nil {
				tc.check(t, resp)
			}
		})
	}
}

func TestProviderErrorHidesBodyAndKey(t *testing.T) {
	const apiKey = "sk-secret-key"
	const prompt = "top-secret-prompt"
	var calls atomic.Int32
	m := newTestModelWithConfig(t, Config{
		APIKey: apiKey,
		Model:  "m",
	}, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"prompt echo: ` + prompt + ` secret-order-42 key ` + apiKey + `"}}`))
	})
	_, err := m.Chat(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: prompt}},
	})
	if err == nil {
		t.Fatal("want an error for a 400 response")
	}
	msg := err.Error()
	for _, forbidden := range []string{prompt, "secret-order-42", apiKey, "prompt echo", "error"} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("error contains provider data %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(msg, "400") {
		t.Fatalf("error = %v, want the HTTP status", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestNoRetryOnServerError(t *testing.T) {
	var calls atomic.Int32
	m := newTestModelWithConfig(t, Config{
		APIKey: "k",
		Model:  "m",
	}, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"body-secret"}}`))
	})
	_, err := m.Chat(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	})
	if err == nil {
		t.Fatal("want an error for a 503 response")
	}
	if !strings.Contains(err.Error(), "503") {
		t.Fatalf("error = %v, want the HTTP status", err)
	}
	if strings.Contains(err.Error(), "body-secret") {
		t.Fatalf("error leaks provider body: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (no retries)", calls.Load())
	}
}

func TestCanceledContextTimeoutAndResponseLimit(t *testing.T) {
	t.Run("pre-canceled context makes no request", func(t *testing.T) {
		var calls atomic.Int32
		m := newTestModelWithConfig(t, Config{APIKey: "k", Model: "m"}, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(successBody))
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := m.Chat(ctx, gobellim.Request{
			Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("calls = %d, want 0", calls.Load())
		}
	})

	t.Run("config timeout interrupts a slow server", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(func() {
			close(release)
			server.Close()
		})
		m, err := New(Config{
			APIKey:  "k",
			BaseURL: server.URL,
			Model:   "m",
			Timeout: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = m.Chat(context.Background(), gobellim.Request{
			Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("timeout took %s, want prompt failure", elapsed)
		}
	})

	t.Run("context cancellation interrupts an in-flight call", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(func() {
			close(release)
			server.Close()
		})
		m, err := New(Config{APIKey: "k", BaseURL: server.URL, Model: "m", Timeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-started
			cancel()
		}()
		start := time.Now()
		_, err = m.Chat(ctx, gobellim.Request{
			Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("cancel took %s, want prompt failure", elapsed)
		}
	})

	t.Run("oversized response is rejected", func(t *testing.T) {
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("a", maxResponseBytes+1)))
		})
		_, err := m.Chat(context.Background(), gobellim.Request{
			Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
		})
		if err == nil {
			t.Fatal("want an error for an oversized response")
		}
		if !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("error = %v, want a size error", err)
		}
		if strings.Contains(err.Error(), "aaaa") {
			t.Fatalf("error leaks response body: %v", err)
		}
	})
}

func TestInvalidInputFailsBeforeRequest(t *testing.T) {
	var calls atomic.Int32
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	})
	cases := []struct {
		name string
		req  gobellim.Request
	}{
		{
			name: "invalid JSON schema",
			req: gobellim.Request{
				Messages:   []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
				JSONSchema: json.RawMessage(`{"type":`),
			},
		},
		{
			name: "non-object JSON schema",
			req: gobellim.Request{
				Messages:   []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
				JSONSchema: json.RawMessage(`[]`),
			},
		},
		{
			name: "null JSON schema",
			req: gobellim.Request{
				Messages:   []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
				JSONSchema: json.RawMessage(`null`),
			},
		},
		{
			name: "invalid tool schema",
			req: gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
				Tools: []gobellim.ToolSpec{{
					Name:   "t",
					Schema: json.RawMessage(`{"type":`),
				}},
			},
		},
		{
			name: "non-object tool schema",
			req: gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
				Tools: []gobellim.ToolSpec{{
					Name:   "t",
					Schema: json.RawMessage(`[]`),
				}},
			},
		},
		{
			name: "unsupported role",
			req: gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.Role("weird"), Content: "hi"}},
			},
		},
		{
			name: "no messages",
			req:  gobellim.Request{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.Chat(context.Background(), tc.req); err == nil {
				t.Fatal("want an error")
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("calls = %d, want 0", calls.Load())
	}
}

func TestEmptyContentMapping(t *testing.T) {
	got := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	}))
	t.Cleanup(server.Close)
	m, err := New(Config{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Chat(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{
			{Role: gobellim.RoleSystem},
			{Role: gobellim.RoleUser},
			{Role: gobellim.RoleAssistant},
			{Role: gobellim.RoleAssistant, ToolCalls: []gobellim.ToolCall{{ID: "call_1", Name: "t", Args: "{}"}}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Messages []struct {
			Role    string  `json:"role"`
			Content *string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(<-got, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Messages) != 4 {
		t.Fatalf("messages = %+v", payload.Messages)
	}
	for i := 0; i < 3; i++ {
		if payload.Messages[i].Content == nil || *payload.Messages[i].Content != "" {
			t.Fatalf("message %d content = %v, want explicit empty string", i, payload.Messages[i].Content)
		}
	}
	if payload.Messages[3].Content != nil {
		t.Fatalf("tool-call-only assistant content = %q, want omitted", *payload.Messages[3].Content)
	}
}

func newTestModelWithConfig(t *testing.T, cfg Config, handler http.HandlerFunc) *Model {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg.BaseURL = server.URL
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func assertJSONEqual(t *testing.T, got, want json.RawMessage) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("unmarshal got %s: %v", got, err)
	}
	if err := json.Unmarshal(want, &wantValue); err != nil {
		t.Fatalf("unmarshal want %s: %v", want, err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("JSON = %s, want %s", got, want)
	}
}
