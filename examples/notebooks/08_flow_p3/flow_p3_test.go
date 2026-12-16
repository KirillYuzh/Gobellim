package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/flow"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type securityState struct {
	Count      int
	Executions int
	Mode       string
}

var (
	secRequester = gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"requester"}}
	secApprover  = gobellim.Principal{UserID: "m-1", Tenant: "acme", Roles: []string{"approver"}}
)

func secApproval() flow.ApproveConfig[securityState] {
	return flow.ApproveConfig[securityState]{
		Permission: "approve:sec",
		Card: func(_ context.Context, _ gobellim.Principal, s securityState) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool:      "orders.refund",
				Operation: gobellim.Write,
				Args:      []byte(fmt.Sprintf(`{"mode":%q}`, s.Mode)),
			}, nil
		},
		Target: func(_ context.Context, p gobellim.Principal, _ securityState) (gobellim.Resource, error) {
			return gobellim.Resource{Type: "order", ID: "A-1", TenantID: p.Tenant}, nil
		},
	}
}

func secFlow(t *testing.T, store flow.RunStore, execute func(context.Context, *securityState) error) *flow.Flow[securityState] {
	t.Helper()
	opts := []flow.Option{
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	}
	if store != nil {
		opts = append(opts, flow.WithRunStore(store, time.Minute))
	}
	wf, err := flow.New[securityState]("security", opts...)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *securityState) error {
		s.Mode = "refund"
		s.Count = 1
		return nil
	})
	wf.Approve("manager", secApproval())
	wf.Step("execute", func(ctx context.Context, _ gobellim.Principal, s *securityState) error {
		s.Executions++
		if execute != nil {
			return execute(ctx, s)
		}
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	return wf
}

func secRunSuspended(t *testing.T, wf *flow.Flow[securityState]) flow.Result[securityState] {
	t.Helper()
	res, err := wf.Run(context.Background(), secRequester, securityState{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != flow.Suspended || res.Suspension == nil {
		t.Fatalf("status=%v suspension=%v, want Suspended", res.Status, res.Suspension)
	}
	return res
}

// faultStore wraps a MemRunStore and can inject a crash before or after a Save.
type faultStore struct {
	*flow.MemRunStore

	mu           sync.Mutex
	armed        bool
	skip         int
	saveThenFail bool
}

func (s *faultStore) arm(skip int, saveThenFail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = true
	s.skip = skip
	s.saveThenFail = saveThenFail
}

func (s *faultStore) disarm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = false
}

func (s *faultStore) Save(ctx context.Context, runID string, rec flow.RunRecord, lease flow.Lease) error {
	s.mu.Lock()
	fail := false
	if s.armed {
		if s.skip > 0 {
			s.skip--
		} else {
			s.armed = false
			fail = true
		}
	}
	saveThenFail := s.saveThenFail
	s.mu.Unlock()
	if !fail {
		return s.MemRunStore.Save(ctx, runID, rec, lease)
	}
	if saveThenFail {
		if err := s.MemRunStore.Save(ctx, runID, rec, lease); err != nil {
			return err
		}
		return fmt.Errorf("%w: injected crash after save", flow.ErrLeaseLost)
	}
	return fmt.Errorf("%w: injected crash before save", flow.ErrLeaseLost)
}

func requireHexKey(t *testing.T, name, key string) {
	t.Helper()
	if len(key) != 64 {
		t.Fatalf("%s key length=%d, want 64 hex chars: %q", name, len(key), key)
	}
	if _, err := hex.DecodeString(key); err != nil {
		t.Fatalf("%s key is not hex: %v (%q)", name, err, key)
	}
}

func requireUniqueKeys(t *testing.T, name string, keys []string) {
	t.Helper()
	seen := make(map[string]struct{}, len(keys))
	for i, key := range keys {
		requireHexKey(t, fmt.Sprintf("%s[%d]", name, i), key)
		if _, dup := seen[key]; dup {
			t.Fatalf("%s contains duplicate key at %d", name, i)
		}
		seen[key] = struct{}{}
	}
}

func cloneSuspensionForTest(s flow.Suspension) flow.Suspension {
	out := s
	out.Cursor = append([]flow.CursorFrame(nil), s.Cursor...)
	out.Proof = append([]byte(nil), s.Proof...)
	out.Card.Args = append([]byte(nil), s.Card.Args...)
	out.Card.Provenance = append([]gobellim.Provenance(nil), s.Card.Provenance...)
	out.Requester.Roles = append([]string(nil), s.Requester.Roles...)
	return out
}

// ── Branch ──────────────────────────────────────────────────────────────────

type branchState struct {
	Mode     string
	Count    int
	Init     int
	Path     []string
	Keys     []string
	IDs      []string
	Executed bool
}

func branchAppend(field *[]string, value string) { *field = append(*field, value) }

func branchApproval() flow.ApproveConfig[branchState] {
	return flow.ApproveConfig[branchState]{
		Permission: "approve:branch",
		Card: func(_ context.Context, _ gobellim.Principal, s branchState) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool:      "orders.refund",
				Operation: gobellim.Write,
				Args:      []byte(fmt.Sprintf(`{"mode":%q}`, s.Mode)),
			}, nil
		},
		Target: func(_ context.Context, p gobellim.Principal, _ branchState) (gobellim.Resource, error) {
			return gobellim.Resource{Type: "order", ID: "A-1", TenantID: p.Tenant}, nil
		},
	}
}

func TestBranchRoutesByCodeAndUnknownKeyFails(t *testing.T) {
	ctx := context.Background()
	audit := &testkit.Recorder{}
	wf, err := flow.New[branchState]("branch",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("start", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
		branchAppend(&s.Path, "start")
		return nil
	})
	wf.Branch("route",
		func(_ context.Context, _ gobellim.Principal, s branchState) (string, error) {
			return s.Mode, nil
		},
		map[string]func(*flow.Flow[branchState]){
			"left": func(c *flow.Flow[branchState]) {
				c.Step("l1", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
					branchAppend(&s.Path, "l1")
					return nil
				})
				c.Step("l2", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
					branchAppend(&s.Path, "l2")
					return nil
				})
			},
			"right": func(c *flow.Flow[branchState]) {
				c.Step("r1", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
					branchAppend(&s.Path, "r1")
					return nil
				})
			},
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	left, err := wf.Run(ctx, secRequester, branchState{Mode: "left"})
	if err != nil || left.Status != flow.Done || strings.Join(left.State.Path, ",") != "start,l1,l2" {
		t.Fatalf("left status=%v path=%v err=%v", left.Status, left.State.Path, err)
	}
	right, err := wf.Run(ctx, secRequester, branchState{Mode: "right"})
	if err != nil || right.Status != flow.Done || strings.Join(right.State.Path, ",") != "start,r1" {
		t.Fatalf("right status=%v path=%v err=%v", right.Status, right.State.Path, err)
	}

	bad, err := wf.Run(ctx, secRequester, branchState{Mode: "missing"})
	if err == nil || bad.Status != flow.Failed {
		t.Fatalf("unknown key status=%v err=%v, want Failed with error", bad.Status, err)
	}
	if !strings.Contains(err.Error(), "unknown case") {
		t.Fatalf("unknown key err=%q, want unknown case", err)
	}
	if strings.Join(bad.State.Path, ",") != "start" {
		t.Fatalf("unknown key path=%v, want pre-branch state preserved", bad.State.Path)
	}
	if audit.Count(gobellim.EventWorkflowFailed) == 0 {
		t.Fatal("unknown route did not emit workflow.failed")
	}

	sentinel := errors.New("route broke")
	failingAudit := &testkit.Recorder{}
	failing, err := flow.New[branchState]("branch",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(failingAudit),
	)
	if err != nil {
		t.Fatal(err)
	}
	failing.Branch("route",
		func(context.Context, gobellim.Principal, branchState) (string, error) {
			return "", sentinel
		},
		map[string]func(*flow.Flow[branchState]){
			"x": func(c *flow.Flow[branchState]) {
				c.Step("never", func(context.Context, gobellim.Principal, *branchState) error { return nil })
			},
		})
	out, err := failing.Run(ctx, secRequester, branchState{})
	if !errors.Is(err, sentinel) || out.Status != flow.Failed {
		t.Fatalf("route error status=%v err=%v, want Failed sentinel", out.Status, err)
	}
	if failingAudit.Count(gobellim.EventWorkflowFailed) == 0 {
		t.Fatal("route error did not emit workflow.failed")
	}
}

func TestBranchNestedApprovalResumesExactNode(t *testing.T) {
	ctx := context.Background()
	wf, err := flow.New[branchState]("nested",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("pre", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
		s.Init++
		branchAppend(&s.Path, "pre")
		return nil
	})
	wf.Branch("outer",
		func(context.Context, gobellim.Principal, branchState) (string, error) { return "one", nil },
		map[string]func(*flow.Flow[branchState]){
			"one": func(c *flow.Flow[branchState]) {
				c.Step("case-pre", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
					s.Count++
					branchAppend(&s.Path, "case-pre")
					return nil
				})
				c.Branch("inner",
					func(context.Context, gobellim.Principal, branchState) (string, error) { return "yes", nil },
					map[string]func(*flow.Flow[branchState]){
						"yes": func(d *flow.Flow[branchState]) {
							d.Step("inner-pre", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
								s.Init++
								branchAppend(&s.Path, "inner-pre")
								return nil
							})
							d.Approve("gate", branchApproval())
							d.Step("inner-post", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
								branchAppend(&s.Path, "inner-post")
								s.Executed = true
								return nil
							})
						},
					})
				c.Step("outer-post", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
					branchAppend(&s.Path, "outer-post")
					return nil
				})
			},
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(ctx, secRequester, branchState{})
	if err != nil || res.Status != flow.Suspended || res.Suspension == nil {
		t.Fatalf("run status=%v susp=%v err=%v", res.Status, res.Suspension, err)
	}
	if strings.Join(res.State.Path, ",") != "pre,case-pre,inner-pre" || res.State.Executed {
		t.Fatalf("state=%+v", res.State)
	}
	if len(res.Suspension.Cursor) != 3 ||
		res.Suspension.Cursor[0].Index != 1 ||
		res.Suspension.Cursor[1].Container != "outer" || res.Suspension.Cursor[1].Case != "one" || res.Suspension.Cursor[1].Index != 1 ||
		res.Suspension.Cursor[2].Container != "inner" || res.Suspension.Cursor[2].Case != "yes" || res.Suspension.Cursor[2].Index != 1 {
		t.Fatalf("cursor=%+v", res.Suspension.Cursor)
	}
	if res.Suspension.Card.Step != "gate" {
		t.Fatalf("card step=%q, want gate", res.Suspension.Card.Step)
	}

	out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
	if err != nil || out.Status != flow.Done {
		t.Fatalf("resume status=%v err=%v", out.Status, err)
	}
	if strings.Join(out.State.Path, ",") != "pre,case-pre,inner-pre,inner-post,outer-post" {
		t.Fatalf("resumed path=%v", out.State.Path)
	}
	if out.State.Init != 2 || out.State.Count != 1 || !out.State.Executed {
		t.Fatalf("pre-approval state re-ran: %+v", out.State)
	}
	if out.RunID == "" || out.RunID != res.RunID || out.RunID != res.Suspension.RunID {
		t.Fatalf("run id changed: run=%q resume=%q susp=%q", res.RunID, out.RunID, res.Suspension.RunID)
	}
	if _, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrReplay) {
		t.Fatalf("replay err=%v, want ErrReplay", err)
	}
}

