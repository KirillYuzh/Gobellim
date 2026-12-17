package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestRAGWebStatic(t *testing.T) {
	const dir = "../../frontend/dist"
	if _, err := os.Stat(dir + "/index.html"); err != nil {
		t.Skip("frontend is not built")
	}
	handler := newApp(dir).routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, ragTestRequest(http.MethodGet, "/", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("index status = %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("index content type = %q", rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Body.String(), `<div id="root">`) {
		t.Fatalf("index body does not look like the app shell")
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, ragTestRequest(http.MethodGet, "/api/unknown", ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown api status = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("unknown api content type = %q", rec.Header().Get("Content-Type"))
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, ragTestRequest(http.MethodGet, "/missing.txt", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback status = %d, want 200", rec.Code)
	}
}
