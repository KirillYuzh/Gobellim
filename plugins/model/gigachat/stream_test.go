package gigachat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit/contract"
)

func newModelForMux(t *testing.T, mux *http.ServeMux) *Model {
	t.Helper()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	m, err := New(Config{
		AuthKey:  "key",
		BaseURL:  server.URL + "/api/v1",
		OAuthURL: server.URL + "/oauth",
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func newStreamModel(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, req chatRequest)) *Model {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok",
			"expires_at":   time.Now().Add(time.Hour).UnixMilli(),
		})
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("accept = %q, want text/event-stream", got)
		}
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode chat: %v", err)
			return
		}
		handler(w, r, req)
	})
	return newModelForMux(t, mux)
}

func writeSSE(w http.ResponseWriter, chunks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, chunk := range chunks {
		_, _ = w.Write([]byte("data: " + chunk + "\n\n"))
	}
}

func collectUpdates(t *testing.T, seq iter.Seq2[gobellim.StreamUpdate, error]) ([]gobellim.StreamUpdate, error) {
	t.Helper()
	var updates []gobellim.StreamUpdate
	for update, err := range seq {
		if err != nil {
			return updates, err
		}
		updates = append(updates, update)
	}
	return updates, nil
}

func TestStreamingContract(t *testing.T) {
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, req chatRequest) {
		if !req.Stream {
			t.Errorf("stream = false, want true")
		}
		writeSSE(w,
			`{"choices":[{"delta":{"role":"assistant","content":"ok"},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{"content":""},"index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2},"model":"GigaChat"}`,
			`[DONE]`,
		)
	})
	contract.CheckStreamingModel(t, m)
}

func TestStreamText(t *testing.T) {
	var got chatRequest
	var gotStream bool
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, req chatRequest) {
		got = req
		gotStream = req.Stream
		writeSSE(w,
			`{"choices":[{"delta":{"role":"assistant","content":"Hel"},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{"content":"lo"},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{"content":""},"index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15},"model":"GigaChat"}`,
			`[DONE]`,
		)
	})
	req := gobellim.Request{
		Messages: []gobellim.Message{
			{Role: gobellim.RoleSystem, Content: "system"},
			{Role: gobellim.RoleUser, Content: "hi"},
		},
		Tools: []gobellim.ToolSpec{{
			Name:        "orders.read",
			Description: "read an order",
			Schema:      json.RawMessage(`{"type":"object"}`),
		}},
		JSONSchema: json.RawMessage(`{"type":"object"}`),
		MaxTokens:  100,
	}
	updates, err := collectUpdates(t, m.Stream(context.Background(), req))
	if err != nil {
		t.Fatal(err)
	}
	if !gotStream || !got.Stream {
		t.Fatalf("request stream = %v, want true", gotStream)
	}
	if len(got.Functions) != 1 || got.Functions[0].Name != "orders.read" {
		t.Fatalf("functions = %+v", got.Functions)
	}
	if !strings.Contains(got.Messages[0].Content, "Return only a JSON object") {
		t.Fatalf("schema was not appended: %q", got.Messages[0].Content)
	}
	if got.FunctionCall != "auto" || got.MaxTokens != 100 {
		t.Fatalf("function_call/max_tokens = %v/%d", got.FunctionCall, got.MaxTokens)
	}

	if len(updates) != 4 {
		t.Fatalf("updates = %+v, want 4", updates)
	}
	if updates[0].Kind != gobellim.StreamTextDelta || updates[0].Text != "Hel" ||
		updates[1].Kind != gobellim.StreamTextDelta || updates[1].Text != "lo" {
		t.Fatalf("text updates = %+v", updates[:2])
	}
	if updates[2].Kind != gobellim.StreamUsage || updates[2].Usage.TotalTokens != 15 {
		t.Fatalf("usage update = %+v", updates[2])
	}
	done := updates[3]
	if done.Kind != gobellim.StreamDone || done.FinishReason != gobellim.FinishStop ||
		done.Model != "GigaChat" || done.Usage.TotalTokens != 15 ||
		done.Usage.PromptTokens != 10 || done.Usage.CompletionTokens != 5 {
		t.Fatalf("done update = %+v", done)
	}
}