func TestBranchPolicyDriftAndTenantChecks(t *testing.T) {
	ctx := context.Background()
	sealer, err := gobellim.NewSealer([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	build := func(permission string, fourEyes bool, targetTenant string, authz gobellim.Authorizer) *flow.Flow[branchState] {
		t.Helper()
		if authz == nil {
			authz = testkit.AllowAll
		}
		wf, err := flow.New[branchState]("policy",
			flow.WithAuthorizer(authz),
			flow.WithAudit(testkit.DiscardAudit()),
			flow.WithStore(flow.NewMemStore()),
			flow.WithSealer(sealer),
		)
		if err != nil {
			t.Fatal(err)
		}
		wf.Branch("route",
			func(context.Context, gobellim.Principal, branchState) (string, error) { return "only", nil },
			map[string]func(*flow.Flow[branchState]){
				"only": func(c *flow.Flow[branchState]) {
					c.Approve("gate", flow.ApproveConfig[branchState]{
						Permission: permission,
						FourEyes:   fourEyes,
						Card: func(_ context.Context, _ gobellim.Principal, s branchState) (gobellim.ApprovalCard, error) {
							return gobellim.ApprovalCard{
								Tool:      "orders.refund",
								Operation: gobellim.Write,
								Args:      []byte(`{"x":1}`),
							}, nil
						},
						Target: func(_ context.Context, _ gobellim.Principal, _ branchState) (gobellim.Resource, error) {
							if targetTenant == "" {
								return gobellim.Resource{Type: "order", ID: "A-1"}, nil
							}
							return gobellim.Resource{Type: "order", ID: "A-1", TenantID: targetTenant}, nil
						},
					})
					c.Step("post", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
						s.Executed = true
						return nil
					})
				},
			})
		if err := wf.Err(); err != nil {
			t.Fatal(err)
		}
		return wf
	}

	baseFlow := build("approve:policy", false, secRequester.Tenant, nil)
	res, err := baseFlow.Run(ctx, secRequester, branchState{})
	if err != nil || res.Status != flow.Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}

	deny := gobellim.AuthorizerFunc(func(context.Context, gobellim.Principal, string, gobellim.Resource) (bool, error) {
		return false, nil
	})
	attempts := []struct {
		name string
		wf   *flow.Flow[branchState]
		err  error
	}{
		{"permission changed", build("approve:policy-v2", false, secRequester.Tenant, nil), flow.ErrFlowDrift},
		{"four-eyes changed", build("approve:policy", true, secRequester.Tenant, nil), flow.ErrFlowDrift},
		{"target other tenant", build("approve:policy", false, "other", nil), flow.ErrUnauthorized},
		{"target tenant missing", build("approve:policy", false, "", nil), flow.ErrFlowDrift},
		{"approver denied", build("approve:policy", false, secRequester.Tenant, deny), flow.ErrUnauthorized},
	}
	for _, a := range attempts {
		t.Run(a.name, func(t *testing.T) {
			out, err := a.wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
			if !errors.Is(err, a.err) {
				t.Fatalf("err=%v, want %v", err, a.err)
			}
			_ = out
		})
	}
	t.Run("wrong tenant approver", func(t *testing.T) {
		wrong := gobellim.Principal{UserID: "m-1", Tenant: "other"}
		out, err := baseFlow.Resume(ctx, wrong, *res.Suspension, res.State, flow.VerdictApprove)
		if !errors.Is(err, flow.ErrUnauthorized) {
			t.Fatalf("status=%v err=%v, want ErrUnauthorized", out.Status, err)
		}
	})

	out, err := baseFlow.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
	if err != nil || out.Status != flow.Done || !out.State.Executed {
		t.Fatalf("valid resume status=%v state=%+v err=%v", out.Status, out.State, err)
	}
}

func TestSuspensionTamperingRejected(t *testing.T) {
	ctx := context.Background()
	var executed atomic.Int32
	wf, err := flow.New[branchState]("tamper",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Branch("route",
		func(context.Context, gobellim.Principal, branchState) (string, error) { return "only", nil },
		map[string]func(*flow.Flow[branchState]){
			"only": func(c *flow.Flow[branchState]) {
				c.Approve("gate", branchApproval())
				c.Step("post", func(context.Context, gobellim.Principal, *branchState) error {
					executed.Add(1)
					return nil
				})
			},
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, branchState{})
	if err != nil || res.Status != flow.Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}

	variants := []struct {
		name string
		mut  func(*flow.Suspension)
	}{
		{"proof changed", func(s *flow.Suspension) { s.Proof = append([]byte(nil), s.Proof...); s.Proof[0] ^= 0xff }},
		{"proof omitted", func(s *flow.Suspension) { s.Proof = nil }},
		{"cursor index changed", func(s *flow.Suspension) { s.Cursor[len(s.Cursor)-1].Index++ }},
		{"cursor emptied", func(s *flow.Suspension) { s.Cursor = nil }},
		{"run id changed", func(s *flow.Suspension) { s.RunID = "run_other" }},
		{"version changed", func(s *flow.Suspension) { s.Version++ }},
		{"nonce changed", func(s *flow.Suspension) { s.Nonce = "n_other" }},
		{"card digest changed", func(s *flow.Suspension) { s.Card.Digest = "forged" }},
		{"card permission changed", func(s *flow.Suspension) { s.Card.RequiredPermission = "approve:forged" }},
		{"card four-eyes changed", func(s *flow.Suspension) { s.Card.FourEyes = !s.Card.FourEyes }},
		{"card args changed", func(s *flow.Suspension) { s.Card.Args = []byte(`{"forged":true}`) }},
		{"requester changed", func(s *flow.Suspension) { s.Requester.UserID = "u-2" }},
		{"requester roles changed", func(s *flow.Suspension) { s.Requester.Roles = append(s.Requester.Roles, "admin") }},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			forged := cloneSuspensionForTest(*res.Suspension)
			v.mut(&forged)
			out, err := wf.Resume(ctx, secApprover, forged, res.State, flow.VerdictApprove)
			if !errors.Is(err, flow.ErrFlowDrift) {
				t.Fatalf("status=%v err=%v, want ErrFlowDrift", out.Status, err)
			}
			if executed.Load() != 0 {
				t.Fatalf("tampered resume executed the post step: %d", executed.Load())
			}
		})
	}

	out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
	if err != nil || out.Status != flow.Done || executed.Load() != 1 {
		t.Fatalf("valid resume status=%v executed=%d err=%v", out.Status, executed.Load(), err)
	}
}

