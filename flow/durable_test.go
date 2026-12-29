package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type p3DurableState struct {
	Mode       string
	Count      int
	Executions int
	Keys       []string
	Path       []string
}

func p3DurableApprove(id string) ApproveConfig[p3DurableState] {
	return ApproveConfig[p3DurableState]{
		Permission: "approve:p3",
		Card: func(_ context.Context, _ gobellim.Principal, s p3DurableState) (gobellim.ApprovalCard, error) {
			return gobellim.ApprovalCard{
				Tool:      "orders.refund",
				Operation: gobellim.Write,
				Args:      []byte(fmt.Sprintf(`{"mode":%q}`, s.Mode)),
			}, nil
		},
		Target: func(_ context.Context, p gobellim.Principal, _ p3DurableState) (gobellim.Resource, error) {
			return gobellim.Resource{Type: "order", ID: "A-1", TenantID: p.Tenant}, nil
		},
	}
}

func p3DurableFlow(t *testing.T, store RunStore, execute func(*p3DurableState) error) *Flow[p3DurableState] {
	t.Helper()
	wf, err := New[p3DurableState]("durable",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("propose", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Mode = "refund"
		s.Count = 1
		return nil
	})
	wf.Approve("manager", p3DurableApprove("manager"))
	wf.Step("execute", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Executions++
		if execute != nil {
			return execute(s)
		}
		return nil
	})
	if err := wf.Err(); err != nil {
		t.Fatal(err)
	}
	return wf
}

func TestP3WithRunStoreValidation(t *testing.T) {
	authz := p3AllowAll()
	if _, err := New[p3State]("f", WithAuthorizer(authz), WithAudit(silentAudit{}), WithRunStore(NewMemRunStore(), 0)); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("zero ttl err=%v, want ErrInvalidConfig", err)
	}
	if _, err := New[p3State]("f", WithAuthorizer(authz), WithAudit(silentAudit{}), WithRunStore(NewMemRunStore(), -time.Second)); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("negative ttl err=%v, want ErrInvalidConfig", err)
	}
	if _, err := New[p3State]("f", WithAuthorizer(authz), WithAudit(silentAudit{}), WithRunStore(nil, time.Minute)); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil store with ttl err=%v, want ErrInvalidConfig", err)
	}
	if _, err := New[p3State]("f", WithAuthorizer(authz), WithAudit(silentAudit{}), WithRunStore(nil, 0)); err != nil {
		t.Fatalf("nil store zero ttl err=%v, want nil", err)
	}
	if _, err := New[p3State]("f", WithAuthorizer(authz), WithAudit(silentAudit{}), WithRunStore(NewMemRunStore(), time.Minute)); err != nil {
		t.Fatalf("valid run store err=%v", err)
	}
}

