package flow

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

func p3SamePrincipal(a, b gobellim.Principal) bool {
	return a.UserID == b.UserID && a.Tenant == b.Tenant
}

func TestContinueRequiresSameRequester(t *testing.T) {
	ctx := context.Background()
	t.Run("suspended checkpoint", func(t *testing.T) {
		store := NewMemRunStore()
		var executions atomic.Int32
		wf := p3DurableFlow(t, store, func(*p3DurableState) error {
			executions.Add(1)
			return nil
		})
		res, err := wf.Run(ctx, requester(), p3DurableState{})
		if err != nil || res.Status != Suspended || res.Suspension == nil {
			t.Fatalf("status=%v err=%v", res.Status, err)
		}
		others := []gobellim.Principal{
			{UserID: "u-2", Tenant: "acme"},
			{UserID: "u-1", Tenant: "other"},
		}
		for _, other := range others {
			out, err := wf.Continue(ctx, other, res.RunID)
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("Continue(%+v) err=%v, want ErrUnauthorized", other, err)
			}
			if out.Status != Failed {
				t.Fatalf("Continue(%+v) status=%v, want Failed", other, out.Status)
			}
		}
		if executions.Load() != 0 {
			t.Fatalf("Continue with another requester ran %d steps", executions.Load())
		}
		rec, found, err := store.Load(ctx, res.RunID)
		if err != nil || !found || rec.Status != Suspended || rec.Suspension == nil {
			t.Fatalf("record changed after rejected Continue: rec=%+v found=%v err=%v", rec, found, err)
		}
		if rec.Suspension.Nonce != res.Suspension.Nonce {
			t.Fatalf("suspension nonce changed after rejected Continue")
		}
	})

	t.Run("running checkpoint", func(t *testing.T) {
		base := NewMemRunStore()
		store := &p3CrashStore{MemRunStore: base, failAt: 4, once: true}
		var executions atomic.Int32
		wf := p3DurableFlow(t, store, func(*p3DurableState) error {
			executions.Add(1)
			return nil
		})
		res, err := wf.Run(ctx, requester(), p3DurableState{})
		if err != nil || res.Status != Suspended || res.Suspension == nil {
			t.Fatalf("status=%v err=%v", res.Status, err)
		}
		if _, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("resume err=%v, want ErrLeaseLost", err)
		}
		rec, found, err := base.Load(ctx, res.RunID)
		if err != nil || !found || rec.Status != Running {
			t.Fatalf("record after interrupted resume=%+v found=%v err=%v", rec, found, err)
		}
		before := executions.Load()
		out, err := wf.Continue(ctx, gobellim.Principal{UserID: "u-2", Tenant: "acme"}, res.RunID)
		if !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("Continue err=%v, want ErrUnauthorized", err)
		}
		if out.Status != Failed {
			t.Fatalf("Continue status=%v, want Failed", out.Status)
		}
		if executions.Load() != before {
			t.Fatalf("Continue with another requester ran a step: executions %d -> %d", before, executions.Load())
		}
		after, found, err := base.Load(ctx, res.RunID)
		if err != nil || !found || after.Status != Running || after.Fence != rec.Fence {
			t.Fatalf("record changed after rejected Continue: rec=%+v found=%v err=%v", after, found, err)
		}
	})
}

