package flow

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

func TestP3MemRunStoreAcquireContentionAndFence(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	now := time.Unix(1_700_000_000, 0)
	store.Now = func() time.Time { return now }

	lease1, ok, err := store.Acquire(ctx, "run-1", "owner-a", time.Minute)
	if err != nil || !ok {
		t.Fatalf("first acquire ok=%v err=%v", ok, err)
	}
	if lease1.Fence != 1 || lease1.RunID != "run-1" || !lease1.ExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("lease1=%+v", lease1)
	}
	if _, ok, err := store.Acquire(ctx, "run-1", "owner-b", time.Minute); err != nil || ok {
		t.Fatalf("contended acquire ok=%v err=%v, want false nil", ok, err)
	}
	if err := store.Release(ctx, "run-1", lease1); err != nil {
		t.Fatal(err)
	}
	lease2, ok, err := store.Acquire(ctx, "run-1", "owner-b", time.Minute)
	if err != nil || !ok || lease2.Fence != 2 {
		t.Fatalf("reacquire lease=%+v ok=%v err=%v, want fence 2", lease2, ok, err)
	}
	if _, ok, err := store.Acquire(ctx, "run-1", "owner-c", time.Minute); err != nil || ok {
		t.Fatalf("contended after reacquire ok=%v err=%v", ok, err)
	}
}

func TestP3MemRunStoreExpiredLeaseCannotSave(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	now := time.Unix(1_700_000_000, 0)
	store.Now = func() time.Time { return now }

	lease, ok, err := store.Acquire(ctx, "run-1", "owner-a", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquire ok=%v err=%v", ok, err)
	}
	rec := RunRecord{Flow: "f", Status: Running, State: []byte(`{"Count":1}`)}
	if err := store.Save(ctx, "run-1", rec, lease); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if err := store.Save(ctx, "run-1", RunRecord{Status: Running, State: []byte(`{"Count":2}`)}, lease); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired save err=%v, want ErrLeaseLost", err)
	}
	loaded, found, err := store.Load(ctx, "run-1")
	if err != nil || !found || !bytes.Equal(loaded.State, []byte(`{"Count":1}`)) {
		t.Fatalf("expired save mutated record: loaded=%+v found=%v err=%v", loaded, found, err)
	}
	fresh, ok, err := store.Acquire(ctx, "run-1", "owner-b", time.Minute)
	if err != nil || !ok || fresh.Fence != 2 {
		t.Fatalf("reclaim lease=%+v ok=%v err=%v", fresh, ok, err)
	}
	if err := store.Save(ctx, "run-1", RunRecord{Status: Running}, lease); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale fence save err=%v, want ErrLeaseLost", err)
	}
	if err := store.Save(ctx, "run-1", RunRecord{Status: Running, State: []byte(`{"Count":3}`)}, fresh); err != nil {
		t.Fatalf("fresh lease save: %v", err)
	}
	if err := store.Release(ctx, "run-1", lease); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale release err=%v, want ErrLeaseLost", err)
	}
	if _, ok, err := store.Acquire(ctx, "run-1", "owner-c", time.Minute); err != nil || ok {
		t.Fatalf("stale release cleared live lease: ok=%v err=%v", ok, err)
	}
	if err := store.Release(ctx, "run-1", fresh); err != nil {
		t.Fatal(err)
	}
}

func TestP3MemRunStoreCanceledContextDoesNotMutate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store := NewMemRunStore()
	if _, ok, err := store.Acquire(ctx, "run-1", "owner", time.Minute); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquire ok=%v err=%v", ok, err)
	}
	if _, found, err := store.Load(ctx, "run-1"); !errors.Is(err, context.Canceled) || found {
		t.Fatalf("canceled load found=%v err=%v", found, err)
	}
	lease, ok, err := store.Acquire(context.Background(), "run-1", "owner", time.Minute)
	if err != nil || !ok || lease.Fence != 1 {
		t.Fatalf("canceled acquire consumed a fence: lease=%+v ok=%v err=%v", lease, ok, err)
	}
	if err := store.Save(ctx, "run-1", RunRecord{Status: Running}, lease); !errors.Is(err, ErrLeaseLost) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled save err=%v, want ErrLeaseLost wrapping context.Canceled", err)
	}
	if _, found, err := store.Load(context.Background(), "run-1"); err != nil || found {
		t.Fatalf("canceled save wrote a record: found=%v err=%v", found, err)
	}
}