func TestSuspensionCursorCannotRedirectToAnotherApproval(t *testing.T) {
	ctx := context.Background()
	var post atomic.Int32
	wf, err := flow.New[branchState]("redirect",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("pre", func(context.Context, gobellim.Principal, *branchState) error { return nil })
	wf.Approve("gate1", branchApproval())
	wf.Step("between", func(context.Context, gobellim.Principal, *branchState) error { return nil })
	wf.Approve("gate2", branchApproval())
	wf.Step("post", func(context.Context, gobellim.Principal, *branchState) error {
		post.Add(1)
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, branchState{})
	if err != nil || res.Status != flow.Suspended || res.Suspension.Card.Step != "gate1" {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}

	// gate2 is at root index 3. Pointing gate1's suspension at it, emptying the
	// cursor, or renaming the card step all invalidate the signature.
	for name, mut := range map[string]func(*flow.Suspension){
		"cursor to gate2": func(s *flow.Suspension) {
			s.Cursor = []flow.CursorFrame{{Index: 3}}
		},
		"empty cursor": func(s *flow.Suspension) {
			s.Cursor = nil
		},
		"step renamed to gate2": func(s *flow.Suspension) {
			s.Card.Step = "gate2"
		},
		"cursor and step to gate2": func(s *flow.Suspension) {
			s.Cursor = []flow.CursorFrame{{Index: 3}}
			s.Card.Step = "gate2"
		},
	} {
		t.Run(name, func(t *testing.T) {
			forged := cloneSuspensionForTest(*res.Suspension)
			mut(&forged)
			out, err := wf.Resume(ctx, secApprover, forged, res.State, flow.VerdictApprove)
			if !errors.Is(err, flow.ErrFlowDrift) {
				t.Fatalf("status=%v err=%v, want ErrFlowDrift", out.Status, err)
			}
			if post.Load() != 0 {
				t.Fatal("forged cursor executed a step")
			}
		})
	}

	second, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
	if err != nil || second.Status != flow.Suspended || second.Suspension == nil {
		t.Fatalf("first approval status=%v susp=%v err=%v", second.Status, second.Suspension, err)
	}
	if second.Suspension.Card.Step != "gate2" || second.Suspension.Nonce == res.Suspension.Nonce {
		t.Fatalf("second suspension step=%q nonce=%q", second.Suspension.Card.Step, second.Suspension.Nonce)
	}
	if post.Load() != 0 {
		t.Fatal("post ran before the second approval")
	}
	done, err := wf.Resume(ctx, secApprover, *second.Suspension, second.State, flow.VerdictApprove)
	if err != nil || done.Status != flow.Done || post.Load() != 1 {
		t.Fatalf("second resume status=%v post=%d err=%v", done.Status, post.Load(), err)
	}
}

// ── Loop ────────────────────────────────────────────────────────────────────

func TestLoopBoundedUntilLimitAndUntilError(t *testing.T) {
	ctx := context.Background()
	wf, err := flow.New[branchState]("loop",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Loop("retry", 5,
		func(_ context.Context, _ gobellim.Principal, s branchState) (bool, error) { return s.Count >= 3, nil },
		func(c *flow.Flow[branchState]) {
			c.Step("inc", func(ctx context.Context, _ gobellim.Principal, s *branchState) error {
				s.Count++
				s.Keys = append(s.Keys, flow.StepKeyFrom(ctx))
				s.IDs = append(s.IDs, flow.StepIDFrom(ctx))
				return nil
			})
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, branchState{})
	if err != nil || res.Status != flow.Done || res.State.Count != 3 {
		t.Fatalf("status=%v count=%d err=%v", res.Status, res.State.Count, err)
	}
	if len(res.State.Keys) != 3 {
		t.Fatalf("keys=%v, want 3", res.State.Keys)
	}
	requireUniqueKeys(t, "loop keys", res.State.Keys)
	for _, id := range res.State.IDs {
		if id != "inc" {
			t.Fatalf("step id=%q, want inc", id)
		}
	}

	audit := &testkit.Recorder{}
	limited, err := flow.New[branchState]("loop-limit",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	limited.Loop("spin", 2,
		func(context.Context, gobellim.Principal, branchState) (bool, error) { return false, nil },
		func(c *flow.Flow[branchState]) {
			c.Step("inc", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
				s.Count++
				return nil
			})
		})
	out, err := limited.Run(ctx, secRequester, branchState{})
	if !errors.Is(err, gobellim.ErrMaxSteps) || out.Status != flow.Failed {
		t.Fatalf("limit status=%v err=%v, want Failed ErrMaxSteps", out.Status, err)
	}
	if !strings.Contains(err.Error(), "exceeded 2") || out.State.Count != 2 {
		t.Fatalf("limit err=%q count=%d", err, out.State.Count)
	}
	if audit.Count(gobellim.EventWorkflowFailed) == 0 {
		t.Fatal("loop limit did not emit workflow.failed")
	}

	untilErr := &testkit.Recorder{}
	sentinel := errors.New("until failed")
	broken, err := flow.New[branchState]("loop-error",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(untilErr),
	)
	if err != nil {
		t.Fatal(err)
	}
	broken.Loop("retry", 2,
		func(context.Context, gobellim.Principal, branchState) (bool, error) { return false, sentinel },
		func(c *flow.Flow[branchState]) {
			c.Step("body", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
				s.Count++
				return nil
			})
		})
	failed, err := broken.Run(ctx, secRequester, branchState{})
	if !errors.Is(err, sentinel) || failed.Status != flow.Failed {
		t.Fatalf("until error status=%v err=%v, want Failed sentinel", failed.Status, err)
	}
	if failed.State.Count != 1 || untilErr.Count(gobellim.EventWorkflowFailed) == 0 {
		t.Fatalf("until error count=%d failedEvents=%d", failed.State.Count, untilErr.Count(gobellim.EventWorkflowFailed))
	}
}

func TestLoopApprovalResumesExactIteration(t *testing.T) {
	ctx := context.Background()
	wf, err := flow.New[branchState]("loop-approval",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("init", func(_ context.Context, _ gobellim.Principal, s *branchState) error {
		s.Init++
		return nil
	})
	wf.Loop("retry", 3,
		func(_ context.Context, _ gobellim.Principal, s branchState) (bool, error) { return s.Count >= 2, nil },
		func(c *flow.Flow[branchState]) {
			c.Step("work", func(ctx context.Context, _ gobellim.Principal, s *branchState) error {
				s.Count++
				branchAppend(&s.Keys, flow.StepKeyFrom(ctx))
				branchAppend(&s.IDs, flow.StepIDFrom(ctx))
				return nil
			})
			c.Approve("gate", branchApproval())
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(ctx, secRequester, branchState{})
	if err != nil || res.Status != flow.Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if res.State.Count != 1 || res.State.Init != 1 {
		t.Fatalf("state=%+v", res.State)
	}
	if len(res.Suspension.Cursor) != 2 || res.Suspension.Cursor[1].Container != "retry" ||
		res.Suspension.Cursor[1].Iteration != 0 || res.Suspension.Cursor[1].Index != 1 {
		t.Fatalf("cursor=%+v", res.Suspension.Cursor)
	}

	second, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
	if err != nil || second.Status != flow.Suspended {
		t.Fatalf("second status=%v err=%v", second.Status, err)
	}
	if second.State.Count != 2 || second.State.Init != 1 {
		t.Fatalf("second state=%+v, pre-approval steps re-ran", second.State)
	}
	if second.RunID != res.RunID || second.Suspension.Nonce == res.Suspension.Nonce {
		t.Fatalf("run id=%q/%q nonce=%q/%q", second.RunID, res.RunID, second.Suspension.Nonce, res.Suspension.Nonce)
	}
	if len(second.Suspension.Cursor) != 2 || second.Suspension.Cursor[1].Iteration != 1 {
		t.Fatalf("second cursor=%+v", second.Suspension.Cursor)
	}
	if len(second.State.Keys) != 2 || second.State.Keys[0] == second.State.Keys[1] {
		t.Fatalf("loop keys=%v, want two distinct keys", second.State.Keys)
	}
	for _, id := range second.State.IDs {
		if id != "work" {
			t.Fatalf("step id=%q, want work", id)
		}
	}
	requireUniqueKeys(t, "loop approval keys", second.State.Keys)

	done, err := wf.Resume(ctx, secApprover, *second.Suspension, second.State, flow.VerdictApprove)
	if err != nil || done.Status != flow.Done || done.State.Count != 2 || done.State.Init != 1 {
		t.Fatalf("done status=%v state=%+v err=%v", done.Status, done.State, err)
	}
}

// ── Parallel ────────────────────────────────────────────────────────────────

type nestedCopy struct {
	Label string
	Hist  []string
}

type parState struct {
	Base       string
	Map        map[string]string
	Items      []int
	Nested     nestedCopy
	Path       []string
	Left       string
	Right      string
	LeftKey    string
	RightKey   string
	LeftID     string
	RightID    string
	Iterations int
	Total      int
	Keys       []string
}

func TestParallelConcurrentIsolatedDeepCopyAndExplicitMerge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wf, err := flow.New[parState]("parallel",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("start", func(_ context.Context, _ gobellim.Principal, s *parState) error {
		s.Base = "base"
		s.Map = map[string]string{"k": "v"}
		s.Items = []int{1, 2}
		s.Nested = nestedCopy{Label: "base", Hist: []string{"h"}}
		s.Path = append(s.Path, "start")
		return nil
	})
	leftReady := make(chan struct{})
	rightReady := make(chan struct{})
	wf.Parallel("par", []flow.ParallelBranch[parState]{
		{
			ID: "left",
			Run: func(ctx context.Context, _ gobellim.Principal, s parState) (parState, error) {
				close(leftReady)
				select {
				case <-rightReady:
				case <-ctx.Done():
					return s, ctx.Err()
				}
				s.Map["left"] = "L"
				s.Items = append(s.Items, 100)
				s.Nested.Label = "left"
				s.Nested.Hist = append(s.Nested.Hist, "left")
				s.Path = append(s.Path, "left")
				s.Left = "L"
				s.LeftKey = flow.StepKeyFrom(ctx)
				s.LeftID = flow.StepIDFrom(ctx)
				if _, ok := s.Map["right"]; ok {
					return s, errors.New("sibling map mutation leaked into left")
				}
				if len(s.Items) != 3 || len(s.Nested.Hist) != 2 || strings.Join(s.Path, ",") != "start,left" {
					return s, errors.New("sibling slice mutation leaked into left")
				}
				return s, nil
			},
		},
		{
			ID: "right",
			Run: func(ctx context.Context, _ gobellim.Principal, s parState) (parState, error) {
				close(rightReady)
				select {
				case <-leftReady:
				case <-ctx.Done():
					return s, ctx.Err()
				}
				s.Map["right"] = "R"
				s.Items = append(s.Items, 200)
				s.Nested.Label = "right"
				s.Nested.Hist = append(s.Nested.Hist, "right")
				s.Path = append(s.Path, "right")
				s.Right = "R"
				s.RightKey = flow.StepKeyFrom(ctx)
				s.RightID = flow.StepIDFrom(ctx)
				if _, ok := s.Map["left"]; ok {
					return s, errors.New("sibling map mutation leaked into right")
				}
				if len(s.Items) != 3 || len(s.Nested.Hist) != 2 || strings.Join(s.Path, ",") != "start,right" {
					return s, errors.New("sibling slice mutation leaked into right")
				}
				return s, nil
			},
		},
	}, func(ctx context.Context, _ gobellim.Principal, s *parState, results map[string]parState) error {
		if flow.StepIDFrom(ctx) != "par" {
			return fmt.Errorf("merge step id=%q, want par", flow.StepIDFrom(ctx))
		}
		requireHexKey(t, "parallel merge", flow.StepKeyFrom(ctx))
		if s.Map["left"] != "" || s.Map["right"] != "" || len(s.Map) != 1 ||
			len(s.Items) != 2 || s.Nested.Label != "base" || len(s.Nested.Hist) != 1 ||
			strings.Join(s.Path, ",") != "start" || s.LeftKey != "" || s.RightKey != "" {
			return fmt.Errorf("parent state mutated before merge: %+v", *s)
		}
		if len(results) != 2 {
			return fmt.Errorf("results=%d, want 2", len(results))
		}
		l, okL := results["left"]
		r, okR := results["right"]
		if !okL || !okR {
			return errors.New("missing branch result")
		}
		if l.Map["left"] != "L" || l.Map["right"] != "" || len(l.Items) != 3 ||
			l.Nested.Label != "left" || strings.Join(l.Nested.Hist, ",") != "h,left" ||
			strings.Join(l.Path, ",") != "start,left" {
			return fmt.Errorf("left result corrupted: %+v", l)
		}
		if r.Map["right"] != "R" || r.Map["left"] != "" || len(r.Items) != 3 ||
			r.Nested.Label != "right" || strings.Join(r.Nested.Hist, ",") != "h,right" ||
			strings.Join(r.Path, ",") != "start,right" {
			return fmt.Errorf("right result corrupted: %+v", r)
		}
		s.Base = l.Base + "+" + r.Base
		s.Left, s.Right = l.Left, r.Right
		s.LeftKey, s.RightKey = l.LeftKey, r.RightKey
		s.LeftID, s.RightID = l.LeftID, r.RightID
		s.Map = map[string]string{"left": l.Map["left"], "right": r.Map["right"]}
		s.Path = append(s.Path, "merge")
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, parState{})
	if err != nil || res.Status != flow.Done {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if res.State.Base != "base+base" || res.State.Left != "L" || res.State.Right != "R" ||
		res.State.Map["left"] != "L" || res.State.Map["right"] != "R" ||
		strings.Join(res.State.Path, ",") != "start,merge" {
		t.Fatalf("merged state=%+v", res.State)
	}
	if res.State.LeftID != "par.left" || res.State.RightID != "par.right" {
		t.Fatalf("branch ids=%q/%q", res.State.LeftID, res.State.RightID)
	}
	requireHexKey(t, "left branch", res.State.LeftKey)
	requireHexKey(t, "right branch", res.State.RightKey)
	if res.State.LeftKey == res.State.RightKey {
		t.Fatal("parallel branches share an idempotency key")
	}
}

func TestParallelErrorCancelsSiblingsAndSkipsMerge(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("branch failed")
	slowStarted := make(chan struct{})
	slowDone := make(chan struct{})
	var canceled atomic.Bool
	var merged atomic.Bool
	audit := &testkit.Recorder{}
	wf, err := flow.New[parState]("parallel-error",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Parallel("par", []flow.ParallelBranch[parState]{
		{
			ID: "slow",
			Run: func(ctx context.Context, _ gobellim.Principal, s parState) (parState, error) {
				defer close(slowDone)
				close(slowStarted)
				<-ctx.Done()
				canceled.Store(true)
				return s, ctx.Err()
			},
		},
		{
			ID: "fail",
			Run: func(_ context.Context, _ gobellim.Principal, s parState) (parState, error) {
				<-slowStarted
				return s, sentinel
			},
		},
	}, func(context.Context, gobellim.Principal, *parState, map[string]parState) error {
		merged.Store(true)
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, parState{})
	if !errors.Is(err, sentinel) || res.Status != flow.Failed {
		t.Fatalf("status=%v err=%v, want Failed sentinel", res.Status, err)
	}
	select {
	case <-slowDone:
	default:
		t.Fatal("slow sibling was still running when Run returned")
	}
	if !canceled.Load() {
		t.Fatal("sibling context was not cancelled")
	}
	if merged.Load() {
		t.Fatal("merge ran after a branch error")
	}
	if audit.Count(gobellim.EventWorkflowFailed) == 0 {
		t.Fatal("parallel error did not emit workflow.failed")
	}
}

func TestParallelManyConcurrentLoopIterationsRaceFree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const (
		iterations = 20
		branches   = 8
	)
	wf, err := flow.New[parState]("parallel-loop",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Loop("many", iterations,
		func(_ context.Context, _ gobellim.Principal, s parState) (bool, error) {
			return s.Iterations >= iterations, nil
		},
		func(c *flow.Flow[parState]) {
			specs := make([]flow.ParallelBranch[parState], branches)
			for i := range specs {
				id := fmt.Sprintf("b%d", i)
				specs[i] = flow.ParallelBranch[parState]{
					ID: id,
					Run: func(ctx context.Context, _ gobellim.Principal, s parState) (parState, error) {
						s.Keys = append(s.Keys, flow.StepKeyFrom(ctx))
						if flow.StepIDFrom(ctx) != "par."+id {
							return s, fmt.Errorf("branch id=%q, want par.%s", flow.StepIDFrom(ctx), id)
						}
						return s, nil
					},
				}
			}
			c.Parallel("par", specs, func(_ context.Context, _ gobellim.Principal, s *parState, results map[string]parState) error {
				if len(results) != branches {
					return fmt.Errorf("results=%d, want %d", len(results), branches)
				}
				merged := make([]string, 0, branches)
				before := len(s.Keys)
				for _, r := range results {
					if len(r.Keys) != before+1 {
						return fmt.Errorf("branch keys=%v, want parent keys plus one", r.Keys)
					}
					merged = append(merged, r.Keys[before])
				}
				sort.Strings(merged)
				s.Keys = append(s.Keys, merged...)
				s.Iterations++
				s.Total += branches
				return nil
			})
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, parState{})
	if err != nil || res.Status != flow.Done {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if res.State.Iterations != iterations || res.State.Total != iterations*branches {
		t.Fatalf("iterations=%d total=%d, want %d/%d", res.State.Iterations, res.State.Total, iterations, iterations*branches)
	}
	if len(res.State.Keys) != iterations*branches {
		t.Fatalf("keys=%d, want %d", len(res.State.Keys), iterations*branches)
	}
	requireUniqueKeys(t, "parallel loop keys", res.State.Keys)
}

type badState struct {
	Ch chan int
}

func TestParallelUnserializableStateFailsCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var ran, merged atomic.Bool
	audit := &testkit.Recorder{}
	wf, err := flow.New[badState]("parallel-bad",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Parallel("par", []flow.ParallelBranch[badState]{
		{
			ID: "one",
			Run: func(_ context.Context, _ gobellim.Principal, s badState) (badState, error) {
				ran.Store(true)
				return s, nil
			},
		},
	}, func(context.Context, gobellim.Principal, *badState, map[string]badState) error {
		merged.Store(true)
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, badState{Ch: make(chan int)})
	if err == nil || res.Status != flow.Failed || !strings.Contains(err.Error(), "clone state") {
		t.Fatalf("status=%v err=%v, want Failed clone state", res.Status, err)
	}
	if ran.Load() || merged.Load() {
		t.Fatalf("ran=%v merged=%v, want both false", ran.Load(), merged.Load())
	}
	if audit.Count(gobellim.EventWorkflowFailed) == 0 {
		t.Fatal("unserializable state did not emit workflow.failed")
	}
}

// ── RunStore lease / fencing / copies ───────────────────────────────────────

func TestRunStoreLeaseTTLFencingAndContexts(t *testing.T) {
	ctx := context.Background()
	store := flow.NewMemRunStore()
	now := time.Unix(1_700_000_000, 0)
	store.Now = func() time.Time { return now }

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok, err := store.Acquire(canceled, "run-1", "owner", time.Minute); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquire ok=%v err=%v", ok, err)
	}
	deadline, dcancel := context.WithDeadline(ctx, now.Add(-time.Second))
	defer dcancel()
	if _, ok, err := store.Acquire(deadline, "run-1", "owner", time.Minute); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired ctx acquire ok=%v err=%v", ok, err)
	}

	// Concurrent Acquire has exactly one winner, and canceled contexts did not
	// consume a fence.
	const n = 32
	start := make(chan struct{})
	var wins atomic.Int32
	var wg sync.WaitGroup
	leases := make([]flow.Lease, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease, ok, err := store.Acquire(ctx, "run-1", fmt.Sprintf("owner-%d", i), time.Minute)
			if err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			if ok {
				wins.Add(1)
				leases[i] = lease
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("winners=%d, want 1", wins.Load())
	}
	var lease flow.Lease
	for _, l := range leases {
		if l.Fence != 0 {
			lease = l
		}
	}
	if lease.Fence != 1 || lease.RunID != "run-1" || !lease.ExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("lease=%+v, want fence 1", lease)
	}

	// Save respects context.
	if err := store.Save(canceled, "run-1", flow.RunRecord{Status: flow.Running}, lease); !errors.Is(err, flow.ErrLeaseLost) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled save err=%v, want ErrLeaseLost wrapping context.Canceled", err)
	}
	if _, found, err := store.Load(canceled, "run-1"); !errors.Is(err, context.Canceled) || found {
		t.Fatalf("canceled load found=%v err=%v", found, err)
	}
	if _, found, err := store.Load(ctx, "run-1"); err != nil || found {
		t.Fatalf("canceled save wrote: found=%v err=%v", found, err)
	}

	// Save validates lease run id, fence and expiry.
	base := flow.RunRecord{Flow: "f", Status: flow.Running, State: []byte(`{"Count":1}`)}
	if err := store.Save(ctx, "run-1", base, flow.Lease{RunID: "other", Fence: lease.Fence, ExpiresAt: lease.ExpiresAt}); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("wrong run id save err=%v", err)
	}
	if err := store.Save(ctx, "run-1", base, flow.Lease{RunID: "run-1", Fence: lease.Fence + 1, ExpiresAt: lease.ExpiresAt}); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("wrong fence save err=%v", err)
	}
	if err := store.Save(ctx, "run-1", base, flow.Lease{RunID: "run-1", Fence: lease.Fence, ExpiresAt: lease.ExpiresAt.Add(time.Second)}); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("wrong expiry save err=%v", err)
	}
	if err := store.Save(ctx, "run-1", base, lease); err != nil {
		t.Fatalf("valid save: %v", err)
	}

	// Expired lease cannot save; a reacquire increments the fence and makes the
	// old lease and release stale.
	now = now.Add(2 * time.Minute)
	if err := store.Save(ctx, "run-1", flow.RunRecord{Status: flow.Running, State: []byte(`{"Count":2}`)}, lease); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("expired save err=%v, want ErrLeaseLost", err)
	}
	loaded, found, err := store.Load(ctx, "run-1")
	if err != nil || !found || !bytes.Equal(loaded.State, []byte(`{"Count":1}`)) {
		t.Fatalf("expired save mutated record: %+v found=%v err=%v", loaded, found, err)
	}
	fresh, ok, err := store.Acquire(ctx, "run-1", "new-owner", time.Minute)
	if err != nil || !ok || fresh.Fence != 2 {
		t.Fatalf("reacquire lease=%+v ok=%v err=%v, want fence 2", fresh, ok, err)
	}
	if err := store.Save(ctx, "run-1", flow.RunRecord{Status: flow.Running}, lease); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("stale fence save err=%v", err)
	}
	if err := store.Release(ctx, "run-1", lease); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("stale release err=%v", err)
	}
	if _, ok, err := store.Acquire(ctx, "run-1", "third", time.Minute); err != nil || ok {
		t.Fatalf("stale release cleared live lease: ok=%v err=%v", ok, err)
	}
	if err := store.Save(ctx, "run-1", flow.RunRecord{Status: flow.Running, State: []byte(`{"Count":3}`)}, fresh); err != nil {
		t.Fatalf("fresh save: %v", err)
	}

	// Release wrong fence/run id fails without clearing the live lease.
	wrongFence := fresh
	wrongFence.Fence++
	if err := store.Release(ctx, "run-1", wrongFence); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("wrong fence release err=%v", err)
	}
	wrongRun := fresh
	wrongRun.RunID = "other"
	if err := store.Release(ctx, "run-1", wrongRun); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("wrong run id release err=%v", err)
	}
	if _, ok, err := store.Acquire(ctx, "run-1", "fourth", time.Minute); err != nil || ok {
		t.Fatalf("bad release cleared live lease: ok=%v err=%v", ok, err)
	}
	if err := store.Release(ctx, "run-1", fresh); err != nil {
		t.Fatalf("valid release: %v", err)
	}
	if err := store.Save(ctx, "run-1", flow.RunRecord{Status: flow.Done}, fresh); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("save after release err=%v", err)
	}

	// An expired but matching lease can still be released.
	next, ok, err := store.Acquire(ctx, "run-1", "fifth", time.Minute)
	if err != nil || !ok || next.Fence != 3 {
		t.Fatalf("acquire lease=%+v ok=%v err=%v, want fence 3", next, ok, err)
	}
	now = now.Add(2 * time.Minute)
	if err := store.Release(ctx, "run-1", next); err != nil {
		t.Fatalf("expired matching release: %v", err)
	}
	after, ok, err := store.Acquire(ctx, "run-1", "sixth", time.Minute)
	if err != nil || !ok || after.Fence != 4 {
		t.Fatalf("acquire after release lease=%+v ok=%v err=%v, want fence 4", after, ok, err)
	}
}

func TestRunStoreCopiesIsolateAllSlices(t *testing.T) {
	ctx := context.Background()
	store := flow.NewMemRunStore()
	lease, ok, err := store.Acquire(ctx, "run-copy", "owner", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	copyRequester := gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"requester"}}
	copyApprover := gobellim.Principal{UserID: "m-1", Tenant: "acme", Roles: []string{"approver"}}
	susp := &flow.Suspension{
		Nonce:  "n-1",
		RunID:  "run-copy",
		Cursor: []flow.CursorFrame{{Container: "loop", Index: 1, Iteration: 2}},
		Card: gobellim.ApprovalCard{
			Tool:       "orders.refund",
			Digest:     "digest",
			Args:       []byte(`{"a":1}`),
			Provenance: []gobellim.Provenance{{Arg: "a", Source: "input", Integrity: gobellim.Derived, Sensitivity: gobellim.Secret}},
		},
		Requester: gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"requester"}},
		Proof:     []byte("proof"),
	}
	orig := flow.RunRecord{
		Flow:       "f",
		Version:    1,
		Status:     flow.Suspended,
		State:      []byte(`{"Mode":"refund"}`),
		Cursor:     []flow.CursorFrame{{Index: 2}},
		Suspension: susp,
		Requester:  gobellim.Principal{UserID: copyRequester.UserID, Tenant: copyRequester.Tenant, Roles: []string{"requester"}},
		Approver:   gobellim.Principal{UserID: copyApprover.UserID, Tenant: copyApprover.Tenant, Roles: []string{"approver"}},
	}
	if err := store.Save(ctx, "run-copy", orig, lease); err != nil {
		t.Fatal(err)
	}
	orig.State[0] = 'X'
	orig.Cursor[0].Index = 99
	orig.Requester.Roles[0] = "mutated"
	orig.Approver.Roles[0] = "mutated"
	susp.Cursor[0].Index = 99
	susp.Card.Args[0] = 'X'
	susp.Card.Provenance[0].Arg = "mutated"
	susp.Proof[0] = 'X'
	susp.Requester.Roles[0] = "mutated"

	got, found, err := store.Load(ctx, "run-copy")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if !bytes.Equal(got.State, []byte(`{"Mode":"refund"}`)) || got.Cursor[0].Index != 2 ||
		!reflect.DeepEqual(got.Requester, copyRequester) || !reflect.DeepEqual(got.Approver, copyApprover) ||
		got.Suspension.Cursor[0].Index != 1 || !bytes.Equal(got.Suspension.Card.Args, []byte(`{"a":1}`)) ||
		got.Suspension.Card.Provenance[0].Arg != "a" || !bytes.Equal(got.Suspension.Proof, []byte("proof")) ||
		got.Suspension.Requester.Roles[0] != "requester" {
		t.Fatalf("save aliased input: got=%+v susp=%+v", got, got.Suspension)
	}

	got.State[0] = 'Y'
	got.Cursor[0].Index = 77
	got.Requester.Roles[0] = "loaded-mutated"
	got.Approver.Roles[0] = "loaded-mutated"
	got.Suspension.Cursor[0].Index = 77
	got.Suspension.Card.Args[0] = 'Y'
	got.Suspension.Card.Provenance[0].Arg = "loaded-mutated"
	got.Suspension.Proof[0] = 'Y'
	got.Suspension.Requester.Roles[0] = "loaded-mutated"
	again, _, err := store.Load(ctx, "run-copy")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again.State, []byte(`{"Mode":"refund"}`)) || again.Cursor[0].Index != 2 ||
		!reflect.DeepEqual(again.Requester, copyRequester) || !reflect.DeepEqual(again.Approver, copyApprover) ||
		again.Suspension.Cursor[0].Index != 1 || !bytes.Equal(again.Suspension.Card.Args, []byte(`{"a":1}`)) ||
		again.Suspension.Card.Provenance[0].Arg != "a" || !bytes.Equal(again.Suspension.Proof, []byte("proof")) ||
		again.Suspension.Requester.Roles[0] != "requester" {
		t.Fatalf("load aliased store: got=%+v susp=%+v", again, again.Suspension)
	}
}