func TestContinueRestoresApprover(t *testing.T) {
	ctx := context.Background()
	base := NewMemRunStore()
	store := &p3CrashStore{MemRunStore: base, failAt: 4, once: true}
	var (
		mu    sync.Mutex
		seen  []gobellim.Principal
		flags []bool
	)
	wf, err := New[p3DurableState]("restore-approver",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Mode = "refund"
		return nil
	})
	wf.Approve("manager", p3DurableApprove("manager"))
	wf.Step("execute", func(ctx context.Context, _ gobellim.Principal, s *p3DurableState) error {
		p, ok := ApproverFrom(ctx)
		mu.Lock()
		seen = append(seen, p)
		flags = append(flags, ok)
		mu.Unlock()
		s.Executions++
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(ctx, requester(), p3DurableState{})
	if err != nil || res.Status != Suspended || res.Suspension == nil {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	approvedBy := approver("m-9")
	if _, err := wf.Resume(ctx, approvedBy, *res.Suspension, res.State, VerdictApprove); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("resume err=%v, want ErrLeaseLost", err)
	}
	rec, found, err := base.Load(ctx, res.RunID)
	if err != nil || !found || rec.Status != Running {
		t.Fatalf("record after interrupted resume=%+v found=%v err=%v", rec, found, err)
	}
	if !p3SamePrincipal(rec.Approver, approvedBy) {
		t.Fatalf("checkpoint approver=%+v, want %+v", rec.Approver, approvedBy)
	}
	if len(seen) != 1 || !flags[0] || !p3SamePrincipal(seen[0], approvedBy) {
		t.Fatalf("approver during resume=%v/%v, want %+v", seen, flags, approvedBy)
	}

	cont, err := wf.Continue(ctx, requester(), res.RunID)
	if err != nil || cont.Status != Done || cont.State.Executions != 1 {
		t.Fatalf("continue status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	if len(seen) != 2 || !flags[1] || !p3SamePrincipal(seen[1], approvedBy) {
		t.Fatalf("approver restored by Continue=%v/%v, want %+v on every execution", seen, flags, approvedBy)
	}
	final, found, err := base.Load(ctx, res.RunID)
	if err != nil || !found || final.Status != Done || !p3SamePrincipal(final.Approver, approvedBy) {
		t.Fatalf("final record=%+v found=%v err=%v", final, found, err)
	}
}

func TestDurableExpiredApprovalIsTerminalAndConsumesNonce(t *testing.T) {
	ctx := context.Background()
	start := time.Unix(1_700_000_000, 0)
	now := start
	store := NewMemRunStore()
	store.Now = func() time.Time { return now }
	var executions atomic.Int32
	wf, err := New[p3DurableState]("durable-expired",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithClock(func() time.Time { return now }),
		WithTTL(time.Minute),
		WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Mode = "refund"
		return nil
	})
	wf.Approve("manager", p3DurableApprove("manager"))
	wf.Step("execute", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Executions++
		executions.Add(1)
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(ctx, requester(), p3DurableState{})
	if err != nil || res.Status != Suspended || res.Suspension == nil {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	now = start.Add(2 * time.Minute)
	out, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove)
	if !errors.Is(err, ErrExpired) || out.Status != Expired {
		t.Fatalf("expired resume status=%v err=%v, want Expired/ErrExpired", out.Status, err)
	}
	if executions.Load() != 0 {
		t.Fatalf("expired approval ran %d steps", executions.Load())
	}
	rec, found, err := store.Load(ctx, res.RunID)
	if err != nil || !found {
		t.Fatalf("load expired record found=%v err=%v", found, err)
	}
	if rec.Status != Expired || rec.Suspension != nil || rec.Error != "expired" {
		t.Fatalf("expired record=%+v, want terminal Expired checkpoint", rec)
	}

	cont, err := wf.Continue(ctx, requester(), res.RunID)
	if !errors.Is(err, ErrExpired) || cont.Status != Expired {
		t.Fatalf("continue expired status=%v err=%v, want Expired/ErrExpired", cont.Status, err)
	}
	if executions.Load() != 0 {
		t.Fatalf("Continue after expiry ran %d steps", executions.Load())
	}

	// A clock rollback before the expiry must not revive the consumed nonce.
	now = start.Add(30 * time.Second)
	replay, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove)
	if !errors.Is(err, ErrReplay) {
		t.Fatalf("rollback resume status=%v err=%v, want ErrReplay", replay.Status, err)
	}
	if executions.Load() != 0 {
		t.Fatalf("rollback resume ran %d steps", executions.Load())
	}
}

func TestApprovalTargetMustBeFullyBound(t *testing.T) {
	cases := []struct {
		name   string
		target gobellim.Resource
	}{
		{name: "empty type", target: gobellim.Resource{Type: "", ID: "A-1", TenantID: "acme"}},
		{name: "empty id", target: gobellim.Resource{Type: "order", ID: "", TenantID: "acme"}},
		{name: "empty tenant", target: gobellim.Resource{Type: "order", ID: "A-1", TenantID: ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var executions atomic.Int32
			wf, err := New[p3DurableState]("target-bound",
				WithAuthorizer(p3AllowAll()),
				WithAudit(silentAudit{}),
				WithTTL(time.Hour),
			)
			if err != nil {
				t.Fatal(err)
			}
			wf.Approve("manager", ApproveConfig[p3DurableState]{
				Permission: "approve:p3",
				Card: func(_ context.Context, _ gobellim.Principal, _ p3DurableState) (gobellim.ApprovalCard, error) {
					return gobellim.ApprovalCard{
						Tool:      "orders.refund",
						Operation: gobellim.Write,
						Args:      []byte(`{"mode":"refund"}`),
					}, nil
				},
				Target: func(_ context.Context, _ gobellim.Principal, _ p3DurableState) (gobellim.Resource, error) {
					return tc.target, nil
				},
			})
			wf.Step("execute", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
				s.Executions++
				executions.Add(1)
				return nil
			})
			if err := wf.Err(); err != nil {
				t.Fatal(err)
			}

			res, err := wf.Run(ctx, requester(), p3DurableState{})
			if err != nil || res.Status != Suspended || res.Suspension == nil {
				t.Fatalf("status=%v err=%v", res.Status, err)
			}
			out, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove)
			if !errors.Is(err, ErrFlowDrift) {
				t.Fatalf("resume err=%v, want ErrFlowDrift", err)
			}
			if out.Status != Failed {
				t.Fatalf("resume status=%v, want Failed", out.Status)
			}
			if executions.Load() != 0 {
				t.Fatalf("unbound target ran %d steps", executions.Load())
			}
		})
	}
}

