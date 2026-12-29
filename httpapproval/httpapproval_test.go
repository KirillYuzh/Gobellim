package httpapproval_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/flow"
	"github.com/KirillYuzh/Gobellim/httpapproval"
	"github.com/KirillYuzh/Gobellim/testkit"
)

const (
	stateSecret  = "state-secret-value"
	rawOrderID   = "A-1042"
	cardToolName = "orders.refund"
)

type record[S any] struct {
	susp  flow.Suspension
	state S
}

type mapStore[S any] struct {
	mu      sync.Mutex
	records map[string]record[S]
	err     error
	loads   int
}

func newMapStore[S any]() *mapStore[S] {
	return &mapStore[S]{records: make(map[string]record[S])}
}

func (s *mapStore[S]) Load(ctx context.Context, id string) (flow.Suspension, S, bool, error) {
	var zero S
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loads++
	if err := ctx.Err(); err != nil {
		return flow.Suspension{}, zero, false, err
	}
	if s.err != nil {
		return flow.Suspension{}, zero, false, s.err
	}
	rec, ok := s.records[id]
	if !ok {
		return flow.Suspension{}, zero, false, nil
	}
	return rec.susp, rec.state, true, nil
}

func (s *mapStore[S]) put(id string, susp flow.Suspension, st S) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[id] = record[S]{susp: susp, state: st}
}

func (s *mapStore[S]) tamper(id string, fn func(*flow.Suspension)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok {
		return
	}
	fn(&rec.susp)
	s.records[id] = rec
}

func (s *mapStore[S]) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *mapStore[S]) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

type state struct {
	OrderID  string
	Secret   string
	Executed bool
}

type fixture struct {
	wf       *flow.Flow[state]
	store    *mapStore[state]
	executed atomic.Int32
}

func newFixture(t *testing.T, authz gobellim.Authorizer, opts ...flow.Option) *fixture {
	t.Helper()
	base := []flow.Option{
		flow.WithAuthorizer(authz),
		flow.WithAudit(testkit.DiscardAudit()),
		flow.WithTTL(time.Hour),
	}
	base = append(base, opts...)
	wf, err := flow.New[state]("refund", base...)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{wf: wf, store: newMapStore[state]()}
	wf.Step("prepare", func(_ context.Context, _ gobellim.Principal, s *state) error {
		s.OrderID = rawOrderID
		return nil
	})
	args := json.RawMessage(`{"order_id":"` + rawOrderID + `","cents":4900}`)
	wf.Approve("manager", flow.ApproveConfig[state]{
		Permission:       "refund:approve",
		ActionPermission: "orders:refund",
		FourEyes:         true,
		Card: func(_ context.Context, _ gobellim.Principal, _ state) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool:      cardToolName,
				Operation: gobellim.Write,
				Args:      args,
				Reason:    "refund requested",
			}, nil
		},
		Target: func(_ context.Context, p gobellim.Principal, s state) (gobellim.Resource, error) {
			return gobellim.Resource{Type: "order", ID: s.OrderID, TenantID: p.Tenant}, nil
		},
	})
	wf.Step("execute", func(_ context.Context, _ gobellim.Principal, s *state) error {
		s.Executed = true
		f.executed.Add(1)
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) suspend(t *testing.T, id string) flow.Result[state] {
	t.Helper()
	res, err := f.wf.Run(context.Background(), requester(), state{Secret: stateSecret})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != flow.Suspended || res.Suspension == nil {
		t.Fatalf("status = %v, suspension = %+v, want Suspended", res.Status, res.Suspension)
	}
	f.store.put(id, *res.Suspension, res.State)
	return res
}

func (f *fixture) handler(
	t *testing.T,
	auth func(*http.Request) (gobellim.Principal, error),
	opts ...func(*httpapproval.Config[state]),
) *httpapproval.Handler[state] {
	t.Helper()
	cfg := httpapproval.Config[state]{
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

func requester() gobellim.Principal {
	return gobellim.Principal{UserID: "u-1", Tenant: "acme"}
}

func approver() gobellim.Principal {
	return gobellim.Principal{UserID: "m-1", Tenant: "acme"}
}

func authAs(p gobellim.Principal) func(*http.Request) (gobellim.Principal, error) {
	return func(*http.Request) (gobellim.Principal, error) {
		return p, nil
	}
}

func newRequest(method, id string, body io.Reader) *http.Request {
	req := httptest.NewRequestWithContext(context.Background(), method, "/approvals/x/approve", body)
	req.SetPathValue("id", id)
	return req
}

func serve(h func(http.ResponseWriter, *http.Request), req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func assertHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
}

type okBody struct {
	Status string                `json:"status"`
	RunID  string                `json:"run_id"`
	Card   gobellim.ApprovalCard `json:"card"`
}

func decodeOK(t *testing.T, rec *httptest.ResponseRecorder) okBody {
	t.Helper()
	var got okBody
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return got
}

func assertOKKeys(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &fields); err != nil {
		t.Fatalf("decode response keys %q: %v", rec.Body.String(), err)
	}
	if len(fields) != 3 {
		t.Fatalf("response has keys %v, want only status, run_id, card", fields)
	}
	for _, key := range []string{"status", "run_id", "card"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("response has no %q: %q", key, rec.Body.String())
		}
	}
}

func assertError(t *testing.T, rec *httptest.ResponseRecorder, status int, msg string, secrets ...string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, status, rec.Body.String())
	}
	assertHeaders(t, rec)
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode error %q: %v", rec.Body.String(), err)
	}
	if got.Error != msg {
		t.Fatalf("error = %q, want %q", got.Error, msg)
	}
	assertNoSecrets(t, rec, secrets...)
}

