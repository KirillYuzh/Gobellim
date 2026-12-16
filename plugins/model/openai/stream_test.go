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

const sseTextOK = "data: {\"model\":\"gpt-test\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n" +
	"data: {\"model\":\"gpt-test\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: [DONE]\n\n"

func writeSSE(w http.ResponseWriter, payload string) {
	_, _ = io.WriteString(w, "data: "+payload+"\n\n")
}

func writeSSEFlush(w http.ResponseWriter, payload string) {
	writeSSE(w, payload)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func collectStream(ctx context.Context, m *Model, req gobellim.Request) ([]gobellim.StreamUpdate, error) {
	var updates []gobellim.StreamUpdate
	for update, err := range m.Stream(ctx, req) {
		if err != nil {
			return updates, err
		}
		updates = append(updates, update)
	}
	return updates, nil
}

func TestStreamingContract(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseTextOK)
	})
	contract.CheckStreamingModel(t, m)
}

func TestStreamTextDeltasRequestAndUsage(t *testing.T) {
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
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"model":"gpt-4o-mini","choices":[{"delta":{"content":"hel"},"finish_reason":null}]}`)
		writeSSE(w, `{"choices":[{"delta":{"content":"lo"},"finish_reason":null}]}`)
		writeSSE(w, `{"model":"gpt-4o-mini","choices":[{"delta":{},"finish_reason":"stop"}]}`)
		writeSSE(w, `{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},"model":"gpt-4o-mini"}`)
		writeSSE(w, `[DONE]`)
	}))
	t.Cleanup(server.Close)
	m, err := New(Config{APIKey: "secret-key", BaseURL: server.URL + "/v1/", Model: "gpt-test"})
	if err != nil {
		t.Fatal(err)
	}

	updates, err := collectStream(context.Background(), m, gobellim.Request{
		Messages: []gobellim.Message{
			{Role: gobellim.RoleSystem, Content: "system"},
			{Role: gobellim.RoleUser, Content: "hi"},
		},
		Tools: []gobellim.ToolSpec{{
			Name:        "orders.read",
			Description: "read an order",
			Schema:      json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
		}},
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`),
		MaxTokens:  50,
	})
	if err != nil {
		t.Fatal(err)
	}
	usage := gobellim.Usage{PromptTokens: 5, CompletionTokens: 7, TotalTokens: 12}
	want := []gobellim.StreamUpdate{
		{Kind: gobellim.StreamTextDelta, Text: "hel"},
		{Kind: gobellim.StreamTextDelta, Text: "lo"},
		{Kind: gobellim.StreamUsage, Usage: usage},
		{Kind: gobellim.StreamDone, FinishReason: gobellim.FinishStop, Model: "gpt-4o-mini", Usage: usage},
	}
	if !reflect.DeepEqual(updates, want) {
		t.Fatalf("updates = %+v, want %+v", updates, want)
	}

	req := <-got
	if req.method != http.MethodPost || req.path != "/v1/chat/completions" {
		t.Fatalf("method/path = %s %s", req.method, req.path)
	}
	if req.auth != "Bearer secret-key" {
		t.Fatalf("Authorization = %q", req.auth)
	}
	if !strings.HasPrefix(req.contentType, "application/json") {
		t.Fatalf("Content-Type = %q", req.contentType)
	}
	var payload chatRequest
	if err := json.Unmarshal(req.body, &payload); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if payload.Model != "gpt-test" || !payload.Stream {
		t.Fatalf("model/stream = %q/%v", payload.Model, payload.Stream)
	}
	if payload.StreamOptions == nil || !payload.StreamOptions.IncludeUsage {
		t.Fatalf("stream_options = %+v, want include_usage=true", payload.StreamOptions)
	}
	if payload.MaxTokens != 50 || len(payload.Messages) != 2 || len(payload.Tools) != 1 {
		t.Fatalf("mapped request = %+v", payload)
	}
	if payload.ResponseFormat == nil || payload.ResponseFormat.Type != "json_schema" {
		t.Fatalf("response_format = %+v", payload.ResponseFormat)
	}
}

