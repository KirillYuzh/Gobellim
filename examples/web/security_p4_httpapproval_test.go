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

	"github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/flow"
	"github.com/KirillYuzh/Gobellim/httpapproval"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type p4ApprovalState struct {
	OrderID  string
	Secret   string
	Executed bool
}

type p4ApprovalRecord struct {
	susp  flow.Suspension
	state p4ApprovalState
}

type p4ApprovalStore struct {
	mu      sync.Mutex
	records map[string]p4ApprovalRecord
	err     error
	loads   int
}

func p4NewApprovalStore() *p4ApprovalStore {
	return &p4ApprovalStore{records: make(map[string]p4ApprovalRecord)}
}

func (s *p4ApprovalStore) Load(ctx context.Context, id string) (flow.Suspension, p4ApprovalState, bool, error) {
	var zero p4ApprovalState
	s.mu.Lock()
	s.loads++
	rec, ok := s.records[id]
	err := s.err
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return flow.Suspension{}, zero, false, err
	}
	if err != nil {
		return flow.Suspension{}, zero, false, err
	}
	if !ok {
		return flow.Suspension{}, zero, false, nil
	}
	return rec.susp, rec.state, true, nil
}

func (s *p4ApprovalStore) put(id string, susp flow.Suspension, state p4ApprovalState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[id] = p4ApprovalRecord{susp: susp, state: state}
}

func (s *p4ApprovalStore) tamper(id string, fn func(*flow.Suspension)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok {
		return
	}
	fn(&rec.susp)
	s.records[id] = rec
}

func (s *p4ApprovalStore) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *p4ApprovalStore) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

type p4ApprovalFixture struct {
	wf       *flow.Flow[p4ApprovalState]
	store    *p4ApprovalStore
	audit    *testkit.Recorder
	executed atomic.Int32
	clockMu  sync.Mutex
	now      time.Time
}

func p4ApprovalRequester() gobellim.Principal {
	return gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"agent"}}
}

func p4ApprovalApprover() gobellim.Principal {
	return gobellim.Principal{UserID: "m-1", Tenant: "acme", Roles: []string{"manager"}}
}

func p4ApprovalAuthz(_ context.Context, p gobellim.Principal, permission string, r gobellim.Resource) (bool, error) {
	if p.Tenant == "" || r.TenantID == "" || p.Tenant != r.TenantID {
		return false, nil
	}
	switch permission {
	case "refund:approve":
		return p.HasRole("manager"), nil
	case "refund:action":
		return p.HasRole("agent"), nil
	default:
		return false, nil
	}
}

