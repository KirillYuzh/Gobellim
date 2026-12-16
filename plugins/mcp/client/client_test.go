package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInitializeListToolsJSON(t *testing.T) {
	server, log := standardServer(t, func(in rpcIn) serverResponse {
		if in.Method != "tools/list" {
			t.Errorf("unexpected method %q", in.Method)
			return serverResponse{status: http.StatusBadRequest}
		}
		var params struct {
			Cursor string `json:"cursor"`
		}
		if len(in.Params) > 0 {
			if err := json.Unmarshal(in.Params, &params); err != nil {
				t.Errorf("decode params: %v", err)
			}
		}
		if params.Cursor == "" {
			return jsonResponse(in.ID, map[string]any{
				"tools": []map[string]any{
					{
						"name":        "alpha",
						"description": "server alpha",
						"inputSchema": map[string]any{"type": "object"},
						"annotations": map[string]any{"readOnlyHint": true},
					},
					{
						"name":        "beta",
						"inputSchema": map[string]any{"type": "object"},
					},
				},
				"nextCursor": "page-2",
			})
		}
		return jsonResponse(in.ID, map[string]any{
			"tools": []map[string]any{
				{"name": "gamma", "inputSchema": map[string]any{"type": "object"}},
			},
		})
	})
	client := newTestClient(t, server.URL, nil)
	if err := client.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := client.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	tools, err := client.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 3 || tools[0].Name != "alpha" || tools[1].Name != "beta" || tools[2].Name != "gamma" {
		t.Fatalf("tools = %+v", tools)
	}
	if tools[0].Description != "server alpha" {
		t.Fatalf("description = %q", tools[0].Description)
	}
	if !strings.Contains(string(tools[0].Annotations), "readOnlyHint") {
		t.Fatalf("annotations = %s", tools[0].Annotations)
	}

	methods, headers, bodies := log.snapshot()
	wantMethods := []string{"initialize", "notifications/initialized", "tools/list", "tools/list"}
	if len(methods) != len(wantMethods) {
		t.Fatalf("methods = %v, want %v", methods, wantMethods)
	}
	for i := range wantMethods {
		if methods[i] != wantMethods[i] {
			t.Fatalf("methods = %v, want %v", methods, wantMethods)
		}
		if got := headers[i].Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("request %d Authorization = %q", i, got)
		}
		if got := headers[i].Get("Content-Type"); got != "application/json" {
			t.Fatalf("request %d Content-Type = %q", i, got)
		}
		if !strings.Contains(headers[i].Get("Accept"), "text/event-stream") {
			t.Fatalf("request %d Accept = %q", i, headers[i].Get("Accept"))
		}
	}
	if headers[0].Get("Mcp-Session-Id") != "" {
		t.Fatalf("initialize sent a session header: %q", headers[0].Get("Mcp-Session-Id"))
	}
	for i := 1; i < len(wantMethods); i++ {
		if got := headers[i].Get("Mcp-Session-Id"); got != "sess-1" {
			t.Fatalf("request %d session = %q", i, got)
		}
		if got := headers[i].Get("MCP-Protocol-Version"); got != "2025-06-18" {
			t.Fatalf("request %d protocol version = %q", i, got)
		}
	}
	var page2 struct {
		Cursor string `json:"cursor"`
	}
	if err := json.Unmarshal(bodies[3].Params, &page2); err != nil {
		t.Fatal(err)
	}
	if page2.Cursor != "page-2" {
		t.Fatalf("cursor = %q", page2.Cursor)
	}
}