func TestRunStoreConcurrentSaveLoadRaceSafety(t *testing.T) {
	ctx := context.Background()
	store := flow.NewMemRunStore()
	lease, ok, err := store.Acquire(ctx, "run-race", "owner", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if err := store.Save(ctx, "run-race", flow.RunRecord{Flow: "f", Status: flow.Running, State: []byte(`{"n":0}`)}, lease); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				rec := flow.RunRecord{
					Flow:      "f",
					Status:    flow.Running,
					State:     []byte(fmt.Sprintf(`{"n":%d}`, w*100+i)),
					Cursor:    []flow.CursorFrame{{Index: i}},
					Requester: secRequester,
					Approver:  secApprover,
				}
				if err := store.Save(ctx, "run-race", rec, lease); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				rec, found, err := store.Load(ctx, "run-race")
				if err != nil || !found {
					errs <- fmt.Errorf("load found=%v: %w", found, err)
					return
				}
				if len(rec.State) == 0 {
					errs <- errors.New("loaded empty state")
					return
				}
				// Mutating the returned copy must not race with Save.
				if len(rec.Requester.Roles) > 0 {
					rec.Requester.Roles[0] = "local"
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestFlowStoreIsStillOneMethodClaim(t *testing.T) {
	var _ flow.Store = flow.NewMemStore()
	typ := reflect.TypeOf((*flow.Store)(nil)).Elem()
	if typ.Kind() != reflect.Interface {
		t.Fatalf("flow.Store kind=%v, want interface", typ.Kind())
	}
	if typ.NumMethod() != 1 || typ.Method(0).Name != "Claim" {
		names := make([]string, typ.NumMethod())
		for i := range typ.NumMethod() {
			names[i] = typ.Method(i).Name
		}
		t.Fatalf("flow.Store methods=%v, want exactly Claim", names)
	}
	if m, ok := typ.MethodByName("Commit"); ok {
		t.Fatalf("flow.Store has forbidden Commit method: %+v", m)
	}
	store := flow.NewMemStore()
	now := time.Now()
	claimed, err := store.Claim(context.Background(), "nonce-1", now.Add(time.Minute))
	if err != nil || !claimed {
		t.Fatalf("first claim ok=%v err=%v", claimed, err)
	}
	if claimed, err := store.Claim(context.Background(), "nonce-1", now.Add(time.Minute)); err != nil || claimed {
		t.Fatalf("second claim ok=%v err=%v, want false nil", claimed, err)
	}
}

// ── Durable flow ────────────────────────────────────────────────────────────

type durState struct {
	Mode        string
	Count       int
	Executions  int
	Path        []string
	Keys        []string
	ApproverID  string
	ApproverOK  bool
	ApproverAll []string
}

func durApproval() flow.ApproveConfig[durState] {
	return flow.ApproveConfig[durState]{
		Permission: "approve:dur",
		Card: func(_ context.Context, _ gobellim.Principal, s durState) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool:      "orders.refund",
				Operation: gobellim.Write,
				Args:      []byte(fmt.Sprintf(`{"mode":%q}`, s.Mode)),
			}, nil
		},
		Target: func(_ context.Context, p gobellim.Principal, _ durState) (gobellim.Resource, error) {
			return gobellim.Resource{Type: "order", ID: "A-1", TenantID: p.Tenant}, nil
		},
	}
}

func newDurFlow(t *testing.T, name string, store flow.RunStore, claims gobellim.ClaimStore, opts ...flow.Option) *flow.Flow[durState] {
	t.Helper()
	base := []flow.Option{
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
	}
	if claims != nil {
		base = append(base, flow.WithStore(claims))
	}
	if store != nil {
		base = append(base, flow.WithRunStore(store, time.Minute))
	}
	base = append(base, opts...)
	wf, err := flow.New[durState](name, base...)
	if err != nil {
		t.Fatal(err)
	}
	return wf
}

type countingClaims struct {
	inner gobellim.ClaimStore
	mu    sync.Mutex
	n     int
}

func newCountingClaims() *countingClaims {
	return &countingClaims{inner: flow.NewMemStore()}
}

func (c *countingClaims) Claim(ctx context.Context, nonce string, expiresAt time.Time) (bool, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.inner.Claim(ctx, nonce, expiresAt)
}

func (c *countingClaims) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func TestDurableRunResumeCheckpointsAndContinue(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	wf := newDurFlow(t, "durable", base, nil)
	var runningSeen flow.RunRecord
	var runningSeenOK bool
	var runID string
	var executions atomic.Int32
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		s.Mode = "refund"
		s.Count = 1
		s.Path = append(s.Path, "propose")
		return nil
	})
	wf.Approve("gate", durApproval())
	wf.Step("execute1", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		executions.Add(1)
		s.Executions++
		s.Path = append(s.Path, "execute1")
		rec, found, err := base.Load(ctx, runID)
		runningSeen, runningSeenOK = rec, found && err == nil
		return err
	})
	wf.Step("execute2", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		executions.Add(1)
		s.Executions++
		s.Path = append(s.Path, "execute2")
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(ctx, secRequester, durState{})
	if err != nil || res.Status != flow.Suspended || res.Suspension == nil {
		t.Fatalf("run status=%v susp=%v err=%v", res.Status, res.Suspension, err)
	}
	runID = res.RunID
	if runID == "" || res.Suspension.RunID != runID || executions.Load() != 0 {
		t.Fatalf("run id=%q susp run=%q executions=%d", runID, res.Suspension.RunID, executions.Load())
	}
	rec, found, err := base.Load(ctx, runID)
	if err != nil || !found {
		t.Fatalf("load suspended found=%v err=%v", found, err)
	}
	if rec.Status != flow.Suspended || rec.Suspension == nil || rec.Suspension.Nonce != res.Suspension.Nonce {
		t.Fatalf("suspended record=%+v", rec)
	}
	if rec.Flow != "durable" || rec.Version != 1 || !reflect.DeepEqual(rec.Requester, secRequester) {
		t.Fatalf("record metadata flow=%q version=%d requester=%+v", rec.Flow, rec.Version, rec.Requester)
	}
	if rec.Approver.UserID != "" || rec.Approver.Tenant != "" || len(rec.Approver.Roles) != 0 {
		t.Fatalf("suspended record has approver before approval: %+v", rec.Approver)
	}
	probe, ok, err := base.Acquire(ctx, runID, "probe", time.Minute)
	if err != nil || !ok {
		t.Fatalf("run did not release lease: ok=%v err=%v", ok, err)
	}
	if err := base.Release(ctx, runID, probe); err != nil {
		t.Fatal(err)
	}

	cont, err := wf.Continue(ctx, secRequester, runID)
	if err != nil || cont.Status != flow.Suspended || cont.Suspension == nil {
		t.Fatalf("continue suspended status=%v susp=%v err=%v", cont.Status, cont.Suspension, err)
	}
	if cont.State.Mode != "refund" || cont.State.Executions != 0 || cont.Suspension.Nonce != res.Suspension.Nonce {
		t.Fatalf("continue suspended state=%+v susp=%+v", cont.State, cont.Suspension)
	}
	if executions.Load() != 0 {
		t.Fatalf("continue suspended executed steps: %d", executions.Load())
	}
	cont.Suspension.Card.Args[0] = 'X'
	afterCont, _, err := base.Load(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterCont.Suspension.Card.Args, res.Suspension.Card.Args) {
		t.Fatal("continue returned an aliased suspension")
	}

	out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
	if err != nil || out.Status != flow.Done {
		t.Fatalf("resume status=%v err=%v", out.Status, err)
	}
	if out.State.Executions != 2 || executions.Load() != 2 || strings.Join(out.State.Path, ",") != "propose,execute1,execute2" {
		t.Fatalf("resume state=%+v executions=%d", out.State, executions.Load())
	}
	if !runningSeenOK || runningSeen.Status != flow.Running || runningSeen.Suspension != nil {
		t.Fatalf("step did not observe Running record: ok=%v rec=%+v", runningSeenOK, runningSeen)
	}
	if !reflect.DeepEqual(runningSeen.Approver, secApprover) || !reflect.DeepEqual(runningSeen.Requester, secRequester) {
		t.Fatalf("running record approver=%+v requester=%+v", runningSeen.Approver, runningSeen.Requester)
	}
	if out.RunID != runID {
		t.Fatalf("run id changed: %q -> %q", runID, out.RunID)
	}
	final, found, err := base.Load(ctx, runID)
	if err != nil || !found || final.Status != flow.Done || final.Suspension != nil {
		t.Fatalf("final record=%+v found=%v err=%v", final, found, err)
	}

	if _, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrReplay) {
		t.Fatalf("repeated resume err=%v, want ErrReplay", err)
	}
	if executions.Load() != 2 {
		t.Fatalf("repeated resume executed steps: %d", executions.Load())
	}
	done, err := wf.Continue(ctx, secRequester, runID)
	if err != nil || done.Status != flow.Done || done.State.Executions != 2 {
		t.Fatalf("continue done status=%v state=%+v err=%v", done.Status, done.State, err)
	}
	if executions.Load() != 2 {
		t.Fatalf("continue done executed steps: %d", executions.Load())
	}
}

