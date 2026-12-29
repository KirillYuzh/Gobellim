package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type execStatus uint8

const (
	execDone execStatus = iota
	execSuspended
)

type runner[S any] struct {
	f                *Flow[S]
	runID            string
	durable          bool
	store            RunStore
	lease            Lease
	suspension       *Suspension
	failedCheckpoint bool
	requester        gobellim.Principal
	approver         *gobellim.Principal
}

// Run executes the flow from the first node. It returns Suspended at an approval
// boundary and Done when every node completed. With a RunStore, Run acquires a
// lease, checkpoints after each completed node and saves the suspension before
// returning, then releases the lease.
func (f *Flow[S]) Run(ctx context.Context, p gobellim.Principal, s S) (Result[S], error) {
	runID := newID("run_")
	if f.err != nil {
		return Result[S]{Status: Failed, State: s, RunID: runID}, f.err
	}
	if err := p.Validate(); err != nil {
		return Result[S]{Status: Failed, State: s, RunID: runID}, err
	}
	durable := f.cfg.runStore != nil
	var lease Lease
	if durable {
		l, ok, err := f.cfg.runStore.Acquire(ctx, runID, newID("owner_"), f.cfg.runLeaseTTL)
		if err != nil {
			return Result[S]{Status: Failed, State: s, RunID: runID}, fmt.Errorf("flow: acquire run lease: %w", err)
		}
		if !ok {
			return Result[S]{Status: Failed, State: s, RunID: runID}, fmt.Errorf("%w: run %s", ErrRunBusy, runID)
		}
		lease = l
		defer func() {
			_ = f.cfg.runStore.Release(context.WithoutCancel(ctx), runID, lease)
		}()
	}

	ctx, cancel := context.WithTimeout(ctx, f.cfg.maxWallTime)
	defer cancel()
	ctx = withRunID(ctx, runID)
	r := &runner[S]{f: f, runID: runID, durable: durable, store: f.cfg.runStore, lease: lease, requester: p}
	st, err := r.runList(ctx, p, f.nodes, CursorFrame{}, nil, 0, &s)
	if err != nil {
		if durable && !r.failedCheckpoint {
			err = r.saveFailure(ctx, &s, err)
		}
		return Result[S]{Status: Failed, State: s, RunID: runID}, err
	}
	if st == execSuspended {
		return Result[S]{Status: Suspended, State: s, Suspension: r.suspension, RunID: runID}, nil
	}
	if durable {
		if err := r.finish(ctx, &s); err != nil {
			return Result[S]{Status: Failed, State: s, RunID: runID}, err
		}
	}
	return Result[S]{Status: Done, State: s, RunID: runID}, nil
}