func TestP3MemRunStoreSaveValidationAndRelease(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	lease, ok, err := store.Acquire(ctx, "run-1", "owner", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if err := store.Save(ctx, "run-1", RunRecord{Status: Running}, Lease{RunID: "other", Fence: lease.Fence, ExpiresAt: lease.ExpiresAt}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("wrong run id save err=%v", err)
	}
	if err := store.Save(ctx, "run-1", RunRecord{Status: Running}, Lease{RunID: "run-1", Fence: lease.Fence + 1, ExpiresAt: lease.ExpiresAt}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("wrong fence save err=%v", err)
	}
	if err := store.Save(ctx, "run-1", RunRecord{Status: Running}, lease); err != nil {
		t.Fatal(err)
	}
	if err := store.Release(ctx, "run-1", lease); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, "run-1", RunRecord{Status: Done}, lease); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("save after release err=%v, want ErrLeaseLost", err)
	}
	// Acquire preserves the record.
	next, ok, err := store.Acquire(ctx, "run-1", "owner2", time.Minute)
	if err != nil || !ok || next.Fence != 2 {
		t.Fatalf("acquire next lease=%+v ok=%v err=%v", next, ok, err)
	}
	rec, found, err := store.Load(ctx, "run-1")
	if err != nil || !found || rec.Status != Running || rec.Flow != "" {
		t.Fatalf("record not preserved: rec=%+v found=%v err=%v", rec, found, err)
	}
	// An expired matching lease can still be released.
	store.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if err := store.Release(ctx, "run-1", next); err != nil {
		t.Fatalf("expired release err=%v", err)
	}
	after, ok, err := store.Acquire(ctx, "run-1", "owner3", time.Minute)
	if err != nil || !ok || after.Fence != 3 {
		t.Fatalf("lease not cleared: lease=%+v ok=%v err=%v", after, ok, err)
	}
}

func TestP3MemRunStoreCopiesIsolateAliases(t *testing.T) {
	ctx := context.Background()
	store := NewMemRunStore()
	lease, _, err := store.Acquire(ctx, "run-1", "owner", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	susp := &Suspension{
		Nonce:     "n",
		RunID:     "run-1",
		Cursor:    []CursorFrame{{Container: "c", Index: 1}},
		Card:      gobellim.ApprovalCard{Digest: "digest", Args: []byte(`{"a":1}`)},
		Requester: gobellim.Principal{UserID: "u-1", Tenant: "acme"},
		Proof:     []byte("proof"),
	}
	orig := RunRecord{
		Flow:       "f",
		Version:    1,
		Status:     Suspended,
		State:      []byte(`{"x":1}`),
		Cursor:     []CursorFrame{{Index: 2}},
		Suspension: susp,
	}
	if err := store.Save(ctx, "run-1", orig, lease); err != nil {
		t.Fatal(err)
	}
	orig.State[0] = 'X'
	orig.Cursor[0].Index = 99
	susp.Cursor[0].Index = 99
	susp.Card.Args[0] = 'X'
	susp.Proof[0] = 'X'

	got, found, err := store.Load(ctx, "run-1")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if !bytes.Equal(got.State, []byte(`{"x":1}`)) || got.Cursor[0].Index != 2 ||
		got.Suspension.Cursor[0].Index != 1 || !bytes.Equal(got.Suspension.Card.Args, []byte(`{"a":1}`)) ||
		!bytes.Equal(got.Suspension.Proof, []byte("proof")) {
		t.Fatalf("save aliased input: %+v susp=%+v", got, got.Suspension)
	}
	got.State[0] = 'Y'
	got.Cursor[0].Index = 77
	got.Suspension.Cursor[0].Index = 77
	got.Suspension.Card.Args[0] = 'Y'
	again, _, err := store.Load(ctx, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again.State, []byte(`{"x":1}`)) || again.Cursor[0].Index != 2 ||
		again.Suspension.Cursor[0].Index != 1 || !bytes.Equal(again.Suspension.Card.Args, []byte(`{"a":1}`)) {
		t.Fatalf("load aliased store: %+v susp=%+v", again, again.Suspension)
	}
}

func TestP3MemRunStoreConcurrentAcquireSingleWinner(t *testing.T) {
	store := NewMemRunStore()
	const n = 16
	start := make(chan struct{})
	var wins atomic.Int32
	var wg sync.WaitGroup
	leases := make([]Lease, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease, ok, err := store.Acquire(context.Background(), "run-race", "owner", time.Minute)
			if err != nil {
				t.Errorf("acquire err=%v", err)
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
}
