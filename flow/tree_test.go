package flow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type p3State struct {
	Mode  string
	Count int
	Init  int
	Path  []string
	Keys  []string
	IDs   []string
}

func p3AllowAll() gobellim.Authorizer {
	return authzFunc(func(context.Context, gobellim.Principal, string, gobellim.Resource) (bool, error) {
		return true, nil
	})
}

func p3New(t *testing.T, opts ...Option) *Flow[p3State] {
	t.Helper()
	base := []Option{
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithTTL(time.Hour),
	}
	base = append(base, opts...)
	f, err := New[p3State]("p3flow", base...)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

type p3Audit struct {
	mu     sync.Mutex
	events []gobellim.Event
}

func (a *p3Audit) Emit(_ context.Context, e gobellim.Event) {
	a.mu.Lock()
	a.events = append(a.events, e)
	a.mu.Unlock()
}

func (a *p3Audit) has(kind gobellim.EventKind) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range a.events {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func p3Append(field *[]string, value string) {
	*field = append(*field, value)
}

func p3Approve(id string) ApproveConfig[p3State] {
	return ApproveConfig[p3State]{
		Permission: "approve:p3",
		Card: func(_ context.Context, _ gobellim.Principal, s p3State) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool:      "orders.refund",
				Operation: gobellim.Write,
				Args:      []byte(`{"mode":"` + s.Mode + `"}`),
			}, nil
		},
		Target: func(_ context.Context, p gobellim.Principal, _ p3State) (gobellim.Resource, error) {
			return gobellim.Resource{Type: "order", ID: "A-1", TenantID: p.Tenant}, nil
		},
	}
}