func TestStreamFunctionCallStringFragments(t *testing.T) {
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w,
			`{"choices":[{"delta":{"function_call":{"name":"orders.read"}},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{"function_call":{"arguments":"{\"id\":"}},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{"function_call":{"arguments":"\"A-1\"}"}},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{},"index":0,"finish_reason":"function_call"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7},"model":"GigaChat"}`,
			`[DONE]`,
		)
	})
	updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "read"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 6 {
		t.Fatalf("updates = %+v, want 6", updates)
	}
	start := updates[0]
	if start.Kind != gobellim.StreamToolCallStart || start.ToolCallIndex != 0 ||
		start.ToolName != "orders.read" || start.ToolCallID == "" {
		t.Fatalf("start = %+v", start)
	}
	if updates[1].Kind != gobellim.StreamToolCallArgs || updates[1].ArgsDelta != `{"id":` ||
		updates[2].Kind != gobellim.StreamToolCallArgs || updates[2].ArgsDelta != `"A-1"}` {
		t.Fatalf("args = %+v", updates[1:3])
	}
	if updates[1].ToolCallID != start.ToolCallID || updates[1].ToolName != start.ToolName {
		t.Fatalf("args did not carry tool call identity: %+v", updates[1])
	}
	end := updates[3]
	if end.Kind != gobellim.StreamToolCallEnd || end.ToolCallIndex != 0 || end.ToolCallID != start.ToolCallID {
		t.Fatalf("end = %+v", end)
	}
	if updates[4].Kind != gobellim.StreamUsage || updates[4].Usage.TotalTokens != 7 {
		t.Fatalf("usage = %+v", updates[4])
	}
	if updates[5].Kind != gobellim.StreamDone || updates[5].FinishReason != gobellim.FinishToolCalls {
		t.Fatalf("done = %+v", updates[5])
	}
}

func TestStreamFunctionCallObjectArguments(t *testing.T) {
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w,
			`{"choices":[{"delta":{"content":"","function_call":{"name":"weather.get","arguments":{"city":"Moscow"}}},"index":0,"finish_reason":"function_call"}],"usage":{"prompt_tokens":2,"completion_tokens":6,"total_tokens":8},"model":"GigaChat"}`,
			`[DONE]`,
		)
	})
	updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "weather"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 5 {
		t.Fatalf("updates = %+v, want 5", updates)
	}
	if updates[0].Kind != gobellim.StreamToolCallStart || updates[0].ToolName != "weather.get" {
		t.Fatalf("start = %+v", updates[0])
	}
	if updates[1].Kind != gobellim.StreamToolCallArgs || updates[1].ArgsDelta != `{"city":"Moscow"}` {
		t.Fatalf("args = %+v", updates[1])
	}
	if updates[2].Kind != gobellim.StreamToolCallEnd {
		t.Fatalf("end = %+v", updates[2])
	}
	if updates[3].Kind != gobellim.StreamUsage || updates[4].Kind != gobellim.StreamDone ||
		updates[4].FinishReason != gobellim.FinishToolCalls {
		t.Fatalf("tail = %+v", updates[3:])
	}
}

func TestStreamAcceptsMessageShape(t *testing.T) {
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w,
			`{"choices":[{"message":{"role":"assistant","content":"hi"},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"message":{"role":"assistant","content":""},"index":0,"finish_reason":"stop"}],"model":"GigaChat"}`,
			`[DONE]`,
		)
	})
	updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 2 || updates[0].Kind != gobellim.StreamTextDelta || updates[0].Text != "hi" ||
		updates[1].Kind != gobellim.StreamDone || updates[1].FinishReason != gobellim.FinishStop {
		t.Fatalf("updates = %+v", updates)
	}
}

func TestStreamFinishReasonsAndDone(t *testing.T) {
	cases := []struct {
		name   string
		finish string
		want   gobellim.FinishReason
	}{
		{name: "stop", finish: "stop", want: gobellim.FinishStop},
		{name: "length", finish: "length", want: gobellim.FinishLength},
		{name: "unknown", finish: "content_filter", want: gobellim.FinishOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
				writeSSE(w,
					`{"choices":[{"delta":{"content":"x"},"index":0}],"model":"GigaChat"}`,
					`{"choices":[{"delta":{},"index":0,"finish_reason":"`+tc.finish+`"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3},"model":"GigaChat"}`,
					`[DONE]`,
				)
			})
			updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
			}))
			if err != nil {
				t.Fatal(err)
			}
			if len(updates) != 3 {
				t.Fatalf("updates = %+v, want 3", updates)
			}
			done := updates[len(updates)-1]
			if done.Kind != gobellim.StreamDone || done.FinishReason != tc.want ||
				done.Model != "GigaChat" || done.Usage.TotalTokens != 3 {
				t.Fatalf("done = %+v, want finish %q", done, tc.want)
			}
			for i, u := range updates[:len(updates)-1] {
				if u.Kind == gobellim.StreamDone {
					t.Fatalf("update %d is StreamDone before the end: %+v", i, updates)
				}
			}
		})
	}
}