// Resume checks an approval and continues from the node after the approval
// boundary. The application passes the requester, the approver, the nonce and
// the card it stored from Run, plus the state it stored. Nothing here is a
// bearer token: the approval endpoint must authenticate the approver and load
// the suspension server-side.
//
// With a RunStore, Resume also acquires the run lease before claiming the nonce.
// A concurrent Resume of the same run therefore loses with ErrRunBusy, or loses
// the claim with ErrReplay once the winner claimed it. The record is saved as
// Running after the claim and before the post-approval steps execute.
func (f *Flow[S]) Resume(
	ctx context.Context,
	approver gobellim.Principal,
	susp Suspension,
	state S,
	v Verdict,
) (Result[S], error) {
	runID := susp.RunID
	zero := Result[S]{RunID: runID}
	if f.err != nil {
		return zero, f.err
	}
	requester := susp.Requester
	card := susp.Card
	nonce := susp.Nonce
	if err := requester.Validate(); err != nil {
		return zero, err
	}
	if err := approver.Validate(); err != nil {
		return zero, err
	}
	if nonce == "" {
		return zero, fmt.Errorf("%w: nonce is required", ErrFlowDrift)
	}
	if !f.signedByUs(&susp) {
		// A suspension this flow did not issue is not an approval. Without this
		// check the struct is a bearer token: the nonce inside it decides
		// single-use, so a caller able to supply one could replay an approval.
		return zero, fmt.Errorf("%w: suspension was not issued by this flow", ErrFlowDrift)
	}
	if susp.Version != f.cfg.version {
		// The signature covers the version, so this is a decision, not tampering:
		// a suspension issued by another revision of the flow is interpreted by
		// steps that may no longer mean the same thing.
		return zero, fmt.Errorf("%w: suspension is version %d, want %d", ErrFlowDrift, susp.Version, f.cfg.version)
	}
	if susp.RunID == "" {
		return zero, fmt.Errorf("%w: suspension has no run id", ErrFlowDrift)
	}
	runID = susp.RunID
	if requester.Tenant != approver.Tenant {
		return zero, fmt.Errorf("%w: approver tenant does not match requester", ErrUnauthorized)
	}
	ctx, cancel := context.WithTimeout(ctx, f.cfg.maxWallTime)
	defer cancel()

	if card.Flow != f.name {
		return zero, fmt.Errorf("%w: card flow is %q, want %q", ErrFlowDrift, card.Flow, f.name)
	}
	if card.ExpiresAt.IsZero() {
		return zero, fmt.Errorf("%w: card has no expiry", ErrFlowDrift)
	}
	if f.cfg.now().After(card.ExpiresAt) {
		if f.cfg.runStore != nil {
			lease, ok, err := f.cfg.runStore.Acquire(ctx, runID, newID("owner_"), f.cfg.runLeaseTTL)
			if err != nil {
				return Result[S]{Status: Failed, State: state, RunID: runID}, fmt.Errorf("flow: acquire run lease: %w", err)
			}
			if !ok {
				return Result[S]{Status: Failed, State: state, RunID: runID}, fmt.Errorf("%w: run %s", ErrRunBusy, runID)
			}
			defer func() {
				_ = f.cfg.runStore.Release(context.WithoutCancel(ctx), runID, lease)
			}()
			// Consume the nonce as well, so a clock rollback cannot revive an
			// expired approval after the terminal Expired checkpoint exists.
			if _, err := f.cfg.store.Claim(ctx, nonce, card.ExpiresAt); err != nil {
				return Result[S]{Status: Failed, State: state, RunID: runID}, fmt.Errorf("flow: store claim: %w", err)
			}
			r := &runner[S]{f: f, runID: runID, durable: true, store: f.cfg.runStore, lease: lease, requester: requester}
			if err := r.checkpoint(ctx, &state, Expired, nil, nil, "expired"); err != nil {
				return Result[S]{Status: Failed, State: state, RunID: runID}, err
			}
		}
		f.emit(ctx, gobellim.Event{
			Kind: gobellim.EventWorkflowExpired, RunID: card.RunID, Flow: f.name, Step: card.Step,
			PrincipalID: approver.UserID, Tenant: approver.Tenant,
		})
		return Result[S]{Status: Expired, State: state, RunID: runID}, fmt.Errorf("%w: expired at %s", ErrExpired, card.ExpiresAt.Format(time.RFC3339))
	}

	approvalCursor, a, err := f.resolveApprovalCursor(susp.Cursor, card.Step)
	if err != nil {
		return zero, err
	}
	if card.RequiredPermission != a.permission || card.FourEyes != a.fourEyes {
		return zero, fmt.Errorf("%w: approval policy changed for step %q", ErrFlowDrift, card.Step)
	}

	runCtx := withRunID(ctx, runID)
	approvalCtx := withStepIdentity(runCtx, card.Step, cursorPath(approvalCursor))
	target, err := a.target(approvalCtx, requester, state)
	if err != nil {
		return Result[S]{Status: Failed, State: state, RunID: runID}, err
	}
	// A target bound to another tenant would let the approver authorize a
	// foreign object. flow repeats this check because Target here is
	// application code, not a Tool declaration. A declared target must name its
	// tenant: filling it from the requester would make the check true by
	// construction.
	if a.hasTarget && (target.Type == "" || target.ID == "" || target.TenantID == "") {
		return Result[S]{Status: Failed, State: state, RunID: runID},
			fmt.Errorf("%w: approval target is not fully bound", ErrFlowDrift)
	}
	if target.TenantID == "" {
		target.TenantID = requester.Tenant
	}
	if target.TenantID != requester.Tenant {
		return Result[S]{Status: Failed, State: state, RunID: runID},
			fmt.Errorf("%w: target is bound to another tenant", ErrUnauthorized)
	}
	ok, err := f.cfg.authz.Allowed(ctx, approver, a.permission, target)
	if err != nil || !ok {
		f.emit(ctx, gobellim.Event{
			Kind: gobellim.EventApprovalDenied, RunID: card.RunID, Flow: f.name, Step: card.Step,
			PrincipalID: approver.UserID, Tenant: approver.Tenant, Error: "approver-permission",
		})
		return Result[S]{Status: Failed, State: state, RunID: runID},
			fmt.Errorf("%w: approver lacks %s", ErrUnauthorized, a.permission)
	}

	durable := f.cfg.runStore != nil
	var lease Lease
	if durable {
		l, acquired, err := f.cfg.runStore.Acquire(ctx, runID, newID("owner_"), f.cfg.runLeaseTTL)
		if err != nil {
			return Result[S]{Status: Failed, State: state, RunID: runID}, fmt.Errorf("flow: acquire run lease: %w", err)
		}
		if !acquired {
			return Result[S]{Status: Failed, State: state, RunID: runID}, fmt.Errorf("%w: run %s", ErrRunBusy, runID)
		}
		lease = l
		defer func() {
			_ = f.cfg.runStore.Release(context.WithoutCancel(ctx), runID, lease)
		}()
	}
	r := &runner[S]{f: f, runID: runID, durable: durable, store: f.cfg.runStore, lease: lease, requester: requester}
	nextCursor := nextCursorAfterApproval(approvalCursor)

	switch v {
	case VerdictReject:
		claimed, err := f.cfg.store.Claim(ctx, nonce, card.ExpiresAt)
		if err != nil {
			return Result[S]{Status: Failed, State: state, RunID: runID}, fmt.Errorf("flow: store claim: %w", err)
		}
		if !claimed {
			return Result[S]{Status: Failed, State: state, RunID: runID}, ErrReplay
		}
		if durable {
			if err := r.checkpoint(runCtx, &state, Rejected, nextCursor, nil, ""); err != nil {
				return Result[S]{Status: Failed, State: state, RunID: runID}, err
			}
		}
		f.emit(ctx, gobellim.Event{
			Kind: gobellim.EventApprovalDenied, RunID: card.RunID, Flow: f.name, Step: card.Step,
			PrincipalID: approver.UserID, Tenant: approver.Tenant,
		})
		return Result[S]{Status: Rejected, State: state, RunID: runID}, nil
	case VerdictApprove:
	default:
		return Result[S]{Status: Failed, State: state, RunID: runID}, fmt.Errorf("%w: %d", ErrVerdict, v)
	}

	if a.fourEyes && approver.UserID == requester.UserID {
		return Result[S]{Status: Failed, State: state, RunID: runID},
			fmt.Errorf("%w: four-eyes requires a different approver", ErrUnauthorized)
	}

	if a.actionPermission != "" {
		ok, err := f.cfg.authz.Allowed(ctx, requester, a.actionPermission, target)
		if err != nil || !ok {
			f.emit(ctx, gobellim.Event{
				Kind: gobellim.EventApprovalDenied, RunID: card.RunID, Flow: f.name, Step: card.Step,
				PrincipalID: approver.UserID, Tenant: approver.Tenant, Error: "action-permission",
			})
			return Result[S]{Status: Failed, State: state, RunID: runID},
				fmt.Errorf("%w: requester lacks %s", ErrUnauthorized, a.actionPermission)
		}
	}

	// Rebuild the card from the stored state and compare the action digest.
	// This catches a non-deterministic builder or a mutated state.
	rebuilt, err := a.card(approvalCtx, requester, state)
	if err != nil {
		return Result[S]{Status: Failed, State: state, RunID: runID}, err
	}
	if rebuilt.Digest == "" {
		rebuilt.Digest = rebuilt.ActionDigest()
	}
	// Compare the digest that binds the approval, not a value recomputed from the
	// card's masked arguments. A card issued by a Task carries the digest of the
	// executable arguments, and ActionDigest would compare two different facts.
	if rebuilt.Digest != card.Digest {
		return Result[S]{Status: Failed, State: state, RunID: runID},
			fmt.Errorf("%w: pending action changed", ErrFlowDrift)
	}

	// Claim before the remaining steps: a crash loses the approval instead of
	// running the post-approval steps twice.
	claimed, err := f.cfg.store.Claim(ctx, nonce, card.ExpiresAt)
	if err != nil {
		return Result[S]{Status: Failed, State: state, RunID: runID}, fmt.Errorf("flow: store claim: %w", err)
	}
	if !claimed {
		return Result[S]{Status: Failed, State: state, RunID: runID}, ErrReplay
	}
	r.approver = &approver
	if durable {
		if err := r.checkpoint(runCtx, &state, Running, nextCursor, nil, ""); err != nil {
			return Result[S]{Status: Failed, State: state, RunID: runID}, err
		}
	}

	f.emit(ctx, gobellim.Event{
		Kind: gobellim.EventApprovalGranted, RunID: card.RunID, Flow: f.name, Step: card.Step,
		PrincipalID: approver.UserID, Tenant: approver.Tenant,
	})
	f.emit(ctx, gobellim.Event{
		Kind: gobellim.EventWorkflowResumed, RunID: card.RunID, Flow: f.name, Step: card.Step,
		PrincipalID: requester.UserID, Tenant: requester.Tenant,
	})

	// The remaining steps run as the requester; ApproverFrom carries the
	// authenticated approver to the step that executes the action.
	st, err := r.resumeList(withApprover(runCtx, approver), requester, f.nodes, CursorFrame{}, nil, nextCursor, &state)
	if err != nil {
		if durable && !r.failedCheckpoint {
			err = r.saveFailure(runCtx, &state, err)
		}
		return Result[S]{Status: Failed, State: state, RunID: runID}, err
	}
	if st == execSuspended {
		return Result[S]{Status: Suspended, State: state, Suspension: r.suspension, RunID: runID}, nil
	}
	if durable {
		if err := r.finish(runCtx, &state); err != nil {
			return Result[S]{Status: Failed, State: state, RunID: runID}, err
		}
	}
	return Result[S]{Status: Done, State: state, RunID: runID}, nil
}