func TestP3BranchRoutes(t *testing.T) {
	audit := &p3Audit{}
	wf, err := New[p3State]("branch",
		WithAuthorizer(p3AllowAll()),
		WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("start", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
		p3Append(&s.Path, "start")
		return nil
	})
	wf.Branch("route",
		func(_ context.Context, _ gobellim.Principal, s p3State) (string, error) {
			return s.Mode, nil
		},
		map[string]func(*Flow[p3State]){
			"left": func(c *Flow[p3State]) {
				c.Step("l1", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
					p3Append(&s.Path, "l1")
					return nil
				})
				c.Step("l2", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
					p3Append(&s.Path, "l2")
					return nil
				})
			},
			"right": func(c *Flow[p3State]) {
				c.Step("r1", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
					p3Append(&s.Path, "r1")
					return nil
				})
			},
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	res, err := wf.Run(ctx, requester(), p3State{Mode: "left"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Done || strings.Join(res.State.Path, ",") != "start,l1,l2" {
		t.Fatalf("status=%v path=%v", res.Status, res.State.Path)
	}
	res, err = wf.Run(ctx, requester(), p3State{Mode: "right"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Done || strings.Join(res.State.Path, ",") != "start,r1" {
		t.Fatalf("status=%v path=%v", res.Status, res.State.Path)
	}

	bad, err := wf.Run(ctx, requester(), p3State{Mode: "missing"})
	if err == nil || bad.Status != Failed {
		t.Fatalf("status=%v err=%v, want Failed with error", bad.Status, err)
	}
	if !audit.has(gobellim.EventWorkflowFailed) {
		t.Fatal("unknown route did not emit workflow.failed")
	}
	if strings.Join(bad.State.Path, ",") != "start" {
		t.Fatalf("path=%v, want pre-branch state preserved", bad.State.Path)
	}
}

func TestP3BranchRouteError(t *testing.T) {
	audit := &p3Audit{}
	wf, err := New[p3State]("branch",
		WithAuthorizer(p3AllowAll()),
		WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("route failed")
	wf.Branch("route",
		func(context.Context, gobellim.Principal, p3State) (string, error) { return "", sentinel },
		map[string]func(*Flow[p3State]){"x": func(*Flow[p3State]) {}})
	res, err := wf.Run(context.Background(), requester(), p3State{})
	if !errors.Is(err, sentinel) || res.Status != Failed {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if !audit.has(gobellim.EventWorkflowFailed) {
		t.Fatal("route error did not emit workflow.failed")
	}
}

func TestP3BranchNestedApprovalResume(t *testing.T) {
	wf := p3New(t)
	wf.Step("pre", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
		s.Init++
		p3Append(&s.Path, "pre")
		return nil
	})
	wf.Branch("outer",
		func(context.Context, gobellim.Principal, p3State) (string, error) { return "one", nil },
		map[string]func(*Flow[p3State]){
			"one": func(c *Flow[p3State]) {
				c.Step("case-pre", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
					s.Count++
					p3Append(&s.Path, "case-pre")
					return nil
				})
				c.Branch("inner",
					func(context.Context, gobellim.Principal, p3State) (string, error) { return "yes", nil },
					map[string]func(*Flow[p3State]){
						"yes": func(d *Flow[p3State]) {
							d.Step("inner-pre", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
								s.Init++
								p3Append(&s.Path, "inner-pre")
								return nil
							})
							d.Approve("inner-approve", p3Approve("inner-approve"))
							d.Step("inner-post", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
								p3Append(&s.Path, "inner-post")
								return nil
							})
						},
					})
				c.Step("outer-post", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
					p3Append(&s.Path, "outer-post")
					return nil
				})
			},
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(context.Background(), requester(), p3State{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Suspended || res.Suspension == nil {
		t.Fatalf("status=%v susp=%v", res.Status, res.Suspension)
	}
	if strings.Join(res.State.Path, ",") != "pre,case-pre,inner-pre" {
		t.Fatalf("path=%v", res.State.Path)
	}
	if res.Suspension.Card.Step != "inner-approve" || len(res.Suspension.Cursor) != 3 {
		t.Fatalf("card step=%q cursor=%+v", res.Suspension.Card.Step, res.Suspension.Cursor)
	}
	if res.Suspension.Cursor[0].Index != 1 ||
		res.Suspension.Cursor[1].Container != "outer" || res.Suspension.Cursor[1].Case != "one" ||
		res.Suspension.Cursor[2].Container != "inner" || res.Suspension.Cursor[2].Case != "yes" ||
		res.Suspension.Cursor[2].Index != 1 {
		t.Fatalf("cursor=%+v", res.Suspension.Cursor)
	}

	out, err := wf.Resume(context.Background(), approver("m-1"), *res.Suspension, res.State, VerdictApprove)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != Done || strings.Join(out.State.Path, ",") != "pre,case-pre,inner-pre,inner-post,outer-post" {
		t.Fatalf("status=%v path=%v", out.Status, out.State.Path)
	}
	if out.State.Init != 2 || out.State.Count != 1 {
		t.Fatalf("pre-approval steps re-ran: init=%d count=%d", out.State.Init, out.State.Count)
	}
	if out.RunID == "" || out.RunID != res.RunID || out.RunID != res.Suspension.RunID {
		t.Fatalf("run id not stable: run=%q resume=%q susp=%q", res.RunID, out.RunID, res.Suspension.RunID)
	}
	if _, err := wf.Resume(context.Background(), approver("m-1"), *res.Suspension, res.State, VerdictApprove); !errors.Is(err, ErrReplay) {
		t.Fatalf("second resume err=%v, want ErrReplay", err)
	}
}

func TestP3BranchPolicyAndCursorDrift(t *testing.T) {
	sealer, err := gobellim.NewSealer([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	build := func(fourEyes bool) *Flow[p3State] {
		wf, err := New[p3State]("branch",
			WithAuthorizer(p3AllowAll()),
			WithStore(NewMemStore()),
			WithSealer(sealer),
			WithAudit(silentAudit{}),
		)
		if err != nil {
			t.Fatal(err)
		}
		wf.Step("pre", func(context.Context, gobellim.Principal, *p3State) error { return nil })
		wf.Branch("route",
			func(context.Context, gobellim.Principal, p3State) (string, error) { return "case", nil },
			map[string]func(*Flow[p3State]){
				"case": func(c *Flow[p3State]) {
					cfg := p3Approve("gate")
					cfg.FourEyes = fourEyes
					c.Approve("gate", cfg)
				},
			})
		return wf
	}
	oldFlow := build(false)
	res, err := oldFlow.Run(context.Background(), requester(), p3State{})
	if err != nil || res.Status != Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}

	changed := build(true)
	if _, err := changed.Resume(context.Background(), approver("m-1"), *res.Suspension, res.State, VerdictApprove); !errors.Is(err, ErrFlowDrift) {
		t.Fatalf("changed policy err=%v, want ErrFlowDrift", err)
	}

	forged := *res.Suspension
	forged.Cursor = cloneFrames(forged.Cursor)
	forged.Cursor[0].Index = 0
	if _, err := oldFlow.Resume(context.Background(), approver("m-1"), forged, res.State, VerdictApprove); !errors.Is(err, ErrFlowDrift) {
		t.Fatalf("unsigned cursor tamper err=%v, want ErrFlowDrift", err)
	}
	forged.Proof = oldFlow.sign(&forged)
	if _, err := oldFlow.Resume(context.Background(), approver("m-1"), forged, res.State, VerdictApprove); !errors.Is(err, ErrFlowDrift) {
		t.Fatalf("signed non-approval cursor err=%v, want ErrFlowDrift", err)
	}
}

func TestP3BranchValidation(t *testing.T) {
	ctx := context.Background()
	route := func(context.Context, gobellim.Principal, p3State) (string, error) { return "x", nil }
	build := func(c *Flow[p3State]) {}
	cases := map[string]func(*Flow[p3State]){
		"x": build,
	}
	check := func(t *testing.T, run func(*Flow[p3State])) {
		t.Helper()
		wf := p3New(t)
		run(wf)
		if !errors.Is(wf.Err(), gobellim.ErrInvalidConfig) {
			t.Fatalf("err=%v, want ErrInvalidConfig", wf.Err())
		}
		if res, err := wf.Run(ctx, requester(), p3State{}); err == nil || res.Status != Failed {
			t.Fatalf("Run status=%v err=%v, want Failed", res.Status, err)
		}
	}
	t.Run("empty id", func(t *testing.T) { check(t, func(f *Flow[p3State]) { f.Branch("", route, cases) }) })
	t.Run("nil route", func(t *testing.T) { check(t, func(f *Flow[p3State]) { f.Branch("b", nil, cases) }) })
	t.Run("no cases", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) { f.Branch("b", route, nil) })
	})
	t.Run("empty case key", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Branch("b", route, map[string]func(*Flow[p3State]){"": build})
		})
	})
	t.Run("nil case body", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Branch("b", route, map[string]func(*Flow[p3State]){"x": nil})
		})
	})
	t.Run("duplicate branch id", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Step("b", func(context.Context, gobellim.Principal, *p3State) error { return nil })
			f.Branch("b", route, cases)
		})
	})
	t.Run("child duplicate id", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Step("same", func(context.Context, gobellim.Principal, *p3State) error { return nil })
			f.Branch("b", route, map[string]func(*Flow[p3State]){
				"x": func(c *Flow[p3State]) {
					c.Step("same", func(context.Context, gobellim.Principal, *p3State) error { return nil })
				},
			})
		})
	})
	t.Run("loop empty id", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Loop("", 2, func(context.Context, gobellim.Principal, p3State) (bool, error) { return true, nil }, build)
		})
	})
	t.Run("loop max zero", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Loop("l", 0, func(context.Context, gobellim.Principal, p3State) (bool, error) { return true, nil }, build)
		})
	})
	t.Run("loop nil until", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) { f.Loop("l", 2, nil, build) })
	})
	t.Run("loop nil body", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Loop("l", 2, func(context.Context, gobellim.Principal, p3State) (bool, error) { return true, nil }, nil)
		})
	})
	t.Run("loop empty body", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Loop("l", 2, func(context.Context, gobellim.Principal, p3State) (bool, error) { return true, nil }, build)
		})
	})
	t.Run("loop duplicate id", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Step("l", func(context.Context, gobellim.Principal, *p3State) error { return nil })
			f.Loop("l", 2, func(context.Context, gobellim.Principal, p3State) (bool, error) { return true, nil }, build)
		})
	})
	t.Run("parallel empty id", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Parallel("", []ParallelBranch[p3State]{{ID: "a", Run: p3BranchRun}},
				func(context.Context, gobellim.Principal, *p3State, map[string]p3State) error { return nil })
		})
	})
	t.Run("parallel no branches", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Parallel("p", nil, func(context.Context, gobellim.Principal, *p3State, map[string]p3State) error { return nil })
		})
	})
	t.Run("parallel nil merge", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Parallel("p", []ParallelBranch[p3State]{{ID: "a", Run: p3BranchRun}}, nil)
		})
	})
	t.Run("parallel empty branch id", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Parallel("p", []ParallelBranch[p3State]{{ID: "", Run: p3BranchRun}},
				func(context.Context, gobellim.Principal, *p3State, map[string]p3State) error { return nil })
		})
	})
	t.Run("parallel nil branch run", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Parallel("p", []ParallelBranch[p3State]{{ID: "a"}},
				func(context.Context, gobellim.Principal, *p3State, map[string]p3State) error { return nil })
		})
	})
	t.Run("parallel duplicate branch", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Parallel("p", []ParallelBranch[p3State]{{ID: "a", Run: p3BranchRun}, {ID: "a", Run: p3BranchRun}},
				func(context.Context, gobellim.Principal, *p3State, map[string]p3State) error { return nil })
		})
	})
	t.Run("parallel duplicate id", func(t *testing.T) {
		check(t, func(f *Flow[p3State]) {
			f.Step("p", func(context.Context, gobellim.Principal, *p3State) error { return nil })
			f.Parallel("p", []ParallelBranch[p3State]{{ID: "a", Run: p3BranchRun}},
				func(context.Context, gobellim.Principal, *p3State, map[string]p3State) error { return nil })
		})
	})
}

