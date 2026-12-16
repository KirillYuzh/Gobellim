package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit/contract"
)

const minimalResponse = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-response","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`

func newTestModel(t *testing.T, handler http.HandlerFunc) *Model {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	m, err := New(Config{
		APIKey:  "sk-ant-test",
		BaseURL: server.URL,
		Model:   "claude-config",
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func minimalRequest() gobellim.Request {
	return gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "ping"}},
	}
}

func TestModelContract(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %q, want /v1/messages", r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "sk-ant-test" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got != defaultVersion {
			t.Errorf("anthropic-version = %q", got)
		}
		if got := r.Header.Get("content-type"); got != "application/json" {
			t.Errorf("content-type = %q", got)
		}
		_, _ = io.WriteString(w, minimalResponse)
	})
	contract.CheckModel(t, m)
}

func TestNewValidatesConfig(t *testing.T) {
	if _, err := New(Config{Model: "claude-test"}); err == nil {
		t.Fatal("want an error for a missing API key")
	}
	if _, err := New(Config{APIKey: "key"}); err == nil {
		t.Fatal("want an error for a missing model")
	}
	if _, err := New(Config{APIKey: "key", Model: "claude-test", Timeout: -time.Second}); err == nil {
		t.Fatal("want an error for a negative timeout")
	}
	if _, err := New(Config{APIKey: "key", Model: "claude-test", MaxTokens: -1}); err == nil {
		t.Fatal("want an error for negative max tokens")
	}
	for _, base := range []string{
		"://bad",
		"ftp://example.test",
		"https://example.test?x=1",
		"https://example.test#frag",
	} {
		if _, err := New(Config{APIKey: "key", Model: "claude-test", BaseURL: base}); err == nil {
			t.Fatalf("base URL %q: want an error", base)
		}
	}
	m, err := New(Config{APIKey: "key", Model: "  claude-test  ", BaseURL: " https://example.test/ "})
	if err != nil {
		t.Fatal(err)
	}
	if m.cfg.Model != "claude-test" {
		t.Fatalf("model = %q, want trimmed model", m.cfg.Model)
	}
	if m.cfg.BaseURL != "https://example.test" {
		t.Fatalf("base URL = %q", m.cfg.BaseURL)
	}
	if m.cfg.AnthropicVersion != defaultVersion {
		t.Fatalf("anthropic version = %q", m.cfg.AnthropicVersion)
	}
	if m.cfg.Timeout != defaultTimeout {
		t.Fatalf("timeout = %s", m.cfg.Timeout)
	}
	if m.cfg.MaxTokens != defaultMaxTokens {
		t.Fatalf("max tokens = %d", m.cfg.MaxTokens)
	}
	if m.client == nil {
		t.Fatal("HTTP client is nil")
	}
}

type wireMessage struct {
	Role    string      `json:"role"`
	Content []wireBlock `json:"content"`
}

type wireBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   string          `json:"content"`
}

type wireRequest struct {
	Model     string        `json:"model"`
	MaxTokens int           `json:"max_tokens"`
	System    string        `json:"system"`
	Stream    bool          `json:"stream"`
	Messages  []wireMessage `json:"messages"`
	Tools     []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
	} `json:"tools"`
}

func TestRequestMapping(t *testing.T) {
	captured := make(chan wireRequest, 1)
	m := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q", r.Method)
		}
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "sk-ant-test" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got != "2023-06-01" {
			t.Errorf("anthropic-version = %q", got)
		}
		if got := r.Header.Get("content-type"); got != "application/json" {
			t.Errorf("content-type = %q", got)
		}
		var got wireRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		captured <- got
		_, _ = io.WriteString(w, minimalResponse)
	})

	const responseSchema = `{"type":"object","properties":{"order":{"type":"string"}},"required":["order"]}`
	const toolSchema = `{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`

	_, err := m.Chat(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{
			{Role: gobellim.RoleSystem, Content: "be brief"},
			{Role: gobellim.RoleSystem, Content: "be safe"},
			{Role: gobellim.RoleUser, Content: "find order"},
			{Role: gobellim.RoleUser, Content: "A-1"},
			{
				Role:    gobellim.RoleAssistant,
				Content: "checking",
				ToolCalls: []gobellim.ToolCall{{
					ID:   "toolu_1",
					Name: "orders.read",
					Args: `{"id":"A-1"}`,
				}},
			},
			{Role: gobellim.RoleTool, ToolCallID: "toolu_1", Content: `{"status":"ok"}`},
			{Role: gobellim.RoleTool, ToolCallID: "toolu_2", Content: `{"status":"no"}`},
		},
		Tools: []gobellim.ToolSpec{{
			Name:        "orders.read",
			Description: "read an order",
			Schema:      json.RawMessage(toolSchema),
		}},
		JSONSchema: json.RawMessage(responseSchema),
		MaxTokens:  100,
	})
	if err != nil {
		t.Fatal(err)
	}
	sent := <-captured

	if sent.Model != "claude-config" {
		t.Fatalf("model = %q", sent.Model)
	}
	if sent.MaxTokens != 100 {
		t.Fatalf("max_tokens = %d, want 100", sent.MaxTokens)
	}
	if sent.Stream {
		t.Fatal("Chat must not set stream")
	}
	wantSystem := "be brief\n\nbe safe\n\n" + schemaInstruction + "\n" + responseSchema
	if sent.System != wantSystem {
		t.Fatalf("system = %q, want %q", sent.System, wantSystem)
	}
	if len(sent.Messages) != 3 {
		t.Fatalf("messages = %+v, want 3 grouped messages", sent.Messages)
	}
	if sent.Messages[0].Role != "user" || len(sent.Messages[0].Content) != 2 {
		t.Fatalf("first message = %+v, want grouped user text blocks", sent.Messages[0])
	}
	if sent.Messages[0].Content[0].Type != "text" || sent.Messages[0].Content[0].Text != "find order" {
		t.Fatalf("first user block = %+v", sent.Messages[0].Content[0])
	}
	if sent.Messages[0].Content[1].Type != "text" || sent.Messages[0].Content[1].Text != "A-1" {
		t.Fatalf("second user block = %+v", sent.Messages[0].Content[1])
	}

	if sent.Messages[1].Role != "assistant" || len(sent.Messages[1].Content) != 2 {
		t.Fatalf("assistant message = %+v", sent.Messages[1])
	}
	if sent.Messages[1].Content[0].Type != "text" || sent.Messages[1].Content[0].Text != "checking" {
		t.Fatalf("assistant text block = %+v", sent.Messages[1].Content[0])
	}
	use := sent.Messages[1].Content[1]
	if use.Type != "tool_use" || use.ID != "toolu_1" || use.Name != "orders.read" || string(use.Input) != `{"id":"A-1"}` {
		t.Fatalf("tool_use block = %+v (input %s)", use, use.Input)
	}

	if sent.Messages[2].Role != "user" || len(sent.Messages[2].Content) != 2 {
		t.Fatalf("tool result message = %+v", sent.Messages[2])
	}
	first := sent.Messages[2].Content[0]
	if first.Type != "tool_result" || first.ToolUseID != "toolu_1" || first.Content != `{"status":"ok"}` {
		t.Fatalf("first tool_result = %+v", first)
	}
	second := sent.Messages[2].Content[1]
	if second.Type != "tool_result" || second.ToolUseID != "toolu_2" || second.Content != `{"status":"no"}` {
		t.Fatalf("second tool_result = %+v", second)
	}

	if len(sent.Tools) != 1 {
		t.Fatalf("tools = %+v", sent.Tools)
	}
	tool := sent.Tools[0]
	if tool.Name != "orders.read" || tool.Description != "read an order" {
		t.Fatalf("tool = %+v", tool)
	}
	if string(tool.InputSchema) != toolSchema {
		t.Fatalf("input_schema = %s, want %s", tool.InputSchema, toolSchema)
	}
}

func TestMaxTokensFallback(t *testing.T) {
	maxTokens := make(chan int, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got wireRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		maxTokens <- got.MaxTokens
		_, _ = io.WriteString(w, minimalResponse)
	}))
	t.Cleanup(server.Close)
	m, err := New(Config{
		APIKey:    "sk-ant-test",
		BaseURL:   server.URL,
		Model:     "claude-config",
		MaxTokens: 321,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, reqMax := range []int{0, -1, 55} {
		req := minimalRequest()
		req.MaxTokens = reqMax
		if _, err := m.Chat(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	want := []int{321, 321, 55}
	for i, w := range want {
		if got := <-maxTokens; got != w {
			t.Fatalf("case %d: max_tokens = %d, want %d", i, got, w)
		}
	}
}

func TestToolEmptySchemaGetsProperties(t *testing.T) {
	captured := make(chan wireRequest, 1)
	m := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		var got wireRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		captured <- got
		_, _ = io.WriteString(w, minimalResponse)
	})
	req := minimalRequest()
	req.Tools = []gobellim.ToolSpec{{
		Name:   "noop",
		Schema: json.RawMessage(`{"type":"object"}`),
	}}
	if _, err := m.Chat(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	sent := <-captured
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(sent.Tools[0].InputSchema, &schema); err != nil {
		t.Fatalf("input_schema = %s: %v", sent.Tools[0].InputSchema, err)
	}
	if _, ok := schema["properties"]; !ok {
		t.Fatalf("input_schema missing properties: %s", sent.Tools[0].InputSchema)
	}
}

func TestResponseMapping(t *testing.T) {
	t.Run("text blocks and usage", func(t *testing.T) {
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"model":"claude-sonnet-4","content":[{"type":"text","text":"hel"},{"type":"text","text":"lo"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":3}}`)
		})
		resp, err := m.Chat(context.Background(), minimalRequest())
		if err != nil {
			t.Fatal(err)
		}
		if resp.Message.Role != gobellim.RoleAssistant || resp.Message.Content != "hello" {
			t.Fatalf("message = %+v", resp.Message)
		}
		if len(resp.Message.ToolCalls) != 0 {
			t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
		}
		if resp.FinishReason != gobellim.FinishStop {
			t.Fatalf("finish = %q", resp.FinishReason)
		}
		if resp.Model != "claude-sonnet-4" {
			t.Fatalf("model = %q", resp.Model)
		}
		if resp.Usage != (gobellim.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}) {
			t.Fatalf("usage = %+v", resp.Usage)
		}
	})

	t.Run("tool_use blocks", func(t *testing.T) {
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"model":"claude-sonnet-4","content":[{"type":"text","text":"calling"},{"type":"tool_use","id":"toolu_1","name":"orders.read","input":{"id": "A-1", "meta": {"x": 2}}},{"type":"tool_use","id":"toolu_2","name":"orders.list","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":12,"output_tokens":4}}`)
		})
		resp, err := m.Chat(context.Background(), minimalRequest())
		if err != nil {
			t.Fatal(err)
		}
		if resp.Message.Content != "calling" {
			t.Fatalf("content = %q", resp.Message.Content)
		}
		if len(resp.Message.ToolCalls) != 2 {
			t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
		}
		first := resp.Message.ToolCalls[0]
		if first.ID != "toolu_1" || first.Name != "orders.read" || first.Args != `{"id":"A-1","meta":{"x":2}}` {
			t.Fatalf("first tool call = %+v", first)
		}
		second := resp.Message.ToolCalls[1]
		if second.ID != "toolu_2" || second.Name != "orders.list" || second.Args != `{}` {
			t.Fatalf("second tool call = %+v", second)
		}
		if resp.FinishReason != gobellim.FinishToolCalls {
			t.Fatalf("finish = %q, want tool_calls", resp.FinishReason)
		}
		if resp.Usage.TotalTokens != 16 {
			t.Fatalf("usage = %+v", resp.Usage)
		}
	})

	t.Run("stop reasons", func(t *testing.T) {
		cases := []struct {
			reason string
			want   gobellim.FinishReason
		}{
			{"end_turn", gobellim.FinishStop},
			{"stop_sequence", gobellim.FinishStop},
			{"max_tokens", gobellim.FinishLength},
			{"pause_turn", gobellim.FinishOther},
			{"", gobellim.FinishOther},
		}
		for _, tc := range cases {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"model":"claude-sonnet-4","content":[{"type":"text","text":"ok"}],"stop_reason":"`+tc.reason+`","usage":{"input_tokens":1,"output_tokens":1}}`)
			})
			resp, err := m.Chat(context.Background(), minimalRequest())
			if err != nil {
				t.Fatal(err)
			}
			if resp.FinishReason != tc.want {
				t.Fatalf("stop_reason %q mapped to %q, want %q", tc.reason, resp.FinishReason, tc.want)
			}
		}
	})

	t.Run("tool calls force tool_calls finish", func(t *testing.T) {
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"model":"claude-sonnet-4","content":[{"type":"tool_use","id":"toolu_1","name":"orders.read","input":{}}],"stop_reason":"end_turn"}`)
		})
		resp, err := m.Chat(context.Background(), minimalRequest())
		if err != nil {
			t.Fatal(err)
		}
		if resp.FinishReason != gobellim.FinishToolCalls {
			t.Fatalf("finish = %q, want tool_calls", resp.FinishReason)
		}
	})

	t.Run("tool_use without tools falls back to other", func(t *testing.T) {
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"model":"claude-sonnet-4","content":[{"type":"text","text":"ok"}],"stop_reason":"tool_use"}`)
		})
		resp, err := m.Chat(context.Background(), minimalRequest())
		if err != nil {
			t.Fatal(err)
		}
		if resp.FinishReason != gobellim.FinishOther {
			t.Fatalf("finish = %q, want other", resp.FinishReason)
		}
	})

	t.Run("model falls back to config", func(t *testing.T) {
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
		})
		resp, err := m.Chat(context.Background(), minimalRequest())
		if err != nil {
			t.Fatal(err)
		}
		if resp.Model != "claude-config" {
			t.Fatalf("model = %q, want config model", resp.Model)
		}
	})

	t.Run("negative usage is clamped", func(t *testing.T) {
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"model":"claude-sonnet-4","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":-2,"output_tokens":5}}`)
		})
		resp, err := m.Chat(context.Background(), minimalRequest())
		if err != nil {
			t.Fatal(err)
		}
		if resp.Usage != (gobellim.Usage{PromptTokens: 0, CompletionTokens: 5, TotalTokens: 5}) {
			t.Fatalf("usage = %+v", resp.Usage)
		}
	})

	t.Run("tool_use input must be an object", func(t *testing.T) {
		for _, input := range []string{`[]`, `"x"`, `null`, `12`} {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"content":[{"type":"tool_use","id":"toolu_1","name":"t","input":`+input+`}],"stop_reason":"tool_use"}`)
			})
			if req, err := m.Chat(context.Background(), minimalRequest()); err == nil {
				t.Fatalf("input %s: want an error, got %+v", input, req)
			}
		}
	})

	t.Run("tool_use missing id or name", func(t *testing.T) {
		for _, block := range []string{
			`{"type":"tool_use","name":"t","input":{}}`,
			`{"type":"tool_use","id":"toolu_1","input":{}}`,
		} {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"content":[`+block+`],"stop_reason":"tool_use"}`)
			})
			if _, err := m.Chat(context.Background(), minimalRequest()); err == nil {
				t.Fatalf("block %s: want an error", block)
			}
		}
	})

	t.Run("duplicate tool_use id", func(t *testing.T) {
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"content":[{"type":"tool_use","id":"toolu_1","name":"a","input":{}},{"type":"tool_use","id":"toolu_1","name":"b","input":{}}],"stop_reason":"tool_use"}`)
		})
		if _, err := m.Chat(context.Background(), minimalRequest()); err == nil {
			t.Fatal("want an error for duplicate tool_use ids")
		}
	})
}