func TestP3DurableRunSavesSuspensionAndResumeCheckpoints(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	var wf *Flow[p3DurableState]
	var runID string
	var runningRec RunRecord
	var runningFound bool
	var runningErr error
	var executions atomic.Int32
	wf = p3DurableFlow(t, store, func(s *p3DurableState) error {
		executions.Add(1)
		runningRec, runningFound, runningErr = store.Load(ctx, runID)
		return nil
	})
	res, err := wf.Run(ctx, requester(), p3DurableState{})
	if err != nil || res.Status != Suspended || res.Suspension == nil {
		t.Fatalf("status=%v err=%v susp=%v", res.Status, err, res.Suspension)
	}
	runID = res.RunID
	if res.RunID == "" || res.Suspension.RunID != res.RunID {
		t.Fatalf("run id=%q suspension run id=%q", res.RunID, res.Suspension.RunID)
	}
	rec, found, err := store.Load(ctx, res.RunID)
	if err != nil || !found {
		t.Fatalf("load suspended record found=%v err=%v", found, err)
	}
	if rec.Status != Suspended || rec.Suspension == nil || rec.Suspension.Nonce != res.Suspension.Nonce {
		t.Fatalf("record=%+v", rec)
	}
	if len(rec.Cursor) != len(res.Suspension.Cursor) || rec.Cursor[0].Index != 1 {
		t.Fatalf("record cursor=%+v suspension cursor=%+v", rec.Cursor, res.Suspension.Cursor)
	}
	var stored p3DurableState
	if err := json.Unmarshal(rec.State, &stored); err != nil || stored.Mode != "refund" || stored.Count != 1 {
		t.Fatalf("stored state=%+v err=%v", stored, err)
	}
	// Run released its lease when it returned.
	probe, ok, err := store.Acquire(ctx, res.RunID, "probe", time.Minute)
	if err != nil || !ok {
		t.Fatalf("lease still held after Run: ok=%v err=%v", ok, err)
	}
	if err := store.Release(ctx, res.RunID, probe); err != nil {
		t.Fatal(err)
	}

	out, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove)
	if err != nil || out.Status != Done || out.State.Executions != 1 {
		t.Fatalf("status=%v state=%+v err=%v", out.Status, out.State, err)
	}
	if executions.Load() != 1 {
		t.Fatalf("execute ran %d times, want 1", executions.Load())
	}
	if !runningFound || runningErr != nil {
		t.Fatalf("step did not observe Running record: found=%v err=%v", runningFound, runningErr)
	}
	if runningRec.Status != Running || runningRec.Suspension != nil || len(runningRec.Cursor) != 1 || runningRec.Cursor[0].Index != 2 {
		t.Fatalf("Running record=%+v", runningRec)
	}
	final, found, err := store.Load(ctx, res.RunID)
	if err != nil || !found || final.Status != Done || final.Suspension != nil {
		t.Fatalf("final record=%+v found=%v err=%v", final, found, err)
	}

	if _, err := wf.Resume(ctx, approver("m-2"), *res.Suspension, res.State, VerdictApprove); !errors.Is(err, ErrReplay) {
		t.Fatalf("repeated resume err=%v, want ErrReplay", err)
	}
	if executions.Load() != 1 {
		t.Fatalf("repeated resume executed the step: %d", executions.Load())
	}
	cont, err := wf.Continue(ctx, requester(), res.RunID)
	if err != nil || cont.Status != Done || cont.State.Executions != 1 {
		t.Fatalf("continue done status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	if executions.Load() != 1 {
		t.Fatalf("continue on Done re-executed the step: %d", executions.Load())
	}
}

func TestP3DurableConcurrentResumeSingleExecution(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	var executions atomic.Int32
	wf := p3DurableFlow(t, store, func(*p3DurableState) error {
		executions.Add(1)
		return nil
	})
	res, err := wf.Run(ctx, requester(), p3DurableState{})
	if err != nil || res.Status != Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	start := make(chan struct{})
	type outcome struct {
		res Result[p3DurableState]
		err error
	}
	outcomes := make([]outcome, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove)
			outcomes[i] = outcome{res: out, err: err}
		}()
	}
	close(start)
	wg.Wait()
	dones, failures := 0, 0
	for _, o := range outcomes {
		if o.err == nil && o.res.Status == Done {
			dones++
			continue
		}
		if errors.Is(o.err, ErrRunBusy) || errors.Is(o.err, ErrReplay) {
			failures++
			continue
		}
		t.Fatalf("unexpected outcome status=%v err=%v", o.res.Status, o.err)
	}
	if dones != 1 || failures != 1 {
		t.Fatalf("dones=%d failures=%d, want 1/1", dones, failures)
	}
	if executions.Load() != 1 {
		t.Fatalf("execute ran %d times, want 1", executions.Load())
	}
}

type p3CrashStore struct {
	*MemRunStore
	mu     sync.Mutex
	failAt int
	once   bool
	calls  int
}