func p3BranchRun(_ context.Context, _ gobellim.Principal, s p3State) (p3State, error) {
	return s, nil
}

func TestP3LoopUntilAndLimit(t *testing.T) {
	ctx := context.Background()
	wf := p3New(t)
	wf.Loop("count", 5,
		func(_ context.Context, _ gobellim.Principal, s p3State) (bool, error) { return s.Count >= 3, nil },
		func(c *Flow[p3State]) {
			c.Step("inc", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
				s.Count++
				return nil
			})
		})
	res, err := wf.Run(ctx, requester(), p3State{})
	if err != nil || res.Status != Done || res.State.Count != 3 {
		t.Fatalf("status=%v count=%d err=%v", res.Status, res.State.Count, err)
	}

	audit := &p3Audit{}
	limited, err := New[p3State]("loop",
		WithAuthorizer(p3AllowAll()),
		WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	limited.Loop("spin", 2,
		func(context.Context, gobellim.Principal, p3State) (bool, error) { return false, nil },
		func(c *Flow[p3State]) {
			c.Step("inc", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
				s.Count++
				return nil
			})
		})
	out, err := limited.Run(ctx, requester(), p3State{})
	if !errors.Is(err, gobellim.ErrMaxSteps) || out.Status != Failed {
		t.Fatalf("status=%v err=%v, want Failed ErrMaxSteps", out.Status, err)
	}
	if !strings.Contains(err.Error(), "loop spin exceeded 2 iterations") {
		t.Fatalf("err=%q", err)
	}
	if out.State.Count != 2 {
		t.Fatalf("body ran %d times, want 2", out.State.Count)
	}
	if !audit.has(gobellim.EventWorkflowFailed) {
		t.Fatal("loop limit did not emit workflow.failed")
	}

	sentinel := errors.New("until broken")
	broken := p3New(t)
	broken.Loop("l", 2,
		func(context.Context, gobellim.Principal, p3State) (bool, error) { return false, sentinel },
		func(c *Flow[p3State]) {
			c.Step("one", func(context.Context, gobellim.Principal, *p3State) error { return nil })
		})
	if out, err := broken.Run(ctx, requester(), p3State{}); !errors.Is(err, sentinel) || out.Status != Failed {
		t.Fatalf("status=%v err=%v", out.Status, err)
	}
}