func TestStreamMalformedAndTruncatedSSE(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
	}{
		{name: "malformed json", chunks: []string{`{not-json}`, `[DONE]`}},
		{name: "truncated json", chunks: []string{`{"choices":[`}},
		{name: "truncated function call", chunks: []string{`{"choices":[{"delta":{"function_call":{"name":"orders.read","arguments":"{\"id\":"}},"index":0}]}`}},
		{name: "ended without completion", chunks: []string{`{"choices":[{"delta":{"content":"hi"},"index":0}]}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
				writeSSE(w, tc.chunks...)
			})
			updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
			}))
			if err == nil {
				t.Fatalf("want an error, got updates %+v", updates)
			}
			for _, u := range updates {
				if u.Kind == gobellim.StreamDone {
					t.Fatalf("stream yielded StreamDone despite error %v", err)
				}
			}
		})
	}
}

func TestStreamProviderErrorStaysOutOfErrors(t *testing.T) {
	const token = "stream-token-secret"
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": token,
			"expires_at":   time.Now().Add(time.Hour).UnixMilli(),
		})
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"prompt echo: secret-order-42 ` + token + `"}`))
	})
	m := newModelForMux(t, mux)
	_, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}))
	if err == nil {
		t.Fatal("want an error for a 400 response")
	}
	if strings.Contains(err.Error(), "secret-order-42") || strings.Contains(err.Error(), token) {
		t.Fatalf("error leaks provider body or token: %v", err)
	}
	if !strings.Contains(err.Error(), "400") {
		t.Fatalf("error = %v, want the HTTP status", err)
	}
}

func TestStreamUnauthorizedRetry(t *testing.T) {
	var oauthHits, chatHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth", func(w http.ResponseWriter, _ *http.Request) {
		oauthHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("tok-%d", oauthHits.Load()),
			"expires_at":   time.Now().Add(time.Hour).UnixMilli(),
		})
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if chatHits.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok-2" {
			t.Errorf("auth = %q, want re-authenticated token", got)
		}
		writeSSE(w,
			`{"choices":[{"delta":{"content":"ok"},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{},"index":0,"finish_reason":"stop"}],"model":"GigaChat"}`,
			`[DONE]`,
		)
	})
	m := newModelForMux(t, mux)
	updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) < 2 || updates[0].Text != "ok" || updates[len(updates)-1].Kind != gobellim.StreamDone {
		t.Fatalf("updates = %+v", updates)
	}
	if oauthHits.Load() != 2 || chatHits.Load() != 2 {
		t.Fatalf("oauth=%d chat=%d, want 2/2", oauthHits.Load(), chatHits.Load())
	}
}

func TestStreamCanceledContext(t *testing.T) {
	var hits atomic.Int32
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		hits.Add(1)
		writeSSE(w, `{"choices":[{"delta":{"content":"late"},"index":0}],"model":"GigaChat"}`, `[DONE]`)
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := collectUpdates(t, m.Stream(ctx, gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}))
	if err == nil {
		t.Fatal("want an error for a canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server hits = %d, want 0 for a canceled context", hits.Load())
	}
}

func TestStreamLive(t *testing.T) {
	if os.Getenv("GIGACHAT_LIVE") != "1" {
		t.Skip("set GIGACHAT_LIVE=1 to run live GigaChat streaming smoke")
	}
	key := os.Getenv("GIGACHAT_AUTH_KEY")
	if key == "" {
		t.Skip("GIGACHAT_AUTH_KEY is not set")
	}
	m, err := New(Config{AuthKey: key, Scope: os.Getenv("SCOPE")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	cases := []struct {
		name string
		req  gobellim.Request
	}{
		{
			name: "text",
			req: gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "Reply with one short word."}},
			},
		},
		{
			name: "function_call",
			req: gobellim.Request{
				Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "Call weather.get for city Moscow."}},
				Tools: []gobellim.ToolSpec{{
					Name:        "weather.get",
					Description: "get weather",
					Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
				}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			updates, err := collectUpdates(t, m.Stream(ctx, tc.req))
			if err != nil {
				t.Fatalf("live stream failed: %v", err)
			}
			if len(updates) == 0 {
				t.Fatal("live stream yielded no updates")
			}
			started := map[int]bool{}
			ended := map[int]bool{}
			for i, u := range updates {
				switch u.Kind {
				case gobellim.StreamToolCallStart:
					started[u.ToolCallIndex] = true
				case gobellim.StreamToolCallEnd:
					ended[u.ToolCallIndex] = true
				}
				if u.Kind == gobellim.StreamDone && i != len(updates)-1 {
					t.Fatalf("live stream kinds = %v: StreamDone is not last", streamKinds(updates))
				}
			}
			for idx := range started {
				if !ended[idx] {
					t.Fatalf("live stream kinds = %v: tool call %d has no end", streamKinds(updates), idx)
				}
			}
			done := updates[len(updates)-1]
			switch done.Kind {
			case gobellim.StreamDone:
			default:
				t.Fatalf("live stream kinds = %v: last update is not StreamDone", streamKinds(updates))
			}
			switch done.FinishReason {
			case gobellim.FinishStop, gobellim.FinishToolCalls, gobellim.FinishLength, gobellim.FinishOther:
			default:
				t.Fatalf("live stream FinishReason = %q", done.FinishReason)
			}
			t.Logf("kinds=%v finish_reason=%s", streamKinds(updates), done.FinishReason)
		})
	}
}