func TestDurableConcurrentResumeSingleExecution(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	var executions atomic.Int32
	wf := newDurFlow(t, "concurrent", base, nil)
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		s.Mode = "refund"
		return nil
	})
	wf.Approve("gate", durApproval())
	wf.Step("execute", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		executions.Add(1)
		s.Executions++
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, durState{})
	if err != nil || res.Status != flow.Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	start := make(chan struct{})
	type outcome struct {
		res flow.Result[durState]
		err error
	}
	outcomes := make([]outcome, 2)
	var wg sync.WaitGroup
	for i := range outcomes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
			outcomes[i] = outcome{out, err}
		}()
	}
	close(start)
	wg.Wait()
	dones, rejected := 0, 0
	for _, o := range outcomes {
		if o.err == nil && o.res.Status == flow.Done {
			dones++
			continue
		}
		if errors.Is(o.err, flow.ErrRunBusy) || errors.Is(o.err, flow.ErrReplay) {
			rejected++
			continue
		}
		t.Fatalf("unexpected outcome status=%v err=%v", o.res.Status, o.err)
	}
	if dones != 1 || rejected != 1 {
		t.Fatalf("dones=%d rejected=%d, want 1/1", dones, rejected)
	}
	if executions.Load() != 1 {
		t.Fatalf("executions=%d, want 1", executions.Load())
	}
	if _, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrReplay) {
		t.Fatalf("repeated resume err=%v, want ErrReplay", err)
	}
	if executions.Load() != 1 {
		t.Fatalf("repeated resume executed: %d", executions.Load())
	}
}