func TestP3LoopApprovalResumesSameIteration(t *testing.T) {
	wf := p3New(t)
	wf.Step("init", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
		s.Init++
		return nil
	})
	wf.Loop("retry", 3,
		func(_ context.Context, _ gobellim.Principal, s p3State) (bool, error) { return s.Count >= 2, nil },
		func(body *Flow[p3State]) {
			body.Step("work", func(ctx context.Context, _ gobellim.Principal, s *p3State) error {
				s.Count++
				s.IDs = append(s.IDs, StepIDFrom(ctx))
				s.Keys = append(s.Keys, StepKeyFrom(ctx))
				return nil
			})
			body.Approve("gate", p3Approve("gate"))
		})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := wf.Run(ctx, requester(), p3State{})
	if err != nil || res.Status != Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if res.State.Count != 1 || res.State.Init != 1 {
		t.Fatalf("state=%+v", res.State)
	}
	if len(res.Suspension.Cursor) != 2 || res.Suspension.Cursor[1].Container != "retry" ||
		res.Suspension.Cursor[1].Iteration != 0 || res.Suspension.Cursor[1].Index != 1 {
		t.Fatalf("cursor=%+v", res.Suspension.Cursor)
	}

	second, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove)
	if err != nil {
		t.Fatal(err)
	}
	if second.Status != Suspended || second.State.Count != 2 || second.State.Init != 1 {
		t.Fatalf("status=%v state=%+v", second.Status, second.State)
	}
	if second.RunID != res.RunID {
		t.Fatalf("run id changed: %q -> %q", res.RunID, second.RunID)
	}
	if second.Suspension.Nonce == res.Suspension.Nonce {
		t.Fatal("a later approval reused the old nonce")
	}
	if second.Suspension.Cursor[1].Iteration != 1 {
		t.Fatalf("second cursor=%+v", second.Suspension.Cursor)
	}
	if len(second.State.Keys) != 2 || second.State.Keys[0] == second.State.Keys[1] {
		t.Fatalf("loop iteration keys=%v, want two distinct keys", second.State.Keys)
	}
	for _, id := range second.State.IDs {
		if id != "work" {
			t.Fatalf("step id=%q, want work", id)
		}
	}
	if len(second.State.Keys[0]) != 64 {
		t.Fatalf("key length=%d, want sha256 hex", len(second.State.Keys[0]))
	}

	final, err := wf.Resume(ctx, approver("m-1"), *second.Suspension, second.State, VerdictApprove)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != Done || final.State.Count != 2 || final.State.Init != 1 {
		t.Fatalf("status=%v state=%+v", final.Status, final.State)
	}
}