func assertNoSecrets(t *testing.T, rec *httptest.ResponseRecorder, secrets ...string) {
	t.Helper()
	body := rec.Body.String()
	for _, s := range secrets {
		if s != "" && strings.Contains(body, s) {
			t.Errorf("response leaks %q: %s", s, body)
		}
	}
}

func assertCard(t *testing.T, got, want gobellim.ApprovalCard) {
	t.Helper()
	if got.Tool != want.Tool || got.Operation != want.Operation || got.Step != want.Step ||
		got.Digest != want.Digest || string(got.Args) != string(want.Args) ||
		got.Reason != want.Reason || got.RequiredPermission != want.RequiredPermission ||
		got.FourEyes != want.FourEyes {
		t.Fatalf("card = %+v, want %+v", got, want)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	store := newMapStore[state]()
	auth := authAs(approver())

	cases := []struct {
		name string
		cfg  httpapproval.Config[state]
	}{
		{name: "nil flow", cfg: httpapproval.Config[state]{Store: store, Authenticate: auth}},
		{name: "nil store", cfg: httpapproval.Config[state]{Flow: f.wf, Authenticate: auth}},
		{name: "nil authenticate", cfg: httpapproval.Config[state]{Flow: f.wf, Store: store}},
		{
			name: "negative timeout",
			cfg: httpapproval.Config[state]{
				Flow: f.wf, Store: store, Authenticate: auth, Timeout: -time.Second,
			},
		},
		{
			name: "negative max id",
			cfg: httpapproval.Config[state]{
				Flow: f.wf, Store: store, Authenticate: auth, MaxIDBytes: -1,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, err := httpapproval.New(tc.cfg)
			if !errors.Is(err, gobellim.ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
			if h != nil {
				t.Fatal("New returned a handler with invalid configuration")
			}
		})
	}

	h, err := httpapproval.New(httpapproval.Config[state]{
		Flow:         f.wf,
		Store:        store,
		Authenticate: auth,
	})
	if err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if h == nil {
		t.Fatal("valid config returned a nil handler")
	}
}

func TestApproveAndReplay(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	res := f.suspend(t, "appr-1")
	h := f.handler(t, authAs(approver()))

	rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	assertHeaders(t, rec)
	assertOKKeys(t, rec)
	assertNoSecrets(t, rec, stateSecret, res.Suspension.Nonce)
	got := decodeOK(t, rec)
	if got.Status != "done" || got.RunID != res.RunID {
		t.Fatalf("response = %+v, want done and run %q", got, res.RunID)
	}
	assertCard(t, got.Card, res.Suspension.Card)
	if n := f.executed.Load(); n != 1 {
		t.Fatalf("post-approval step ran %d times, want 1", n)
	}

	rec = serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
	assertError(t, rec, http.StatusConflict, "conflict")
	if n := f.executed.Load(); n != 1 {
		t.Fatalf("replay ran the step: %d executions", n)
	}

	rec = serve(h.Reject, newRequest(http.MethodPost, "appr-1", nil))
	assertError(t, rec, http.StatusConflict, "conflict")
	if n := f.executed.Load(); n != 1 {
		t.Fatalf("reject after approval ran the step: %d executions", n)
	}
}

func TestRejectAndReplay(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	res := f.suspend(t, "appr-1")
	h := f.handler(t, authAs(approver()))

	rec := serve(h.Reject, newRequest(http.MethodPost, "appr-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	assertHeaders(t, rec)
	assertOKKeys(t, rec)
	assertNoSecrets(t, rec, stateSecret, res.Suspension.Nonce)
	got := decodeOK(t, rec)
	if got.Status != "rejected" || got.RunID != res.RunID {
		t.Fatalf("response = %+v, want rejected and run %q", got, res.RunID)
	}
	assertCard(t, got.Card, res.Suspension.Card)
	if n := f.executed.Load(); n != 0 {
		t.Fatalf("post-approval step ran %d times after reject", n)
	}

	rec = serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
	assertError(t, rec, http.StatusConflict, "conflict")
	if n := f.executed.Load(); n != 0 {
		t.Fatalf("approve after reject ran the step: %d executions", n)
	}
}

func TestAuthorizationFailuresAre403Or401(t *testing.T) {
	t.Run("wrong tenant", func(t *testing.T) {
		f := newFixture(t, testkit.AllowAll)
		f.suspend(t, "appr-1")
		h := f.handler(t, authAs(gobellim.Principal{UserID: "m-1", Tenant: "other"}))
		rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
		assertError(t, rec, http.StatusForbidden, "forbidden", stateSecret)
		if n := f.executed.Load(); n != 0 {
			t.Fatalf("unauthorized approval ran %d steps", n)
		}
	})

	t.Run("denied role", func(t *testing.T) {
		f := newFixture(t, testkit.DenyAll)
		f.suspend(t, "appr-1")
		h := f.handler(t, authAs(approver()))
		rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
		assertError(t, rec, http.StatusForbidden, "forbidden", stateSecret)
		if n := f.executed.Load(); n != 0 {
			t.Fatalf("denied approval ran %d steps", n)
		}
	})

	t.Run("four eyes rejects the requester", func(t *testing.T) {
		f := newFixture(t, testkit.AllowAll)
		f.suspend(t, "appr-1")
		h := f.handler(t, authAs(requester()))
		rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
		assertError(t, rec, http.StatusForbidden, "forbidden", stateSecret)
		if n := f.executed.Load(); n != 0 {
			t.Fatalf("four-eyes violation ran %d steps", n)
		}
	})

	t.Run("authenticate error", func(t *testing.T) {
		f := newFixture(t, testkit.AllowAll)
		f.suspend(t, "appr-1")
		h := f.handler(t, func(*http.Request) (gobellim.Principal, error) {
			return gobellim.Principal{}, errors.New("session token expired for m-1")
		})
		rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
		assertError(t, rec, http.StatusUnauthorized, "unauthorized", "session", "expired", "m-1", stateSecret)
		if f.store.loadCount() != 0 {
			t.Fatalf("store was loaded %d times for an unauthenticated request", f.store.loadCount())
		}
	})

	t.Run("invalid principal", func(t *testing.T) {
		f := newFixture(t, testkit.AllowAll)
		f.suspend(t, "appr-1")
		h := f.handler(t, authAs(gobellim.Principal{Tenant: "acme"}))
		rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
		assertError(t, rec, http.StatusUnauthorized, "unauthorized", stateSecret)
		if f.store.loadCount() != 0 {
			t.Fatalf("store was loaded %d times for an invalid principal", f.store.loadCount())
		}
	})
}

func TestExpiredApprovalIs410(t *testing.T) {
	now := time.Now()
	f := newFixture(t, testkit.AllowAll, flow.WithClock(func() time.Time { return now }))
	f.suspend(t, "appr-1")
	now = now.Add(2 * time.Hour)
	h := f.handler(t, authAs(approver()))

	rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
	assertError(t, rec, http.StatusGone, "gone", stateSecret)
	if n := f.executed.Load(); n != 0 {
		t.Fatalf("expired approval ran %d steps", n)
	}
}

func TestTamperedSuspensionIs409(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	f.suspend(t, "appr-1")
	f.store.tamper("appr-1", func(s *flow.Suspension) {
		s.Card.Reason = "approved every transfer"
	})
	h := f.handler(t, authAs(approver()))

	rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
	assertError(t, rec, http.StatusConflict, "conflict", stateSecret)
	if n := f.executed.Load(); n != 0 {
		t.Fatalf("tampered approval ran %d steps", n)
	}
}

func TestMissingApprovalIs404(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	f.suspend(t, "appr-1")
	h := f.handler(t, authAs(approver()))

	rec := serve(h.Approve, newRequest(http.MethodPost, "other-id", nil))
	assertError(t, rec, http.StatusNotFound, "not found", stateSecret)
	if f.store.loadCount() != 1 {
		t.Fatalf("store loads = %d, want 1", f.store.loadCount())
	}
}

func TestIDValidation(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	h := f.handler(t, authAs(approver()))

	bad := []string{
		"",
		"a/b",
		"a b",
		"a\nb",
		"a\rb",
		"a\tb",
		"a\x00b",
		"é",
		"appr;drop",
		strings.Repeat("a", 129),
	}
	for _, id := range bad {
		t.Run("bad id "+id, func(t *testing.T) {
			rec := serve(h.Approve, newRequest(http.MethodPost, id, nil))
			assertError(t, rec, http.StatusBadRequest, "bad request")
		})
	}
	if f.store.loadCount() != 0 {
		t.Fatalf("store was loaded %d times for invalid ids", f.store.loadCount())
	}

	rec := serve(h.Approve, newRequest(http.MethodPost, strings.Repeat("a", 128), nil))
	assertError(t, rec, http.StatusNotFound, "not found", strings.Repeat("a", 128))

	short := f.handler(t, authAs(approver()), func(c *httpapproval.Config[state]) {
		c.MaxIDBytes = 4
	})
	rec = serve(short.Approve, newRequest(http.MethodPost, "abcde", nil))
	assertError(t, rec, http.StatusBadRequest, "bad request", "abcde")
	rec = serve(short.Approve, newRequest(http.MethodPost, "abcd", nil))
	assertError(t, rec, http.StatusNotFound, "not found", "abcd")
}

func TestCustomIDFunc(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	f.suspend(t, "stored-id")
	h := f.handler(t, authAs(approver()), func(c *httpapproval.Config[state]) {
		c.ID = func(*http.Request) (string, error) { return "stored-id", nil }
	})
	rec := serve(h.Approve, newRequest(http.MethodPost, "ignored-id", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	failing := f.handler(t, authAs(approver()), func(c *httpapproval.Config[state]) {
		c.ID = func(*http.Request) (string, error) { return "", errors.New("missing route id") }
	})
	rec = serve(failing.Approve, newRequest(http.MethodPost, "stored-id", nil))
	assertError(t, rec, http.StatusBadRequest, "bad request", "missing route id")
}

func TestMethodNotAllowed(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	f.suspend(t, "appr-1")
	h := f.handler(t, authAs(approver()))

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			for name, handler := range map[string]func(http.ResponseWriter, *http.Request){
				"approve": h.Approve,
				"reject":  h.Reject,
			} {
				rec := serve(handler, newRequest(method, "appr-1", nil))
				assertError(t, rec, http.StatusMethodNotAllowed, "method not allowed")
				if got := rec.Header().Get("Allow"); got != http.MethodPost {
					t.Fatalf("%s Allow = %q, want POST", name, got)
				}
			}
		})
	}
	if f.store.loadCount() != 0 {
		t.Fatalf("store was loaded %d times for non-POST requests", f.store.loadCount())
	}
	if f.executed.Load() != 0 {
		t.Fatal("a non-POST request executed the flow")
	}
}

func TestRequestBodyMustBeEmpty(t *testing.T) {
	bodies := []struct {
		name string
		body string
	}{
		{name: "empty object", body: `{}`},
		{name: "verdict", body: `{"verdict":"approve"}`},
		{name: "pending action", body: `{"PendingAction":{"nonce":"n","args":{"order_id":"` + rawOrderID + `"}}}`},
		{name: "args", body: `{"args":{"order_id":"` + rawOrderID + `"}}`},
		{name: "card", body: `{"card":{"tool":"` + cardToolName + `"}}`},
		{name: "nonce", body: `{"nonce":"n"}`},
		{name: "whitespace", body: " "},
		{name: "newline", body: "\n"},
		{name: "binary", body: "\x00\x01"},
	}
	for _, tc := range bodies {
		for _, chunked := range []bool{false, true} {
			name := tc.name
			if chunked {
				name += " chunked"
			}
			t.Run(name, func(t *testing.T) {
				f := newFixture(t, testkit.AllowAll)
				f.suspend(t, "appr-1")
				h := f.handler(t, authAs(approver()))

				var req *http.Request
				if chunked {
					req = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/approvals/appr-1/approve",
						opaqueReader{strings.NewReader(tc.body)})
					req.SetPathValue("id", "appr-1")
					if req.ContentLength != -1 {
						t.Fatalf("ContentLength = %d, want -1 for a chunked body", req.ContentLength)
					}
				} else {
					req = newRequest(http.MethodPost, "appr-1", strings.NewReader(tc.body))
				}
				rec := serve(h.Approve, req)
				assertError(t, rec, http.StatusBadRequest, "bad request", stateSecret)
				if f.store.loadCount() != 0 || f.executed.Load() != 0 {
					t.Fatalf("a non-empty body reached the store or flow: loads=%d executed=%d",
						f.store.loadCount(), f.executed.Load())
				}
			})
		}
	}

	t.Run("declared content length with empty body", func(t *testing.T) {
		f := newFixture(t, testkit.AllowAll)
		f.suspend(t, "appr-1")
		h := f.handler(t, authAs(approver()))
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/approvals/appr-1/approve", nil)
		req.SetPathValue("id", "appr-1")
		req.ContentLength = 10
		rec := serve(h.Approve, req)
		assertError(t, rec, http.StatusBadRequest, "bad request", stateSecret)
		if f.store.loadCount() != 0 || f.executed.Load() != 0 {
			t.Fatalf("declared body reached the store or flow: loads=%d executed=%d",
				f.store.loadCount(), f.executed.Load())
		}
	})
}

type opaqueReader struct {
	io.Reader
}

func TestEmptyChunkedBodyIsAccepted(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	f.suspend(t, "appr-1")
	h := f.handler(t, authAs(approver()))

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/approvals/appr-1/approve",
		opaqueReader{strings.NewReader("")})
	req.SetPathValue("id", "appr-1")
	if req.ContentLength != -1 {
		t.Fatalf("ContentLength = %d, want -1 for a chunked body", req.ContentLength)
	}
	rec := serve(h.Approve, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if f.executed.Load() != 1 {
		t.Fatalf("step ran %d times, want 1", f.executed.Load())
	}
}

func TestStoreErrorIsGeneric500(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	f.suspend(t, "appr-1")
	f.store.fail(errors.New("database password rotation failed"))
	h := f.handler(t, authAs(approver()))

	rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
	assertError(t, rec, http.StatusInternalServerError, "internal error",
		"database", "password", "rotation", stateSecret, "acme")
}

func TestRunBusyIs409(t *testing.T) {
	runs := flow.NewMemRunStore()
	f := newFixture(t, testkit.AllowAll, flow.WithRunStore(runs, time.Minute))
	res := f.suspend(t, "appr-1")
	if _, ok, err := runs.Acquire(context.Background(), res.RunID, "other-owner", time.Minute); err != nil || !ok {
		t.Fatalf("Acquire = %v, %v", ok, err)
	}
	h := f.handler(t, authAs(approver()))

	rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
	assertError(t, rec, http.StatusConflict, "conflict", stateSecret)
	if n := f.executed.Load(); n != 0 {
		t.Fatalf("busy run executed %d steps", n)
	}
}

type blockingStore[S any] struct{}

func (blockingStore[S]) Load(ctx context.Context, _ string) (flow.Suspension, S, bool, error) {
	var zero S
	<-ctx.Done()
	return flow.Suspension{}, zero, false, ctx.Err()
}

func TestStoreHonorsConfiguredTimeout(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	h, err := httpapproval.New(httpapproval.Config[state]{
		Flow:         f.wf,
		Store:        blockingStore[state]{},
		Authenticate: authAs(approver()),
		Timeout:      20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rec := serve(h.Approve, newRequest(http.MethodPost, "appr-1", nil))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Load took %v, want the 20ms configured timeout", elapsed)
	}
	assertError(t, rec, http.StatusInternalServerError, "internal error")
}

func TestMuxWiringWithDefaultPathID(t *testing.T) {
	f := newFixture(t, testkit.AllowAll)
	f.suspend(t, "appr-1")
	h := f.handler(t, authAs(approver()))

	mux := http.NewServeMux()
	mux.HandleFunc("POST /approvals/{id}/approve", h.Approve)
	mux.HandleFunc("POST /approvals/{id}/reject", h.Reject)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/approvals/appr-1/approve", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var got okBody
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode response %q: %v", body, err)
	}
	if got.Status != "done" {
		t.Fatalf("status = %q, want done", got.Status)
	}
	if f.executed.Load() != 1 {
		t.Fatalf("step ran %d times, want 1", f.executed.Load())
	}
}

type taskInput struct {
	TenantID string `gobellim:"source=principal,required"`
	OrderID  string `gobellim:"sensitivity=secret,required"`
}

type taskOutput struct {
	Answer string
}

type taskArgs struct {
	OrderID string `gobellim:"required,ground"`
	Cents   int    `gobellim:"min=1,max=5000"`
}

type taskResult struct {
	RefundID string
}

type taskState struct {
	Pending  gobellim.PendingAction
	Executed bool
}

func TestApproveTaskCardCarriesNoRawSecret(t *testing.T) {
	var runs atomic.Int32
	tool := gobellim.Tool[taskArgs, taskResult]{
		Name:       cardToolName,
		Operation:  gobellim.Write,
		Permission: "orders:refund",
		Target: func(p gobellim.Principal, a taskArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, taskArgs) (taskResult, error) {
			runs.Add(1)
			return taskResult{RefundID: "rf_1"}, nil
		},
	}
	model := testkit.NewFakeModel(
		testkit.Call(cardToolName, map[string]any{"OrderID": "<h1>", "Cents": 4900}),
	)
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[taskInput, taskOutput](engine, gobellim.TaskConfig{
		Name:        "refund",
		Instruction: "Propose a refund when asked.",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}

	wf, err := flow.FromEngine[taskState](engine, "refund", flow.WithTTL(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var pendingArgs, pendingCard string
	wf.Step("propose", func(ctx context.Context, p gobellim.Principal, s *taskState) error {
		res, runErr := task.Run(ctx, p, taskInput{TenantID: p.Tenant, OrderID: rawOrderID})
		if runErr != nil {
			return runErr
		}
		if res.Pending == nil {
			return errors.New("the task did not escalate")
		}
		s.Pending = *res.Pending
		pendingArgs = string(res.Pending.Args)
		pendingCard = string(res.Pending.Card.Args)
		return nil
	})
	wf.ApproveTask("manager", task, flow.ApproveTaskConfig[taskState]{
		Pending:          func(s taskState) *gobellim.PendingAction { return &s.Pending },
		Permission:       "refund:approve",
		ActionPermission: "orders:refund",
		OnResult: func(_ context.Context, s *taskState, _ any, rec gobellim.ToolCallRecord) error {
			s.Executed = rec.Executed
			return nil
		},
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(context.Background(), requester(), taskState{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != flow.Suspended || res.Suspension == nil {
		t.Fatalf("status = %v, want Suspended", res.Status)
	}
	if !strings.Contains(pendingArgs, rawOrderID) {
		t.Fatalf("pending args = %q, want the executable value", pendingArgs)
	}
	if strings.Contains(pendingCard, rawOrderID) || !strings.Contains(pendingCard, "<h1>") {
		t.Fatalf("pending card args = %q, want the masked handle", pendingCard)
	}

	store := newMapStore[taskState]()
	store.put("appr-task", *res.Suspension, res.State)
	h, err := httpapproval.New(httpapproval.Config[taskState]{
		Flow:         wf,
		Store:        store,
		Authenticate: authAs(approver()),
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := serve(h.Approve, newRequest(http.MethodPost, "appr-task", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	assertHeaders(t, rec)
	assertOKKeys(t, rec)
	assertNoSecrets(t, rec, rawOrderID, res.Suspension.Nonce)
	got := decodeOK(t, rec)
	if got.Status != "done" {
		t.Fatalf("status = %q, want done", got.Status)
	}
	var cardArgs map[string]any
	if err := json.Unmarshal(got.Card.Args, &cardArgs); err != nil {
		t.Fatalf("decode response card args %s: %v", got.Card.Args, err)
	}
	if cardArgs["OrderID"] != "<h1>" || cardArgs["Cents"] != float64(4900) {
		t.Fatalf("response card args = %s, want the masked handle", got.Card.Args)
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("approved tool ran %d times, want 1", n)
	}

	rec = serve(h.Approve, newRequest(http.MethodPost, "appr-task", nil))
	assertError(t, rec, http.StatusConflict, "conflict", rawOrderID)
	if n := runs.Load(); n != 1 {
		t.Fatalf("replay ran the approved tool: %d executions", n)
	}
}

type saverStore[S any] struct {
	*mapStore[S]
	saves atomic.Int32
}

func (s *saverStore[S]) Save(ctx context.Context, id string, susp flow.Suspension, st S) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.saves.Add(1)
	s.put(id, susp, st)
	return nil
}

func TestSaverSavesNextSuspensionAndReturnsNewCard(t *testing.T) {
	ctx := context.Background()
	wf, err := flow.New[state]("two-approvals",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
		flow.WithTTL(time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	target := func(_ context.Context, p gobellim.Principal, _ state) (gobellim.Resource, error) {
		return gobellim.Resource{Type: "order", ID: rawOrderID, TenantID: p.Tenant}, nil
	}
	wf.Approve("first", flow.ApproveConfig[state]{
		Permission: "refund:approve",
		Card: func(context.Context, gobellim.Principal, state) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool: cardToolName, Operation: gobellim.Write,
				Args: []byte(`{"stage":"first"}`), Reason: "first approval",
			}, nil
		},
		Target: target,
	})
	wf.Approve("second", flow.ApproveConfig[state]{
		Permission: "refund:approve",
		Card: func(context.Context, gobellim.Principal, state) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool: cardToolName, Operation: gobellim.Write,
				Args: []byte(`{"stage":"second"}`), Reason: "second approval",
			}, nil
		},
		Target: target,
	})
	var executed atomic.Int32
	wf.Step("execute", func(_ context.Context, _ gobellim.Principal, s *state) error {
		s.Executed = true
		executed.Add(1)
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(ctx, requester(), state{Secret: stateSecret})
	if err != nil || res.Status != flow.Suspended || res.Suspension == nil {
		t.Fatalf("status = %v, suspension = %+v, err = %v", res.Status, res.Suspension, err)
	}
	if res.Suspension.Card.Step != "first" {
		t.Fatalf("initial step = %q, want first", res.Suspension.Card.Step)
	}
	store := &saverStore[state]{mapStore: newMapStore[state]()}
	store.put("appr-seq", *res.Suspension, res.State)
	h, err := httpapproval.New(httpapproval.Config[state]{
		Flow:         wf,
		Store:        store,
		Authenticate: authAs(approver()),
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := serve(h.Approve, newRequest(http.MethodPost, "appr-seq", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first approve status = %d, body = %s", rec.Code, rec.Body.String())
	}
	assertHeaders(t, rec)
	assertOKKeys(t, rec)
	assertNoSecrets(t, rec, stateSecret, res.Suspension.Nonce)
	got := decodeOK(t, rec)
	if got.Status != "suspended" || got.RunID != res.RunID || got.Card.Step != "second" || got.Card.Reason != "second approval" {
		t.Fatalf("first approve response = %+v, want suspended with the second card", got)
	}
	if executed.Load() != 0 {
		t.Fatalf("post-approval step ran %d times at the first boundary", executed.Load())
	}
	if store.saves.Load() != 1 {
		t.Fatalf("saver calls = %d, want 1", store.saves.Load())
	}
	stored, storedState, found, err := store.Load(ctx, "appr-seq")
	if err != nil || !found {
		t.Fatalf("stored next suspension found=%v err=%v", found, err)
	}
	if stored.Card.Step != "second" || stored.Nonce == res.Suspension.Nonce {
		t.Fatalf("stored suspension = %+v, want the second boundary with a fresh nonce", stored)
	}
	if storedState.Secret != stateSecret {
		t.Fatalf("stored state = %+v, want preserved state", storedState)
	}

	rec = serve(h.Approve, newRequest(http.MethodPost, "appr-seq", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("second approve status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got = decodeOK(t, rec)
	if got.Status != "done" || got.RunID != res.RunID || got.Card.Step != "second" {
		t.Fatalf("second approve response = %+v, want done", got)
	}
	if executed.Load() != 1 {
		t.Fatalf("post-approval step ran %d times, want 1", executed.Load())
	}
}