// Continue recovers a run from its durable checkpoint. A suspended record
// returns the stored suspension without executing; a terminal record returns
// its stored status and state; a running record resumes from its cursor without
// re-claiming an approval nonce (so a crash between steps is retried with the
// same StepKeyFrom idempotency key: at-least-once, not exactly-once for an
// external effect). It requires WithRunStore.
func (f *Flow[S]) Continue(ctx context.Context, p gobellim.Principal, runID string) (Result[S], error) {
	if f.err != nil {
		return Result[S]{Status: Failed, RunID: runID}, f.err
	}
	if f.cfg.runStore == nil {
		return Result[S]{RunID: runID}, fmt.Errorf("%w: Continue requires WithRunStore", gobellim.ErrInvalidConfig)
	}
	if runID == "" {
		return Result[S]{RunID: runID}, fmt.Errorf("%w: run id is required", gobellim.ErrInvalidConfig)
	}
	if err := p.Validate(); err != nil {
		return Result[S]{Status: Failed, RunID: runID}, err
	}
	// Check existence before acquiring: Acquire creates a slot in MemRunStore,
	// and an unknown run id must not leave one behind.
	rec, found, err := f.cfg.runStore.Load(ctx, runID)
	if err != nil {
		return Result[S]{Status: Failed, RunID: runID}, fmt.Errorf("flow: load run: %w", err)
	}
	if !found {
		return Result[S]{Status: Failed, RunID: runID}, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	lease, ok, err := f.cfg.runStore.Acquire(ctx, runID, newID("owner_"), f.cfg.runLeaseTTL)
	if err != nil {
		return Result[S]{Status: Failed, RunID: runID}, fmt.Errorf("flow: acquire run lease: %w", err)
	}
	if !ok {
		return Result[S]{Status: Failed, RunID: runID}, fmt.Errorf("%w: run %s", ErrRunBusy, runID)
	}
	defer func() {
		_ = f.cfg.runStore.Release(context.WithoutCancel(ctx), runID, lease)
	}()
	// Re-read under the lease: another writer may have checkpointed between the
	// existence check and Acquire.
	rec, found, err = f.cfg.runStore.Load(ctx, runID)
	if err != nil {
		return Result[S]{Status: Failed, RunID: runID}, fmt.Errorf("flow: load run: %w", err)
	}
	if !found {
		return Result[S]{Status: Failed, RunID: runID}, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	if rec.Requester.UserID != p.UserID || rec.Requester.Tenant != p.Tenant {
		return Result[S]{Status: Failed, RunID: runID},
			fmt.Errorf("%w: caller is not the run requester", ErrUnauthorized)
	}
	if (rec.Flow != "" && rec.Flow != f.name) || (rec.Version != 0 && rec.Version != f.cfg.version) {
		return Result[S]{Status: Failed, RunID: runID},
			fmt.Errorf("%w: run record belongs to flow %q version %d", ErrFlowDrift, rec.Flow, rec.Version)
	}
	var state S
	if len(rec.State) > 0 {
		if err := json.Unmarshal(rec.State, &state); err != nil {
			return Result[S]{Status: Failed, RunID: runID}, fmt.Errorf("flow: decode state: %w", err)
		}
	}
	switch rec.Status {
	case Suspended:
		if rec.Suspension == nil {
			return Result[S]{Status: Failed, State: state, RunID: runID},
				fmt.Errorf("%w: suspended record has no suspension", ErrFlowDrift)
		}
		return Result[S]{Status: Suspended, State: state, Suspension: cloneSuspension(rec.Suspension), RunID: runID}, nil
	case Done, Rejected:
		return Result[S]{Status: rec.Status, State: state, RunID: runID}, nil
	case Expired:
		return Result[S]{Status: Expired, State: state, RunID: runID}, fmt.Errorf("%w: run expired", ErrExpired)
	case Failed:
		var failErr error
		if rec.Error != "" {
			failErr = errors.New(rec.Error)
		}
		return Result[S]{Status: Failed, State: state, RunID: runID}, failErr
	case Running:
	default:
		return Result[S]{Status: Failed, State: state, RunID: runID},
			fmt.Errorf("flow: unknown run status %d", rec.Status)
	}

	ctx, cancel := context.WithTimeout(ctx, f.cfg.maxWallTime)
	defer cancel()
	runCtx := withRunID(ctx, runID)
	r := &runner[S]{f: f, runID: runID, durable: true, store: f.cfg.runStore, lease: lease, requester: rec.Requester}
	if rec.Approver.UserID != "" && rec.Approver.Tenant != "" {
		approver := rec.Approver
		r.approver = &approver
		runCtx = withApprover(runCtx, approver)
	}
	cursor := cloneFrames(rec.Cursor)
	var st execStatus
	if len(cursor) == 0 {
		st, err = r.runList(runCtx, p, f.nodes, CursorFrame{}, nil, 0, &state)
	} else {
		st, err = r.resumeList(runCtx, p, f.nodes, CursorFrame{}, nil, cursor, &state)
	}
	if err != nil {
		if !r.failedCheckpoint {
			err = r.saveFailure(runCtx, &state, err)
		}
		return Result[S]{Status: Failed, State: state, RunID: runID}, err
	}
	if st == execSuspended {
		return Result[S]{Status: Suspended, State: state, Suspension: r.suspension, RunID: runID}, nil
	}
	if err := r.finish(runCtx, &state); err != nil {
		return Result[S]{Status: Failed, State: state, RunID: runID}, err
	}
	return Result[S]{Status: Done, State: state, RunID: runID}, nil
}

func (r *runner[S]) checkpoint(ctx context.Context, s *S, status Status, cursor []CursorFrame, susp *Suspension, errText string) error {
	if !r.durable {
		return nil
	}
	state, err := json.Marshal(*s)
	if err != nil {
		r.failedCheckpoint = true
		return fmt.Errorf("flow: serialize state: %w", err)
	}
	rec := RunRecord{
		RunID:      r.runID,
		Flow:       r.f.name,
		Version:    r.f.cfg.version,
		Status:     status,
		State:      state,
		Cursor:     cloneFrames(cursor),
		Suspension: cloneSuspension(susp),
		Error:      errText,
		Requester:  r.requester,
	}
	if r.approver != nil {
		rec.Approver = *r.approver
	}
	if err := r.store.Save(ctx, r.runID, rec, r.lease); err != nil {
		r.failedCheckpoint = true
		return fmt.Errorf("flow: checkpoint save: %w", err)
	}
	return nil
}

func (r *runner[S]) checkpointFailed(ctx context.Context, p gobellim.Principal, step string, err error) error {
	r.f.emit(ctx, gobellim.Event{
		Kind: gobellim.EventWorkflowFailed, Flow: r.f.name, Step: step,
		PrincipalID: p.UserID, Tenant: p.Tenant, Error: "checkpoint-failed",
	})
	return err
}

func (r *runner[S]) saveFailure(ctx context.Context, s *S, cause error) error {
	if err := r.checkpoint(ctx, s, Failed, nil, nil, cause.Error()); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func (r *runner[S]) finish(ctx context.Context, s *S) error {
	return r.checkpoint(ctx, s, Done, []CursorFrame{{Index: len(r.f.nodes)}}, nil, "")
}

func (r *runner[S]) runList(ctx context.Context, p gobellim.Principal, nodes []*node[S], listCtx CursorFrame, prefix []CursorFrame, start int, s *S) (execStatus, error) {
	for i := start; i < len(nodes); i++ {
		st, err := r.runNode(ctx, p, nodes[i], prefix, listCtx, i, s)
		if err != nil || st == execSuspended {
			return st, err
		}
	}
	return execDone, nil
}

func (r *runner[S]) runNode(ctx context.Context, p gobellim.Principal, n *node[S], prefix []CursorFrame, listCtx CursorFrame, idx int, s *S) (execStatus, error) {
	nodePath := appendFrame(prefix, CursorFrame{
		Container: listCtx.Container, Index: idx, Case: listCtx.Case, Iteration: listCtx.Iteration,
	})
	nextCur := appendFrame(prefix, CursorFrame{
		Container: listCtx.Container, Index: idx + 1, Case: listCtx.Case, Iteration: listCtx.Iteration,
	})
	f := r.f
	switch n.kind {
	case nodeStep:
		stepCtx := withStepIdentity(ctx, n.id, cursorPath(nodePath))
		if err := n.run(stepCtx, p, s); err != nil {
			f.emit(ctx, gobellim.Event{
				Kind: gobellim.EventWorkflowFailed, Flow: f.name, Step: n.id,
				PrincipalID: p.UserID, Tenant: p.Tenant, Error: "step-failed",
			})
			return 0, err
		}
		if err := r.checkpoint(ctx, s, Running, nextCur, nil, ""); err != nil {
			return 0, r.checkpointFailed(ctx, p, n.id, err)
		}
		return execDone, nil

	case nodeApprove:
		approvalBase := withoutApprover(ctx)
		a := n.approve
		if a.when != nil {
			ok, err := a.when(withStepIdentity(approvalBase, n.id, cursorPath(nodePath)), p, *s)
			if err != nil {
				f.emit(ctx, gobellim.Event{
					Kind: gobellim.EventWorkflowFailed, Flow: f.name, Step: n.id,
					PrincipalID: p.UserID, Tenant: p.Tenant, Error: "when-failed",
				})
				return 0, err
			}
			if !ok {
				if err := r.checkpoint(ctx, s, Running, nextCur, nil, ""); err != nil {
					return 0, r.checkpointFailed(ctx, p, n.id, err)
				}
				return execDone, nil
			}
		}
		card, err := a.card(withStepIdentity(approvalBase, n.id, cursorPath(nodePath)), p, *s)
		if err != nil {
			f.emit(ctx, gobellim.Event{
				Kind: gobellim.EventWorkflowFailed, Flow: f.name, Step: n.id,
				PrincipalID: p.UserID, Tenant: p.Tenant, Error: "card-failed",
			})
			return 0, err
		}
		card.RunID = r.runID
		card.Flow = f.name
		card.Step = n.id
		card.RequiredPermission = a.permission
		card.FourEyes = a.fourEyes
		if card.ExpiresAt.IsZero() {
			// A card that already carries an expiry came from a Task, whose approval
			// is bound to that deadline. Overwriting it would give one approval two
			// lifetimes: flow would accept a decision the engine has already expired.
			card.ExpiresAt = f.cfg.now().Add(f.ttlFor(a))
		}
		if card.Digest == "" {
			card.Digest = card.ActionDigest()
		}
		susp := &Suspension{
			Nonce:     newID("n_"),
			Version:   f.cfg.version,
			RunID:     r.runID,
			Cursor:    cloneFrames(nodePath),
			Card:      card,
			ExpiresAt: card.ExpiresAt,
			Requester: p,
		}
		susp.Proof = f.sign(susp)
		if r.durable {
			if err := r.checkpoint(ctx, s, Suspended, nodePath, susp, ""); err != nil {
				return 0, r.checkpointFailed(ctx, p, n.id, err)
			}
		}
		f.emit(ctx, gobellim.Event{
			Kind: gobellim.EventWorkflowSuspended, RunID: card.RunID, Flow: f.name, Step: n.id,
			PrincipalID: p.UserID, Tenant: p.Tenant, Decision: gobellim.Escalate,
		})
		f.emit(ctx, gobellim.Event{
			Kind: gobellim.EventApprovalRequested, RunID: card.RunID, Flow: f.name, Step: n.id,
			PrincipalID: p.UserID, Tenant: p.Tenant, Decision: gobellim.Escalate,
		})
		r.suspension = susp
		return execSuspended, nil

	case nodeBranch:
		key, err := n.route(withStepIdentity(ctx, n.id, cursorPath(nodePath)), p, *s)
		if err != nil {
			f.emit(ctx, gobellim.Event{
				Kind: gobellim.EventWorkflowFailed, Flow: f.name, Step: n.id,
				PrincipalID: p.UserID, Tenant: p.Tenant, Error: "branch-route",
			})
			return 0, err
		}
		body, ok := n.cases[key]
		if !ok {
			f.emit(ctx, gobellim.Event{
				Kind: gobellim.EventWorkflowFailed, Flow: f.name, Step: n.id,
				PrincipalID: p.UserID, Tenant: p.Tenant, Error: "branch-unknown",
			})
			return 0, fmt.Errorf("flow: branch %s selected unknown case %q", n.id, key)
		}
		st, err := r.runList(ctx, p, body, CursorFrame{Container: n.id, Case: key}, nodePath, 0, s)
		if err != nil || st == execSuspended {
			return st, err
		}
		if err := r.checkpoint(ctx, s, Running, nextCur, nil, ""); err != nil {
			return 0, r.checkpointFailed(ctx, p, n.id, err)
		}
		return execDone, nil

	case nodeLoop:
		st, err := r.runLoop(ctx, p, n, nodePath, 0, nil, s)
		if err != nil || st == execSuspended {
			return st, err
		}
		if err := r.checkpoint(ctx, s, Running, nextCur, nil, ""); err != nil {
			return 0, r.checkpointFailed(ctx, p, n.id, err)
		}
		return execDone, nil

	case nodeParallel:
		if err := r.runParallel(ctx, p, n, nodePath, s); err != nil {
			return 0, err
		}
		if err := r.checkpoint(ctx, s, Running, nextCur, nil, ""); err != nil {
			return 0, r.checkpointFailed(ctx, p, n.id, err)
		}
		return execDone, nil

	default:
		return 0, fmt.Errorf("%w: unknown node kind", gobellim.ErrInvalidConfig)
	}
}

func (r *runner[S]) runLoop(ctx context.Context, p gobellim.Principal, n *node[S], nodePath []CursorFrame, startIter int, resumeBody []CursorFrame, s *S) (execStatus, error) {
	for iter := startIter; iter < n.max; iter++ {
		childLCTX := CursorFrame{Container: n.id, Iteration: iter}
		var (
			st  execStatus
			err error
		)
		if iter == startIter && resumeBody != nil {
			st, err = r.resumeList(ctx, p, n.body, childLCTX, nodePath, resumeBody, s)
		} else {
			st, err = r.runList(ctx, p, n.body, childLCTX, nodePath, 0, s)
		}
		if err != nil || st == execSuspended {
			return st, err
		}
		untilPath := appendFrame(nodePath, CursorFrame{Container: n.id, Iteration: iter, Index: -1})
		ok, err := n.until(withStepIdentity(ctx, n.id, cursorPath(untilPath)), p, *s)
		if err != nil {
			r.f.emit(ctx, gobellim.Event{
				Kind: gobellim.EventWorkflowFailed, Flow: r.f.name, Step: n.id,
				PrincipalID: p.UserID, Tenant: p.Tenant, Error: "loop-until",
			})
			return 0, err
		}
		if ok {
			return execDone, nil
		}
		if iter+1 < n.max {
			nextIter := appendFrame(nodePath, CursorFrame{Container: n.id, Iteration: iter + 1, Index: 0})
			if err := r.checkpoint(ctx, s, Running, nextIter, nil, ""); err != nil {
				return 0, r.checkpointFailed(ctx, p, n.id, err)
			}
		}
	}
	err := fmt.Errorf("flow: loop %s exceeded %d iterations: %w", n.id, n.max, gobellim.ErrMaxSteps)
	r.f.emit(ctx, gobellim.Event{
		Kind: gobellim.EventWorkflowFailed, Flow: r.f.name, Step: n.id,
		PrincipalID: p.UserID, Tenant: p.Tenant, Error: "loop-limit",
	})
	return 0, err
}

func (r *runner[S]) resumeList(ctx context.Context, p gobellim.Principal, nodes []*node[S], listCtx CursorFrame, prefix []CursorFrame, cursor []CursorFrame, s *S) (execStatus, error) {
	if len(cursor) == 0 {
		return r.runList(ctx, p, nodes, listCtx, prefix, 0, s)
	}
	head := cursor[0]
	if !sameList(head, listCtx) {
		return 0, fmt.Errorf("%w: cursor container does not match flow", ErrFlowDrift)
	}
	if head.Index < 0 || head.Index > len(nodes) {
		return 0, fmt.Errorf("%w: cursor index %d out of range", ErrFlowDrift, head.Index)
	}
	if len(cursor) == 1 {
		if head.Index == len(nodes) {
			return execDone, nil
		}
		return r.runList(ctx, p, nodes, listCtx, prefix, head.Index, s)
	}
	if head.Index >= len(nodes) {
		return 0, fmt.Errorf("%w: cursor enters a container past the end", ErrFlowDrift)
	}
	n := nodes[head.Index]
	nodePath := appendFrame(prefix, CursorFrame{
		Container: listCtx.Container, Index: head.Index, Case: listCtx.Case, Iteration: listCtx.Iteration,
	})
	child := cursor[1:]
	switch n.kind {
	case nodeBranch:
		if child[0].Container != n.id || child[0].Iteration != 0 {
			return 0, fmt.Errorf("%w: cursor does not match branch %s", ErrFlowDrift, n.id)
		}
		body, ok := n.cases[child[0].Case]
		if !ok {
			return 0, fmt.Errorf("%w: cursor names unknown branch case %q", ErrFlowDrift, child[0].Case)
		}
		st, err := r.resumeList(ctx, p, body, CursorFrame{Container: n.id, Case: child[0].Case}, nodePath, child, s)
		if err != nil || st == execSuspended {
			return st, err
		}
	case nodeLoop:
		if child[0].Container != n.id || child[0].Case != "" {
			return 0, fmt.Errorf("%w: cursor does not match loop %s", ErrFlowDrift, n.id)
		}
		k := child[0].Iteration
		if k < 0 || k >= n.max {
			return 0, fmt.Errorf("%w: cursor loop iteration %d out of range", ErrFlowDrift, k)
		}
		st, err := r.runLoop(ctx, p, n, nodePath, k, child, s)
		if err != nil || st == execSuspended {
			return st, err
		}
	default:
		return 0, fmt.Errorf("%w: cursor enters non-container node %s", ErrFlowDrift, n.id)
	}
	nextCur := appendFrame(prefix, CursorFrame{
		Container: listCtx.Container, Index: head.Index + 1, Case: listCtx.Case, Iteration: listCtx.Iteration,
	})
	if err := r.checkpoint(ctx, s, Running, nextCur, nil, ""); err != nil {
		return 0, r.checkpointFailed(ctx, p, n.id, err)
	}
	return r.runList(ctx, p, nodes, listCtx, prefix, head.Index+1, s)
}

func (r *runner[S]) runParallel(ctx context.Context, p gobellim.Principal, n *node[S], nodePath []CursorFrame, s *S) error {
	// Snapshot is marshalled once and unmarshalled per branch: every branch gets
	// an independent deep copy, and the parent state is untouched until merge.
	snap, err := json.Marshal(*s)
	if err != nil {
		r.f.emit(ctx, gobellim.Event{
			Kind: gobellim.EventWorkflowFailed, Flow: r.f.name, Step: n.id,
			PrincipalID: p.UserID, Tenant: p.Tenant, Error: "parallel-clone",
		})
		return fmt.Errorf("flow: parallel %s: clone state: %w", n.id, err)
	}
	clones := make([]S, len(n.branches))
	for i := range n.branches {
		if err := json.Unmarshal(snap, &clones[i]); err != nil {
			r.f.emit(ctx, gobellim.Event{
				Kind: gobellim.EventWorkflowFailed, Flow: r.f.name, Step: n.id,
				PrincipalID: p.UserID, Tenant: p.Tenant, Error: "parallel-clone",
			})
			return fmt.Errorf("flow: parallel %s: clone state: %w", n.id, err)
		}
	}

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]S, len(n.branches))
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	for i, b := range n.branches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stepID := n.id + "." + b.ID
			out, err := b.Run(withStepIdentity(cctx, stepID, cursorPath(nodePath)), p, clones[i])
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				cancel()
				return
			}
			results[i] = out
		}()
	}
	wg.Wait()
	if firstErr != nil {
		r.f.emit(ctx, gobellim.Event{
			Kind: gobellim.EventWorkflowFailed, Flow: r.f.name, Step: n.id,
			PrincipalID: p.UserID, Tenant: p.Tenant, Error: "parallel-failed",
		})
		return firstErr
	}
	byID := make(map[string]S, len(n.branches))
	for i, b := range n.branches {
		byID[b.ID] = results[i]
	}
	if err := n.merge(withStepIdentity(ctx, n.id, cursorPath(nodePath)), p, s, byID); err != nil {
		r.f.emit(ctx, gobellim.Event{
			Kind: gobellim.EventWorkflowFailed, Flow: r.f.name, Step: n.id,
			PrincipalID: p.UserID, Tenant: p.Tenant, Error: "parallel-merge",
		})
		return err
	}
	return nil
}
