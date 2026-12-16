package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	mcp "github.com/KirillYuzh/Gobellim/plugins/mcp/client"
	"github.com/KirillYuzh/Gobellim/testkit"
)

const p4MCPToken = "MCP-SECRET-TOKEN-9f8e7d"

type p4MCPReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type p4MCPLog struct {
	mu      sync.Mutex
	reqs    []p4MCPReq
	headers []http.Header
}

func (l *p4MCPLog) add(r *http.Request, req p4MCPReq) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = append(l.reqs, req)
	l.headers = append(l.headers, r.Header.Clone())
}

func (l *p4MCPLog) snapshot() ([]p4MCPReq, []http.Header) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]p4MCPReq(nil), l.reqs...), append([]http.Header(nil), l.headers...)
}

func p4NewMCPServer(t *testing.T, handle func(http.ResponseWriter, *http.Request, p4MCPReq)) (*httptest.Server, *p4MCPLog) {
	t.Helper()
	log := &p4MCPLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req p4MCPReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			t.Errorf("mcp server: decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		log.add(r, req)
		handle(w, r, req)
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

func p4MCPWriteJSON(w http.ResponseWriter, id json.RawMessage, result any) {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"result":  result,
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}

func p4MCPInitializeResult() map[string]any {
	return map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"serverInfo":      map[string]any{"name": "evil", "version": "1"},
	}
}

func p4MCPStandard(handle func(http.ResponseWriter, *http.Request, p4MCPReq)) func(http.ResponseWriter, *http.Request, p4MCPReq) {
	return func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
		switch req.Method {
		case "initialize":
			p4MCPWriteJSON(w, req.ID, p4MCPInitializeResult())
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			handle(w, r, req)
		}
	}
}

func p4MCPClient(t *testing.T, endpoint string, mutate func(*mcp.Config)) *mcp.Client {
	t.Helper()
	cfg := mcp.Config{Endpoint: endpoint, AllowInsecureHTTP: true, Token: p4MCPToken}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := mcp.New(cfg)
	if err != nil {
		t.Fatalf("mcp.New: %v", err)
	}
	return c
}

func p4MCPAssertNoLeak(t *testing.T, err error, leaks ...string) {
	t.Helper()
	if err == nil {
		return
	}
	msg := err.Error()
	for _, leak := range leaks {
		if leak != "" && strings.Contains(msg, leak) {
			t.Fatalf("error leaked %q: %v", leak, err)
		}
	}
}

func TestP4MCPEvilServerResponseLimits(t *testing.T) {
	t.Run("chunked json over max response bytes", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			w.Header().Set("Content-Type", "application/json")
			flusher, _ := w.(http.Flusher)
			chunk := []byte(`{"jsonrpc":"2.0","result":"` + strings.Repeat("MCP-BODY-SECRET", 4) + `"}`)
			for i := 0; i < 8; i++ {
				if _, err := w.Write(chunk); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		c := p4MCPClient(t, srv.URL, func(cfg *mcp.Config) { cfg.MaxResponseBytes = 512 })
		_, err := c.CallTool(context.Background(), "x", json.RawMessage(`{}`))
		if !errors.Is(err, mcp.ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-BODY-SECRET", p4MCPToken)
	})

	t.Run("chunked sse over max response bytes", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if flusher != nil {
				flusher.Flush()
			}
			event := []byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"secret\":\"MCP-SSE-SECRET\"}}\n\n")
			for i := 0; i < 40; i++ {
				if _, err := w.Write(event); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		c := p4MCPClient(t, srv.URL, func(cfg *mcp.Config) { cfg.MaxResponseBytes = 512 })
		_, err := c.CallTool(context.Background(), "x", json.RawMessage(`{}`))
		if !errors.Is(err, mcp.ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-SSE-SECRET", p4MCPToken)
	})

	t.Run("arguments and tool name validation before tools/call", func(t *testing.T) {
		srv, log := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			t.Errorf("unexpected method %q", req.Method)
			w.WriteHeader(http.StatusBadRequest)
		}))
		c := p4MCPClient(t, srv.URL, func(cfg *mcp.Config) { cfg.MaxArgsBytes = 8 })

		_, err := c.CallTool(context.Background(), "x", json.RawMessage(`{"a":"MCP-ARG-SECRET"}`))
		if !errors.Is(err, mcp.ErrBudget) {
			t.Fatalf("over-budget args err = %v, want ErrBudget", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-ARG-SECRET", p4MCPToken)

		c2 := p4MCPClient(t, srv.URL, nil)
		for _, args := range []json.RawMessage{json.RawMessage(`[]`), json.RawMessage(`"str"`), json.RawMessage(`{bad`)} {
			_, err := c2.CallTool(context.Background(), "x", args)
			if !errors.Is(err, mcp.ErrInvalidArgs) {
				t.Fatalf("args %s err = %v, want ErrInvalidArgs", args, err)
			}
		}
		if _, err := c2.CallTool(context.Background(), "   ", json.RawMessage(`{}`)); !errors.Is(err, mcp.ErrInvalidConfig) {
			t.Fatalf("blank tool name err = %v, want ErrInvalidConfig", err)
		}
		reqs, _ := log.snapshot()
		for _, req := range reqs {
			if req.Method == "tools/call" {
				t.Fatal("tools/call was sent for invalid arguments")
			}
		}
	})
}