func TestProviderErrorHidesBodyAndKey(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		body         string
		wantContains []string
	}{
		{
			name:         "typed error",
			status:       http.StatusBadRequest,
			body:         `{"type":"error","error":{"type":"invalid_request_error","message":"prompt echo: secret-order-42 key sk-ant-secret"}}`,
			wantContains: []string{"400"},
		},
		{
			name:         "untyped error",
			status:       http.StatusInternalServerError,
			body:         `secret-order-42 sk-ant-secret`,
			wantContains: []string{"500"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := m.Chat(context.Background(), minimalRequest())
			if err == nil {
				t.Fatal("want an error for a non-2xx response")
			}
			msg := err.Error()
			for _, want := range tc.wantContains {
				if !strings.Contains(msg, want) {
					t.Fatalf("error = %q, want it to contain %q", msg, want)
				}
			}
			for _, secret := range []string{"secret-order-42", "sk-ant-secret", "prompt echo"} {
				if strings.Contains(msg, secret) {
					t.Fatalf("error leaks %q: %q", secret, msg)
				}
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("provider hits = %d, want 1 (no internal retries)", got)
			}
		})
	}
}

func TestProviderErrorReportsStatusOnly(t *testing.T) {
	msg := providerError(http.StatusTeapot).Error()
	if !strings.Contains(msg, "418") {
		t.Fatalf("error = %q, want status code", msg)
	}
	if strings.Contains(strings.ToLower(msg), "teapot") {
		t.Fatalf("error = %q, must not include provider reason phrase", msg)
	}
}