func (s *p3CrashStore) Save(ctx context.Context, runID string, rec RunRecord, lease Lease) error {
	s.mu.Lock()
	s.calls++
	call := s.calls
	failAt := s.failAt
	if failAt > 0 && call >= failAt && s.once {
		s.failAt = 0
	}
	s.mu.Unlock()
	if failAt > 0 && call >= failAt {
		return fmt.Errorf("%w: injected save failure", ErrLeaseLost)
	}
	return s.MemRunStore.Save(ctx, runID, rec, lease)
}

func (s *p3CrashStore) disableFailure() {
	s.mu.Lock()
	s.failAt = 0
	s.mu.Unlock()
}

func TestP3DurableRecoveryContinuesAfterCrash(t *testing.T) {
	ctx := context.Background()
	base := NewMemRunStore()
	store := &p3CrashStore{MemRunStore: base, failAt: 2}
	wf, err := New[p3DurableState]("recover",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	keys := map[string][]string{}
	recordKey := func(ctx context.Context) {
		mu.Lock()
		keys[StepIDFrom(ctx)] = append(keys[StepIDFrom(ctx)], StepKeyFrom(ctx))
		mu.Unlock()
	}
	wf.Step("one", func(ctx context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Count++
		recordKey(ctx)
		return nil
	})
	wf.Step("two", func(ctx context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Count++
		s.Path = append(s.Path, "two")
		recordKey(ctx)
		return nil
	})
	wf.Step("three", func(ctx context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Count++
		s.Path = append(s.Path, "three")
		recordKey(ctx)
		return nil
	})

	crashed, err := wf.Run(ctx, requester(), p3DurableState{})
	if !errors.Is(err, ErrLeaseLost) || crashed.Status != Failed {
		t.Fatalf("crash run status=%v err=%v, want Failed ErrLeaseLost", crashed.Status, err)
	}
	if crashed.RunID == "" {
		t.Fatal("failed durable run has no RunID")
	}
	rec, found, err := base.Load(ctx, crashed.RunID)
	if err != nil || !found || rec.Status != Running {
		t.Fatalf("record after crash=%+v found=%v err=%v", rec, found, err)
	}
	var mid p3DurableState
	if err := json.Unmarshal(rec.State, &mid); err != nil || mid.Count != 1 {
		t.Fatalf("checkpoint state=%+v err=%v, want after step one only", mid, err)
	}

	store.disableFailure()
	out, err := wf.Continue(ctx, requester(), crashed.RunID)
	if err != nil || out.Status != Done {
		t.Fatalf("continue status=%v state=%+v err=%v", out.Status, out.State, err)
	}
	if out.State.Count != 3 || fmt.Sprint(out.State.Path) != "[two three]" {
		t.Fatalf("state=%+v", out.State)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys["one"]) != 1 {
		t.Fatalf("completed step one ran %d times, want 1", len(keys["one"]))
	}
	if len(keys["two"]) != 2 || keys["two"][0] != keys["two"][1] {
		t.Fatalf("retried step two keys=%v, want the same idempotency key twice", keys["two"])
	}
	if len(keys["three"]) != 1 {
		t.Fatalf("step three ran %d times, want 1", len(keys["three"]))
	}
	if len(keys["one"][0]) != 64 {
		t.Fatalf("step key length=%d", len(keys["one"][0]))
	}
}

func TestP3DurableRecoveryInsideLoop(t *testing.T) {
	ctx := context.Background()
	base := NewMemRunStore()
	store := &p3CrashStore{MemRunStore: base, failAt: 2}
	wf, err := New[p3DurableState]("looprecover",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	var external atomic.Int32
	wf.Loop("l", 3,
		func(_ context.Context, _ gobellim.Principal, s p3DurableState) (bool, error) {
			return s.Count >= 2, nil
		},
		func(c *Flow[p3DurableState]) {
			c.Step("inc", func(ctx context.Context, _ gobellim.Principal, s *p3DurableState) error {
				external.Add(1)
				s.Count++
				s.Keys = append(s.Keys, StepKeyFrom(ctx))
				return nil
			})
		})
	crashed, err := wf.Run(ctx, requester(), p3DurableState{})
	if !errors.Is(err, ErrLeaseLost) || crashed.Status != Failed {
		t.Fatalf("status=%v err=%v", crashed.Status, err)
	}
	store.disableFailure()
	out, err := wf.Continue(ctx, requester(), crashed.RunID)
	if err != nil || out.Status != Done || out.State.Count != 2 {
		t.Fatalf("continue status=%v state=%+v err=%v", out.Status, out.State, err)
	}
	if external.Load() != 2 {
		t.Fatalf("loop body ran %d times externally, want 2 total (no re-run of iteration 0)", external.Load())
	}
	if len(out.State.Keys) != 2 || out.State.Keys[0] == out.State.Keys[1] {
		t.Fatalf("loop keys=%v", out.State.Keys)
	}
}

func TestP3DurableTransientCheckpointFailureDoesNotBecomeFailedRecord(t *testing.T) {
	ctx := context.Background()
	base := NewMemRunStore()
	store := &p3CrashStore{MemRunStore: base, failAt: 2, once: true}
	wf, err := New[p3DurableState]("transient",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("one", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Count++
		return nil
	})
	wf.Step("two", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Count++
		return nil
	})
	crashed, err := wf.Run(ctx, requester(), p3DurableState{})
	if !errors.Is(err, ErrLeaseLost) || crashed.Status != Failed {
		t.Fatalf("status=%v err=%v", crashed.Status, err)
	}
	rec, found, err := base.Load(ctx, crashed.RunID)
	if err != nil || !found || rec.Status != Running {
		t.Fatalf("lease-lost checkpoint overwrote record: rec=%+v found=%v err=%v", rec, found, err)
	}
	out, err := wf.Continue(ctx, requester(), crashed.RunID)
	if err != nil || out.Status != Done || out.State.Count != 2 {
		t.Fatalf("continue status=%v state=%+v err=%v", out.Status, out.State, err)
	}
}

func TestP3DurableContinueSuspendedAndTerminal(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	wf := p3DurableFlow(t, store, nil)
	res, err := wf.Run(ctx, requester(), p3DurableState{})
	if err != nil || res.Status != Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	cont, err := wf.Continue(ctx, requester(), res.RunID)
	if err != nil || cont.Status != Suspended || cont.Suspension == nil {
		t.Fatalf("continue suspended status=%v susp=%v err=%v", cont.Status, cont.Suspension, err)
	}
	if cont.Suspension.Nonce != res.Suspension.Nonce || cont.Suspension.RunID != res.RunID || cont.State.Mode != "refund" {
		t.Fatalf("continue suspended returned=%+v state=%+v", cont.Suspension, cont.State)
	}

	unknown, err := wf.Continue(ctx, requester(), "run_missing")
	if !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("unknown continue err=%v, want ErrRunNotFound", err)
	}
	if unknown.Status != Failed {
		t.Fatalf("unknown continue status=%v, want Failed", unknown.Status)
	}

	noStore := p3New(t)
	if _, err := noStore.Continue(ctx, requester(), "run"); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("continue without store err=%v, want ErrInvalidConfig", err)
	}

	rej, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictReject)
	if err != nil || rej.Status != Rejected {
		t.Fatalf("reject status=%v err=%v", rej.Status, err)
	}
	rejCont, err := wf.Continue(ctx, requester(), res.RunID)
	if err != nil || rejCont.Status != Rejected || rejCont.State.Executions != 0 {
		t.Fatalf("continue rejected status=%v state=%+v err=%v", rejCont.Status, rejCont.State, err)
	}
}

