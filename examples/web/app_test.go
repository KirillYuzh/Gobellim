package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type eventCapture struct {
	mu     sync.Mutex
	events []traceEvent
}

func newCaptureSession(id string, decisions ...string) (*runSession, *eventCapture) {
	cap := &eventCapture{}
	size := len(decisions)
	if size == 0 {
		size = 1
	}
	ch := make(chan string, size)
	for _, d := range decisions {
		ch <- d
	}
	s := &runSession{
		id:        id,
		approvals: ch,
		writeEvent: func(ev traceEvent) error {
			cap.mu.Lock()
			cap.events = append(cap.events, ev)
			cap.mu.Unlock()
			return nil
		},
	}
	return s, cap
}

func (c *eventCapture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, ev := range c.events {
		b.WriteString(ev.Kind)
		b.WriteByte(' ')
		b.WriteString(ev.Title)
		b.WriteByte(' ')
		b.WriteString(ev.Body)
		b.WriteByte(' ')
		b.WriteString(ev.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestGateLabOffline(t *testing.T) {
	s, cap := newCaptureSession("s1")
	if err := runGateLab(context.Background(), s, &envConfig{}, runRequest{}); err != nil {
		t.Fatalf("runGateLab: %v", err)
	}
	text := cap.text()
	for _, want := range []string{
		"unknown-tool",
		"ungrounded",
		"write-untrusted",
		"tenant-mismatch",
		"orders.read · результат",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("trace missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "danger.wipe · результат") {
		t.Errorf("write handler executed without approval:\n%s", text)
	}
}

func TestStreamWithMock(t *testing.T) {
	s, cap := newCaptureSession("s1")
	if err := runStreamChat(context.Background(), s, &envConfig{override: mockModel{}}, runRequest{}); err != nil {
		t.Fatalf("runStreamChat: %v", err)
	}
	var streamed string
	for _, ev := range cap.events {
		if ev.Kind == "delta" {
			streamed += ev.Text
		}
	}
	if streamed == "" {
		t.Fatal("expected streamed text deltas")
	}
}

func TestAssistantTraceWithFakeModel(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Call("orders.list", map[string]any{}),
		testkit.Call("orders.read", map[string]any{"order_id": "<h1>"}),
		testkit.Reply(`{"answer":"ORD-1001 стоит 100.00, статус paid."}`),
	)
	s, cap := newCaptureSession("s1")
	if err := runAssistant(context.Background(), s, &envConfig{override: model}, runRequest{}); err != nil {
		t.Fatalf("runAssistant: %v", err)
	}
	text := cap.text()
	for _, want := range []string{
		"tool call · orders.list",
		"orders.list · результат",
		"tool call · orders.read",
		"orders.read · результат",
		"ORD-1001",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("trace missing %q:\n%s", want, text)
		}
	}
}

func TestRefundApprovalWithFakeModel(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Call("orders.read", map[string]any{"order_id": "<h1>"}),
		testkit.Call("orders.refund", map[string]any{"order_id": "<h1>", "cents": 4900}),
	)
	s, cap := newCaptureSession("s1", "approve")
	if err := runRefundApproval(context.Background(), s, &envConfig{override: model}, runRequest{}); err != nil {
		t.Fatalf("runRefundApproval: %v", err)
	}
	text := cap.text()
	for _, want := range []string{
		"orders.refund · результат",
		`"status":"refunded"`,
		"ExecuteApproved",
		"ErrApprovalReplay",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("trace missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "ожидали ErrApprovalReplay") || strings.Contains(text, "business-validate") {
		t.Errorf("second approval should fail on nonce claim, not validation:\n%s", text)
	}
	var foundCard bool
	for _, ev := range cap.events {
		if ev.Kind == "approval" && ev.Card != nil && ev.Card.Tool == "orders.refund" {
			foundCard = true
		}
	}
	if !foundCard {
		t.Error("approval event with card was not emitted")
	}
}

func TestRefundApprovalRejectDoesNotExecute(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Call("orders.read", map[string]any{"order_id": "<h1>"}),
		testkit.Call("orders.refund", map[string]any{"order_id": "<h1>", "cents": 4900}),
	)
	s, cap := newCaptureSession("s1", "reject")
	if err := runRefundApproval(context.Background(), s, &envConfig{override: model}, runRequest{}); err != nil {
		t.Fatalf("runRefundApproval: %v", err)
	}
	text := cap.text()
	if strings.Contains(text, "orders.refund · результат") {
		t.Errorf("refund executed after reject:\n%s", text)
	}
	if !strings.Contains(text, "отклонено") {
		t.Errorf("trace missing rejection:\n%s", text)
	}
}

func TestRefundFlowWithFakeModel(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Call("orders.read", map[string]any{"order_id": "<h1>"}),
		testkit.Call("orders.refund", map[string]any{"order_id": "<h1>", "cents": 4900}),
	)
	s, cap := newCaptureSession("s1", "approve")
	if err := runRefundFlow(context.Background(), s, &envConfig{override: model}, runRequest{}); err != nil {
		t.Fatalf("runRefundFlow: %v", err)
	}
	text := cap.text()
	for _, want := range []string{
		"Run → suspended",
		"orders.refund · результат",
		"Resume → done",
		"executed=true",
		"notified=true",
		"ErrReplay",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("trace missing %q:\n%s", want, text)
		}
	}
}

func TestScenarioSSE(t *testing.T) {
	a := newApp(&envConfig{}, "")
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/scenarios/lab", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{"data: ", `"kind":"gate-deny"`, `"kind":"done"`} {
		if !strings.Contains(body, want) {
			t.Errorf("SSE body missing %q:\n%s", want, body)
		}
	}
}

func TestStaticFallback(t *testing.T) {
	dir := t.TempDir()
	index := dir + "/index.html"
	if err := os.WriteFile(index, []byte(`<div id="root"></div>`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := newApp(&envConfig{}, dir)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/flow", nil)
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="root"`) {
		t.Fatalf("fallback: status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/nope", nil)
	rec = httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown api: status=%d want 404", rec.Code)
	}
}

func TestApprovalEndpoint(t *testing.T) {
	sess, _ := newCaptureSession("sess-1")
	a := newApp(&envConfig{}, "")
	a.sessions["sess-1"] = sess
	body := strings.NewReader(`{"decision":"approve"}`)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/sessions/sess-1/approval", body)
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	// A second decision cannot be queued while the first is unread.
	req = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/sessions/sess-1/approval", strings.NewReader(`{"decision":"reject"}`))
	rec = httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("second decision status = %d, want 409", rec.Code)
	}
	select {
	case got := <-sess.approvals:
		if got != "approve" {
			t.Fatalf("decision = %q", got)
		}
	default:
		t.Fatal("decision was not delivered")
	}
	var _ gobellim.Model = mockModel{}
}