func TestProviderErrorOversizedBodyStillReportsStatus(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, strings.Repeat("a", maxResponseBytes+1))
	})
	_, err := m.Chat(context.Background(), minimalRequest())
	if err == nil {
		t.Fatal("want an error for a non-2xx response")
	}
	msg := err.Error()
	if !strings.Contains(msg, "400") {
		t.Fatalf("error = %q, want HTTP 400", msg)
	}
	if strings.Contains(msg, "exceeds") || strings.Contains(msg, "aaaa") {
		t.Fatalf("error = %q, should report status, not body size/content", msg)
	}
}

func TestTimeout(t *testing.T) {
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
		APIKey:  "sk-ant-test",
		BaseURL: server.URL,
		Model:   "claude-config",
		Timeout: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Chat(context.Background(), minimalRequest())
	if err == nil {
		t.Fatal("want a timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
}

func TestCanceledContext(t *testing.T) {
	var hits atomic.Int32
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, minimalResponse)
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := m.Chat(ctx, minimalRequest())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("provider hits = %d, want 0", got)
	}
}

func TestInvalidToolArgumentsFailBeforeRequest(t *testing.T) {
	argsCases := []string{`{"id":`, `[]`, `"x"`, ``, `null`}
	for _, args := range argsCases {
		var hits atomic.Int32
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, minimalResponse)
		})
		_, err := m.Chat(context.Background(), gobellim.Request{
			Messages: []gobellim.Message{
				{Role: gobellim.RoleUser, Content: "hi"},
				{
					Role: gobellim.RoleAssistant,
					ToolCalls: []gobellim.ToolCall{{
						ID:   "toolu_1",
						Name: "orders.read",
						Args: args,
					}},
				},
			},
		})
		if err == nil {
			t.Fatalf("args %q: want an error", args)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("args %q: provider hits = %d, want 0", args, got)
		}
	}
}

