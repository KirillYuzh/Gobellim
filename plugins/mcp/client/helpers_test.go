package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type rpcIn struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type serverResponse struct {
	status      int
	contentType string
	body        []byte
	header      http.Header
}

type requestLog struct {
	mu      sync.Mutex
	methods []string
	headers []http.Header
	bodies  []rpcIn
}

func (l *requestLog) add(r *http.Request, in rpcIn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.methods = append(l.methods, in.Method)
	l.headers = append(l.headers, r.Header.Clone())
	l.bodies = append(l.bodies, in)
}

func (l *requestLog) snapshot() (methods []string, headers []http.Header, bodies []rpcIn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.methods...),
		append([]http.Header(nil), l.headers...),
		append([]rpcIn(nil), l.bodies...)
}

func newRPCServer(t *testing.T, handle func(in rpcIn) serverResponse) (*httptest.Server, *requestLog) {
	t.Helper()
	log := &requestLog{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in rpcIn
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		log.add(r, in)
		resp := handle(in)
		for k, values := range resp.header {
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		if resp.contentType != "" {
			w.Header().Set("Content-Type", resp.contentType)
		}
		if resp.status != 0 {
			w.WriteHeader(resp.status)
		}
		if len(resp.body) > 0 {
			_, _ = w.Write(resp.body)
		}
	}))
	t.Cleanup(server.Close)
	return server, log
}

func jsonResponse(id json.RawMessage, result any) serverResponse {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"result":  result,
	})
	return serverResponse{status: http.StatusOK, contentType: "application/json", body: payload}
}

func jsonRPCError(id json.RawMessage, code int, message string) serverResponse {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"error": map[string]any{
			"code":    code,
			"message": message,
			"data":    "server data that must not leak",
		},
	})
	return serverResponse{status: http.StatusOK, contentType: "application/json", body: payload}
}

func acceptedResponse() serverResponse {
	return serverResponse{status: http.StatusAccepted}
}

func initializeResponse(in rpcIn) serverResponse {
	resp := jsonResponse(in.ID, map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"serverInfo":      map[string]any{"name": "fake", "version": "1"},
	})
	h := http.Header{}
	h.Set("Mcp-Session-Id", "sess-1")
	resp.header = h
	return resp
}

// standardServer answers the handshake and delegates other methods to next.
func standardServer(t *testing.T, next func(in rpcIn) serverResponse) (*httptest.Server, *requestLog) {
	t.Helper()
	return newRPCServer(t, func(in rpcIn) serverResponse {
		switch in.Method {
		case "initialize":
			return initializeResponse(in)
		case "notifications/initialized":
			return acceptedResponse()
		default:
			return next(in)
		}
	})
}

func newTestClient(t *testing.T, endpoint string, mutate func(*Config)) *Client {
	t.Helper()
	cfg := Config{
		Endpoint:          endpoint,
		AllowInsecureHTTP: true,
		Token:             "test-token",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