func TestStreamDisableUsageOption(t *testing.T) {
	got := make(chan chatRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload chatRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		got <- payload
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseTextOK)
	}))
	t.Cleanup(server.Close)
	m, err := New(Config{
		APIKey:             "k",
		BaseURL:            server.URL,
		Model:              "m",
		DisableStreamUsage: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collectStream(context.Background(), m, gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}
	payload := <-got
	if !payload.Stream || payload.StreamOptions != nil {
		t.Fatalf("stream/stream_options = %v/%+v, want true/nil", payload.Stream, payload.StreamOptions)
	}
}

func TestStreamToolCallAssembly(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"orders.read","arguments":""}}]},"finish_reason":null}]}`)
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"id\":"}}]},"finish_reason":null}]}`)
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"A-1\"}"}}]},"finish_reason":null}]}`)
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"orders.list","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":null}]}`)
		writeSSE(w, `{"model":"stream-model","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
		writeSSE(w, `[DONE]`)
	})
	updates, err := collectStream(context.Background(), m, gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "list"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []gobellim.StreamUpdate{
		{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolCallID: "call_1", ToolName: "orders.read"},
		{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `{"id":`},
		{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `"A-1"}`},
		{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 1, ToolCallID: "call_2", ToolName: "orders.list"},
		{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 1, ArgsDelta: `{"q":"x"}`},
		{Kind: gobellim.StreamToolCallEnd, ToolCallIndex: 0},
		{Kind: gobellim.StreamToolCallEnd, ToolCallIndex: 1},
		{Kind: gobellim.StreamDone, FinishReason: gobellim.FinishToolCalls, Model: "stream-model"},
	}
	if !reflect.DeepEqual(updates, want) {
		t.Fatalf("updates = %+v, want %+v", updates, want)
	}
}

func TestStreamToolCallStartWhenNameArrivesLater(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"arguments":"{\"a\":"}}]},"finish_reason":null}]}`)
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"late.tool","arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`)
		writeSSE(w, `[DONE]`)
	})
	updates, err := collectStream(context.Background(), m, gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "run"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []gobellim.StreamUpdate{
		{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolCallID: "call_x", ToolName: "late.tool"},
		{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `{"a":`},
		{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `1}`},
		{Kind: gobellim.StreamToolCallEnd, ToolCallIndex: 0},
		{Kind: gobellim.StreamDone, FinishReason: gobellim.FinishToolCalls, Model: "gpt-test"},
	}
	if !reflect.DeepEqual(updates, want) {
		t.Fatalf("updates = %+v, want %+v", updates, want)
	}
}

func TestStreamFinishReasons(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		finish gobellim.FinishReason
	}{
		{
			name:   "stop",
			body:   writeSSEBody(`{"choices":[{"delta":{"content":"x"},"finish_reason":"stop"}]}`, "[DONE]"),
			finish: gobellim.FinishStop,
		},
		{
			name:   "length",
			body:   writeSSEBody(`{"choices":[{"delta":{"content":"x"},"finish_reason":"length"}]}`, "[DONE]"),
			finish: gobellim.FinishLength,
		},
		{
			name:   "unknown",
			body:   writeSSEBody(`{"choices":[{"delta":{"content":"x"},"finish_reason":"content_filter"}]}`, "[DONE]"),
			finish: gobellim.FinishOther,
		},
		{
			name:   "omitted defaults to stop",
			body:   writeSSEBody(`{"choices":[{"delta":{"content":"x"},"finish_reason":null}]}`, "[DONE]"),
			finish: gobellim.FinishStop,
		},
		{
			name:   "tool_calls without calls is normalized",
			body:   writeSSEBody(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, "[DONE]"),
			finish: gobellim.FinishOther,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			})
			updates, err := collectStream(context.Background(), m, gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(updates) == 0 {
				t.Fatal("no updates")
			}
			last := updates[len(updates)-1]
			if last.Kind != gobellim.StreamDone {
				t.Fatalf("last update = %+v, want done", last)
			}
			if last.FinishReason != tc.finish {
				t.Fatalf("finish = %q, want %q", last.FinishReason, tc.finish)
			}
			for _, update := range updates[:len(updates)-1] {
				if update.Kind == gobellim.StreamDone {
					t.Fatalf("multiple done updates: %+v", updates)
				}
			}
		})
	}
}

func writeSSEBody(payloads ...string) string {
	var b strings.Builder
	for _, payload := range payloads {
		b.WriteString("data: ")
		b.WriteString(payload)
		b.WriteString("\n\n")
	}
	return b.String()
}