func TestDurableContinueTerminalRejectedFailedExpired(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	wf := newDurFlow(t, "terminal", base, nil)
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		s.Mode = "refund"
		return nil
	})
	wf.Approve("gate", durApproval())
	wf.Step("execute", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		s.Executions++
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, durState{})
	if err != nil || res.Status != flow.Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	rejected, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictReject)
	if err != nil || rejected.Status != flow.Rejected || rejected.State.Executions != 0 {
		t.Fatalf("reject status=%v state=%+v err=%v", rejected.Status, rejected.State, err)
	}
	cont, err := wf.Continue(ctx, secRequester, res.RunID)
	if err != nil || cont.Status != flow.Rejected || cont.State.Executions != 0 {
		t.Fatalf("continue rejected status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	if wrong, err := wf.Continue(ctx, gobellim.Principal{UserID: "u-2", Tenant: "acme"}, res.RunID); !errors.Is(err, flow.ErrUnauthorized) {
		t.Fatalf("wrong principal continue rejected status=%v err=%v", wrong.Status, err)
	}

	// Failed terminal: a failing step persists Failed + Error; Continue returns
	// the stored status, state and error text without re-running the step.
	sentinel := errors.New("step boom")
	var runs atomic.Int32
	failedFlow := newDurFlow(t, "failed", base, nil)
	failedFlow.Step("mark", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		s.Count = 7
		return nil
	})
	failedFlow.Step("boom", func(context.Context, gobellim.Principal, *durState) error {
		runs.Add(1)
		return sentinel
	})
	failedFlow.Step("never", func(context.Context, gobellim.Principal, *durState) error {
		runs.Add(1)
		return nil
	})
	if err := failedFlow.Err(); err != nil {
		t.Fatal(err)
	}
	failed, err := failedFlow.Run(ctx, secRequester, durState{})
	if !errors.Is(err, sentinel) || failed.Status != flow.Failed {
		t.Fatalf("failed run status=%v err=%v", failed.Status, err)
	}
	if runs.Load() != 1 {
		t.Fatalf("failed run step calls=%d, want 1", runs.Load())
	}
	fcont, err := failedFlow.Continue(ctx, secRequester, failed.RunID)
	if fcont.Status != flow.Failed || fcont.State.Count != 7 || err == nil || err.Error() != sentinel.Error() {
		t.Fatalf("continue failed status=%v state=%+v err=%v", fcont.Status, fcont.State, err)
	}
	if runs.Load() != 1 {
		t.Fatalf("continue failed re-ran steps: %d", runs.Load())
	}
	if _, err := failedFlow.Continue(ctx, gobellim.Principal{UserID: "u-2", Tenant: "acme"}, failed.RunID); !errors.Is(err, flow.ErrUnauthorized) {
		t.Fatalf("wrong principal continue failed err=%v", err)
	}

	// Expired terminal record: Continue returns the stored status/state without
	// executing anything, and still enforces the requester.
	const expiredID = "run_expired"
	lease, ok, err := base.Acquire(ctx, expiredID, "seed", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	expiredState, err := json.Marshal(durState{Mode: "expired", Executions: 9})
	if err != nil {
		t.Fatal(err)
	}
	if err := base.Save(ctx, expiredID, flow.RunRecord{
		RunID:     expiredID,
		Flow:      "terminal",
		Version:   1,
		Status:    flow.Expired,
		State:     expiredState,
		Requester: secRequester,
	}, lease); err != nil {
		t.Fatal(err)
	}
	if err := base.Release(ctx, expiredID, lease); err != nil {
		t.Fatal(err)
	}
	expired, err := wf.Continue(ctx, secRequester, expiredID)
	if err != nil || expired.Status != flow.Expired || expired.State.Mode != "expired" || expired.State.Executions != 9 {
		t.Fatalf("continue expired status=%v state=%+v err=%v", expired.Status, expired.State, err)
	}
	if _, err := wf.Continue(ctx, gobellim.Principal{UserID: "u-2", Tenant: "acme"}, expiredID); !errors.Is(err, flow.ErrUnauthorized) {
		t.Fatalf("wrong principal continue expired err=%v", err)
	}
}

func TestDurableCrashBetweenClaimAndStepContinuesOnce(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	store := &faultStore{MemRunStore: base}
	claims := newCountingClaims()
	var keySeen, idSeen string
	var seenApprover gobellim.Principal
	var seenApproverOK bool
	wf := newDurFlow(t, "crash-claim", store, claims)
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		s.Mode = "refund"
		s.Count = 1
		return nil
	})
	wf.Approve("gate", durApproval())
	wf.Step("execute", func(ctx context.Context, _ gobellim.Principal, s *durState) error {
		keySeen = flow.StepKeyFrom(ctx)
		idSeen = flow.StepIDFrom(ctx)
		seenApprover, seenApproverOK = flow.ApproverFrom(ctx)
		s.Executions++
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, durState{})
	if err != nil || res.Status != flow.Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if claims.count() != 0 {
		t.Fatalf("claims before resume=%d, want 0", claims.count())
	}

	// Crash after the post-claim Running checkpoint is durable.
	store.arm(0, true)
	if out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("resume status=%v err=%v, want ErrLeaseLost", out.Status, err)
	}
	if claims.count() != 1 {
		t.Fatalf("claims after resume=%d, want 1", claims.count())
	}
	if idSeen != "" {
		t.Fatalf("post-approval step ran before crash: id=%q", idSeen)
	}
	rec, found, err := base.Load(ctx, res.RunID)
	if err != nil || !found || rec.Status != flow.Running || rec.Suspension != nil {
		t.Fatalf("record after crash=%+v found=%v err=%v", rec, found, err)
	}
	if !reflect.DeepEqual(rec.Approver, secApprover) || !reflect.DeepEqual(rec.Requester, secRequester) {
		t.Fatalf("record approver=%+v requester=%+v", rec.Approver, rec.Requester)
	}
	if rec.State == nil || !bytes.Contains(rec.State, []byte("refund")) {
		t.Fatalf("record state=%s", rec.State)
	}

	before := claims.count()
	cont, err := wf.Continue(ctx, secRequester, res.RunID)
	if err != nil || cont.Status != flow.Done || cont.State.Executions != 1 {
		t.Fatalf("continue status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	if claims.count() != before {
		t.Fatalf("continue re-claimed the approval: calls %d -> %d", before, claims.count())
	}
	if idSeen != "execute" || !seenApproverOK || !reflect.DeepEqual(seenApprover, secApprover) {
		t.Fatalf("continue step id=%q approver=%+v ok=%v", idSeen, seenApprover, seenApproverOK)
	}
	requireHexKey(t, "continued step", keySeen)

	if _, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrReplay) {
		t.Fatalf("repeated client resume err=%v, want ErrReplay", err)
	}
	if cont2, err := wf.Continue(ctx, secRequester, res.RunID); err != nil || cont2.Status != flow.Done || cont2.State.Executions != 1 {
		t.Fatalf("repeated continue status=%v state=%+v err=%v", cont2.Status, cont2.State, err)
	}
}

