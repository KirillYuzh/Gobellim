package flow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

var (
	// ErrLeaseLost reports a write or release whose lease is no longer the
	// current owner of the run: expired, released, or superseded by a newer
	// fence.
	ErrLeaseLost = errors.New("flow: run lease lost")
	// ErrRunNotFound reports Continue for a run the store has never saved.
	ErrRunNotFound = errors.New("flow: run not found")
	// ErrRunBusy reports a run whose live lease belongs to another caller.
	ErrRunBusy = errors.New("flow: run busy")
)

// Lease is the right to write one run record until ExpiresAt. Fence is
// monotonic per run: acquiring after release or expiry increments it, so a
// stale lease can never overwrite a newer checkpoint.
type Lease struct {
	RunID     string
	Fence     uint64
	ExpiresAt time.Time
}

// RunRecord is the durable checkpoint of one flow run. State is the JSON
// encoding of the workflow state; Cursor points at the next node to execute
// (or at the approval node for a suspended record). Error carries a terminal
// failure message so a recovered Failed status has an error again.
type RunRecord struct {
	RunID      string
	Flow       string
	Version    int
	Status     Status
	State      []byte
	Cursor     []CursorFrame
	Suspension *Suspension
	Error      string
	Fence      uint64
	UpdatedAt  time.Time
	// Requester is the authenticated principal that started the run. Continue
	// requires the caller to be the same user in the same tenant, so knowing a
	// run id does not hand the run (or its suspension) to another caller.
	Requester gobellim.Principal
	// Approver is the authenticated principal that approved the action in
	// flight. Resume records it after the claim and before the post-approval
	// steps; Continue restores it for ApproverFrom.
	Approver gobellim.Principal
}

// RunStore persists flow checkpoints with leases and fencing. It is separate
// from flow.Store (the single-method ClaimStore): a claim makes one approval
// single-use, while a RunStore lease makes one replica the only writer of a
// run's checkpoint. A RunStore never replaces Claim.
//
// Save must reject a stale fence, an expired lease, a mismatched lease RunID or
// a canceled context with an error wrapping ErrLeaseLost, and must not write in
// that case. Acquire must be atomic: when a live lease exists it returns
// (zero, false, nil); otherwise it increments the fencing token and returns
// the lease. Acquire with a canceled context must not mutate state.
type RunStore interface {
	Load(ctx context.Context, runID string) (RunRecord, bool, error)
	Acquire(ctx context.Context, runID, owner string, ttl time.Duration) (Lease, bool, error)
	Save(ctx context.Context, runID string, rec RunRecord, lease Lease) error
	Release(ctx context.Context, runID string, lease Lease) error
}

// MemRunStore is an in-process RunStore for tests and single-replica
// deployments. Now overrides the clock; a nil Now means time.Now.
type MemRunStore struct {
	Now func() time.Time

	mu    sync.Mutex
	slots map[string]*runSlot
}

type runSlot struct {
	rec        RunRecord
	hasRecord  bool
	fence      uint64
	hasLease   bool
	leaseUntil time.Time
}

// NewMemRunStore returns an empty in-memory run store.
func NewMemRunStore() *MemRunStore {
	return &MemRunStore{slots: make(map[string]*runSlot)}
}

func (m *MemRunStore) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *MemRunStore) slotLocked(runID string) *runSlot {
	if m.slots == nil {
		m.slots = make(map[string]*runSlot)
	}
	slot := m.slots[runID]
	if slot == nil {
		slot = &runSlot{}
		m.slots[runID] = slot
	}
	return slot
}

// Acquire takes the exclusive lease of runID when no live lease exists.
func (m *MemRunStore) Acquire(ctx context.Context, runID, owner string, ttl time.Duration) (Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	now := m.now()
	slot := m.slotLocked(runID)
	if slot.hasLease && now.Before(slot.leaseUntil) {
		return Lease{}, false, nil
	}
	slot.fence++
	expires := now.Add(ttl)
	slot.hasLease = true
	slot.leaseUntil = expires
	return Lease{RunID: runID, Fence: slot.fence, ExpiresAt: expires}, true, nil
}

// Load returns a deep copy of the stored record.
func (m *MemRunStore) Load(ctx context.Context, runID string) (RunRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return RunRecord{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return RunRecord{}, false, err
	}
	slot := m.slots[runID]
	if slot == nil || !slot.hasRecord {
		return RunRecord{}, false, nil
	}
	return cloneRunRecord(slot.rec), true, nil
}

// Save writes rec when lease is the current, unexpired lease of runID.
func (m *MemRunStore) Save(ctx context.Context, runID string, rec RunRecord, lease Lease) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrLeaseLost, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrLeaseLost, err)
	}
	now := m.now()
	slot := m.slots[runID]
	if slot == nil || lease.RunID != runID || lease.Fence != slot.fence ||
		!slot.hasLease || !now.Before(slot.leaseUntil) ||
		(!lease.ExpiresAt.IsZero() && !lease.ExpiresAt.Equal(slot.leaseUntil)) {
		return fmt.Errorf("%w: run %s", ErrLeaseLost, runID)
	}
	out := cloneRunRecord(rec)
	out.RunID = runID
	out.Fence = lease.Fence
	out.UpdatedAt = now
	slot.rec = out
	slot.hasRecord = true
	return nil
}

// Release clears the lease when lease.Fence matches the current fence. An
// expired but still matching lease is cleared too.
func (m *MemRunStore) Release(ctx context.Context, runID string, lease Lease) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	slot := m.slots[runID]
	if slot == nil || (lease.RunID != "" && lease.RunID != runID) || slot.fence != lease.Fence {
		return fmt.Errorf("%w: run %s", ErrLeaseLost, runID)
	}
	slot.hasLease = false
	slot.leaseUntil = time.Time{}
	return nil
}

func cloneRunRecord(r RunRecord) RunRecord {
	out := r
	out.State = bytes.Clone(r.State)
	out.Cursor = cloneFrames(r.Cursor)
	out.Suspension = cloneSuspension(r.Suspension)
	out.Requester.Roles = slices.Clone(r.Requester.Roles)
	out.Approver.Roles = slices.Clone(r.Approver.Roles)
	return out
}

func cloneSuspension(s *Suspension) *Suspension {
	if s == nil {
		return nil
	}
	out := *s
	out.Proof = bytes.Clone(s.Proof)
	out.Cursor = cloneFrames(s.Cursor)
	out.Requester.Roles = slices.Clone(s.Requester.Roles)
	out.Card.Args = bytes.Clone(s.Card.Args)
	out.Card.Provenance = slices.Clone(s.Card.Provenance)
	return &out
}

func cloneFrames(frames []CursorFrame) []CursorFrame {
	if len(frames) == 0 {
		return nil
	}
	return append([]CursorFrame(nil), frames...)
}

func appendFrame(prefix []CursorFrame, frame CursorFrame) []CursorFrame {
	out := make([]CursorFrame, len(prefix)+1)
	copy(out, prefix)
	out[len(prefix)] = frame
	return out
}
