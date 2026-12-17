package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KirillYuzh/Gobellim/examples/rag/internal/recipes"
)

func ragTestRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = "127.0.0.1:8788"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func TestRAGWebRecipesAndGuard(t *testing.T) {
	handler := newApp("").routes()

	t.Run("recipes", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, ragTestRequest(http.MethodGet, "/api/recipes", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("recipes status = %d", rec.Code)
		}
		var got []recipes.Recipe
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got) < 20 {
			t.Fatalf("recipes = %d, want at least 20", len(got))
		}
		for _, r := range got {
			if r.Name == "" || r.Description == "" {
				t.Fatalf("empty recipe info: %+v", r)
			}
		}
	})

	t.Run("host guard", func(t *testing.T) {
		req := ragTestRequest(http.MethodGet, "/api/healthz", "")
		req.Host = "evil.example"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("bad host status = %d, want 403", rec.Code)
		}
	})

	t.Run("origin guard", func(t *testing.T) {
		req := ragTestRequest(http.MethodPost, "/api/search", `{}`)
		req.Header.Set("Origin", "http://evil.example")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("bad origin status = %d, want 403", rec.Code)
		}
	})

	t.Run("search validation", func(t *testing.T) {
		cases := []struct {
			name string
			req  *http.Request
			want int
		}{
			{"method", ragTestRequest(http.MethodGet, "/api/search", ""), http.StatusMethodNotAllowed},
			{"content type", func() *http.Request {
				req := ragTestRequest(http.MethodPost, "/api/search", "")
				req.Header.Set("Content-Type", "text/plain")
				return req
			}(), http.StatusUnsupportedMediaType},
			{"invalid json", ragTestRequest(http.MethodPost, "/api/search", "{"), http.StatusBadRequest},
			{"unknown field", ragTestRequest(http.MethodPost, "/api/search", `{"extra":1}`), http.StatusBadRequest},
			{"unknown recipe", ragTestRequest(http.MethodPost, "/api/search", `{"recipe":"missing","question":"q"}`), http.StatusNotFound},
			{"empty question", ragTestRequest(http.MethodPost, "/api/search", `{"recipe":"dense","question":"   "}`), http.StatusBadRequest},
			{"top-k too large", ragTestRequest(http.MethodPost, "/api/search", `{"recipe":"dense","question":"q","top_k":51}`), http.StatusBadRequest},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, tc.req)
				if rec.Code != tc.want {
					t.Fatalf("status = %d body=%s, want %d", rec.Code, rec.Body.String(), tc.want)
				}
			})
		}
	})

	t.Run("static path traversal", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, ragTestRequest(http.MethodGet, "/.git/config", ""))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("dot path status = %d, want 400", rec.Code)
		}
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, ragTestRequest(http.MethodPost, "/index.html", ""))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("static POST status = %d, want 405", rec.Code)
		}
	})
}

func TestRAGWebSearchIntegration(t *testing.T) {
	handler := newApp("").routes()
	body := `{"recipe":"dense","question":"operator precedence","top_k":2}`
	req := ragTestRequest(http.MethodPost, "/api/search", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("search status = %d body=%s", rec.Code, rec.Body.String())
	}
	var chunks []recipes.Chunk
	if err := json.Unmarshal(rec.Body.Bytes(), &chunks); err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	for i, c := range chunks {
		if c.Rank != i+1 || strings.TrimSpace(c.Text) == "" {
			t.Fatalf("bad chunk %d: %+v", i, c)
		}
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"rank"`)) {
		t.Fatalf("response is not a chunk array")
	}
}