func p4NewApprovalFixture(t *testing.T) *p4ApprovalFixture {
	t.Helper()
	f := &p4ApprovalFixture{
		store: p4NewApprovalStore(),
		audit: &testkit.Recorder{},
		now:   time.Unix(1700000000, 0),
	}
	wf, err := flow.New[p4ApprovalState]("p4-refund",
		flow.WithAuthorizer(gobellim.AuthorizerFunc(p4ApprovalAuthz)),
		flow.WithAudit(f.audit),
		flow.WithTTL(time.Minute),
		flow.WithClock(func() time.Time {
			f.clockMu.Lock()
			defer f.clockMu.Unlock()
			return f.now
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("prepare", func(_ context.Context, _ gobellim.Principal, s *p4ApprovalState) error {
		s.OrderID = "ORD-SECRET-1001"
		s.Secret = "STATE-SECRET-777"
		return nil
	})
	wf.Approve("manager", flow.ApproveConfig[p4ApprovalState]{
		Permission:       "refund:approve",
		ActionPermission: "refund:action",
		FourEyes:         true,
		Card: func(context.Context, gobellim.Principal, p4ApprovalState) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool:      "orders.refund",
				Operation: gobellim.Write,
				Args:      json.RawMessage(`{"order_id":"<h1>","cents":4900}`),
				Reason:    "refund requested",
			}, nil
		},
		Target: func(_ context.Context, p gobellim.Principal, s p4ApprovalState) (gobellim.Resource, error) {
			return gobellim.Resource{Type: "order", ID: s.OrderID, TenantID: p.Tenant}, nil
		},
	})
	wf.Step("execute", func(_ context.Context, _ gobellim.Principal, s *p4ApprovalState) error {
		s.Executed = true
		f.executed.Add(1)
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	f.wf = wf
	return f
}

func (f *p4ApprovalFixture) suspend(t *testing.T, id string) flow.Result[p4ApprovalState] {
	t.Helper()
	res, err := f.wf.Run(context.Background(), p4ApprovalRequester(), p4ApprovalState{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != flow.Suspended || res.Suspension == nil {
		t.Fatalf("status=%v susp=%v, want suspended", res.Status, res.Suspension)
	}
	f.store.put(id, *res.Suspension, res.State)
	return res
}

func (f *p4ApprovalFixture) advance(d time.Duration) {
	f.clockMu.Lock()
	defer f.clockMu.Unlock()
	f.now = f.now.Add(d)
}

func (f *p4ApprovalFixture) handler(t *testing.T, auth func(*http.Request) (gobellim.Principal, error), opts ...func(*httpapproval.Config[p4ApprovalState])) *httpapproval.Handler[p4ApprovalState] {
	t.Helper()
	cfg := httpapproval.Config[p4ApprovalState]{
		Flow:         f.wf,
		Store:        f.store,
		Authenticate: auth,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	h, err := httpapproval.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func p4ApprovalAuthAs(p gobellim.Principal) func(*http.Request) (gobellim.Principal, error) {
	return func(*http.Request) (gobellim.Principal, error) { return p, nil }
}

func p4ApprovalRequest(method, id string, body io.Reader) *http.Request {
	req := httptest.NewRequestWithContext(context.Background(), method, "/approvals/x/approve", body)
	req.SetPathValue("id", id)
	return req
}

func p4ApprovalServe(h func(http.ResponseWriter, *http.Request), req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func p4ApprovalAssertHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
}

func p4ApprovalAssertError(t *testing.T, rec *httptest.ResponseRecorder, status int, msg string, forbidden ...string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, status, rec.Body.String())
	}
	p4ApprovalAssertHeaders(t, rec)
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	if len(got) != 1 || got["error"] != msg {
		t.Fatalf("error body = %v, want only error=%q", got, msg)
	}
	body := rec.Body.String()
	for _, s := range forbidden {
		if s != "" && strings.Contains(body, s) {
			t.Fatalf("response leaked %q: %s", s, body)
		}
	}
}

func TestP4HTTPApprovalMethodIDAndBodyPentest(t *testing.T) {
	f := p4NewApprovalFixture(t)
	f.suspend(t, "appr-1")
	h := f.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions} {
		for name, handler := range map[string]func(http.ResponseWriter, *http.Request){"approve": h.Approve, "reject": h.Reject} {
			t.Run(method+"/"+name, func(t *testing.T) {
				rec := p4ApprovalServe(handler, p4ApprovalRequest(method, "appr-1", nil))
				p4ApprovalAssertError(t, rec, http.StatusMethodNotAllowed, "method not allowed")
				if got := rec.Header().Get("Allow"); got != http.MethodPost {
					t.Fatalf("Allow = %q, want POST", got)
				}
			})
		}
	}
	if f.store.loadCount() != 0 || f.executed.Load() != 0 {
		t.Fatalf("non-POST reached store/flow: loads=%d executed=%d", f.store.loadCount(), f.executed.Load())
	}

	badIDs := []string{
		"", "a/b", "../x", "..%2F", `a\b`, "a b", "a\tb", "a\nb", "a\rb", "a\x00b",
		"é", "appr;drop", ".", "..", strings.Repeat("a", 129),
	}
	for _, id := range badIDs {
		t.Run("bad id "+id, func(t *testing.T) {
			rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, id, nil))
			p4ApprovalAssertError(t, rec, http.StatusBadRequest, "bad request", id)
		})
	}
	if f.store.loadCount() != 0 {
		t.Fatalf("invalid ids reached store %d times", f.store.loadCount())
	}

	badBodies := []string{
		`{}`, `{"verdict":"approve"}`, `{"decision":"reject"}`,
		`{"nonce":"n"}`, `{"PendingAction":{"nonce":"n"}}`,
		`{"args":{"order_id":"ORD-SECRET-1001"}}`,
		`{"card":{"tool":"orders.refund"}}`, " ", "\n", "\x00\x01",
	}
	for _, body := range badBodies {
		for _, chunked := range []bool{false, true} {
			name := fmt.Sprintf("body %.10q chunked=%v", body, chunked)
			t.Run(name, func(t *testing.T) {
				var req *http.Request
				if chunked {
					req = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/approvals/x/approve", p4OpaqueReader{strings.NewReader(body)})
					req.SetPathValue("id", "appr-1")
					if req.ContentLength != -1 {
						t.Fatalf("ContentLength = %d, want -1", req.ContentLength)
					}
				} else {
					req = p4ApprovalRequest(http.MethodPost, "appr-1", strings.NewReader(body))
				}
				rec := p4ApprovalServe(h.Approve, req)
				p4ApprovalAssertError(t, rec, http.StatusBadRequest, "bad request", "STATE-SECRET-777", "ORD-SECRET-1001")
			})
		}
	}
	t.Run("content length positive empty body", func(t *testing.T) {
		req := p4ApprovalRequest(http.MethodPost, "appr-1", nil)
		req.ContentLength = 10
		rec := p4ApprovalServe(h.Approve, req)
		p4ApprovalAssertError(t, rec, http.StatusBadRequest, "bad request", "STATE-SECRET-777")
	})
	t.Run("content length zero with bytes smuggled", func(t *testing.T) {
		req := p4ApprovalRequest(http.MethodPost, "appr-1", strings.NewReader("x"))
		req.ContentLength = 0
		rec := p4ApprovalServe(h.Approve, req)
		p4ApprovalAssertError(t, rec, http.StatusBadRequest, "bad request", "STATE-SECRET-777")
	})
	if f.store.loadCount() != 0 || f.executed.Load() != 0 {
		t.Fatalf("body reached store/flow: loads=%d executed=%d", f.store.loadCount(), f.executed.Load())
	}

	t.Run("empty chunked body accepted", func(t *testing.T) {
		f2 := p4NewApprovalFixture(t)
		f2.suspend(t, "appr-1")
		h2 := f2.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/approvals/x/approve", p4OpaqueReader{strings.NewReader("")})
		req.SetPathValue("id", "appr-1")
		if req.ContentLength != -1 {
			t.Fatalf("ContentLength = %d, want -1", req.ContentLength)
		}
		rec := p4ApprovalServe(h2.Approve, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
	})
}

type p4OpaqueReader struct{ io.Reader }

func TestP4HTTPApprovalAuthTenantRoleFourEyes(t *testing.T) {
	f := p4NewApprovalFixture(t)
	f.suspend(t, "appr-1")

	t.Run("missing authenticate is invalid config", func(t *testing.T) {
		_, err := httpapproval.New(httpapproval.Config[p4ApprovalState]{Flow: f.wf, Store: f.store})
		if !errors.Is(err, gobellim.ErrInvalidConfig) {
			t.Fatalf("err = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("auth error", func(t *testing.T) {
		h := f.handler(t, func(*http.Request) (gobellim.Principal, error) {
			return gobellim.Principal{}, errors.New("AUTH-SECRET-ERROR")
		})
		rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		p4ApprovalAssertError(t, rec, http.StatusUnauthorized, "unauthorized", "AUTH-SECRET-ERROR")
	})
	t.Run("invalid principal", func(t *testing.T) {
		h := f.handler(t, p4ApprovalAuthAs(gobellim.Principal{UserID: "m-1"}))
		rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		p4ApprovalAssertError(t, rec, http.StatusUnauthorized, "unauthorized")
	})
	if f.store.loadCount() != 0 {
		t.Fatalf("unauthenticated reached store: %d", f.store.loadCount())
	}

	cases := []struct {
		name string
		p    gobellim.Principal
	}{
		{"missing role", gobellim.Principal{UserID: "m-2", Tenant: "acme", Roles: []string{"viewer"}}},
		{"foreign tenant", gobellim.Principal{UserID: "m-2", Tenant: "other", Roles: []string{"manager"}}},
		{"four eyes same user", gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"agent", "manager"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f2 := p4NewApprovalFixture(t)
			f2.suspend(t, "appr-1")
			h := f2.handler(t, p4ApprovalAuthAs(tc.p))
			rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
			p4ApprovalAssertError(t, rec, http.StatusForbidden, "forbidden", "STATE-SECRET-777", "ORD-SECRET-1001", "<h1>")
			if f2.executed.Load() != 0 {
				t.Fatal("unauthorized approval executed the flow")
			}
		})
	}
}

func TestP4HTTPApprovalSuccessReplayTamperExpired(t *testing.T) {
	t.Run("approve masks card and replays", func(t *testing.T) {
		f := p4NewApprovalFixture(t)
		res := f.suspend(t, "appr-1")
		h := f.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))
		rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		p4ApprovalAssertHeaders(t, rec)
		body := rec.Body.String()
		for _, secret := range []string{"STATE-SECRET-777", "ORD-SECRET-1001", res.Suspension.Nonce, "\"pending\""} {
			if strings.Contains(body, secret) {
				t.Fatalf("response leaked %q: %s", secret, body)
			}
		}
		var decoded struct {
			Status string                `json:"status"`
			RunID  string                `json:"run_id"`
			Card   gobellim.ApprovalCard `json:"card"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Status != "done" || decoded.Card.Tool != "orders.refund" {
			t.Fatalf("decoded = %+v", decoded)
		}
		var cardArgs map[string]any
		if err := json.Unmarshal(decoded.Card.Args, &cardArgs); err != nil {
			t.Fatal(err)
		}
		if cardArgs["order_id"] != "<h1>" {
			t.Fatalf("card args = %s, want masked handle", decoded.Card.Args)
		}
		if f.executed.Load() != 1 {
			t.Fatalf("executed = %d, want 1", f.executed.Load())
		}
		replay := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		p4ApprovalAssertError(t, replay, http.StatusConflict, "conflict", "STATE-SECRET-777", "ORD-SECRET-1001")
		if f.executed.Load() != 1 {
			t.Fatalf("replay executed flow: %d", f.executed.Load())
		}
		p4ApprovalCheckAuditClean(t, f.audit.Events(), "STATE-SECRET-777", "ORD-SECRET-1001", res.Suspension.Nonce)
	})

	t.Run("reject then approve replay", func(t *testing.T) {
		f := p4NewApprovalFixture(t)
		f.suspend(t, "appr-1")
		h := f.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))
		rec := p4ApprovalServe(h.Reject, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("reject status = %d body=%s", rec.Code, rec.Body.String())
		}
		var decoded struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Status != "rejected" || f.executed.Load() != 0 {
			t.Fatalf("status=%q executed=%d", decoded.Status, f.executed.Load())
		}
		after := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		p4ApprovalAssertError(t, after, http.StatusConflict, "conflict")
		if f.executed.Load() != 0 {
			t.Fatal("approve after reject executed flow")
		}
	})

	t.Run("expired is 410", func(t *testing.T) {
		f := p4NewApprovalFixture(t)
		f.suspend(t, "appr-1")
		f.advance(2 * time.Minute)
		h := f.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))
		rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		p4ApprovalAssertError(t, rec, http.StatusGone, "gone", "STATE-SECRET-777", "ORD-SECRET-1001")
		if f.executed.Load() != 0 {
			t.Fatal("expired approval executed")
		}
	})

	t.Run("tampered suspension is 409", func(t *testing.T) {
		f := p4NewApprovalFixture(t)
		f.suspend(t, "appr-1")
		f.store.tamper("appr-1", func(s *flow.Suspension) { s.RunID = "tampered-run" })
		h := f.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))
		rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		p4ApprovalAssertError(t, rec, http.StatusConflict, "conflict", "STATE-SECRET-777", "ORD-SECRET-1001")
		if f.executed.Load() != 0 {
			t.Fatal("tampered approval executed")
		}
	})
}

func TestP4HTTPApprovalConcurrencyStoreErrorTimeout(t *testing.T) {
	t.Run("parallel decisions exactly one wins", func(t *testing.T) {
		f := p4NewApprovalFixture(t)
		f.suspend(t, "appr-1")
		h := f.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))
		const n = 16
		codes := make(chan int, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				handler := h.Approve
				if i%2 == 1 {
					handler = h.Reject
				}
				rec := p4ApprovalServe(handler, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
				codes <- rec.Code
			}(i)
		}
		wg.Wait()
		close(codes)
		ok, conflict := 0, 0
		for code := range codes {
			switch code {
			case http.StatusOK:
				ok++
			case http.StatusConflict:
				conflict++
			default:
				t.Fatalf("unexpected status %d", code)
			}
		}
		if ok != 1 || conflict != n-1 {
			t.Fatalf("ok=%d conflict=%d, want 1 and %d", ok, conflict, n-1)
		}
		if f.executed.Load() > 1 {
			t.Fatalf("flow executed %d times", f.executed.Load())
		}
	})

	t.Run("store error generic 500", func(t *testing.T) {
		f := p4NewApprovalFixture(t)
		f.suspend(t, "appr-1")
		f.store.fail(errors.New("STORE-EXPLODED-SECRET"))
		h := f.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))
		rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		p4ApprovalAssertError(t, rec, http.StatusInternalServerError, "internal error", "STORE-EXPLODED-SECRET", "STATE-SECRET-777", "ORD-SECRET-1001")
	})

	t.Run("canceled context does not execute", func(t *testing.T) {
		f := p4NewApprovalFixture(t)
		f.suspend(t, "appr-1")
		h := f.handler(t, p4ApprovalAuthAs(p4ApprovalApprover()))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/approvals/x/approve", nil)
		req.SetPathValue("id", "appr-1")
		rec := p4ApprovalServe(h.Approve, req)
		p4ApprovalAssertError(t, rec, http.StatusInternalServerError, "internal error", "STATE-SECRET-777", "ORD-SECRET-1001")
		if f.executed.Load() != 0 {
			t.Fatalf("canceled approval executed %d times", f.executed.Load())
		}
	})

	t.Run("timeout bounds load", func(t *testing.T) {
		release := make(chan struct{})
		blocking := p4BlockingStore{release: release}
		wf, err := flow.New[p4ApprovalState]("p4-blocking",
			flow.WithAuthorizer(gobellim.AuthorizerFunc(p4ApprovalAuthz)),
			flow.WithAudit(testkit.DiscardAudit()),
		)
		if err != nil {
			t.Fatal(err)
		}
		h, err := httpapproval.New(httpapproval.Config[p4ApprovalState]{
			Flow:         wf,
			Store:        blocking,
			Authenticate: p4ApprovalAuthAs(p4ApprovalApprover()),
			Timeout:      30 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		rec := p4ApprovalServe(h.Approve, p4ApprovalRequest(http.MethodPost, "appr-1", nil))
		close(release)
		p4ApprovalAssertError(t, rec, http.StatusInternalServerError, "internal error")
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("timeout took %s", elapsed)
		}
	})
}

type p4BlockingStore struct {
	release <-chan struct{}
}

func (s p4BlockingStore) Load(ctx context.Context, _ string) (flow.Suspension, p4ApprovalState, bool, error) {
	select {
	case <-ctx.Done():
		return flow.Suspension{}, p4ApprovalState{}, false, ctx.Err()
	case <-s.release:
		return flow.Suspension{}, p4ApprovalState{}, false, nil
	}
}

func p4ApprovalCheckAuditClean(t *testing.T, v any, forbidden ...string) {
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