func TestSSEResponseWaitsForMatchingID(t *testing.T) {
	server, _ := standardServer(t, func(in rpcIn) serverResponse {
		if in.Method != "tools/list" {
			t.Errorf("unexpected method %q", in.Method)
			return serverResponse{status: http.StatusBadRequest}
		}
		var body strings.Builder
		body.WriteString("event: message\n")
		body.WriteString("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		body.WriteString("data: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{\"tools\":[]}}\n\n")
		fmt.Fprintf(&body, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[{\"name\":\"sse\",\"inputSchema\":{\"type\":\"object\"}}]}}\n\n", in.ID)
		return serverResponse{status: http.StatusOK, contentType: "text/event-stream; charset=utf-8", body: []byte(body.String())}
	})
	client := newTestClient(t, server.URL, nil)
	tools, err := client.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Name != "sse" {
		t.Fatalf("tools = %+v", tools)
	}
}

func TestPaginationErrors(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*Config)
		handler  func(in rpcIn) serverResponse
		wantErr  error
		wantSubs string
	}{
		{
			name: "duplicate tool name across pages",
			handler: func(in rpcIn) serverResponse {
				var params struct {
					Cursor string `json:"cursor"`
				}
				_ = json.Unmarshal(in.Params, &params)
				if params.Cursor == "" {
					return jsonResponse(in.ID, map[string]any{
						"tools":      []map[string]any{{"name": "dup", "inputSchema": map[string]any{"type": "object"}}},
						"nextCursor": "next",
					})
				}
				return jsonResponse(in.ID, map[string]any{
					"tools": []map[string]any{{"name": "dup", "inputSchema": map[string]any{"type": "object"}}},
				})
			},
			wantErr: ErrInvalidResponse,
		},
		{
			name: "repeated cursor",
			handler: func(in rpcIn) serverResponse {
				var params struct {
					Cursor string `json:"cursor"`
				}
				_ = json.Unmarshal(in.Params, &params)
				return jsonResponse(in.ID, map[string]any{
					"tools":      []map[string]any{{"name": "tool-" + params.Cursor, "inputSchema": map[string]any{"type": "object"}}},
					"nextCursor": "loop",
				})
			},
			wantErr: ErrProtocol,
		},
		{
			name:   "page budget",
			mutate: func(cfg *Config) { cfg.MaxPages = 1 },
			handler: func(in rpcIn) serverResponse {
				return jsonResponse(in.ID, map[string]any{
					"tools":      []map[string]any{{"name": "a", "inputSchema": map[string]any{"type": "object"}}},
					"nextCursor": "more",
				})
			},
			wantErr: ErrBudget,
		},
		{
			name:   "tool budget",
			mutate: func(cfg *Config) { cfg.MaxTools = 1 },
			handler: func(in rpcIn) serverResponse {
				return jsonResponse(in.ID, map[string]any{
					"tools": []map[string]any{
						{"name": "a", "inputSchema": map[string]any{"type": "object"}},
						{"name": "b", "inputSchema": map[string]any{"type": "object"}},
					},
				})
			},
			wantErr: ErrBudget,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := standardServer(t, tc.handler)
			client := newTestClient(t, server.URL, tc.mutate)
			_, err := client.ListTools(context.Background())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestLimitsValidationAndDefaults(t *testing.T) {
	negatives := []struct {
		name string
		cfg  Config
	}{
		{"timeout", Config{Endpoint: "https://example.test/mcp", Timeout: -1}},
		{"max response", Config{Endpoint: "https://example.test/mcp", MaxResponseBytes: -1}},
		{"max schema", Config{Endpoint: "https://example.test/mcp", MaxSchemaBytes: -1}},
		{"max args", Config{Endpoint: "https://example.test/mcp", MaxArgsBytes: -1}},
		{"max tools", Config{Endpoint: "https://example.test/mcp", MaxTools: -1}},
		{"max pages", Config{Endpoint: "https://example.test/mcp", MaxPages: -1}},
	}
	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}

	client, err := New(Config{Endpoint: "https://example.test/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	if client.cfg.Timeout != defaultTimeout ||
		client.cfg.MaxResponseBytes != defaultMaxResponseBytes ||
		client.cfg.MaxSchemaBytes != defaultMaxSchemaBytes ||
		client.cfg.MaxArgsBytes != defaultMaxArgsBytes ||
		client.cfg.MaxTools != defaultMaxTools ||
		client.cfg.MaxPages != defaultMaxPages {
		t.Fatalf("defaults = %+v", client.cfg)
	}
}

func TestLimitsEnforced(t *testing.T) {
	t.Run("schema bytes", func(t *testing.T) {
		server, _ := standardServer(t, func(in rpcIn) serverResponse {
			return jsonResponse(in.ID, map[string]any{
				"tools": []map[string]any{
					{"name": "a", "inputSchema": map[string]any{"type": "object", "description": "too large"}},
				},
			})
		})
		client := newTestClient(t, server.URL, func(cfg *Config) { cfg.MaxSchemaBytes = 8 })
		if _, err := client.ListTools(context.Background()); !errors.Is(err, ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
	})

	t.Run("response bytes", func(t *testing.T) {
		server, _ := newRPCServer(t, func(in rpcIn) serverResponse {
			return serverResponse{
				status:      http.StatusOK,
				contentType: "application/json",
				body:        []byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"x","version":"1"}}}`),
			}
		})
		client := newTestClient(t, server.URL, func(cfg *Config) { cfg.MaxResponseBytes = 16 })
		if err := client.Initialize(context.Background()); !errors.Is(err, ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
	})

	t.Run("argument bytes", func(t *testing.T) {
		server, log := standardServer(t, func(in rpcIn) serverResponse {
			t.Errorf("tools/call must not be sent over budget")
			return serverResponse{status: http.StatusBadRequest}
		})
		client := newTestClient(t, server.URL, func(cfg *Config) { cfg.MaxArgsBytes = 4 })
		_, err := client.CallTool(context.Background(), "t", json.RawMessage(`{"a":"value"}`))
		if !errors.Is(err, ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
		methods, _, _ := log.snapshot()
		for _, m := range methods {
			if m == "tools/call" {
				t.Fatal("tools/call was sent despite an over-budget argument")
			}
		}
	})
}

func TestConfigValidation(t *testing.T) {
	cases := []struct {
		name     string
		cfg      Config
		contains string
	}{
		{"empty endpoint", Config{}, ""},
		{"ftp scheme", Config{Endpoint: "ftp://example.test/mcp"}, ""},
		{"http without opt-in", Config{Endpoint: "http://example.test/mcp"}, ""},
		{"userinfo", Config{Endpoint: "https://user:supersecret@example.test/mcp"}, "supersecret"},
		{"fragment", Config{Endpoint: "https://example.test/mcp#frag"}, ""},
		{"header injection", Config{Endpoint: "https://example.test/mcp", Headers: map[string]string{"X-Test": "a\r\nb"}}, "a\r\nb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
			if tc.contains != "" && strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error leaked user input: %v", err)
			}
		})
	}

	if _, err := New(Config{Endpoint: "http://example.test/mcp", AllowInsecureHTTP: true}); err != nil {
		t.Fatalf("AllowInsecureHTTP: %v", err)
	}
}

func TestHTTPClientIsClonedNotMutated(t *testing.T) {
	original := &http.Client{}
	headers := map[string]string{"X-Custom": "one"}
	client, err := New(Config{Endpoint: "https://example.test/mcp", HTTPClient: original, Headers: headers, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if original.Timeout != 0 || original.CheckRedirect != nil {
		t.Fatalf("original client was mutated: %+v", original)
	}
	if client.client == original {
		t.Fatal("client shares the caller's http.Client")
	}
	if client.client.Timeout != defaultTimeout {
		t.Fatalf("internal timeout = %s, want %s", client.client.Timeout, defaultTimeout)
	}
	if client.client.CheckRedirect == nil {
		t.Fatal("internal client has no redirect policy")
	}
	headers["X-Custom"] = "changed"
	if got := client.headers.Get("X-Custom"); got != "one" {
		t.Fatalf("headers not copied: %q", got)
	}
	if got := client.headers.Get("Authorization"); got != "Bearer tok" {
		t.Fatalf("Authorization = %q", got)
	}

	custom := &http.Client{Timeout: 2 * time.Second}
	client, err = New(Config{Endpoint: "https://example.test/mcp", HTTPClient: custom, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if custom.Timeout != 2*time.Second {
		t.Fatalf("custom client was mutated: %s", custom.Timeout)
	}
	if client.client.Timeout != 2*time.Second {
		t.Fatalf("non-zero custom timeout was overwritten: %s", client.client.Timeout)
	}
}

func TestRPCErrorDoesNotLeakServerText(t *testing.T) {
	server, _ := standardServer(t, func(in rpcIn) serverResponse {
		if in.Method == "tools/call" {
			return jsonRPCError(in.ID, -32000, "secret bearer test-token bad args TOP-SECRET-ARG")
		}
		return serverResponse{status: http.StatusBadRequest}
	})
	client := newTestClient(t, server.URL, nil)
	_, err := client.CallTool(context.Background(), "t", json.RawMessage(`{"q":"TOP-SECRET-ARG"}`))
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("err = %v, want ErrProtocol", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "tools/call") || !strings.Contains(msg, "-32000") {
		t.Fatalf("error lacks method or rpc code: %q", msg)
	}
	for _, leak := range []string{"test-token", "TOP-SECRET-ARG", "secret bearer", "server data"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("error leaks %q: %q", leak, msg)
		}
	}

	t.Run("http body", func(t *testing.T) {
		server, _ := newRPCServer(t, func(in rpcIn) serverResponse {
			return serverResponse{status: http.StatusInternalServerError, body: []byte("test-token TOP-SECRET-BODY")}
		})
		client := newTestClient(t, server.URL, nil)
		err := client.Initialize(context.Background())
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
		if !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("error lacks status: %v", err)
		}
		for _, leak := range []string{"test-token", "TOP-SECRET-BODY"} {
			if strings.Contains(err.Error(), leak) {
				t.Fatalf("error leaks %q: %v", leak, err)
			}
		}
	})

	t.Run("malformed json", func(t *testing.T) {
		server, _ := newRPCServer(t, func(in rpcIn) serverResponse {
			return serverResponse{
				status:      http.StatusOK,
				contentType: "application/json",
				body:        []byte(`{"token":"test-token"`),
			}
		})
		client := newTestClient(t, server.URL, nil)
		err := client.Initialize(context.Background())
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("err = %v, want ErrInvalidResponse", err)
		}
		if strings.Contains(err.Error(), "test-token") {
			t.Fatalf("error leaks token: %v", err)
		}
	})
}

func TestRedirectBlockedAndTokenNotLeaked(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	t.Cleanup(target.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	client := newTestClient(t, redirect.URL, nil)
	err := client.Initialize(context.Background())
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("err = %v, want ErrProtocol", err)
	}
	if !strings.Contains(err.Error(), "302") {
		t.Fatalf("error lacks redirect status: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("redirect target was reached %d times", hits.Load())
	}
	if strings.Contains(err.Error(), "test-token") {
		t.Fatalf("error leaks token: %v", err)
	}

	t.Run("custom CheckRedirect cannot cross origins", func(t *testing.T) {
		hits.Store(0)
		custom := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
		client := newTestClient(t, redirect.URL, func(cfg *Config) { cfg.HTTPClient = custom })
		err := client.Initialize(context.Background())
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("redirect target was reached %d times", hits.Load())
		}
		if strings.Contains(err.Error(), "test-token") {
			t.Fatalf("error leaks token: %v", err)
		}
	})
}

func TestTimeoutAndCancel(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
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
		client := newTestClient(t, server.URL, func(cfg *Config) { cfg.Timeout = 30 * time.Millisecond })
		start := time.Now()
		err := client.Initialize(context.Background())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("timeout took %s", elapsed)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(started) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(func() {
			close(release)
			server.Close()
		})
		client := newTestClient(t, server.URL, func(cfg *Config) { cfg.Timeout = 5 * time.Second })
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()
		err := client.Initialize(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want Canceled", err)
		}
	})

	t.Run("nil context", func(t *testing.T) {
		client, err := New(Config{Endpoint: "https://example.test/mcp"})
		if err != nil {
			t.Fatal(err)
		}
		var nilCtx context.Context
		if err := client.Initialize(nilCtx); err == nil {
			t.Fatal("want an error for a nil context")
		}
	})
}

func TestCallToolRequestAndIsError(t *testing.T) {
	server, log := standardServer(t, func(in rpcIn) serverResponse {
		if in.Method != "tools/call" {
			t.Errorf("unexpected method %q", in.Method)
			return serverResponse{status: http.StatusBadRequest}
		}
		return jsonResponse(in.ID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": "server failure text"}},
			"isError": true,
		})
	})
	client := newTestClient(t, server.URL, nil)

	result, err := client.CallTool(context.Background(), "remote.do", json.RawMessage(`{"id":"A-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Fatalf("result = %+v, want IsError", result)
	}
	if _, err := client.CallTool(context.Background(), "remote.do", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CallTool(context.Background(), "remote.do", json.RawMessage(`[]`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("err = %v, want ErrInvalidArgs", err)
	}

	_, _, bodies := log.snapshot()
	var callParams []struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	for _, body := range bodies {
		if body.Method != "tools/call" {
			continue
		}
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(body.Params, &p); err != nil {
			t.Fatal(err)
		}
		callParams = append(callParams, p)
	}
	if len(callParams) != 2 {
		t.Fatalf("tools/call requests = %d, want 2", len(callParams))
	}
	if callParams[0].Name != "remote.do" || string(callParams[0].Arguments) != `{"id":"A-1"}` {
		t.Fatalf("first params = %+v", callParams[0])
	}
	if string(callParams[1].Arguments) != `{}` {
		t.Fatalf("nil arguments encoded as %s, want {}", callParams[1].Arguments)
	}
}