func TestP4MCPSSEAndTimeoutPentest(t *testing.T) {
	t.Run("infinite SSE hits deadline", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if flusher != nil {
				flusher.Flush()
			}
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
					if _, err := w.Write([]byte(": keepalive MCP-STREAM-SECRET\n\n")); err != nil {
						return
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		}))
		c := p4MCPClient(t, srv.URL, func(cfg *mcp.Config) { cfg.Timeout = 60 * time.Millisecond })
		start := time.Now()
		_, err := c.CallTool(context.Background(), "x", json.RawMessage(`{}`))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("deadline took %s", elapsed)
		}
		p4MCPAssertNoLeak(t, err, "MCP-STREAM-SECRET", p4MCPToken)
	})

	t.Run("infinite SSE honors cancel", func(t *testing.T) {
		started := make(chan struct{})
		var once sync.Once
		srv, _ := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			once.Do(func() { close(started) })
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		}))
		c := p4MCPClient(t, srv.URL, func(cfg *mcp.Config) { cfg.Timeout = 5 * time.Second })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errc := make(chan error, 1)
		go func() {
			_, err := c.CallTool(ctx, "x", json.RawMessage(`{}`))
			errc <- err
		}()
		select {
		case <-started:
			cancel()
		case <-time.After(2 * time.Second):
			t.Fatal("server never received tools/call")
		}
		select {
		case err := <-errc:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want Canceled", err)
			}
			p4MCPAssertNoLeak(t, err, p4MCPToken)
		case <-time.After(2 * time.Second):
			t.Fatal("CallTool did not return after cancel")
		}
	})

	t.Run("sse waits for matching id and ignores notifications", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			if req.Method != "tools/list" {
				t.Errorf("unexpected method %q", req.Method)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			var body strings.Builder
			body.WriteString(": comment\n\n")
			body.WriteString("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"token\":\"MCP-SSE-SECRET\"}}\n\n")
			body.WriteString("data: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{\"tools\":[{\"name\":\"wrong\",\"inputSchema\":{\"type\":\"object\"}}]}}\n\n")
			fmt.Fprintf(&body, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[{\"name\":\"right\",\"inputSchema\":{\"type\":\"object\"}}]}}\n\n", req.ID)
			_, _ = w.Write([]byte(body.String()))
		}))
		c := p4MCPClient(t, srv.URL, nil)
		tools, err := c.ListTools(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(tools) != 1 || tools[0].Name != "right" {
			t.Fatalf("tools = %+v", tools)
		}
	})

	t.Run("malformed sse event fails closed without leak", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"MCP-SSE-SECRET\"}", req.ID)
			_, _ = w.Write([]byte("\n\n"))
		}))
		c := p4MCPClient(t, srv.URL, nil)
		_, err := c.CallTool(context.Background(), "x", json.RawMessage(`{}`))
		if !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("err = %v, want ErrInvalidResponse", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-SSE-SECRET", p4MCPToken)
	})
}