func TestStreamMalformedBodyStaysOutOfErrors(t *testing.T) {
	const secret = "secret-order-42"
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"` + secret + `"}}]` + "\n\n"))
	})
	_, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}))
	if err == nil {
		t.Fatal("want an error for a malformed chunk")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the provider body: %v", err)
	}
}

func TestStreamBoundsTotalResponse(t *testing.T) {
	line := []byte(`data: {"choices":[]}` + "\n\n")
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		for written := 0; written <= maxStreamBytes+len(line); written += len(line) {
			if _, err := w.Write(line); err != nil {
				return
			}
		}
	})
	updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}))
	if err == nil {
		t.Fatalf("want an error for an oversized stream, got updates %+v", updates)
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want an oversized stream error", err)
	}
	for _, u := range updates {
		if u.Kind == gobellim.StreamDone {
			t.Fatalf("stream yielded StreamDone despite error %v", err)
		}
	}
}

func TestStreamLengthFinishDoesNotUpgradeToolCall(t *testing.T) {
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w,
			`{"choices":[{"delta":{"function_call":{"name":"orders.read"}},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{"function_call":{"arguments":"{\"id\":\"A-1\"}"}},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{},"index":0,"finish_reason":"length"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3},"model":"GigaChat"}`,
			`[DONE]`,
		)
	})
	updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) == 0 {
		t.Fatal("no updates")
	}
	done := updates[len(updates)-1]
	if done.Kind != gobellim.StreamDone || done.FinishReason != gobellim.FinishLength {
		t.Fatalf("done = %+v, want FinishLength", done)
	}
}

func TestStreamFinishToolCallsWithoutCalls(t *testing.T) {
	m := newStreamModel(t, func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w,
			`{"choices":[{"delta":{"content":"hi"},"index":0}],"model":"GigaChat"}`,
			`{"choices":[{"delta":{},"index":0,"finish_reason":"function_call"}],"model":"GigaChat"}`,
			`[DONE]`,
		)
	})
	updates, err := collectUpdates(t, m.Stream(context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) == 0 {
		t.Fatal("no updates")
	}
	done := updates[len(updates)-1]
	if done.Kind != gobellim.StreamDone || done.FinishReason != gobellim.FinishOther {
		t.Fatalf("done = %+v, want FinishOther", done)
	}
}

func streamKinds(updates []gobellim.StreamUpdate) []gobellim.StreamUpdateKind {
	kinds := make([]gobellim.StreamUpdateKind, len(updates))
	for i, u := range updates {
		kinds[i] = u.Kind
	}
	return kinds
}

func TestStreamCanceledMidStream(t *testing.T) {
	m := newStreamModel(t, func(w http.ResponseWriter, r *http.Request, _ chatRequest) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"first"},"index":0}],"model":"GigaChat"}` + "\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan gobellim.StreamUpdate, 1)
	var (
		wg     sync.WaitGroup
		gotErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for update, err := range m.Stream(ctx, gobellim.Request{
			Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "hi"}},
		}) {
			if err != nil {
				gotErr = err
				return
			}
			first <- update
		}
	}()

	select {
	case update := <-first:
		if update.Kind != gobellim.StreamTextDelta || update.Text != "first" {
			t.Fatalf("first update = %+v", update)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first update")
	}
	cancel()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the canceled stream to finish")
	}
	if !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", gotErr)
	}
}