func sseEvent(event, data string) string {
	return "event: " + event + "\ndata: " + data + "\n\n"
}

func collectUpdates(m *Model, ctx context.Context, req gobellim.Request) ([]gobellim.StreamUpdate, error) {
	var updates []gobellim.StreamUpdate
	for upd, err := range m.Stream(ctx, req) {
		if err != nil {
			return updates, err
		}
		updates = append(updates, upd)
	}
	return updates, nil
}

func minimalSSE() string {
	return sseEvent("message_start", `{"type":"message_start","message":{"model":"claude-response","usage":{"input_tokens":3}}}`) +
		sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"pong"}}`) +
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`) +
		sseEvent("message_stop", `{"type":"message_stop"}`)
}

func TestStreamingContract(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		var got wireRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if !got.Stream {
			t.Errorf("stream = false, want true")
		}
		if got := r.Header.Get("accept"); got != "text/event-stream" {
			t.Errorf("accept = %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, minimalSSE())
	})
	contract.CheckStreamingModel(t, m)
}

func TestStreamRequestMapping(t *testing.T) {
	captured := make(chan wireRequest, 1)
	m := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "sk-ant-test" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got != defaultVersion {
			t.Errorf("anthropic-version = %q", got)
		}
		if got := r.Header.Get("content-type"); got != "application/json" {
			t.Errorf("content-type = %q", got)
		}
		if got := r.Header.Get("accept"); got != "text/event-stream" {
			t.Errorf("accept = %q", got)
		}
		var got wireRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		captured <- got
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, minimalSSE())
	})

	const responseSchema = `{"type":"object","properties":{"order":{"type":"string"}}}`
	const toolSchema = `{"type":"object","properties":{"id":{"type":"string"}}}`
	_, err := collectUpdates(m, context.Background(), gobellim.Request{
		Messages: []gobellim.Message{
			{Role: gobellim.RoleSystem, Content: "be brief"},
			{Role: gobellim.RoleUser, Content: "list"},
		},
		Tools: []gobellim.ToolSpec{{
			Name:        "orders.read",
			Description: "read an order",
			Schema:      json.RawMessage(toolSchema),
		}},
		JSONSchema: json.RawMessage(responseSchema),
		MaxTokens:  88,
	})
	if err != nil {
		t.Fatal(err)
	}
	sent := <-captured
	if !sent.Stream {
		t.Fatal("stream = false, want true")
	}
	if sent.Model != "claude-config" || sent.MaxTokens != 88 {
		t.Fatalf("model/max_tokens = %q/%d", sent.Model, sent.MaxTokens)
	}
	if !strings.Contains(sent.System, "be brief") || !strings.Contains(sent.System, schemaInstruction) || !strings.Contains(sent.System, responseSchema) {
		t.Fatalf("system = %q", sent.System)
	}
	if len(sent.Messages) != 1 || sent.Messages[0].Role != "user" || len(sent.Messages[0].Content) != 1 {
		t.Fatalf("messages = %+v", sent.Messages)
	}
	if len(sent.Tools) != 1 || sent.Tools[0].Name != "orders.read" || string(sent.Tools[0].InputSchema) != toolSchema {
		t.Fatalf("tools = %+v", sent.Tools)
	}
}