func TestStreamMalformedAndTruncated(t *testing.T) {
	cases := []struct {
		name     string
		fn       func(w http.ResponseWriter)
		contains string
	}{
		{
			name: "truncated without done",
			fn: func(w http.ResponseWriter) {
				writeSSE(w, `{"choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`)
			},
		},
		{
			name: "empty stream",
			fn:   func(http.ResponseWriter) {},
		},
		{
			name: "malformed json",
			fn: func(w http.ResponseWriter) {
				writeSSE(w, `secret-malformed-payload`)
			},
			contains: "secret-malformed-payload",
		},
		{
			name: "provider error payload",
			fn: func(w http.ResponseWriter) {
				writeSSE(w, `{"error":{"message":"secret-sse-secret"}}`)
			},
			contains: "secret-sse-secret",
		},
		{
			name: "provider error event",
			fn: func(w http.ResponseWriter) {
				_, _ = io.WriteString(w, "event: error\ndata: {\"message\":\"secret-event-secret\"}\n\n")
			},
			contains: "secret-event-secret",
		},
		{
			name: "incomplete tool call",
			fn: func(w http.ResponseWriter) {
				writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"arguments":"{}"}}]},"finish_reason":null}]}`)
				writeSSE(w, `[DONE]`)
			},
		},
		{
			name: "tool call delta without id or name",
			fn: func(w http.ResponseWriter) {
				writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0}]},"finish_reason":"tool_calls"}]}`)
				writeSSE(w, `[DONE]`)
			},
		},
		{
			name: "duplicate tool call id",
			fn: func(w http.ResponseWriter) {
				writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"a","arguments":"{}"}}]},"finish_reason":null}]}`)
				writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_1","type":"function","function":{"name":"b","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
				writeSSE(w, `[DONE]`)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				tc.fn(w)
			})
			updates, err := collectStream(context.Background(), m, gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
			})
			if err == nil {
				t.Fatal("want an error")
			}
			for _, update := range updates {
				if update.Kind == gobellim.StreamDone {
					t.Fatalf("stream emitted done despite error: %+v", updates)
				}
			}
			if tc.contains != "" && strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error leaks stream data %q: %v", tc.contains, err)
			}
		})
	}
}

func TestStreamProviderErrorHidesBodyAndKeyNoRetry(t *testing.T) {
	const apiKey = "sk-stream-secret"
	const prompt = "stream-prompt-secret"
	var calls atomic.Int32
	m := newTestModelWithConfig(t, Config{
		APIKey: apiKey,
		Model:  "m",
	}, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"` + prompt + ` body-secret-key ` + apiKey + `"}}`))
	})
	updates, err := collectStream(context.Background(), m, gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: prompt}},
	})
	if err == nil {
		t.Fatal("want an error for a 502 response")
	}
	if len(updates) != 0 {
		t.Fatalf("updates = %+v, want none", updates)
	}
	msg := err.Error()
	for _, forbidden := range []string{prompt, "body-secret-key", apiKey} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("error contains provider data %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(msg, "502") {
		t.Fatalf("error = %v, want the HTTP status", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (no retries)", calls.Load())
	}
}

func TestStreamMultilineSSE(t *testing.T) {
	m := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		body := ": keepalive\r\n" +
			"event: message\r\n" +
			"data: {\"choices\":\r\n" +
			"data: [{\"delta\":{\"content\":\"hel\"},\"finish_reason\":null}]}\r\n" +
			"\r\n" +
			"data:   {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\r\n" +
			"\r\n" +
			"data: [DONE]"
		_, _ = io.WriteString(w, body)
	})
	updates, err := collectStream(context.Background(), m, gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []gobellim.StreamUpdate{
		{Kind: gobellim.StreamTextDelta, Text: "hel"},
		{Kind: gobellim.StreamDone, FinishReason: gobellim.FinishStop, Model: "gpt-test"},
	}
	if !reflect.DeepEqual(updates, want) {
		t.Fatalf("updates = %+v, want %+v", updates, want)
	}
}

func TestStreamCancelAndTimeout(t *testing.T) {
	t.Run("pre-canceled context makes no request", func(t *testing.T) {
		var calls atomic.Int32
		m := newTestModelWithConfig(t, Config{APIKey: "k", Model: "m"}, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sseTextOK)
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := collectStream(ctx, m, gobellim.Request{
			Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("calls = %d, want 0", calls.Load())
		}
	})

	t.Run("context cancellation mid-stream", func(t *testing.T) {
		release := make(chan struct{})
		m := newTestModelWithConfig(t, Config{APIKey: "k", Model: "m", Timeout: 5 * time.Second}, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSEFlush(w, `{"choices":[{"delta":{"content":"first"},"finish_reason":null}]}`)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		t.Cleanup(func() { close(release) })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var (
			updates []gobellim.StreamUpdate
			gotErr  error
		)
		start := time.Now()
		for update, err := range m.Stream(ctx, gobellim.Request{
			Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
		}) {
			if err != nil {
				gotErr = err
				break
			}
			updates = append(updates, update)
			cancel()
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", gotErr)
		}
		if len(updates) != 1 || updates[0].Kind != gobellim.StreamTextDelta || updates[0].Text != "first" {
			t.Fatalf("updates = %+v, want the first text delta", updates)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("cancel took %s, want prompt failure", elapsed)
		}
	})

	t.Run("config timeout interrupts a slow stream", func(t *testing.T) {
		release := make(chan struct{})
		m := newTestModelWithConfig(t, Config{
			APIKey:  "k",
			Model:   "m",
			Timeout: 50 * time.Millisecond,
		}, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSEFlush(w, `{"choices":[{"delta":{"content":"first"},"finish_reason":null}]}`)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		t.Cleanup(func() { close(release) })
		start := time.Now()
		_, err := collectStream(context.Background(), m, gobellim.Request{
			Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("timeout took %s, want prompt failure", elapsed)
		}
	})
}