// A change to the approval policy at the step the cursor names is drift, not a
// way to loosen the stored approval.
func TestP3LoopApprovalPolicyChanged(t *testing.T) {
	sealer, err := gobellim.NewSealer([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	build := func(fourEyes bool) *Flow[p3State] {
		wf, err := New[p3State]("loop",
			WithAuthorizer(p3AllowAll()),
			WithStore(NewMemStore()),
			WithSealer(sealer),
			WithAudit(silentAudit{}),
		)
		if err != nil {
			t.Fatal(err)
		}
		wf.Loop("l", 2,
			func(context.Context, gobellim.Principal, p3State) (bool, error) { return false, nil },
			func(c *Flow[p3State]) {
				cfg := p3Approve("gate")
				cfg.FourEyes = fourEyes
				c.Approve("gate", cfg)
			})
		return wf
	}
	res, err := build(false).Run(context.Background(), requester(), p3State{})
	if err != nil || res.Status != Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if _, err := build(true).Resume(context.Background(), approver("m-1"), *res.Suspension, res.State, VerdictApprove); !errors.Is(err, ErrFlowDrift) {
		t.Fatalf("err=%v, want ErrFlowDrift", err)
	}
}

type p3ParState struct {
	Base     string
	Left     string
	Right    string
	Path     []string
	LeftID   string
	RightID  string
	LeftKey  string
	RightKey string
}

func TestP3ParallelConcurrentIsolatedAndMerged(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	wf, err := New[p3ParState]("parallel",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	startL := make(chan struct{})
	startR := make(chan struct{})
	wf.Step("start", func(_ context.Context, _ gobellim.Principal, s *p3ParState) error {
		s.Base = "base"
		s.Path = append(s.Path, "start")
		return nil
	})
	wf.Parallel("par", []ParallelBranch[p3ParState]{
		{
			ID: "left",
			Run: func(ctx context.Context, _ gobellim.Principal, s p3ParState) (p3ParState, error) {
				close(startL)
				select {
				case <-startR:
				case <-ctx.Done():
					return s, ctx.Err()
				}
				s.Left = "L"
				s.LeftID = StepIDFrom(ctx)
				s.LeftKey = StepKeyFrom(ctx)
				s.Path = append(s.Path, "left")
				return s, nil
			},
		},
		{
			ID: "right",
			Run: func(ctx context.Context, _ gobellim.Principal, s p3ParState) (p3ParState, error) {
				close(startR)
				select {
				case <-startL:
				case <-ctx.Done():
					return s, ctx.Err()
				}
				s.Right = "R"
				s.RightID = StepIDFrom(ctx)
				s.RightKey = StepKeyFrom(ctx)
				s.Path = append(s.Path, "right")
				return s, nil
			},
		},
	}, func(ctx context.Context, _ gobellim.Principal, s *p3ParState, results map[string]p3ParState) error {
		if StepIDFrom(ctx) != "par" {
			return errors.New("merge has wrong step id")
		}
		if strings.Join(s.Path, ",") != "start" {
			return errors.New("parent state was mutated before merge")
		}
		l, okL := results["left"]
		r, okR := results["right"]
		if !okL || !okR || len(results) != 2 {
			return errors.New("missing branch result")
		}
		if strings.Contains(strings.Join(l.Path, ","), "right") || strings.Contains(strings.Join(r.Path, ","), "left") {
			return errors.New("sibling state leaked between branches")
		}
		s.Left = l.Left
		s.Right = r.Right
		s.LeftID = l.LeftID
		s.RightID = r.RightID
		s.LeftKey = l.LeftKey
		s.RightKey = r.RightKey
		s.Path = append(s.Path, "merge")
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	res, err := wf.Run(ctx, requester(), p3ParState{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Done || res.State.Left != "L" || res.State.Right != "R" ||
		strings.Join(res.State.Path, ",") != "start,merge" || res.State.Base != "base" {
		t.Fatalf("status=%v state=%+v", res.Status, res.State)
	}
	if res.State.LeftID != "par.left" || res.State.RightID != "par.right" {
		t.Fatalf("branch ids=%q/%q", res.State.LeftID, res.State.RightID)
	}
	if len(res.State.LeftKey) != 64 || len(res.State.RightKey) != 64 || res.State.LeftKey == res.State.RightKey {
		t.Fatalf("branch keys=%q/%q", res.State.LeftKey, res.State.RightKey)
	}
}

func TestP3ParallelErrorCancelsAndSkipsMerge(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("branch failed")
	aReady := make(chan struct{})
	var canceled atomic.Bool
	var mergeCalled atomic.Bool
	audit := &p3Audit{}
	wf, err := New[p3ParState]("parallel",
		WithAuthorizer(p3AllowAll()),
		WithAudit(audit),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Parallel("par", []ParallelBranch[p3ParState]{
		{
			ID: "slow",
			Run: func(ctx context.Context, _ gobellim.Principal, s p3ParState) (p3ParState, error) {
				close(aReady)
				<-ctx.Done()
				canceled.Store(true)
				return s, ctx.Err()
			},
		},
		{
			ID: "fail",
			Run: func(ctx context.Context, _ gobellim.Principal, s p3ParState) (p3ParState, error) {
				select {
				case <-aReady:
				case <-ctx.Done():
					return s, ctx.Err()
				}
				return s, sentinel
			},
		},
	}, func(context.Context, gobellim.Principal, *p3ParState, map[string]p3ParState) error {
		mergeCalled.Store(true)
		return nil
	})
	res, err := wf.Run(ctx, requester(), p3ParState{})
	if !errors.Is(err, sentinel) || res.Status != Failed {
		t.Fatalf("status=%v err=%v, want Failed sentinel", res.Status, err)
	}
	if !canceled.Load() {
		t.Fatal("sibling was not cancelled")
	}
	if mergeCalled.Load() {
		t.Fatal("merge ran after a branch error")
	}
	if !audit.has(gobellim.EventWorkflowFailed) {
		t.Fatal("parallel failure did not emit workflow.failed")
	}
}

type p3BadState struct {
	Ch chan int
}

func TestP3ParallelCloneError(t *testing.T) {
	var ran atomic.Bool
	var merged atomic.Bool
	wf, err := New[p3BadState]("parallel",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Parallel("par", []ParallelBranch[p3BadState]{
		{
			ID: "one",
			Run: func(_ context.Context, _ gobellim.Principal, s p3BadState) (p3BadState, error) {
				ran.Store(true)
				return s, nil
			},
		},
	}, func(context.Context, gobellim.Principal, *p3BadState, map[string]p3BadState) error {
		merged.Store(true)
		return nil
	})
	res, err := wf.Run(context.Background(), requester(), p3BadState{Ch: make(chan int)})
	if err == nil || res.Status != Failed || !strings.Contains(err.Error(), "clone state") {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if ran.Load() || merged.Load() {
		t.Fatalf("ran=%v merged=%v, want both false", ran.Load(), merged.Load())
	}
}