func TestStreamTextAndToolUse(t *testing.T) {
	body := sseEvent("message_start", `{"type":"message_start","message":{"model":"claude-sonnet-4","usage":{"input_tokens":10}}}`) +
		sseEvent("ping", `{"type":"ping"}`) +
		sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`) +
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}`) +
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		sseEvent("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"orders.read","input":{}}}`) +
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"id\":"}}`) +
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"A-1\"}"}}`) +
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":1}`) +
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}`) +
		sseEvent("message_stop", `{"type":"message_stop"}`)
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	})
	updates, err := collectUpdates(m, context.Background(), minimalRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 9 {
		t.Fatalf("updates = %+v, want 9", updates)
	}
	if updates[0].Kind != gobellim.StreamUsage || updates[0].Usage != (gobellim.Usage{PromptTokens: 10, TotalTokens: 10}) {
		t.Fatalf("first update = %+v", updates[0])
	}
	if updates[1].Kind != gobellim.StreamTextDelta || updates[1].Text != "Hello" {
		t.Fatalf("text update 1 = %+v", updates[1])
	}
	if updates[2].Kind != gobellim.StreamTextDelta || updates[2].Text != " world" {
		t.Fatalf("text update 2 = %+v", updates[2])
	}
	start := updates[3]
	if start.Kind != gobellim.StreamToolCallStart || start.ToolCallIndex != 1 || start.ToolCallID != "toolu_1" || start.ToolName != "orders.read" {
		t.Fatalf("tool start = %+v", start)
	}
	if updates[4].Kind != gobellim.StreamToolCallArgs || updates[4].ToolCallIndex != 1 || updates[4].ArgsDelta != `{"id":` {
		t.Fatalf("tool args 1 = %+v", updates[4])
	}
	if updates[5].Kind != gobellim.StreamToolCallArgs || updates[5].ToolCallIndex != 1 || updates[5].ArgsDelta != `"A-1"}` {
		t.Fatalf("tool args 2 = %+v", updates[5])
	}
	if updates[6].Kind != gobellim.StreamToolCallEnd || updates[6].ToolCallIndex != 1 {
		t.Fatalf("tool end = %+v", updates[6])
	}
	if updates[7].Kind != gobellim.StreamUsage || updates[7].Usage != (gobellim.Usage{PromptTokens: 10, CompletionTokens: 7, TotalTokens: 17}) {
		t.Fatalf("usage update = %+v", updates[7])
	}
	done := updates[8]
	if done.Kind != gobellim.StreamDone || done.FinishReason != gobellim.FinishToolCalls || done.Model != "claude-sonnet-4" || done.Usage != updates[7].Usage {
		t.Fatalf("done = %+v", done)
	}
}

func TestStreamStopReasonMapping(t *testing.T) {
	cases := []struct {
		reason string
		want   gobellim.FinishReason
	}{
		{"end_turn", gobellim.FinishStop},
		{"stop_sequence", gobellim.FinishStop},
		{"tool_use", gobellim.FinishToolCalls},
		{"max_tokens", gobellim.FinishLength},
		{"pause_turn", gobellim.FinishOther},
		{"", gobellim.FinishOther},
	}
	for _, tc := range cases {
		body := sseEvent("message_start", `{"type":"message_start","message":{"model":"claude-sonnet-4","usage":{"input_tokens":2}}}`)
		if tc.reason == "tool_use" {
			body += sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"orders.read"}}`)
			body += sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`)
		}
		body += sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+tc.reason+`"},"usage":{"output_tokens":1}}`)
		body += sseEvent("message_stop", `{"type":"message_stop"}`)
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, body)
		})
		updates, err := collectUpdates(m, context.Background(), minimalRequest())
		if err != nil {
			t.Fatal(err)
		}
		if len(updates) == 0 {
			t.Fatal("no updates")
		}
		done := updates[len(updates)-1]
		if done.Kind != gobellim.StreamDone || done.FinishReason != tc.want {
			t.Fatalf("stop_reason %q: last update = %+v, want FinishReason %q", tc.reason, done, tc.want)
		}
	}
}

