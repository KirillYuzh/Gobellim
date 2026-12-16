package main

import (
	"context"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type eventCapture struct {
	mu        sync.Mutex
	events    []traceEvent
	decisions []string
}

func newCaptureSession(id string, decisions ...string) (*runSession, *eventCapture) {
	cap := &eventCapture{decisions: append([]string(nil), decisions...)}
	var s *runSession
	s = newRunSession(id, func(ev traceEvent) error {
		cap.mu.Lock()
		cap.events = append(cap.events, ev)
		decision := ""
		haveDecision := false
		if ev.Kind == "approval" && len(cap.decisions) > 0 {
			decision = cap.decisions[0]
			cap.decisions = cap.decisions[1:]
			haveDecision = true
		}
		cap.mu.Unlock()
		if haveDecision {
			_ = s.decide(decision)
		}
		return nil
	})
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

func newTestRequest(method, target, body string) *http.Request {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, target, rdr)
	req.Host = "127.0.0.1:8787"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func serve(a *app, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	return rec
}

func TestGateLabOffline(t *testing.T) {
	s, cap := newCaptureSession("s1")
	if err := runGateLab(context.Background(), s, &envConfig{}, runRequest{}); err != nil {
		t.Fatalf("runGateLab: %v", err)
	}
	s.close()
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
	s.close()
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
	s.close()
	text := cap.text()
	for _, want := range []string{
		"tool call · orders.list",
		"args hidden",
		"orders.list · результат",
		"completed",
		"tool call · orders.read",
		"orders.read · результат",
		"ORD-1001",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("trace missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Synthetic Customer A") {
		t.Errorf("raw tool result leaked into trace:\n%s", text)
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
	s.close()
	text := cap.text()
	for _, want := range []string{
		"orders.refund · результат",
		"completed",
		"ExecuteApproved",
		"ErrApprovalReplay",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("trace missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, `"status":"refunded"`) || strings.Contains(text, "RF-1001") {
		t.Errorf("raw refund result leaked into trace:\n%s", text)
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
	s.close()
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
	s.close()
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

func TestFlowErrorOmitsModelReply(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Reply(`{"category":"other","reply":"SECRET-REPLY-333"}`),
	)
	s, cap := newCaptureSession("s1")
	err := runRefundFlow(context.Background(), s, &envConfig{override: model}, runRequest{})
	s.close()
	if err == nil {
		t.Fatal("expected flow error")
	}
	if strings.Contains(err.Error(), "SECRET-REPLY-333") {
		t.Errorf("flow error leaked model reply: %v", err)
	}
	if strings.Contains(cap.text(), "SECRET-REPLY-333") {
		t.Errorf("trace leaked model reply:\n%s", cap.text())
	}
}

func TestScenarioSSE(t *testing.T) {
	a := newApp(&envConfig{}, "")
	rec := serve(a, newTestRequest(http.MethodPost, "/api/scenarios/lab", `{}`))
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
	index := filepath.Join(dir, "index.html")
	if err := os.WriteFile(index, []byte(`<div id="root"></div>`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := newApp(&envConfig{}, dir)
	rec := serve(a, newTestRequest(http.MethodGet, "/flow", ""))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="root"`) {
		t.Fatalf("fallback: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = serve(a, newTestRequest(http.MethodGet, "/api/nope", ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown api: status=%d want 404", rec.Code)
	}
}

func TestStaticDenials(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("index.html", `<div id="root"></div>`)
	mustWrite("assets/app.js", `console.log("ok")`)
	mustWrite(".env", "SECRET=1")
	mustWrite("sub/.git/config", "[core]")
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	a := newApp(&envConfig{}, dir)

	cases := []struct {
		name       string
		method     string
		target     string
		wantStatus int
		wantBody   string
	}{
		{name: "index", method: http.MethodGet, target: "/", wantStatus: http.StatusOK, wantBody: `id="root"`},
		{name: "spa fallback", method: http.MethodGet, target: "/flow", wantStatus: http.StatusOK, wantBody: `id="root"`},
		{name: "asset", method: http.MethodGet, target: "/assets/app.js", wantStatus: http.StatusOK, wantBody: `console.log`},
		{name: "dotdot", method: http.MethodGet, target: "/..", wantStatus: http.StatusBadRequest},
		{name: "escaped dotdot", method: http.MethodGet, target: "/%2e%2e", wantStatus: http.StatusBadRequest},
		{name: "backslash", method: http.MethodGet, target: `/\`, wantStatus: http.StatusBadRequest},
		{name: "dotfile", method: http.MethodGet, target: "/.env", wantStatus: http.StatusBadRequest},
		{name: "dotdir", method: http.MethodGet, target: "/sub/.git/config", wantStatus: http.StatusBadRequest},
		{name: "symlink escape", method: http.MethodGet, target: "/link.txt", wantStatus: http.StatusBadRequest},
		{name: "post static", method: http.MethodPost, target: "/", wantStatus: http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(a, newTestRequest(tc.method, tc.target, ""))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantBody != "" && !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("body missing %q: %s", tc.wantBody, rec.Body.String())
			}
			if tc.wantStatus != http.StatusOK && strings.Contains(rec.Body.String(), `id="root"`) {
				t.Fatalf("denied request fell back to index: %s", rec.Body.String())
			}
		})
	}
}

func TestHTTPGuards(t *testing.T) {
	a := newApp(&envConfig{}, "")
	big := `{"message":"` + strings.Repeat("a", maxRequestBodyBytes+100) + `"}`
	cases := []struct {
		name        string
		method      string
		target      string
		host        string
		origin      string
		contentType string
		body        string
		wantStatus  int
	}{
		{name: "healthz", method: http.MethodGet, target: "/api/healthz", host: "localhost:8787", wantStatus: http.StatusOK},
		{name: "healthz ipv6", method: http.MethodGet, target: "/api/healthz", host: "[::1]:8787", wantStatus: http.StatusOK},
		{name: "bad host", method: http.MethodGet, target: "/api/healthz", host: "evil.example", wantStatus: http.StatusForbidden},
		{name: "bad host static", method: http.MethodGet, target: "/", host: "evil.example", wantStatus: http.StatusForbidden},
		{name: "cross origin", method: http.MethodPost, target: "/api/scenarios/lab", host: "127.0.0.1:8787", origin: "http://evil.example", contentType: "application/json", body: `{}`, wantStatus: http.StatusForbidden},
		{name: "same origin", method: http.MethodPost, target: "/api/scenarios/lab", host: "127.0.0.1:8787", origin: "http://127.0.0.1:8787", contentType: "application/json", body: `{}`, wantStatus: http.StatusOK},
		{name: "wrong method", method: http.MethodGet, target: "/api/scenarios/lab", host: "127.0.0.1:8787", wantStatus: http.StatusMethodNotAllowed},
		{name: "wrong content type", method: http.MethodPost, target: "/api/scenarios/lab", host: "127.0.0.1:8787", contentType: "text/plain", body: `{}`, wantStatus: http.StatusUnsupportedMediaType},
		{name: "missing content type approval", method: http.MethodPost, target: "/api/sessions/nope/approval", host: "127.0.0.1:8787", body: `{"decision":"approve"}`, wantStatus: http.StatusUnsupportedMediaType},
		{name: "body too large", method: http.MethodPost, target: "/api/scenarios/lab", host: "127.0.0.1:8787", contentType: "application/json", body: big, wantStatus: http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(context.Background(), tc.method, tc.target, strings.NewReader(tc.body))
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := serve(a, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			for header, want := range map[string]string{
				"X-Content-Type-Options": "nosniff",
				"X-Frame-Options":        "DENY",
				"Referrer-Policy":        "no-referrer",
			} {
				if got := rec.Header().Get(header); got != want {
					t.Errorf("header %s = %q, want %q", header, got, want)
				}
			}
		})
	}
}

func TestScenarioAllowsEmptyBodyWithoutContentType(t *testing.T) {
	a := newApp(&envConfig{}, "")
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/scenarios/lab", nil)
	req.Host = "127.0.0.1:8787"
	rec := serve(a, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestAllowedHost(t *testing.T) {
	cases := map[string]bool{
		"localhost":       true,
		"localhost:8787":  true,
		"127.0.0.1":       true,
		"127.0.0.1:8787":  true,
		"[::1]":           true,
		"[::1]:8787":      true,
		"":                false,
		"evil.example":    false,
		"localhost.evil":  false,
		"10.0.0.1:8787":   false,
		"127.0.0.1:8787e": false,
	}
	for host, want := range cases {
		if got := allowedHost(host); got != want {
			t.Errorf("allowedHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func startPendingApproval(t *testing.T, a *app, id string) (*runSession, context.CancelFunc, <-chan bool, <-chan error) {
	t.Helper()
	seen := make(chan struct{})
	var once sync.Once
	sess := newRunSession(id, func(ev traceEvent) error {
		if ev.Kind == "approval" {
			once.Do(func() { close(seen) })
		}
		return nil
	})
	a.mu.Lock()
	a.sessions[id] = sess
	a.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	resCh := make(chan bool, 1)
	errCh := make(chan error, 1)
	go func() {
		ok, err := sess.AskApproval(ctx, gobellim.ApprovalCard{Tool: "orders.refund"})
		resCh <- ok
		errCh <- err
	}()
	select {
	case <-seen:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("approval event was not emitted")
	}
	return sess, cancel, resCh, errCh
}

func TestApprovalPreSeedFails(t *testing.T) {
	a := newApp(&envConfig{}, "")
	sess, _ := newCaptureSession("sess-1")
	defer sess.close()
	a.mu.Lock()
	a.sessions["sess-1"] = sess
	a.mu.Unlock()
	rec := serve(a, newTestRequest(http.MethodPost, "/api/sessions/sess-1/approval", `{"decision":"approve"}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body=%s", rec.Code, rec.Body.String())
	}
}

func TestApprovalConcurrentExactlyOneWins(t *testing.T) {
	a := newApp(&envConfig{}, "")
	sess, cancel, resCh, errCh := startPendingApproval(t, a, "sess-1")
	defer func() {
		cancel()
		sess.close()
	}()

	const n = 8
	statuses := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := `{"decision":"approve"}`
			if i%2 == 1 {
				body = `{"decision":"reject"}`
			}
			rec := serve(a, newTestRequest(http.MethodPost, "/api/sessions/sess-1/approval", body))
			statuses <- rec.Code
		}(i)
	}
	wg.Wait()
	close(statuses)
	okCount, conflictCount := 0, 0
	for code := range statuses {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	if okCount != 1 || conflictCount != n-1 {
		t.Fatalf("ok=%d conflict=%d, want 1 and %d", okCount, conflictCount, n-1)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("AskApproval: %v", err)
	}
	<-resCh

	rec := serve(a, newTestRequest(http.MethodPost, "/api/sessions/sess-1/approval", `{"decision":"approve"}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("post-decision status = %d, want 409", rec.Code)
	}
}

func TestApprovalDuplicateDecision(t *testing.T) {
	a := newApp(&envConfig{}, "")
	sess, cancel, resCh, errCh := startPendingApproval(t, a, "sess-1")
	defer func() {
		cancel()
		sess.close()
	}()
	rec := serve(a, newTestRequest(http.MethodPost, "/api/sessions/sess-1/approval", `{"decision":"approve"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("first status = %d, body=%s", rec.Code, rec.Body.String())
	}
	rec = serve(a, newTestRequest(http.MethodPost, "/api/sessions/sess-1/approval", `{"decision":"reject"}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("second status = %d, want 409, body=%s", rec.Code, rec.Body.String())
	}
	if ok := <-resCh; !ok {
		t.Fatal("expected approve decision")
	}
	if err := <-errCh; err != nil {
		t.Fatalf("AskApproval: %v", err)
	}
}

func TestApprovalContextCancelClearsPending(t *testing.T) {
	a := newApp(&envConfig{}, "")
	sess, cancel, _, errCh := startPendingApproval(t, a, "sess-1")
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("AskApproval err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AskApproval did not return after cancel")
	}
	rec := serve(a, newTestRequest(http.MethodPost, "/api/sessions/sess-1/approval", `{"decision":"approve"}`))
	sess.close()
	if rec.Code != http.StatusConflict {
		t.Fatalf("status after cancel = %d, want 409", rec.Code)
	}
}

func TestSessionSinkNonBlockingAndClosed(t *testing.T) {
	release := make(chan struct{})
	s := newRunSession("s", func(traceEvent) error {
		<-release
		return nil
	})
	done := make(chan struct{})
	go func() {
		sink := sessionSink{s: s}
		for i := 0; i < maxSessionEvents+100; i++ {
			sink.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventModelRetried})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sessionSink.Emit blocked")
	}
	close(release)
	s.close()
	// Emitting after close or with a nil session is a safe no-op.
	sessionSink{s: s}.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventModelRetried})
	var nilSink sessionSink
	nilSink.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventModelRetried})
}

func TestScenarioConcurrencyLimit(t *testing.T) {
	a := newApp(&envConfig{}, "")
	for i := 0; i < maxConcurrentScenarios; i++ {
		a.sem <- struct{}{}
	}
	rec := serve(a, newTestRequest(http.MethodPost, "/api/scenarios/lab", `{}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("saturated status = %d, want 503", rec.Code)
	}
	for i := 0; i < maxConcurrentScenarios; i++ {
		<-a.sem
	}
	rec = serve(a, newTestRequest(http.MethodPost, "/api/scenarios/lab", `{}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("after release status = %d, want 200", rec.Code)
	}
}

func TestSSEDoesNotLeakSensitiveValues(t *testing.T) {
	cases := []struct {
		name   string
		model  gobellim.Model
		secret string
	}{
		{
			name: "tool args",
			model: testkit.NewFakeModel(
				testkit.Call("orders.read", map[string]any{"order_id": "SECRET-ARG-111"}),
				testkit.Reply(`{"answer":"ok"}`),
			),
			secret: "SECRET-ARG-111",
		},
		{
			name: "tool result",
			model: testkit.NewFakeModel(
				testkit.Call("orders.read", map[string]any{"order_id": "<h1>"}),
				testkit.Reply(`{"answer":"ok"}`),
			),
			secret: "Synthetic Customer A",
		},
		{
			name:   "model error",
			model:  errorModel{msg: "SECRET-ERR-222"},
			secret: "SECRET-ERR-222",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp(&envConfig{override: tc.model}, "")
			rec := serve(a, newTestRequest(http.MethodPost, "/api/scenarios/assistant", `{}`))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if strings.Contains(body, tc.secret) {
				t.Fatalf("SSE leaked %q:\n%s", tc.secret, body)
			}
			if !strings.Contains(body, `"kind":"done"`) {
				t.Fatalf("SSE missing done event:\n%s", body)
			}
		})
	}
}

type errorModel struct{ msg string }

func (m errorModel) Chat(context.Context, gobellim.Request) (gobellim.Response, error) {
	return gobellim.Response{}, errors.New(m.msg)
}

type failingResponseWriter struct{ header http.Header }

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *failingResponseWriter) WriteHeader(int)           {}
func (w *failingResponseWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }
func (w *failingResponseWriter) Flush()                    {}

type cancelAwareStreamingModel struct {
	once    sync.Once
	started chan struct{}
}

func (m *cancelAwareStreamingModel) Chat(context.Context, gobellim.Request) (gobellim.Response, error) {
	return gobellim.Response{}, nil
}

func (m *cancelAwareStreamingModel) Stream(ctx context.Context, _ gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(yield func(gobellim.StreamUpdate, error) bool) {
		m.once.Do(func() { close(m.started) })
		if !yield(gobellim.StreamUpdate{Kind: gobellim.StreamTextDelta, Text: "hi"}, nil) {
			return
		}
		<-ctx.Done()
	}
}

func TestSSEWriteFailureCancelsRun(t *testing.T) {
	model := &cancelAwareStreamingModel{started: make(chan struct{})}
	a := newApp(&envConfig{override: model}, "")
	req := newTestRequest(http.MethodPost, "/api/scenarios/stream", `{}`)
	fw := &failingResponseWriter{}
	done := make(chan struct{})
	go func() {
		a.routes().ServeHTTP(fw, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("run was not cancelled after SSE write failure")
	}
}

func TestExtractTaskInputFullDelimiter(t *testing.T) {
	payload := `{"tenant_id":"demo","order_id":"ORD-1001","text":"user wrote </task_input> inside"}`
	messages := []gobellim.Message{{
		Role:    gobellim.RoleUser,
		Content: "<task_input>" + payload + "</task_input>",
	}}
	got := extractTaskInput(messages)
	if got == nil {
		t.Fatal("extractTaskInput returned nil")
	}
	if got["order_id"] != "ORD-1001" {
		t.Errorf("order_id = %v", got["order_id"])
	}
	if got["text"] != "user wrote </task_input> inside" {
		t.Errorf("text = %v", got["text"])
	}
}