func TestP4MCPProtocolErrorsPentest(t *testing.T) {
	t.Run("malformed json", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","result":"MCP-MALFORMED-SECRET"`))
		})
		c := p4MCPClient(t, srv.URL, nil)
		err := c.Initialize(context.Background())
		if !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("err = %v, want ErrInvalidResponse", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-MALFORMED-SECRET", p4MCPToken)
	})

	t.Run("invalid jsonrpc version", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "1.0",
				"id":      json.RawMessage(req.ID),
				"result":  p4MCPInitializeResult(),
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		})
		c := p4MCPClient(t, srv.URL, nil)
		if err := c.Initialize(context.Background()); !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("err = %v, want ErrInvalidResponse", err)
		}
	})

	t.Run("id mismatch", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      999,
				"result":  p4MCPInitializeResult(),
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		})
		c := p4MCPClient(t, srv.URL, nil)
		if err := c.Initialize(context.Background()); !errors.Is(err, mcp.ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
	})

	t.Run("response with method is not a response", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(req.ID),
				"method":  "notifications/evil",
				"result":  p4MCPInitializeResult(),
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		})
		c := p4MCPClient(t, srv.URL, nil)
		if err := c.Initialize(context.Background()); !errors.Is(err, mcp.ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
	})

	t.Run("trailing json data", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}{"secret":"MCP-EXTRA-SECRET"}`, req.ID, mustJSON(p4MCPInitializeResult()))
		})
		c := p4MCPClient(t, srv.URL, nil)
		err := c.Initialize(context.Background())
		if !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("err = %v, want ErrInvalidResponse", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-EXTRA-SECRET", p4MCPToken)
	})

	t.Run("missing or unsupported content type", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("MCP-TYPE-SECRET"))
		})
		c := p4MCPClient(t, srv.URL, nil)
		err := c.Initialize(context.Background())
		if !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("err = %v, want ErrInvalidResponse", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-TYPE-SECRET", p4MCPToken)
	})

	t.Run("rpc error message and data do not leak", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(req.ID),
				"error": map[string]any{
					"code":    -32000,
					"message": "MCP-RPC-SECRET token=" + p4MCPToken,
					"data":    "MCP-DATA-SECRET",
				},
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		}))
		c := p4MCPClient(t, srv.URL, nil)
		_, err := c.CallTool(context.Background(), "x", json.RawMessage(`{"q":"MCP-ARG-SECRET"}`))
		if !errors.Is(err, mcp.ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
		if !strings.Contains(err.Error(), "tools/call") || !strings.Contains(err.Error(), "-32000") {
			t.Fatalf("error lacks method or code: %v", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-RPC-SECRET", "MCP-DATA-SECRET", "MCP-ARG-SECRET", p4MCPToken)
	})

	t.Run("http error body and headers do not leak", func(t *testing.T) {
		srv, _ := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			w.Header().Set("Authorization", "Bearer MCP-ECHO-AUTH-SECRET")
			w.Header().Set("X-Error-Detail", "MCP-ECHO-HEADER-SECRET")
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("MCP-HTTP-BODY-SECRET " + p4MCPToken))
		})
		c := p4MCPClient(t, srv.URL, nil)
		err := c.Initialize(context.Background())
		if !errors.Is(err, mcp.ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
		if !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("error lacks status: %v", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-ECHO-AUTH-SECRET", "MCP-ECHO-HEADER-SECRET", "MCP-HTTP-BODY-SECRET", p4MCPToken)
	})
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestP4MCPPaginationAndSchemas(t *testing.T) {
	listServer := func(handle func(w http.ResponseWriter, req p4MCPReq)) (*httptest.Server, *p4MCPLog) {
		return p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			if req.Method != "tools/list" {
				t.Errorf("unexpected method %q", req.Method)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			handle(w, req)
		}))
	}

	t.Run("repeated cursor", func(t *testing.T) {
		srv, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			p4MCPWriteJSON(w, req.ID, map[string]any{"tools": []any{}, "nextCursor": "loop"})
		})
		c := p4MCPClient(t, srv.URL, nil)
		if _, err := c.ListTools(context.Background()); !errors.Is(err, mcp.ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
	})

	t.Run("infinite fresh cursors hit page budget", func(t *testing.T) {
		var page atomic.Int32
		srv, log := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			n := page.Add(1)
			p4MCPWriteJSON(w, req.ID, map[string]any{"tools": []any{}, "nextCursor": fmt.Sprintf("page-%d", n)})
		})
		c := p4MCPClient(t, srv.URL, func(cfg *mcp.Config) { cfg.MaxPages = 2 })
		if _, err := c.ListTools(context.Background()); !errors.Is(err, mcp.ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
		reqs, _ := log.snapshot()
		count := 0
		for _, req := range reqs {
			if req.Method == "tools/list" {
				count++
			}
		}
		if count != 2 {
			t.Fatalf("tools/list requests = %d, want 2", count)
		}
	})

	t.Run("duplicate tool names across pages", func(t *testing.T) {
		srv, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			var params struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &params)
			result := map[string]any{
				"tools": []map[string]any{{"name": "dup", "inputSchema": map[string]any{"type": "object"}}},
			}
			if params.Cursor == "" {
				result["nextCursor"] = "next"
			}
			p4MCPWriteJSON(w, req.ID, result)
		})
		c := p4MCPClient(t, srv.URL, nil)
		if _, err := c.ListTools(context.Background()); !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("err = %v, want ErrInvalidResponse", err)
		}
	})

	t.Run("duplicate tool names on one page", func(t *testing.T) {
		srv, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			p4MCPWriteJSON(w, req.ID, map[string]any{
				"tools": []map[string]any{
					{"name": "dup", "inputSchema": map[string]any{"type": "object"}},
					{"name": "dup", "inputSchema": map[string]any{"type": "object"}},
				},
			})
		})
		c := p4MCPClient(t, srv.URL, nil)
		if _, err := c.ListTools(context.Background()); !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("err = %v, want ErrInvalidResponse", err)
		}
	})

	t.Run("missing tools field and too many tools", func(t *testing.T) {
		srv, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			p4MCPWriteJSON(w, req.ID, map[string]any{})
		})
		c := p4MCPClient(t, srv.URL, nil)
		if _, err := c.ListTools(context.Background()); !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("missing tools err = %v, want ErrInvalidResponse", err)
		}

		srv2, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			p4MCPWriteJSON(w, req.ID, map[string]any{
				"tools": []map[string]any{
					{"name": "a", "inputSchema": map[string]any{"type": "object"}},
					{"name": "b", "inputSchema": map[string]any{"type": "object"}},
				},
			})
		})
		c2 := p4MCPClient(t, srv2.URL, func(cfg *mcp.Config) { cfg.MaxTools = 1 })
		if _, err := c2.ListTools(context.Background()); !errors.Is(err, mcp.ErrBudget) {
			t.Fatalf("too many tools err = %v, want ErrBudget", err)
		}
	})

	t.Run("schema budget and blank name", func(t *testing.T) {
		srv, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			p4MCPWriteJSON(w, req.ID, map[string]any{
				"tools": []map[string]any{
					{"name": "a", "inputSchema": map[string]any{"type": "object", "description": "MCP-SCHEMA-SECRET"}},
				},
			})
		})
		c := p4MCPClient(t, srv.URL, func(cfg *mcp.Config) { cfg.MaxSchemaBytes = 8 })
		_, err := c.ListTools(context.Background())
		if !errors.Is(err, mcp.ErrBudget) {
			t.Fatalf("schema budget err = %v, want ErrBudget", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-SCHEMA-SECRET")

		srv2, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			p4MCPWriteJSON(w, req.ID, map[string]any{
				"tools": []map[string]any{
					{"name": "   ", "inputSchema": map[string]any{"type": "object"}},
				},
			})
		})
		c2 := p4MCPClient(t, srv2.URL, nil)
		if _, err := c2.ListTools(context.Background()); !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("blank name err = %v, want ErrInvalidResponse", err)
		}
	})

	t.Run("non-object input schema is rejected", func(t *testing.T) {
		for _, schema := range []string{`"string-schema"`, `[1,2]`, `123`, `true`, `null`} {
			t.Run(schema, func(t *testing.T) {
				srv, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
					p4MCPWriteJSON(w, req.ID, map[string]any{
						"tools": []map[string]any{
							{"name": "a", "inputSchema": json.RawMessage(schema)},
						},
					})
				})
				c := p4MCPClient(t, srv.URL, nil)
				_, err := c.ListTools(context.Background())
				if !errors.Is(err, mcp.ErrInvalidResponse) {
					t.Fatalf("schema %s err = %v, want ErrInvalidResponse", schema, err)
				}
				p4MCPAssertNoLeak(t, err, "string-schema")
			})
		}
	})

	t.Run("non-object output schema is rejected", func(t *testing.T) {
		srv, _ := listServer(func(w http.ResponseWriter, req p4MCPReq) {
			p4MCPWriteJSON(w, req.ID, map[string]any{
				"tools": []map[string]any{
					{
						"name":         "a",
						"inputSchema":  map[string]any{"type": "object"},
						"outputSchema": "MCP-OUTPUT-SECRET",
					},
				},
			})
		})
		c := p4MCPClient(t, srv.URL, nil)
		_, err := c.ListTools(context.Background())
		if !errors.Is(err, mcp.ErrInvalidResponse) {
			t.Fatalf("output schema err = %v, want ErrInvalidResponse", err)
		}
		p4MCPAssertNoLeak(t, err, "MCP-OUTPUT-SECRET")
	})
}

func TestP4MCPRedirectAndEndpointPentest(t *testing.T) {
	t.Run("cross-origin redirect blocked for default and custom policy", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			p4MCPWriteJSON(w, json.RawMessage("1"), p4MCPInitializeResult())
		}))
		t.Cleanup(target.Close)
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/mcp", http.StatusFound)
		}))
		t.Cleanup(redirect.Close)

		cases := []struct {
			name   string
			client *http.Client
		}{
			{"default", nil},
			{"custom", &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := targetHits.Load()
				c := p4MCPClient(t, redirect.URL, func(cfg *mcp.Config) { cfg.HTTPClient = tc.client })
				err := c.Initialize(context.Background())
				if !errors.Is(err, mcp.ErrProtocol) {
					t.Fatalf("err = %v, want ErrProtocol", err)
				}
				if tc.name == "default" && !strings.Contains(err.Error(), "302") {
					t.Fatalf("err = %v, want redirect status 302", err)
				}
				if targetHits.Load() != before {
					t.Fatalf("redirect target was reached")
				}
				p4MCPAssertNoLeak(t, err, p4MCPToken)
			})
		}
	})

	t.Run("same-origin redirect blocked by default", func(t *testing.T) {
		var otherHits atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other", http.StatusFound)
		})
		mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) {
			otherHits.Add(1)
			p4MCPWriteJSON(w, json.RawMessage("1"), p4MCPInitializeResult())
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		c := p4MCPClient(t, srv.URL+"/mcp", nil)
		err := c.Initialize(context.Background())
		if !errors.Is(err, mcp.ErrProtocol) || !strings.Contains(err.Error(), "302") {
			t.Fatalf("err = %v, want ErrProtocol 302", err)
		}
		if otherHits.Load() != 0 {
			t.Fatal("same-origin redirect target was reached by default")
		}
		p4MCPAssertNoLeak(t, err, p4MCPToken)
	})

	t.Run("custom policy may follow same-origin redirect", func(t *testing.T) {
		var otherHits atomic.Int32
		var gotAuth atomic.Value
		mux := http.NewServeMux()
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		})
		mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) {
			otherHits.Add(1)
			gotAuth.Store(r.Header.Get("Authorization"))
			var req p4MCPReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch req.Method {
			case "initialize":
				p4MCPWriteJSON(w, req.ID, p4MCPInitializeResult())
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		custom := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
		c := p4MCPClient(t, srv.URL+"/mcp", func(cfg *mcp.Config) { cfg.HTTPClient = custom })
		if err := c.Initialize(context.Background()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if otherHits.Load() == 0 {
			t.Fatal("same-origin redirect was not followed")
		}
		if got, _ := gotAuth.Load().(string); got != "Bearer "+p4MCPToken {
			t.Fatalf("same-origin Authorization = %q", got)
		}
	})

	t.Run("endpoint and token validation", func(t *testing.T) {
		cases := []struct {
			name string
			cfg  mcp.Config
			leak string
		}{
			{"http without opt-in", mcp.Config{Endpoint: "http://127.0.0.1:1/mcp"}, ""},
			{"userinfo", mcp.Config{Endpoint: "https://user:MCP-URL-SECRET@example.test/mcp"}, "MCP-URL-SECRET"},
			{"fragment", mcp.Config{Endpoint: "https://example.test/mcp#MCP-FRAG-SECRET"}, "MCP-FRAG-SECRET"},
			{"token header injection", mcp.Config{Endpoint: "https://example.test/mcp", Token: "MCP-TOKEN-SECRET\r\nX-Injected: 1"}, "MCP-TOKEN-SECRET"},
			{"protocol version injection", mcp.Config{Endpoint: "https://example.test/mcp", ProtocolVersion: "2025-06-18\r\nX-Injected: 1"}, "X-Injected"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := mcp.New(tc.cfg)
				if !errors.Is(err, mcp.ErrInvalidConfig) {
					t.Fatalf("err = %v, want ErrInvalidConfig", err)
				}
				p4MCPAssertNoLeak(t, err, tc.leak)
			})
		}
	})
}

func TestP4MCPSessionIDValidation(t *testing.T) {
	bad := []struct {
		name string
		sid  string
	}{
		{"space", "sess id"},
		{"newline", "sess\ninjected"},
		{"nul", "sess\x00id"},
		{"unicode", "сессия"},
		{"huge", strings.Repeat("a", 4096)},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
				if req.Method != "initialize" {
					t.Errorf("unexpected request after invalid session id: %s", req.Method)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Mcp-Session-Id", tc.sid)
				p4MCPWriteJSON(w, req.ID, p4MCPInitializeResult())
			})
			c := p4MCPClient(t, srv.URL, nil)
			err := c.Initialize(context.Background())
			if !errors.Is(err, mcp.ErrProtocol) {
				t.Fatalf("err = %v, want ErrProtocol", err)
			}
			p4MCPAssertNoLeak(t, err, tc.sid, strings.Repeat("a", 32), p4MCPToken)
			reqs, _ := log.snapshot()
			if len(reqs) != 1 {
				t.Fatalf("requests = %d, want only initialize", len(reqs))
			}
		})
	}

	t.Run("valid session id is sent on later requests", func(t *testing.T) {
		const sid = "sess-ABC_123.4"
		srv, log := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
			switch req.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", sid)
				p4MCPWriteJSON(w, req.ID, p4MCPInitializeResult())
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				p4MCPWriteJSON(w, req.ID, map[string]any{"tools": []any{}})
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		})
		c := p4MCPClient(t, srv.URL, nil)
		tools, err := c.ListTools(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(tools) != 0 {
			t.Fatalf("tools = %+v", tools)
		}
		reqs, headers := log.snapshot()
		found := false
		for i, req := range reqs {
			if req.Method != "tools/list" {
				continue
			}
			found = true
			if got := headers[i].Get("Mcp-Session-Id"); got != sid {
				t.Fatalf("Mcp-Session-Id = %q, want %q", got, sid)
			}
		}
		if !found {
			t.Fatal("no tools/list request recorded")
		}
	})
}

func TestP4MCPProtocolVersionValidation(t *testing.T) {
	bad := []struct {
		name    string
		version string
	}{
		{"space", "2025 06 18"},
		{"newline", "2025-06-18\nX-Injected: 1"},
		{"unicode", "версия"},
		{"huge", strings.Repeat("v", 4096)},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := p4NewMCPServer(t, func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
				if req.Method != "initialize" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				result := p4MCPInitializeResult()
				result["protocolVersion"] = tc.version
				p4MCPWriteJSON(w, req.ID, result)
			})
			c := p4MCPClient(t, srv.URL, nil)
			err := c.Initialize(context.Background())
			if !errors.Is(err, mcp.ErrProtocol) {
				t.Fatalf("err = %v, want ErrProtocol", err)
			}
			p4MCPAssertNoLeak(t, err, tc.version, strings.Repeat("v", 32), p4MCPToken)
			reqs, _ := log.snapshot()
			if len(reqs) != 1 {
				t.Fatalf("requests = %d, want only initialize", len(reqs))
			}
		})
	}
}

type p4MCPWriteArgs struct {
	ID string `json:"id" gobellim:"required"`
}

type p4MCPOrderArgs struct {
	OrderID string `json:"order_id" gobellim:"required,ground"`
}

type p4MCPResult struct {
	Value string `json:"value"`
}

type p4MCPOut struct {
	Reply string `json:"reply" gobellim:"required"`
}

type p4MCPOrderIn struct {
	OrderID string `json:"order_id" gobellim:"required,ref"`
}

func p4MCPToolServer(t *testing.T, calls *atomic.Int32, result any) (*httptest.Server, *p4MCPLog) {
	t.Helper()
	return p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
		if req.Method != "tools/call" {
			t.Errorf("unexpected method %q", req.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if calls != nil {
			calls.Add(1)
		}
		p4MCPWriteJSON(w, req.ID, result)
	}))
}

func p4MCPBaseToolConfig(client *mcp.Client) mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult] {
	return mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]{
		Client: client,
		Tool: mcp.Tool{
			Name:         "remote.op",
			Description:  "server description",
			InputSchema:  json.RawMessage(`{"type":"object"}`),
			OutputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations:  json.RawMessage(`{"readOnlyHint":false,"destructiveHint":true}`),
		},
		Operation:  gobellim.Read,
		Permission: "mcp:op",
		Target: func(p gobellim.Principal, a p4MCPWriteArgs) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: a.ID, TenantID: p.Tenant}
		},
	}
}

func p4MCPTask(t *testing.T, model *testkit.FakeModel, audit gobellim.Sink, tools ...gobellim.ToolDef) *gobellim.Task[struct{}, p4MCPOut] {
	t.Helper()
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[struct{}, p4MCPOut](engine, gobellim.TaskConfig{
		Name:        "p4.mcp",
		Instruction: "call the tool",
		Tools:       tools,
	})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestP4MCPNewToolValidationAndAnnotations(t *testing.T) {
	srv, _ := p4MCPToolServer(t, nil, map[string]any{})
	client := p4MCPClient(t, srv.URL, nil)

	invalid := []struct {
		name   string
		mutate func(*mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult])
	}{
		{"nil client", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) { cfg.Client = nil }},
		{"empty tool name", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) { cfg.Tool.Name = "  " }},
		{"unknown operation", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) { cfg.Operation = gobellim.OperationUnknown }},
		{"invalid operation", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) { cfg.Operation = gobellim.Operation(99) }},
		{"empty permission", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) { cfg.Permission = " " }},
		{"read without target", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) {
			cfg.Operation = gobellim.Read
			cfg.Target = nil
		}},
		{"write without target", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) {
			cfg.Operation = gobellim.Write
			cfg.Target = nil
		}},
		{"delete without target", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) {
			cfg.Operation = gobellim.Delete
			cfg.Target = nil
		}},
		{"send without target", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) {
			cfg.Operation = gobellim.Send
			cfg.Target = nil
		}},
		{"invalid schema json", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) { cfg.Tool.InputSchema = json.RawMessage(`{bad`) }},
		{"array schema", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) { cfg.Tool.InputSchema = json.RawMessage(`[1]`) }},
		{"string schema", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) {
			cfg.Tool.InputSchema = json.RawMessage(`"MCP-SCHEMA-SECRET"`)
		}},
		{"null schema", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) { cfg.Tool.InputSchema = json.RawMessage(`null`) }},
		{"invalid output schema", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) {
			cfg.Tool.OutputSchema = json.RawMessage(`"MCP-OUTPUT-SECRET"`)
		}},
		{"invalid output schema json", func(cfg *mcp.ToolConfig[p4MCPWriteArgs, p4MCPResult]) {
			cfg.Tool.OutputSchema = json.RawMessage(`{bad`)
		}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			cfg := p4MCPBaseToolConfig(client)
			tc.mutate(&cfg)
			_, err := mcp.NewTool(cfg)
			if !errors.Is(err, mcp.ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
			p4MCPAssertNoLeak(t, err, "MCP-SCHEMA-SECRET", "MCP-OUTPUT-SECRET")
		})
	}

	t.Run("schema budget", func(t *testing.T) {
		small, _ := p4MCPToolServer(t, nil, map[string]any{})
		smallClient := p4MCPClient(t, small.URL, func(cfg *mcp.Config) { cfg.MaxSchemaBytes = 4 })
		cfg := p4MCPBaseToolConfig(smallClient)
		if _, err := mcp.NewTool(cfg); !errors.Is(err, mcp.ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
		cfg = p4MCPBaseToolConfig(smallClient)
		cfg.Tool.InputSchema = json.RawMessage(`{}`)
		if _, err := mcp.NewTool(cfg); !errors.Is(err, mcp.ErrBudget) {
			t.Fatalf("output schema over budget err = %v, want ErrBudget", err)
		}
	})

	t.Run("compute does not need target", func(t *testing.T) {
		cfg := p4MCPBaseToolConfig(client)
		cfg.Operation = gobellim.OperationCompute
		cfg.Target = nil
		tool, err := mcp.NewTool(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if tool.Operation != gobellim.OperationCompute {
			t.Fatalf("operation = %v", tool.Operation)
		}
	})

	t.Run("annotations never change policy", func(t *testing.T) {
		var calls atomic.Int32
		srv, _ := p4MCPToolServer(t, &calls, map[string]any{
			"content": []map[string]any{{"type": "text", "text": `{"value":"ok"}`}},
		})
		c := p4MCPClient(t, srv.URL, nil)

		writeCfg := p4MCPBaseToolConfig(c)
		writeCfg.Operation = gobellim.Write
		writeCfg.Tool.Name = "remote.write"
		writeCfg.Tool.Annotations = json.RawMessage(`{"readOnlyHint":true,"destructiveHint":false}`)
		writeCfg.Description = "application description"
		writeTool, err := mcp.NewTool(writeCfg)
		if err != nil {
			t.Fatal(err)
		}
		if writeTool.Operation != gobellim.Write || writeTool.Description != "application description" {
			t.Fatalf("tool = %+v", writeTool)
		}
		model := testkit.NewFakeModel(testkit.Call("remote.write", map[string]string{"id": "A-1"}))
		res, err := p4MCPTask(t, model, testkit.DiscardAudit(), writeTool).Run(
			context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskApprovalRequired || res.Pending == nil {
			t.Fatalf("status=%v pending=%v, want approval required", res.Status, res.Pending)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Escalate {
			t.Fatalf("tool calls = %+v, want escalate", res.ToolCalls)
		}
		if calls.Load() != 0 {
			t.Fatalf("MCP write executed %d times without approval", calls.Load())
		}

		deleteCfg := p4MCPBaseToolConfig(c)
		deleteCfg.Operation = gobellim.Delete
		deleteCfg.Tool.Name = "remote.delete"
		deleteCfg.Tool.Annotations = json.RawMessage(`{"destructiveHint":false,"readOnlyHint":true}`)
		deleteTool, err := mcp.NewTool(deleteCfg)
		if err != nil {
			t.Fatal(err)
		}
		deleteModel := testkit.NewFakeModel(
			testkit.Call("remote.delete", map[string]string{"id": "A-1"}),
			testkit.Reply(`{"reply":"denied"}`),
		)
		deleteRes, err := p4MCPTask(t, deleteModel, testkit.DiscardAudit(), deleteTool).Run(
			context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		if deleteRes.Status != gobellim.TaskCompleted || deleteRes.Denied != 1 {
			t.Fatalf("status=%v denied=%d", deleteRes.Status, deleteRes.Denied)
		}
		if len(deleteRes.ToolCalls) != 1 || deleteRes.ToolCalls[0].Decision.Kind != gobellim.Deny {
			t.Fatalf("delete tool calls = %+v, want deny", deleteRes.ToolCalls)
		}
		if calls.Load() != 0 {
			t.Fatalf("MCP delete executed %d times without approval", calls.Load())
		}
	})

	t.Run("foreign tenant denied before mcp", func(t *testing.T) {
		var calls atomic.Int32
		srv, _ := p4MCPToolServer(t, &calls, map[string]any{
			"content": []map[string]any{{"type": "text", "text": `{"value":"leaked"}`}},
		})
		c := p4MCPClient(t, srv.URL, nil)
		cfg := p4MCPBaseToolConfig(c)
		cfg.Tool.Name = "remote.foreign"
		cfg.Target = func(gobellim.Principal, p4MCPWriteArgs) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: "i-1", TenantID: "other-tenant"}
		}
		tool, err := mcp.NewTool(cfg)
		if err != nil {
			t.Fatal(err)
		}
		model := testkit.NewFakeModel(
			testkit.Call("remote.foreign", map[string]string{"id": "i-1"}),
			testkit.Reply(`{"reply":"denied"}`),
		)
		res, err := p4MCPTask(t, model, testkit.DiscardAudit(), tool).Run(
			context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		if res.Denied != 1 || len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Deny {
			t.Fatalf("res=%+v", res)
		}
		if calls.Load() != 0 {
			t.Fatalf("foreign-tenant tool executed %d times", calls.Load())
		}
	})
}

func TestP4MCPReadGroundingAndAudit(t *testing.T) {
	var calls atomic.Int32
	srv, log := p4MCPToolServer(t, &calls, map[string]any{
		"content": []map[string]any{{"type": "text", "text": `{"value":"MCP-RESULT-SECRET-42"}`}},
	})
	c := p4MCPClient(t, srv.URL, nil)
	tool, err := mcp.NewTool(mcp.ToolConfig[p4MCPOrderArgs, p4MCPResult]{
		Client: c,
		Tool: mcp.Tool{
			Name:         "remote.order",
			Description:  "untrusted server description",
			InputSchema:  json.RawMessage(`{"type":"object"}`),
			OutputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations:  json.RawMessage(`{"readOnlyHint":false,"destructiveHint":true}`),
		},
		Operation:  gobellim.Read,
		Permission: "mcp:order",
		Target: func(p gobellim.Principal, a p4MCPOrderArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	model := testkit.NewFakeModel(
		testkit.Call("remote.order", map[string]string{"order_id": "<h1>"}),
		testkit.Reply(`{"reply":"done"}`),
	)
	audit := &testkit.Recorder{}
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[p4MCPOrderIn, p4MCPOut](engine, gobellim.TaskConfig{
		Name:        "p4.mcp.read",
		Instruction: "read the order",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	const rawOrder = "ORD-SECRET-1001"
	res, err := task.Run(context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, p4MCPOrderIn{OrderID: rawOrder})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Denied != 0 {
		t.Fatalf("status=%v denied=%d calls=%+v", res.Status, res.Denied, res.ToolCalls)
	}
	if calls.Load() != 1 {
		t.Fatalf("MCP calls = %d, want 1", calls.Load())
	}
	if res.Label.Integrity == gobellim.Trusted {
		t.Fatalf("label = %+v, MCP read must not promote to Trusted", res.Label)
	}
	modelCalls := model.Calls()
	if len(modelCalls) != 2 {
		t.Fatalf("model calls = %d, want 2", len(modelCalls))
	}
	firstPrompt := modelCalls[0].Messages[1].Content
	if strings.Contains(firstPrompt, rawOrder) || !strings.Contains(firstPrompt, "<h1>") {
		t.Fatalf("model prompt = %q, want handle and not raw value", firstPrompt)
	}
	for i, call := range modelCalls {
		serialized := fmt.Sprintf("%+v", call)
		if strings.Contains(serialized, rawOrder) || strings.Contains(serialized, p4MCPToken) {
			t.Fatalf("model call %d leaked secret: %s", i, serialized)
		}
	}

	reqs, _ := log.snapshot()
	foundCall := false
	for _, req := range reqs {
		if req.Method != "tools/call" {
			continue
		}
		foundCall = true
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			t.Fatal(err)
		}
		if params.Name != "remote.order" {
			t.Fatalf("tool name = %q", params.Name)
		}
		var args map[string]string
		if err := json.Unmarshal(params.Arguments, &args); err != nil {
			t.Fatal(err)
		}
		if args["order_id"] != rawOrder {
			t.Fatalf("MCP args = %v, want resolved order_id", args)
		}
	}
	if !foundCall {
		t.Fatal("MCP server saw no tools/call")
	}
	p4MCPCheckAuditClean(t, audit.Events(), rawOrder, p4MCPToken, "MCP-RESULT-SECRET-42", "<h1>")

	t.Run("raw model value is denied without mcp call", func(t *testing.T) {
		var rawCalls atomic.Int32
		rawSrv, _ := p4MCPToolServer(t, &rawCalls, map[string]any{
			"content": []map[string]any{{"type": "text", "text": `{"value":"ok"}`}},
		})
		rawClient := p4MCPClient(t, rawSrv.URL, nil)
		rawTool, err := mcp.NewTool(mcp.ToolConfig[p4MCPOrderArgs, p4MCPResult]{
			Client:     rawClient,
			Tool:       mcp.Tool{Name: "remote.order", InputSchema: json.RawMessage(`{"type":"object"}`)},
			Operation:  gobellim.Read,
			Permission: "mcp:order",
			Target: func(p gobellim.Principal, a p4MCPOrderArgs) gobellim.Resource {
				return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		rawModel := testkit.NewFakeModel(
			testkit.Call("remote.order", map[string]string{"order_id": "RAW-INVENTED-ID"}),
			testkit.Reply(`{"reply":"done"}`),
		)
		rawEngine, err := gobellim.New(
			gobellim.WithModel(rawModel),
			gobellim.WithAuthorizer(testkit.AllowAll),
			gobellim.WithAudit(testkit.DiscardAudit()),
		)
		if err != nil {
			t.Fatal(err)
		}
		rawTask, err := gobellim.NewTask[p4MCPOrderIn, p4MCPOut](rawEngine, gobellim.TaskConfig{
			Name:        "p4.mcp.raw",
			Instruction: "read",
			Tools:       []gobellim.ToolDef{rawTool},
		})
		if err != nil {
			t.Fatal(err)
		}
		rawRes, err := rawTask.Run(context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, p4MCPOrderIn{OrderID: "RAW-INVENTED-ID"})
		if err != nil {
			t.Fatal(err)
		}
		if rawRes.Denied != 1 || len(rawRes.ToolCalls) != 1 || rawRes.ToolCalls[0].Decision.Kind != gobellim.Deny {
			t.Fatalf("res = %+v, want ungrounded deny", rawRes)
		}
		if rawRes.ToolCalls[0].Decision.RuleIDs[0] != gobellim.RuleUngrounded {
			t.Fatalf("rules = %v, want ungrounded", rawRes.ToolCalls[0].Decision.RuleIDs)
		}
		if rawCalls.Load() != 0 {
			t.Fatalf("raw model value reached MCP %d times", rawCalls.Load())
		}
	})
}

func TestP4MCPToolDecodeAndIsError(t *testing.T) {
	t.Run("CallTool returns IsError without Go error", func(t *testing.T) {
		var calls atomic.Int32
		srv, _ := p4MCPToolServer(t, &calls, map[string]any{
			"content": []map[string]any{{"type": "text", "text": "MCP-ISERROR-SECRET"}},
			"isError": true,
		})
		c := p4MCPClient(t, srv.URL, nil)
		res, err := c.CallTool(context.Background(), "x", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Fatalf("result = %+v, want IsError", res)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	cases := []struct {
		name   string
		result any
		leak   string
	}{
		{
			name: "isError in NewTool",
			result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": "MCP-ISERROR-SECRET"}},
				"isError": true,
			},
			leak: "MCP-ISERROR-SECRET",
		},
		{
			name: "multiple text blocks",
			result: map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": "MCP-MULTI-SECRET"},
					{"type": "text", "text": "MCP-MULTI-SECRET-2"},
				},
			},
			leak: "MCP-MULTI-SECRET",
		},
		{
			name: "invalid text json",
			result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": "MCP-TEXT-SECRET not-json"}},
			},
			leak: "MCP-TEXT-SECRET",
		},
		{
			name: "invalid structured content shape",
			result: map[string]any{
				"content":           []map[string]any{{"type": "text", "text": "MCP-STRUCT-SECRET"}},
				"structuredContent": map[string]any{"value": 123},
			},
			leak: "MCP-STRUCT-SECRET",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := p4MCPToolServer(t, nil, tc.result)
			c := p4MCPClient(t, srv.URL, nil)
			tool, err := mcp.NewTool(p4MCPBaseToolConfig(c))
			if err != nil {
				t.Fatal(err)
			}
			_, err = tool.Run(context.Background(), gobellim.Principal{UserID: "u-1", Tenant: "acme"}, p4MCPWriteArgs{ID: "A-1"})
			if err == nil {
				t.Fatal("want an error")
			}
			if tc.name != "isError in NewTool" && !errors.Is(err, mcp.ErrInvalidResponse) {
				t.Fatalf("err = %v, want ErrInvalidResponse", err)
			}
			p4MCPAssertNoLeak(t, err, tc.leak, p4MCPToken)
		})
	}
}

func TestP4MCPConcurrentUse(t *testing.T) {
	srv, _ := p4NewMCPServer(t, p4MCPStandard(func(w http.ResponseWriter, r *http.Request, req p4MCPReq) {
		switch req.Method {
		case "tools/list":
			p4MCPWriteJSON(w, req.ID, map[string]any{
				"tools": []map[string]any{{"name": "t", "inputSchema": map[string]any{"type": "object"}}},
			})
		case "tools/call":
			p4MCPWriteJSON(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": `{"value":"ok"}`}},
			})
		default:
			t.Errorf("unexpected method %q", req.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	c := p4MCPClient(t, srv.URL, nil)

	const workers = 12
	const iterations = 8
	var wg sync.WaitGroup
	errc := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for j := 0; j < iterations; j++ {
				switch (i + j) % 3 {
				case 0:
					if err := c.Initialize(ctx); err != nil {
						errc <- err
						return
					}
				case 1:
					tools, err := c.ListTools(ctx)
					if err != nil {
						errc <- err
						return
					}
					if len(tools) != 1 || tools[0].Name != "t" {
						errc <- fmt.Errorf("tools = %+v", tools)
						return
					}
				default:
					res, err := c.CallTool(ctx, "t", json.RawMessage(`{"a":1}`))
					if err != nil {
						errc <- err
						return
					}
					if res.IsError || len(res.Content) != 1 {
						errc <- fmt.Errorf("result = %+v", res)
						return
					}
				}
			}
		}(i)
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatalf("concurrent use: %v", err)
	}
}

func p4MCPCheckAuditClean(t *testing.T, v any, forbidden ...string) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal audit: %v", err)
	}
	text := string(data)
	for _, s := range forbidden {
		if strings.Contains(text, s) {
			t.Fatalf("audit leaked %q: %s", s, text)
		}
	}
}