func TestStreamTruncatedAndMalformed(t *testing.T) {
	t.Run("truncated", func(t *testing.T) {
		body := sseEvent("message_start", `{"type":"message_start","message":{"model":"claude-sonnet-4","usage":{"input_tokens":2}}}`) +
			sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
			sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half"}}`)
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		})
		_, err := collectUpdates(m, context.Background(), minimalRequest())
		if err == nil || !strings.Contains(err.Error(), "message_stop") {
			t.Fatalf("error = %v, want missing message_stop", err)
		}
	})

	t.Run("malformed JSON", func(t *testing.T) {
		body := sseEvent("message_start", `{"type":"message_start","secret-order-42":`) + sseEvent("message_stop", `{"type":"message_stop"}`)
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		})
		_, err := collectUpdates(m, context.Background(), minimalRequest())
		if err == nil {
			t.Fatal("want an error for malformed SSE JSON")
		}
		if strings.Contains(err.Error(), "secret-order-42") {
			t.Fatalf("error leaks stream body: %v", err)
		}
	})

	t.Run("incomplete tool call", func(t *testing.T) {
		body := sseEvent("message_start", `{"type":"message_start","message":{"model":"claude-sonnet-4","usage":{"input_tokens":2}}}`) +
			sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"orders.read"}}`) +
			sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`) +
			sseEvent("message_stop", `{"type":"message_stop"}`)
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		})
		updates, err := collectUpdates(m, context.Background(), minimalRequest())
		if err == nil || !strings.Contains(err.Error(), "incomplete tool call") {
			t.Fatalf("error = %v, want incomplete tool call", err)
		}
		for _, upd := range updates {
			if upd.Kind == gobellim.StreamDone {
				t.Fatalf("unexpected done update: %+v", upd)
			}
		}
	})
}