func TestDurableCrashAfterEffectRetriesWithSameKey(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	store := &faultStore{MemRunStore: base}
	var keys []string
	var mu sync.Mutex
	var handlerCalls atomic.Int32
	wf := newDurFlow(t, "crash-effect", store, nil)
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		s.Mode = "refund"
		return nil
	})
	wf.Approve("gate", durApproval())
	wf.Step("execute", func(ctx context.Context, _ gobellim.Principal, s *durState) error {
		handlerCalls.Add(1)
		mu.Lock()
		keys = append(keys, flow.StepKeyFrom(ctx))
		mu.Unlock()
		s.Executions++
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, durState{})
	if err != nil || res.Status != flow.Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}

	// Let the post-claim Running checkpoint succeed, then crash before the
	// checkpoint after the external effect: the step ran, the record still
	// points at it.
	store.arm(1, false)
	if out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("resume status=%v err=%v, want ErrLeaseLost", out.Status, err)
	}
	if handlerCalls.Load() != 1 {
		t.Fatalf("handler calls after crash=%d, want 1", handlerCalls.Load())
	}
	rec, found, err := base.Load(ctx, res.RunID)
	if err != nil || !found || rec.Status != flow.Running || rec.Suspension != nil {
		t.Fatalf("record after crash=%+v found=%v err=%v", rec, found, err)
	}
	if decodedState(t, rec.State).Executions != 0 {
		t.Fatalf("checkpoint unexpectedly includes post-step state: %s", rec.State)
	}

	cont, err := wf.Continue(ctx, secRequester, res.RunID)
	if err != nil || cont.Status != flow.Done || cont.State.Executions != 1 {
		t.Fatalf("continue status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	if handlerCalls.Load() != 2 {
		t.Fatalf("handler calls after continue=%d, want 2 (at-least-once)", handlerCalls.Load())
	}
	mu.Lock()
	if len(keys) != 2 || keys[0] != keys[1] {
		mu.Unlock()
		t.Fatalf("retried step keys=%v, want the same idempotency key", keys)
	}
	k := keys[0]
	mu.Unlock()
	requireHexKey(t, "retried step", k)

	if _, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrReplay) {
		t.Fatalf("repeated client resume err=%v, want ErrReplay", err)
	}
	if cont2, err := wf.Continue(ctx, secRequester, res.RunID); err != nil || cont2.Status != flow.Done || cont2.State.Executions != 1 {
		t.Fatalf("repeated continue status=%v state=%+v err=%v", cont2.Status, cont2.State, err)
	}
	if handlerCalls.Load() != 2 {
		t.Fatalf("repeated resume/continue re-executed: calls=%d", handlerCalls.Load())
	}
}

func decodedState(t *testing.T, raw []byte) durState {
	t.Helper()
	var s durState
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode state %s: %v", raw, err)
	}
	return s
}

func TestDurableSaveFailureStopsLaterSteps(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	store := &faultStore{MemRunStore: base}
	var counts [3]atomic.Int32
	var mu sync.Mutex
	keys := map[string][]string{}
	recordKey := func(ctx context.Context) {
		mu.Lock()
		keys[flow.StepIDFrom(ctx)] = append(keys[flow.StepIDFrom(ctx)], flow.StepKeyFrom(ctx))
		mu.Unlock()
	}
	wf := newDurFlow(t, "steps", store, nil)
	for i, id := range []string{"one", "two", "three"} {
		idx := i
		wf.Step(id, func(ctx context.Context, _ gobellim.Principal, s *durState) error {
			counts[idx].Add(1)
			s.Count++
			recordKey(ctx)
			return nil
		})
	}
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	// The checkpoint after step one succeeds; the one after step two fails.
	store.arm(1, false)
	res, err := wf.Run(ctx, secRequester, durState{})
	if !errors.Is(err, flow.ErrLeaseLost) || res.Status != flow.Failed {
		t.Fatalf("run status=%v err=%v, want Failed ErrLeaseLost", res.Status, err)
	}
	if counts[0].Load() != 1 || counts[1].Load() != 1 || counts[2].Load() != 0 {
		t.Fatalf("step counts after crash=%d/%d/%d, want 1/1/0", counts[0].Load(), counts[1].Load(), counts[2].Load())
	}
	rec, found, err := base.Load(ctx, res.RunID)
	if err != nil || !found || rec.Status != flow.Running {
		t.Fatalf("record after crash=%+v found=%v err=%v", rec, found, err)
	}
	if decodedState(t, rec.State).Count != 1 {
		t.Fatalf("checkpoint state=%s, want only step one", rec.State)
	}

	store.disarm()
	cont, err := wf.Continue(ctx, secRequester, res.RunID)
	if err != nil || cont.Status != flow.Done || cont.State.Count != 3 {
		t.Fatalf("continue status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	if counts[0].Load() != 1 || counts[1].Load() != 2 || counts[2].Load() != 1 {
		t.Fatalf("step counts after continue=%d/%d/%d, want 1/2/1", counts[0].Load(), counts[1].Load(), counts[2].Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys["two"]) != 2 || keys["two"][0] != keys["two"][1] {
		t.Fatalf("retried step two keys=%v, want same key", keys["two"])
	}
	if len(keys["one"]) != 1 || len(keys["three"]) != 1 {
		t.Fatalf("completed step keys one=%v three=%v", keys["one"], keys["three"])
	}
}

func TestDurableConcurrentContinueSingleExecution(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	store := &faultStore{MemRunStore: base}
	var one, two, three atomic.Int32
	wf := newDurFlow(t, "concurrent-continue", store, nil)
	wf.Step("one", func(context.Context, gobellim.Principal, *durState) error {
		one.Add(1)
		return nil
	})
	wf.Step("two", func(context.Context, gobellim.Principal, *durState) error {
		two.Add(1)
		return nil
	})
	wf.Step("three", func(context.Context, gobellim.Principal, *durState) error {
		three.Add(1)
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	store.arm(1, false)
	res, err := wf.Run(ctx, secRequester, durState{})
	if !errors.Is(err, flow.ErrLeaseLost) || res.Status != flow.Failed {
		t.Fatalf("run status=%v err=%v, want Failed ErrLeaseLost", res.Status, err)
	}
	if one.Load() != 1 || two.Load() != 1 || three.Load() != 0 {
		t.Fatalf("counts=%d/%d/%d", one.Load(), two.Load(), three.Load())
	}
	store.disarm()

	const n = 4
	start := make(chan struct{})
	type outcome struct {
		res flow.Result[durState]
		err error
	}
	outcomes := make([]outcome, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := wf.Continue(ctx, secRequester, res.RunID)
			outcomes[i] = outcome{out, err}
		}()
	}
	close(start)
	wg.Wait()
	dones := 0
	for _, o := range outcomes {
		if o.err == nil && o.res.Status == flow.Done {
			dones++
			continue
		}
		if errors.Is(o.err, flow.ErrRunBusy) {
			continue
		}
		t.Fatalf("unexpected continue outcome status=%v err=%v", o.res.Status, o.err)
	}
	if dones == 0 {
		t.Fatal("no concurrent Continue won")
	}
	if one.Load() != 1 || two.Load() != 2 || three.Load() != 1 {
		t.Fatalf("counts after concurrent continue=%d/%d/%d, want 1/2/1", one.Load(), two.Load(), three.Load())
	}
}

func TestDurableSaveFailureInPostApprovalStopsLaterSteps(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	store := &faultStore{MemRunStore: base}
	var first, second atomic.Int32
	var mu sync.Mutex
	var firstKeys []string
	wf := newDurFlow(t, "post-save", store, nil)
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		s.Mode = "refund"
		return nil
	})
	wf.Approve("gate", durApproval())
	wf.Step("execute1", func(ctx context.Context, _ gobellim.Principal, s *durState) error {
		first.Add(1)
		mu.Lock()
		firstKeys = append(firstKeys, flow.StepKeyFrom(ctx))
		mu.Unlock()
		s.Executions++
		return nil
	})
	wf.Step("execute2", func(_ context.Context, _ gobellim.Principal, s *durState) error {
		second.Add(1)
		s.Executions++
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, secRequester, durState{})
	if err != nil || res.Status != flow.Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}

	// Skip the post-claim Running checkpoint, fail the checkpoint after execute1.
	store.arm(1, false)
	if out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("resume status=%v err=%v, want ErrLeaseLost", out.Status, err)
	}
	if first.Load() != 1 || second.Load() != 0 {
		t.Fatalf("after failed resume first=%d second=%d, want 1/0 (later step stopped)", first.Load(), second.Load())
	}
	rec, found, err := base.Load(ctx, res.RunID)
	if err != nil || !found || rec.Status != flow.Running {
		t.Fatalf("record=%+v found=%v err=%v", rec, found, err)
	}

	store.disarm()
	cont, err := wf.Continue(ctx, secRequester, res.RunID)
	if err != nil || cont.Status != flow.Done || cont.State.Executions != 2 {
		t.Fatalf("continue status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	if first.Load() != 2 || second.Load() != 1 {
		t.Fatalf("after continue first=%d second=%d, want 2/1", first.Load(), second.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(firstKeys) != 2 || firstKeys[0] != firstKeys[1] {
		t.Fatalf("retried execute1 keys=%v, want same key", firstKeys)
	}
}

func TestContinueRejectsTamperedRunRecordCursorAndFlow(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	store := &faultStore{MemRunStore: base}
	var counts [3]atomic.Int32
	wf := newDurFlow(t, "tampered-record", store, nil)
	for i, id := range []string{"one", "two", "three"} {
		idx := i
		wf.Step(id, func(context.Context, gobellim.Principal, *durState) error {
			counts[idx].Add(1)
			return nil
		})
	}
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	store.arm(1, false)
	res, err := wf.Run(ctx, secRequester, durState{})
	if !errors.Is(err, flow.ErrLeaseLost) || res.Status != flow.Failed {
		t.Fatalf("run status=%v err=%v", res.Status, err)
	}
	store.disarm()
	original, found, err := base.Load(ctx, res.RunID)
	if err != nil || !found || original.Status != flow.Running {
		t.Fatalf("record=%+v found=%v err=%v", original, found, err)
	}
	if counts[0].Load() != 1 || counts[1].Load() != 1 || counts[2].Load() != 0 {
		t.Fatalf("counts=%d/%d/%d", counts[0].Load(), counts[1].Load(), counts[2].Load())
	}

	writeRec := func(rec flow.RunRecord) {
		t.Helper()
		lease, ok, err := base.Acquire(ctx, rec.RunID, "seed", time.Minute)
		if err != nil || !ok {
			t.Fatalf("acquire seed lease ok=%v err=%v", ok, err)
		}
		if err := base.Save(ctx, rec.RunID, rec, lease); err != nil {
			t.Fatalf("save seed record: %v", err)
		}
		if err := base.Release(ctx, rec.RunID, lease); err != nil {
			t.Fatalf("release seed lease: %v", err)
		}
	}
	copyRec := func() flow.RunRecord {
		rec := original
		rec.State = append([]byte(nil), original.State...)
		rec.Cursor = append([]flow.CursorFrame(nil), original.Cursor...)
		return rec
	}

	variants := []struct {
		name string
		mut  func(*flow.RunRecord)
	}{
		{"wrong container", func(r *flow.RunRecord) {
			r.Cursor = []flow.CursorFrame{{Container: "other", Index: 1}}
		}},
		{"negative index", func(r *flow.RunRecord) {
			r.Cursor = []flow.CursorFrame{{Index: -1}}
		}},
		{"index past end", func(r *flow.RunRecord) {
			r.Cursor = []flow.CursorFrame{{Index: 99}}
		}},
		{"cursor enters a step as container", func(r *flow.RunRecord) {
			r.Cursor = []flow.CursorFrame{{Index: 1}, {Container: "two", Index: 0}}
		}},
		{"wrong flow", func(r *flow.RunRecord) { r.Flow = "other-flow" }},
		{"wrong version", func(r *flow.RunRecord) { r.Version = 999 }},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			rec := copyRec()
			v.mut(&rec)
			writeRec(rec)
			before := [3]int32{counts[0].Load(), counts[1].Load(), counts[2].Load()}
			out, err := wf.Continue(ctx, secRequester, res.RunID)
			if !errors.Is(err, flow.ErrFlowDrift) || out.Status != flow.Failed {
				t.Fatalf("status=%v err=%v, want Failed ErrFlowDrift", out.Status, err)
			}
			if counts[0].Load() != before[0] || counts[1].Load() != before[1] || counts[2].Load() != before[2] {
				t.Fatalf("tampered record executed steps: counts=%d/%d/%d", counts[0].Load(), counts[1].Load(), counts[2].Load())
			}
		})
	}

	writeRec(original)
	done, err := wf.Continue(ctx, secRequester, res.RunID)
	if err != nil || done.Status != flow.Done {
		t.Fatalf("restored continue status=%v err=%v", done.Status, err)
	}
	if counts[0].Load() != 1 || counts[1].Load() != 2 || counts[2].Load() != 1 {
		t.Fatalf("restored continue counts=%d/%d/%d, want 1/2/1", counts[0].Load(), counts[1].Load(), counts[2].Load())
	}
}

func TestStepKeyIsDeterministicHexAndDoesNotLeakSecrets(t *testing.T) {
	ctx := context.Background()
	const secret = "TOP-SECRET-STATE-VALUE-42"
	if flow.StepKeyFrom(ctx) != "" || flow.StepIDFrom(ctx) != "" {
		t.Fatal("step identity leaked outside a flow callback")
	}
	if _, ok := flow.ApproverFrom(ctx); ok {
		t.Fatal("ApproverFrom present outside a flow")
	}
	var keys []string
	var ids []string
	wf := newDurFlow(t, "keys", nil, nil)
	wf.Step("work", func(ctx context.Context, _ gobellim.Principal, s *durState) error {
		s.Mode = secret
		keys = append(keys, flow.StepKeyFrom(ctx))
		ids = append(ids, flow.StepIDFrom(ctx))
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		res, err := wf.Run(ctx, secRequester, durState{})
		if err != nil || res.Status != flow.Done {
			t.Fatalf("run %d status=%v err=%v", i, res.Status, err)
		}
	}
	if len(keys) != 2 || len(keys[0]) != 64 || len(keys[1]) != 64 || keys[0] == keys[1] {
		t.Fatalf("keys=%v, want two different 64-char keys for different runs", keys)
	}
	for i, key := range keys {
		requireHexKey(t, fmt.Sprintf("run key %d", i), key)
		if strings.Contains(key, secret) || strings.Contains(key, "work") || strings.Contains(ids[i], secret) {
			t.Fatalf("key/id leaks state or step: key=%q id=%q", key, ids[i])
		}
		if ids[i] != "work" {
			t.Fatalf("step id=%q, want work", ids[i])
		}
	}

	// A stored approver contains only identity fields, never state secrets.
	approver := gobellim.Principal{UserID: "m-1", Tenant: "acme", Roles: []string{"approver"}}
	raw, err := json.Marshal(approver)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("approver JSON carries state secret: %s", raw)
	}
}

// BUGFIX reproduction (a): Continue must reject a caller that is not the run's
// requester before reading or executing anything.
func TestContinueRequiresSameRequester(t *testing.T) {
	ctx := context.Background()
	store := flow.NewMemRunStore()
	var executions int
	wf := secFlow(t, store, func(context.Context, *securityState) error {
		executions++
		return nil
	})
	res := secRunSuspended(t, wf)

	intruder := gobellim.Principal{UserID: "u-2", Tenant: "acme"}
	cont, err := wf.Continue(ctx, intruder, res.RunID)
	if !errors.Is(err, flow.ErrUnauthorized) {
		t.Fatalf("intruder continue status=%v err=%v, want ErrUnauthorized", cont.Status, err)
	}
	if cont.Suspension != nil {
		t.Fatal("intruder continue revealed the suspension")
	}

	otherTenant := gobellim.Principal{UserID: "u-1", Tenant: "other"}
	if cont, err := wf.Continue(ctx, otherTenant, res.RunID); !errors.Is(err, flow.ErrUnauthorized) {
		t.Fatalf("other-tenant continue status=%v err=%v, want ErrUnauthorized", cont.Status, err)
	} else if cont.Suspension != nil {
		t.Fatal("other-tenant continue revealed the suspension")
	}

	out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove)
	if err != nil || out.Status != flow.Done {
		t.Fatalf("resume status=%v err=%v", out.Status, err)
	}
	if executions != 1 {
		t.Fatalf("executions=%d, want 1", executions)
	}
	if cont, err := wf.Continue(ctx, intruder, res.RunID); !errors.Is(err, flow.ErrUnauthorized) {
		t.Fatalf("intruder continue after done status=%v err=%v, want ErrUnauthorized", cont.Status, err)
	}
	if executions != 1 {
		t.Fatalf("intruder continue executed the step: executions=%d", executions)
	}
}