func TestP3DurableContinueFailedTerminal(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	sentinel := errors.New("step boom")
	wf, err := New[p3DurableState]("fail",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("mark", func(_ context.Context, _ gobellim.Principal, s *p3DurableState) error {
		s.Count = 7
		return nil
	})
	wf.Step("boom", func(context.Context, gobellim.Principal, *p3DurableState) error {
		return sentinel
	})
	res, err := wf.Run(ctx, requester(), p3DurableState{})
	if !errors.Is(err, sentinel) || res.Status != Failed {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	// RunRecord.Error persists only the message, so Continue reconstructs a
	// fresh errors.New(rec.Error) and cannot preserve the sentinel's identity.
	// Matching the text is the strongest guarantee a durable record can keep.
	cont, err := wf.Continue(ctx, requester(), res.RunID)
	if cont.Status != Failed || cont.State.Count != 7 || err == nil || err.Error() != sentinel.Error() {
		t.Fatalf("continue failed status=%v state=%+v err=%v", cont.Status, cont.State, err)
	}
	rec, found, err := store.Load(ctx, res.RunID)
	if err != nil || !found || rec.Status != Failed || rec.Error != sentinel.Error() {
		t.Fatalf("failed record=%+v found=%v err=%v", rec, found, err)
	}
}

func TestP3DurableStateMustSerialize(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	wf, err := New[p3BadState]("bad",
		WithAuthorizer(p3AllowAll()),
		WithAudit(silentAudit{}),
		WithRunStore(store, time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	wf.Step("noop", func(context.Context, gobellim.Principal, *p3BadState) error { return nil })
	res, err := wf.Run(ctx, requester(), p3BadState{Ch: make(chan int)})
	if err == nil || res.Status != Failed || !strings.Contains(err.Error(), "serialize state") {
		t.Fatalf("status=%v err=%v, want Failed serialize state", res.Status, err)
	}
}

func TestP3StepIdentityAndKeys(t *testing.T) {
	ctx := context.Background()
	var (
		stepID, stepKey     string
		whenID, whenKey     string
		cardID, cardKey     string
		targetID, targetKey string
		whenApproverSeen    bool
		afterID, afterKey   string
		secret              = "top-secret-order"
	)
	wf := p3New(t)
	wf.Step("one", func(ctx context.Context, _ gobellim.Principal, s *p3State) error {
		stepID, stepKey = StepIDFrom(ctx), StepKeyFrom(ctx)
		s.Mode = secret
		return nil
	})
	wf.Approve("gate", ApproveConfig[p3State]{
		Permission: "approve:p3",
		When: func(ctx context.Context, _ gobellim.Principal, _ p3State) (bool, error) {
			whenID, whenKey = StepIDFrom(ctx), StepKeyFrom(ctx)
			_, whenApproverSeen = ApproverFrom(ctx)
			return true, nil
		},
		Card: func(ctx context.Context, _ gobellim.Principal, _ p3State) (gobellim.ApprovalCard, error) {
			cardID, cardKey = StepIDFrom(ctx), StepKeyFrom(ctx)
			return gobellim.ApprovalCard{Tool: "orders.refund", Operation: gobellim.Write, Args: []byte(`{"a":1}`)}, nil
		},
		Target: func(ctx context.Context, p gobellim.Principal, _ p3State) (gobellim.Resource, error) {
			targetID, targetKey = StepIDFrom(ctx), StepKeyFrom(ctx)
			return gobellim.Resource{Type: "order", ID: "A-1", TenantID: p.Tenant}, nil
		},
	})
	wf.Step("after", func(ctx context.Context, _ gobellim.Principal, _ *p3State) error {
		afterID, afterKey = StepIDFrom(ctx), StepKeyFrom(ctx)
		return nil
	})
	res, err := wf.Run(ctx, requester(), p3State{})
	if err != nil || res.Status != Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	done, err := wf.Resume(ctx, approver("m-1"), *res.Suspension, res.State, VerdictApprove)
	if err != nil || done.Status != Done {
		t.Fatalf("resume status=%v err=%v", done.Status, err)
	}
	if stepID != "one" || whenID != "gate" || cardID != "gate" || targetID != "gate" || afterID != "after" {
		t.Fatalf("ids=%q/%q/%q/%q/%q", stepID, whenID, cardID, targetID, afterID)
	}
	for name, key := range map[string]string{
		"step": stepKey, "when": whenKey, "card": cardKey, "target": targetKey, "after": afterKey,
	} {
		if len(key) != 64 {
			t.Fatalf("%s key length=%d, want 64 hex", name, len(key))
		}
		if strings.Contains(key, secret) {
			t.Fatalf("%s key contains state secret", name)
		}
	}
	if whenKey != cardKey || cardKey != targetKey {
		t.Fatalf("approval keys differ: when=%q card=%q target=%q", whenKey, cardKey, targetKey)
	}
	if stepKey == afterKey || stepKey == cardKey || afterKey == cardKey {
		t.Fatal("different steps share an idempotency key")
	}
	if whenApproverSeen {
		t.Fatal("ApproverFrom is present before an approval")
	}
	if res.RunID == "" || res.RunID != done.RunID || res.RunID != res.Suspension.RunID {
		t.Fatalf("run ids: run=%q resume=%q susp=%q", res.RunID, done.RunID, res.Suspension.RunID)
	}
}

func TestP3ResumeAcceptsEmptyCursorOnlyForTopLevelApproval(t *testing.T) {
	ctx := context.Background()
	sealer, err := gobellim.NewSealer([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	buildTop := func() *Flow[p3State] {
		wf, err := New[p3State]("top",
			WithAuthorizer(p3AllowAll()),
			WithStore(NewMemStore()),
			WithSealer(sealer),
			WithAudit(silentAudit{}),
		)
		if err != nil {
			t.Fatal(err)
		}
		wf.Step("pre", func(context.Context, gobellim.Principal, *p3State) error { return nil })
		wf.Approve("gate", p3Approve("gate"))
		wf.Step("post", func(_ context.Context, _ gobellim.Principal, s *p3State) error {
			s.Count++
			return nil
		})
		return wf
	}
	f := buildTop()
	res, err := f.Run(ctx, requester(), p3State{})
	if err != nil || res.Status != Suspended {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	legacy := *res.Suspension
	legacy.Cursor = nil
	legacy.Proof = f.sign(&legacy)
	out, err := f.Resume(ctx, approver("m-1"), legacy, res.State, VerdictApprove)
	if err != nil || out.Status != Done || out.State.Count != 1 {
		t.Fatalf("legacy top-level resume status=%v state=%+v err=%v", out.Status, out.State, err)
	}

	buildNested := func() *Flow[p3State] {
		wf2, err := New[p3State]("top",
			WithAuthorizer(p3AllowAll()),
			WithStore(NewMemStore()),
			WithSealer(sealer),
			WithAudit(silentAudit{}),
		)
		if err != nil {
			t.Fatal(err)
		}
		wf2.Step("pre", func(context.Context, gobellim.Principal, *p3State) error { return nil })
		wf2.Branch("route",
			func(context.Context, gobellim.Principal, p3State) (string, error) { return "c", nil },
			map[string]func(*Flow[p3State]){
				"c": func(c *Flow[p3State]) { c.Approve("gate", p3Approve("gate")) },
			})
		return wf2
	}
	nested := buildNested()
	nestedRes, err := nested.Run(ctx, requester(), p3State{})
	if err != nil || nestedRes.Status != Suspended {
		t.Fatalf("nested status=%v err=%v", nestedRes.Status, err)
	}
	stripped := *nestedRes.Suspension
	stripped.Cursor = nil
	stripped.Proof = nested.sign(&stripped)
	if _, err := nested.Resume(ctx, approver("m-1"), stripped, nestedRes.State, VerdictApprove); !errors.Is(err, ErrFlowDrift) {
		t.Fatalf("nested empty cursor err=%v, want ErrFlowDrift", err)
	}
}