func TestStreamProviderErrorsLeakNothing(t *testing.T) {
	t.Run("non-2xx", func(t *testing.T) {
		var hits atomic.Int32
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"secret-order-42 sk-ant-secret"}}`)
		})
		_, err := collectUpdates(m, context.Background(), minimalRequest())
		if err == nil {
			t.Fatal("want an error for a non-2xx stream response")
		}
		if !strings.Contains(err.Error(), "429") {
			t.Fatalf("error = %q, want HTTP status", err)
		}
		for _, secret := range []string{"secret-order-42", "sk-ant-secret", "rate_limit_error"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaks %q: %v", secret, err)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("hits = %d, want 1 (no retries)", got)
		}
	})

	t.Run("error event", func(t *testing.T) {
		var hits atomic.Int32
		body := sseEvent("message_start", `{"type":"message_start","message":{"model":"claude-sonnet-4","usage":{"input_tokens":2}}}`) +
			sseEvent("error", `{"type":"error","error":{"type":"overloaded_error","message":"secret-order-42 sk-ant-secret"}}`) +
			sseEvent("message_stop", `{"type":"message_stop"}`)
		m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, body)
		})
		updates, err := collectUpdates(m, context.Background(), minimalRequest())
		if err == nil {
			t.Fatal("want an error for an error event")
		}
		if !strings.Contains(err.Error(), "overloaded_error") {
			t.Fatalf("error = %q, want error type", err)
		}
		for _, secret := range []string{"secret-order-42", "sk-ant-secret"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaks %q: %v", secret, err)
			}
		}
		for _, upd := range updates {
			if upd.Kind == gobellim.StreamDone {
				t.Fatalf("unexpected done update: %+v", upd)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("hits = %d, want 1 (no retries)", got)
		}
	})
}

func TestStreamCanceledContext(t *testing.T) {
	var hits atomic.Int32
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, minimalSSE())
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	updates, err := collectUpdates(m, ctx, minimalRequest())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if len(updates) != 0 {
		t.Fatalf("updates = %+v, want none", updates)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("hits = %d, want 0", got)
	}
}

func TestStreamTimeout(t *testing.T) {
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
		APIKey:  "sk-ant-test",
		BaseURL: server.URL,
		Model:   "claude-config",
		Timeout: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = collectUpdates(m, context.Background(), minimalRequest())
	if err == nil {
		t.Fatal("want a timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
}

func TestInvalidSchemasFailBeforeRequest(t *testing.T) {
	t.Run("tool schema", func(t *testing.T) {
		for _, schema := range []string{`{"id":`, `[]`, `null`} {
			var hits atomic.Int32
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(w, minimalResponse)
			})
			req := minimalRequest()
			req.Tools = []gobellim.ToolSpec{{
				Name:   "orders.read",
				Schema: json.RawMessage(schema),
			}}
			if _, err := m.Chat(context.Background(), req); err == nil {
				t.Fatalf("schema %q: want an error", schema)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("schema %q: provider hits = %d, want 0", schema, got)
			}
		}
	})

	t.Run("response schema", func(t *testing.T) {
		for _, schema := range []string{`{"id":`, `[]`, `null`} {
			var hits atomic.Int32
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(w, minimalResponse)
			})
			req := minimalRequest()
			req.JSONSchema = json.RawMessage(schema)
			if _, err := m.Chat(context.Background(), req); err == nil {
				t.Fatalf("schema %q: want an error", schema)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("schema %q: provider hits = %d, want 0", schema, got)
			}
		}
	})
}

func TestStreamUsageFromMessageStartAndDelta(t *testing.T) {
	cases := []struct {
		name string
		body string
		want gobellim.Usage
	}{
		{
			name: "message_start output tokens are kept when message_delta omits usage",
			body: sseEvent("message_start", `{"type":"message_start","message":{"model":"m","usage":{"input_tokens":4,"output_tokens":1}}}`) +
				sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`) +
				sseEvent("message_stop", `{"type":"message_stop"}`),
			want: gobellim.Usage{PromptTokens: 4, CompletionTokens: 1, TotalTokens: 5},
		},
		{
			name: "message_delta updates input and output tokens",
			body: sseEvent("message_start", `{"type":"message_start","message":{"model":"m","usage":{"input_tokens":4,"output_tokens":1}}}`) +
				sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":6,"output_tokens":3}}`) +
				sseEvent("message_stop", `{"type":"message_stop"}`),
			want: gobellim.Usage{PromptTokens: 6, CompletionTokens: 3, TotalTokens: 9},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			})
			updates, err := collectUpdates(m, context.Background(), minimalRequest())
			if err != nil {
				t.Fatal(err)
			}
			if len(updates) == 0 {
				t.Fatal("no updates")
			}
			done := updates[len(updates)-1]
			if done.Kind != gobellim.StreamDone || done.Usage != tc.want {
				t.Fatalf("last update = %+v, want usage %+v", done, tc.want)
			}
		})
	}
}