// BUGFIX reproduction (b): a crash after the post-claim Running checkpoint must
// not lose the approver; Continue restores ApproverFrom for the post-approval
// step.
func TestContinueRestoresApprover(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	store := &faultStore{MemRunStore: base}
	var (
		mu              sync.Mutex
		seenApprover    gobellim.Principal
		seenApproverOK  bool
		preApproverSeen bool
	)
	wf, err := flow.New[securityState]("security",
		flow.WithAuthorizer(testkit.AllowAll),
		flow.WithAudit(testkit.DiscardAudit()),
		flow.WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("propose", func(ctx context.Context, _ gobellim.Principal, s *securityState) error {
		if _, ok := flow.ApproverFrom(ctx); ok {
			mu.Lock()
			preApproverSeen = true
			mu.Unlock()
		}
		s.Mode = "refund"
		return nil
	})
	wf.Approve("manager", secApproval())
	wf.Step("execute", func(ctx context.Context, _ gobellim.Principal, s *securityState) error {
		ap, ok := flow.ApproverFrom(ctx)
		mu.Lock()
		seenApprover, seenApproverOK = ap, ok
		mu.Unlock()
		if !ok {
			return errors.New("approver is absent after recovery")
		}
		s.Executions++
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res := secRunSuspended(t, wf)
	// Crash after the Running checkpoint following the claim: the record is
	// saved Running, but Resume reports a failure and the step never ran.
	store.arm(0, true)
	if out, err := wf.Resume(ctx, secApprover, *res.Suspension, res.State, flow.VerdictApprove); !errors.Is(err, flow.ErrLeaseLost) {
		t.Fatalf("resume status=%v err=%v, want ErrLeaseLost", out.Status, err)
	}
	rec, found, err := base.Load(ctx, res.RunID)
	if err != nil || !found || rec.Status != flow.Running || rec.Suspension != nil {
		t.Fatalf("record after crash=%+v found=%v err=%v", rec, found, err)
	}
	if !reflect.DeepEqual(rec.Approver, secApprover) || !reflect.DeepEqual(rec.Requester, secRequester) {
		t.Fatalf("stored approver=%+v requester=%+v", rec.Approver, rec.Requester)
	}

	cont, err := wf.Continue(ctx, secRequester, res.RunID)
	if err != nil || cont.Status != flow.Done || cont.State.Executions != 1 {
		t.Fatalf("continue status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if preApproverSeen {
		t.Fatal("ApproverFrom was present before approval")
	}
	if !seenApproverOK || !reflect.DeepEqual(seenApprover, secApprover) {
		t.Fatalf("recovered approver=%+v ok=%v, want %+v", seenApprover, seenApproverOK, secApprover)
	}
}

func TestContinueBeforeApprovalHasNoApprover(t *testing.T) {
	ctx := context.Background()
	base := flow.NewMemRunStore()
	store := &faultStore{MemRunStore: base}
	var approverSeen atomic.Bool
	wf := newDurFlow(t, "pre-approval", store, nil)
	wf.Step("one", func(context.Context, gobellim.Principal, *durState) error { return nil })
	wf.Step("two", func(ctx context.Context, _ gobellim.Principal, s *durState) error {
		if _, ok := flow.ApproverFrom(ctx); ok {
			approverSeen.Store(true)
		}
		s.Executions++
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	store.arm(1, false)
	res, err := wf.Run(ctx, secRequester, durState{})
	if !errors.Is(err, flow.ErrLeaseLost) || res.Status != flow.Failed {
		t.Fatalf("run status=%v err=%v", res.Status, err)
	}
	if approverSeen.Load() {
		t.Fatal("ApproverFrom was present in an ordinary step")
	}
	store.disarm()
	cont, err := wf.Continue(ctx, secRequester, res.RunID)
	if err != nil || cont.Status != flow.Done {
		t.Fatalf("continue status=%v err=%v", cont.Status, err)
	}
	if approverSeen.Load() {
		t.Fatal("ApproverFrom was restored without an approval")
	}
}
