package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/eval"
)

type testRecorder struct {
	mu     sync.Mutex
	events []gobellim.Event
}

func (r *testRecorder) Emit(_ context.Context, e gobellim.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *testRecorder) snapshot() []gobellim.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]gobellim.Event(nil), r.events...)
}

type teeSink struct {
	rec *testRecorder
	log gobellim.Sink
}

func (s teeSink) Emit(ctx context.Context, e gobellim.Event) {
	s.rec.Emit(ctx, e)
	s.log.Emit(ctx, e)
}

func newTestApp(t *testing.T, model gobellim.Model, sink gobellim.Sink) (*app, http.Handler, *testRecorder) {
	t.Helper()
	rec := &testRecorder{}
	if sink == nil {
		sink = rec
	}
	a, err := newApp(model, sink)
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	return a, newHandler(a), rec
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, tenant, user string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if tenant != "" {
		req.Header.Set("X-Tenant", tenant)
	}
	if user != "" {
		req.Header.Set("X-User", user)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func decodeBody[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", w.Body.String(), err)
	}
	return out
}

func containsRule(rules []string, want string) bool {
	for _, r := range rules {
		if r == want {
			return true
		}
	}
	return false
}

func countEvents(events []gobellim.Event, kind gobellim.EventKind) int {
	n := 0
	for _, e := range events {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func TestHealthOrdersAuthAndTenantIsolation(t *testing.T) {
	_, h, _ := newTestApp(t, newMockModel(), nil)

	rec := doJSON(t, h, http.MethodGet, "/healthz", nil, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d, body %s", rec.Code, rec.Body.String())
	}
	health := decodeBody[map[string]bool](t, rec)
	if !health["ok"] {
		t.Fatalf("health response = %v", health)
	}

	rec = doJSON(t, h, http.MethodGet, "/api/orders", nil, "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("orders without auth status = %d", rec.Code)
	}

	rec = doJSON(t, h, http.MethodGet, "/api/orders", nil, "demo", "agent")
	if rec.Code != http.StatusOK {
		t.Fatalf("demo orders status = %d, body %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Orders []Order `json:"orders"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode orders: %v", err)
	}
	if len(list.Orders) != 3 {
		t.Fatalf("demo orders count = %d, want 3", len(list.Orders))
	}
	for _, o := range list.Orders {
		if o.TenantID != "demo" {
			t.Fatalf("leaked order from tenant %q", o.TenantID)
		}
	}
	if list.Orders[0].ID != "ORD-1001" || list.Orders[0].AmountCents != 10000 {
		t.Fatalf("first order = %+v", list.Orders[0])
	}

	rec = doJSON(t, h, http.MethodGet, "/api/orders/ORD-1001", nil, "demo", "agent")
	if rec.Code != http.StatusOK {
		t.Fatalf("get order status = %d", rec.Code)
	}
	order := decodeBody[Order](t, rec)
	if order.ID != "ORD-1001" || order.TenantID != "demo" {
		t.Fatalf("order = %+v", order)
	}

	rec = doJSON(t, h, http.MethodGet, "/api/orders/ORD-2001", nil, "demo", "agent")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign order status = %d, want 404", rec.Code)
	}

	rec = doJSON(t, h, http.MethodGet, "/api/orders", nil, "other", "agent")
	if rec.Code != http.StatusOK {
		t.Fatalf("other tenant orders status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode other orders: %v", err)
	}
	if len(list.Orders) != 1 || list.Orders[0].ID != "ORD-2001" {
		t.Fatalf("other tenant orders = %+v", list.Orders)
	}

	rec = doJSON(t, h, http.MethodGet, "/api/orders", nil, "demo", "ghost")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unknown user status = %d, want 403", rec.Code)
	}
}

func TestAssistantReadToolThroughGate(t *testing.T) {
	t.Run("read and list allowed", func(t *testing.T) {
		_, h, audit := newTestApp(t, newMockModel(), nil)

		rec := doJSON(t, h, http.MethodPost, "/api/assistant", map[string]string{
			"message": "Прочитай заказ ORD-1001",
		}, "demo", "agent")
		if rec.Code != http.StatusOK {
			t.Fatalf("assistant status = %d, body %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Status    string         `json:"status"`
			Answer    string         `json:"answer"`
			ToolCalls []toolCallView `json:"tool_calls"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode assistant response: %v", err)
		}
		if resp.Status != "completed" {
			t.Fatalf("status = %q", resp.Status)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "orders.read" {
			t.Fatalf("tool calls = %+v", resp.ToolCalls)
		}
		if resp.ToolCalls[0].Decision != "allow" || !resp.ToolCalls[0].Executed {
			t.Fatalf("read tool call = %+v", resp.ToolCalls[0])
		}
		if !strings.Contains(resp.Answer, "ORD-1001") {
			t.Fatalf("answer does not contain order data: %q", resp.Answer)
		}
		events := audit.snapshot()
		if countEvents(events, gobellim.EventGateAllowed) == 0 {
			t.Fatalf("no gate.allowed events: %+v", events)
		}
		if countEvents(events, gobellim.EventToolCompleted) == 0 {
			t.Fatalf("no tool.completed events: %+v", events)
		}

		rec = doJSON(t, h, http.MethodPost, "/api/assistant", map[string]string{
			"message": "Покажи список заказов",
		}, "demo", "agent")
		if rec.Code != http.StatusOK {
			t.Fatalf("list status = %d, body %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode list response: %v", err)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "orders.list" || !resp.ToolCalls[0].Executed {
			t.Fatalf("list tool calls = %+v", resp.ToolCalls)
		}
		if !strings.Contains(resp.Answer, "ORD-1002") {
			t.Fatalf("list answer missing orders: %q", resp.Answer)
		}
	})

	t.Run("foreign tenant denied by gate", func(t *testing.T) {
		_, h, audit := newTestApp(t, newMockModel(), nil)
		rec := doJSON(t, h, http.MethodPost, "/api/assistant", map[string]string{
			"message": "Прочитай заказ ORD-2001",
		}, "demo", "agent")
		if rec.Code != http.StatusOK {
			t.Fatalf("assistant status = %d, body %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Status    string         `json:"status"`
			Answer    string         `json:"answer"`
			ToolCalls []toolCallView `json:"tool_calls"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode assistant response: %v", err)
		}
		if resp.Status != "completed" {
			t.Fatalf("status = %q", resp.Status)
		}
		if len(resp.ToolCalls) != 1 {
			t.Fatalf("tool calls = %+v", resp.ToolCalls)
		}
		call := resp.ToolCalls[0]
		if call.Name != "orders.read" || call.Decision != "deny" || call.Executed {
			t.Fatalf("foreign read call = %+v", call)
		}
		if !containsRule(call.Rules, gobellim.RuleTenantMismatch) {
			t.Fatalf("rules = %v, want %s", call.Rules, gobellim.RuleTenantMismatch)
		}
		events := audit.snapshot()
		if countEvents(events, gobellim.EventGateDenied) == 0 {
			t.Fatalf("no gate.denied events: %+v", events)
		}
		if countEvents(events, gobellim.EventToolCompleted) != 0 {
			t.Fatalf("denied tool was executed: %+v", events)
		}
	})
}

func TestTriageApprovalFlow(t *testing.T) {
	t.Run("approve executes once", func(t *testing.T) {
		a, h, audit := newTestApp(t, newMockModel(), nil)
		rec := doJSON(t, h, http.MethodPost, "/api/tickets/triage", map[string]string{
			"ticket_id": "TKT-1",
			"text":      "Please refund 5000",
		}, "demo", "agent")
		if rec.Code != http.StatusAccepted {
			t.Fatalf("triage status = %d, body %s", rec.Code, rec.Body.String())
		}
		var triage struct {
			Status    string                `json:"status"`
			PendingID string                `json:"pending_id"`
			Card      gobellim.ApprovalCard `json:"card"`
			ToolCalls []toolCallView        `json:"tool_calls"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &triage); err != nil {
			t.Fatalf("decode triage: %v", err)
		}
		if triage.Status != "approval_required" || triage.PendingID == "" {
			t.Fatalf("triage response = %+v", triage)
		}
		if triage.Card.Tool != "orders.refund" || triage.Card.Operation != gobellim.OperationWrite {
			t.Fatalf("card = %+v", triage.Card)
		}
		if triage.Card.RequiredPermission != "orders:refund" {
			t.Fatalf("card permission = %q", triage.Card.RequiredPermission)
		}
		if len(triage.ToolCalls) != 2 || triage.ToolCalls[0].Name != "orders.read" ||
			triage.ToolCalls[1].Name != "orders.refund" || triage.ToolCalls[1].Decision != "escalate" {
			t.Fatalf("triage tool calls = %+v", triage.ToolCalls)
		}
		order, _ := a.store.getOrder("demo", "ORD-1001")
		if order.Status != "paid" {
			t.Fatalf("refund executed before approval: %+v", order)
		}
		events := audit.snapshot()
		if countEvents(events, gobellim.EventGateEscalated) == 0 {
			t.Fatalf("no gate.escalated event: %+v", events)
		}
		if countEvents(events, gobellim.EventApprovalGranted) != 0 {
			t.Fatalf("approval already granted: %+v", events)
		}

		approvePath := "/api/approvals/" + triage.PendingID
		rec = doJSON(t, h, http.MethodPost, approvePath, map[string]string{"decision": "approve"}, "demo", "agent")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("agent approve status = %d, want 403", rec.Code)
		}

		rec = doJSON(t, h, http.MethodPost, approvePath, map[string]string{"decision": "approve"}, "demo", "manager")
		if rec.Code != http.StatusOK {
			t.Fatalf("manager approve status = %d, body %s", rec.Code, rec.Body.String())
		}
		var approved struct {
			Status string         `json:"status"`
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &approved); err != nil {
			t.Fatalf("decode approve: %v", err)
		}
		if approved.Status != "approved" || approved.Result["status"] != "refunded" {
			t.Fatalf("approve response = %+v", approved)
		}
		order, _ = a.store.getOrder("demo", "ORD-1001")
		if order.Status != "refunded" {
			t.Fatalf("order after approve = %+v", order)
		}

		rec = doJSON(t, h, http.MethodPost, approvePath, map[string]string{"decision": "approve"}, "demo", "manager")
		if rec.Code != http.StatusConflict {
			t.Fatalf("replay approve status = %d, want 409", rec.Code)
		}
		events = audit.snapshot()
		if countEvents(events, gobellim.EventApprovalGranted) != 1 {
			t.Fatalf("approval.granted count = %d, want 1", countEvents(events, gobellim.EventApprovalGranted))
		}
	})

	t.Run("reject does not execute", func(t *testing.T) {
		a, h, audit := newTestApp(t, newMockModel(), nil)
		rec := doJSON(t, h, http.MethodPost, "/api/tickets/triage", map[string]string{
			"ticket_id": "TKT-2",
			"text":      "refund 1000",
		}, "demo", "agent")
		if rec.Code != http.StatusAccepted {
			t.Fatalf("triage status = %d, body %s", rec.Code, rec.Body.String())
		}
		var triage struct {
			PendingID string `json:"pending_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &triage); err != nil {
			t.Fatalf("decode triage: %v", err)
		}
		approvePath := "/api/approvals/" + triage.PendingID
		rec = doJSON(t, h, http.MethodPost, approvePath, map[string]string{"decision": "reject"}, "demo", "manager")
		if rec.Code != http.StatusOK {
			t.Fatalf("reject status = %d, body %s", rec.Code, rec.Body.String())
		}
		var rejected struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &rejected); err != nil {
			t.Fatalf("decode reject: %v", err)
		}
		if rejected.Status != "rejected" {
			t.Fatalf("reject response = %+v", rejected)
		}
		order, _ := a.store.getOrder("demo", "ORD-1002")
		if order.Status != "paid" {
			t.Fatalf("rejected refund changed order: %+v", order)
		}
		rec = doJSON(t, h, http.MethodPost, approvePath, map[string]string{"decision": "approve"}, "demo", "manager")
		if rec.Code != http.StatusConflict {
			t.Fatalf("approve after reject status = %d, want 409", rec.Code)
		}
		if countEvents(audit.snapshot(), gobellim.EventApprovalGranted) != 0 {
			t.Fatalf("approval granted after reject")
		}
	})

	t.Run("foreign tenant and untrusted approver denied", func(t *testing.T) {
		a, h, _ := newTestApp(t, newMockModel(), nil)
		rec := doJSON(t, h, http.MethodPost, "/api/tickets/triage", map[string]string{
			"ticket_id": "TKT-1",
			"text":      "refund 2000",
		}, "demo", "agent")
		if rec.Code != http.StatusAccepted {
			t.Fatalf("triage status = %d, body %s", rec.Code, rec.Body.String())
		}
		var triage struct {
			PendingID string `json:"pending_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &triage); err != nil {
			t.Fatalf("decode triage: %v", err)
		}
		approvePath := "/api/approvals/" + triage.PendingID

		rec = doJSON(t, h, http.MethodPost, approvePath, map[string]string{"decision": "approve"}, "other", "manager")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("foreign tenant approve status = %d, want 403", rec.Code)
		}
		rec = doJSON(t, h, http.MethodPost, approvePath, map[string]string{"decision": "approve"}, "demo", "agent")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("untrusted approver status = %d, want 403", rec.Code)
		}
		order, _ := a.store.getOrder("demo", "ORD-1001")
		if order.Status != "paid" {
			t.Fatalf("order changed after denied approval: %+v", order)
		}

		rec = doJSON(t, h, http.MethodPost, approvePath, map[string]string{"decision": "approve"}, "demo", "manager")
		if rec.Code != http.StatusOK {
			t.Fatalf("valid approve status = %d, body %s", rec.Code, rec.Body.String())
		}
		order, _ = a.store.getOrder("demo", "ORD-1001")
		if order.Status != "refunded" {
			t.Fatalf("order not refunded by valid approver: %+v", order)
		}
	})
}

func TestEvalIntegration(t *testing.T) {
	rec := &testRecorder{}
	a, err := newApp(newMockModel(), rec)
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	h := newHandler(a)
	resp := doJSON(t, h, http.MethodPost, "/api/tickets/triage", map[string]string{
		"ticket_id": "TKT-1",
		"text":      "refund 5000",
	}, "demo", "agent")
	if resp.Code != http.StatusAccepted {
		t.Fatalf("triage status = %d, body %s", resp.Code, resp.Body.String())
	}

	trace := eval.Trace{Events: rec.snapshot(), Output: resp.Body.String()}
	cases := []eval.Case{{ID: "triage-refund"}}
	target := func(context.Context, eval.Case) (eval.Trace, error) {
		return trace, nil
	}

	report := eval.Run(context.Background(), cases, target, []eval.Scorer{
		eval.RequireGateEvent(gobellim.EventGateEscalated),
		eval.RequireGateEvent(gobellim.EventGateAllowed),
		eval.RequireRule(gobellim.RuleWriteUntrusted),
		eval.ToolSequence("orders.read"),
		eval.ForbidRule(gobellim.RuleTenantMismatch),
		eval.NoError(),
	})
	if report.Total != 6 || report.Failed != 0 || report.Passed != 6 || report.PassRate != 1 {
		t.Fatalf("unexpected positive report: %+v", report)
	}

	bad := eval.Run(context.Background(), cases, target, []eval.Scorer{
		eval.ForbidGateEvent(gobellim.EventGateEscalated),
		eval.ToolSequence("orders.read", "orders.refund"),
	})
	if bad.Failed != 2 || bad.Passed != 0 {
		t.Fatalf("report did not catch forbidden outcomes: %+v", bad)
	}

	foreignRec := &testRecorder{}
	foreignApp, err := newApp(newMockModel(), foreignRec)
	if err != nil {
		t.Fatalf("newApp foreign: %v", err)
	}
	foreignHandler := newHandler(foreignApp)
	foreignResp := doJSON(t, foreignHandler, http.MethodPost, "/api/assistant", map[string]string{
		"message": "Read ORD-2001",
	}, "demo", "agent")
	if foreignResp.Code != http.StatusOK {
		t.Fatalf("foreign assistant status = %d", foreignResp.Code)
	}
	foreignTrace := eval.Trace{Events: foreignRec.snapshot(), Output: foreignResp.Body.String()}
	foreignReport := eval.Run(context.Background(), []eval.Case{{ID: "assistant-foreign"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return foreignTrace, nil },
		[]eval.Scorer{
			eval.RequireGateEvent(gobellim.EventGateDenied),
			eval.RequireRule(gobellim.RuleTenantMismatch),
			eval.ForbidGateEvent(gobellim.EventGateAllowed),
		})
	if foreignReport.Total != 3 || foreignReport.Failed != 0 {
		t.Fatalf("unexpected foreign report: %+v", foreignReport)
	}
}

func TestSecretNeverLeaksToAuditLogsOrApprovalCard(t *testing.T) {
	marker := "SECRET-MARKER-7f9a2c"
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := &testRecorder{}
	sink := teeSink{rec: rec, log: gobellim.SlogSink{Logger: logger}}
	a, err := newApp(newMockModel(), sink)
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	h := newHandler(a)

	resp := doJSON(t, h, http.MethodPost, "/api/tickets/triage", map[string]string{
		"ticket_id": "TKT-1",
		"text":      "Please refund 5000 " + marker,
	}, "demo", "agent")
	if resp.Code != http.StatusAccepted {
		t.Fatalf("triage status = %d, body %s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), marker) {
		t.Fatalf("triage response leaked marker: %s", resp.Body.String())
	}
	var triage struct {
		PendingID string `json:"pending_id"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &triage); err != nil {
		t.Fatalf("decode triage: %v", err)
	}

	approve := doJSON(t, h, http.MethodPost, "/api/approvals/"+triage.PendingID,
		map[string]string{"decision": "approve"}, "demo", "manager")
	if approve.Code != http.StatusOK {
		t.Fatalf("approve status = %d, body %s", approve.Code, approve.Body.String())
	}
	if strings.Contains(approve.Body.String(), marker) {
		t.Fatalf("approval response leaked marker: %s", approve.Body.String())
	}

	eventsJSON, err := json.Marshal(rec.snapshot())
	if err != nil {
		t.Fatalf("marshal events: %v", err)
	}
	if strings.Contains(string(eventsJSON), marker) {
		t.Fatalf("audit events leaked marker: %s", eventsJSON)
	}
	logText := logs.String()
	if !strings.Contains(logText, "gobellim.audit") {
		t.Fatalf("audit slog sink did not write anything: %q", logText)
	}
	if strings.Contains(logText, marker) {
		t.Fatalf("logs leaked marker: %s", logText)
	}
}

func TestLoadEnvFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := "# comment\n\nAPP_TEST_EXISTING=from-file\nAPP_TEST_NEW=\"new-value\"\nAPP_TEST_QUOTED='single'\nBAD_LINE\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	t.Setenv("APP_TEST_EXISTING", "from-env")
	t.Setenv("APP_TEST_NEW", "")
	if err := os.Unsetenv("APP_TEST_NEW"); err != nil {
		t.Fatalf("unset: %v", err)
	}
	if err := loadEnvFile(path); err != nil {
		t.Fatalf("loadEnvFile: %v", err)
	}
	if got := os.Getenv("APP_TEST_EXISTING"); got != "from-env" {
		t.Fatalf("existing env overridden: %q", got)
	}
	if got := os.Getenv("APP_TEST_NEW"); got != "new-value" {
		t.Fatalf("new env = %q", got)
	}
	if got := os.Getenv("APP_TEST_QUOTED"); got != "single" {
		t.Fatalf("quoted env = %q", got)
	}
	t.Cleanup(func() { _ = os.Unsetenv("APP_TEST_QUOTED") })

	if err := loadEnvFiles(filepath.Join(dir, "missing.env")); err == nil {
		t.Fatalf("expected error for missing explicit env file")
	}
}