func TestStreamFinishReasonConsistency(t *testing.T) {
	cases := []struct {
		name string
		body string
		want gobellim.FinishReason
	}{
		{
			name: "tool_use stop reason without tool block becomes other",
			body: sseEvent("message_start", `{"type":"message_start","message":{"model":"m","usage":{"input_tokens":1}}}`) +
				sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`) +
				sseEvent("message_stop", `{"type":"message_stop"}`),
			want: gobellim.FinishOther,
		},
		{
			name: "tool_use block with end_turn becomes tool_calls",
			body: sseEvent("message_start", `{"type":"message_start","message":{"model":"m","usage":{"input_tokens":1}}}`) +
				sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"t"}}`) +
				sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`) +
				sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`) +
				sseEvent("message_stop", `{"type":"message_stop"}`),
			want: gobellim.FinishToolCalls,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			})
			updates, err := collectUpdates(m, context.Background(), minimalRequest())
			if err != nil {
				t.Fatal(err)
			}
			if len(updates) == 0 {
				t.Fatal("no updates")
			}
			done := updates[len(updates)-1]
			if done.Kind != gobellim.StreamDone || done.FinishReason != tc.want {
				t.Fatalf("last update = %+v, want finish %q", done, tc.want)
			}
		})
	}
}

func TestStreamOrderingAndMalformed(t *testing.T) {
	start := sseEvent("message_start", `{"type":"message_start","message":{"model":"m","usage":{"input_tokens":1}}}`)
	cases := []struct {
		name     string
		body     string
		contains string
	}{
		{
			name: "unclosed text block",
			body: start +
				sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`) +
				sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`) +
				sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`) +
				sseEvent("message_stop", `{"type":"message_stop"}`),
			contains: "incomplete content block",
		},
		{
			name:     "delta before message_start",
			body:     sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`),
			contains: "before message_start",
		},
		{
			name: "delta without block start",
			body: start +
				sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`),
			contains: "unstarted content block",
		},
		{
			name: "text delta inside tool_use block",
			body: start +
				sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"t"}}`) +
				sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`),
			contains: "non-text block",
		},
		{
			name:     "duplicate message_start",
			body:     start + start + sseEvent("message_stop", `{"type":"message_stop"}`),
			contains: "duplicate message_start",
		},
		{
			name:     "message_start missing message",
			body:     sseEvent("message_start", `{"type":"message_start"}`),
			contains: "missing message",
		},
		{
			name:     "message_stop before message_start",
			body:     sseEvent("message_stop", `{"type":"message_stop"}`),
			contains: "before message_start",
		},
		{
			name: "duplicate tool_use id",
			body: start +
				sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"a"}}`) +
				sseEvent("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"b"}}`),
			contains: "duplicate tool_use id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			})
			updates, err := collectUpdates(m, context.Background(), minimalRequest())
			if err == nil {
				t.Fatal("want an error")
			}
			if !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error = %v, want %q", err, tc.contains)
			}
			for _, upd := range updates {
				if upd.Kind == gobellim.StreamDone {
					t.Fatalf("unexpected done update: %+v", upd)
				}
			}
		})
	}
}

func TestStreamErrorTypeDoesNotLeak(t *testing.T) {
	const secretType = "sk-ant-secret_value"
	const secretMessage = "secret-order-42"
	body := sseEvent("message_start", `{"type":"message_start","message":{"model":"m","usage":{"input_tokens":1}}}`) +
		sseEvent("error", `{"type":"error","error":{"type":"`+secretType+`","message":"`+secretMessage+`"}}`) +
		sseEvent("message_stop", `{"type":"message_stop"}`)
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	})
	updates, err := collectUpdates(m, context.Background(), minimalRequest())
	if err == nil {
		t.Fatal("want an error for an error event")
	}
	for _, secret := range []string{secretType, secretMessage} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
	for _, upd := range updates {
		if upd.Kind == gobellim.StreamDone {
			t.Fatalf("unexpected done update: %+v", upd)
		}
	}
}

func TestStreamMidStreamCancel(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, minimalSSE())
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		updates []gobellim.StreamUpdate
		gotErr  error
	)
	for upd, err := range m.Stream(ctx, minimalRequest()) {
		if err != nil {
			gotErr = err
			break
		}
		updates = append(updates, upd)
		cancel()
	}
	if !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", gotErr)
	}
	for _, upd := range updates {
		if upd.Kind == gobellim.StreamDone {
			t.Fatalf("unexpected done update after cancellation: %+v", upd)
		}
	}
}

func TestStreamLimitReader(t *testing.T) {
	exact := &streamLimitReader{r: strings.NewReader("0123456789"), limit: 10}
	data, err := io.ReadAll(exact)
	if err != nil {
		t.Fatalf("exact limit: %v", err)
	}
	if string(data) != "0123456789" {
		t.Fatalf("exact limit data = %q", data)
	}
	over := &streamLimitReader{r: strings.NewReader("0123456789X"), limit: 10}
	if _, err := io.ReadAll(over); !errors.Is(err, errStreamTooBig) {
		t.Fatalf("over limit error = %v, want errStreamTooBig", err)
	}
}
