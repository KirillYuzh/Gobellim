package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/plugins/model/gigachat"
)

// TestLiveGigaChat is an opt-in smoke test against the real GigaChat API.
// It is skipped unless GIGACHAT_LIVE=1 and reads the key from examples/.env.
func TestLiveGigaChat(t *testing.T) {
	if os.Getenv("GIGACHAT_LIVE") != "1" {
		t.Skip("set GIGACHAT_LIVE=1 to call the real GigaChat API")
	}
	if err := loadEnvFile("../.env"); err != nil {
		t.Fatal(err)
	}
	authKey := os.Getenv("GIGACHAT_AUTH_KEY")
	if authKey == "" {
		t.Fatal("GIGACHAT_AUTH_KEY is empty in examples/.env")
	}

	model, err := gigachat.New(gigachat.Config{
		AuthKey:     authKey,
		Scope:       os.Getenv("SCOPE"),
		InsecureTLS: os.Getenv("GIGACHAT_INSECURE_TLS") == "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := newApp(model, gobellim.SlogSink{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	body := `{"message":"Show the list of orders"}`
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/assistant", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "demo")
	req.Header.Set("X-User", "agent")
	rec := httptest.NewRecorder()
	newHandler(a).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("assistant: status=%d body=%s", rec.Code, rec.Body.String())
	}
	t.Logf("assistant response: %s", rec.Body.String())

	// Triage is inherently model-dependent: GigaChat may either complete or
	// escalate the refund. Both are valid; an error status is not.
	triageBody := `{"ticket_id":"TKT-1","text":"The item arrived damaged. Please refund 5000."}`
	treq := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/tickets/triage", strings.NewReader(triageBody))
	treq.Header.Set("Content-Type", "application/json")
	treq.Header.Set("X-Tenant", "demo")
	treq.Header.Set("X-User", "agent")
	trec := httptest.NewRecorder()
	newHandler(a).ServeHTTP(trec, treq)
	if trec.Code != http.StatusOK && trec.Code != http.StatusAccepted {
		t.Fatalf("triage: status=%d body=%s", trec.Code, trec.Body.String())
	}
	t.Logf("triage status=%d body=%s", trec.Code, trec.Body.String())
}