func TestSecondApprovalBoundaryClearsPreviousApprover(t *testing.T) {
	ctx := context.Background()
	var (
		betweenSeen      bool
		betweenOK        bool
		secondWhenSeen   bool
		secondCardSeen   bool
		finalSeen        bool
		finalPrincipal   gobellim.Principal
		secondTargetSeen bool
	)
	target := func(_ context.Context, p gobellim.Principal, _ p3State) (gobellim.Resource, error) {
		return gobellim.Resource{Type: "order", ID: "A-1", TenantID: p.Tenant}, nil
	}
	wf := p3New(t)
	wf.Approve("first", ApproveConfig[p3State]{
		Permission: "approve:p3",
		Card: func(_ context.Context, _ gobellim.Principal, _ p3State) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{Tool: "orders.refund", Operation: gobellim.Write, Args: []byte(`{"step":1}`)}, nil
		},
		Target: target,
	})
	wf.Step("between", func(ctx context.Context, _ gobellim.Principal, _ *p3State) error {
		p, ok := ApproverFrom(ctx)
		betweenOK = ok
		betweenSeen = ok && p3SamePrincipal(p, approver("m-1"))
		return nil
	})
	wf.Approve("second", ApproveConfig[p3State]{
		Permission: "approve:p3",
		When: func(ctx context.Context, _ gobellim.Principal, _ p3State) (bool, error) {
			_, secondWhenSeen = ApproverFrom(ctx)
			return true, nil
		},
		Card: func(ctx context.Context, _ gobellim.Principal, _ p3State) (gobellim.ApprovalCard, error) {
			_, secondCardSeen = ApproverFrom(ctx)
			return gobellim.ApprovalCard{Tool: "orders.refund", Operation: gobellim.Write, Args: []byte(`{"step":2}`)}, nil
		},
		Target: func(ctx context.Context, p gobellim.Principal, _ p3State) (gobellim.Resource, error) {
			_, secondTargetSeen = ApproverFrom(ctx)
			return target(ctx, p, p3State{})
		},
	})
	wf.Step("final", func(ctx context.Context, _ gobellim.Principal, _ *p3State) error {
		p, ok := ApproverFrom(ctx)
		finalSeen = ok
		finalPrincipal = p
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}

	res, err := wf.Run(ctx, requester(), p3State{})
	if err != nil || res.Status != Suspended || res.Suspension == nil || res.Suspension.Card.Step != "first" {
		t.Fatalf("first status=%v susp=%+v err=%v", res.Status, res.Suspension, err)
	}
	second, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove)
	if err != nil || second.Status != Suspended || second.Suspension == nil || second.Suspension.Card.Step != "second" {
		t.Fatalf("second status=%v susp=%+v err=%v", second.Status, second.Suspension, err)
	}
	if !betweenOK || !betweenSeen {
		t.Fatalf("step between approvals approver=%v seen=%v, want m-1", betweenOK, betweenSeen)
	}
	if secondWhenSeen || secondCardSeen {
		t.Fatalf("second approval callbacks saw previous approver: when=%v card=%v", secondWhenSeen, secondCardSeen)
	}
	if secondTargetSeen {
		t.Fatal("second approval Target saw previous approver")
	}
	done, err := wf.Resume(ctx, approver("m-2"), *second.Suspension, second.State, VerdictApprove)
	if err != nil || done.Status != Done {
		t.Fatalf("final status=%v err=%v", done.Status, err)
	}
	if !finalSeen || !p3SamePrincipal(finalPrincipal, approver("m-2")) {
		t.Fatalf("final approver=%+v seen=%v, want m-2", finalPrincipal, finalSeen)
	}
}
