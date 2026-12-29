package flow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

var (
	// ErrExpired reports an approval whose lifetime is over.
	ErrExpired = errors.New("flow: approval expired")
	// ErrReplay reports an approval nonce that was already used.
	ErrReplay = errors.New("flow: approval already used")
	// ErrFlowDrift reports a card or step that no longer matches the flow.
	ErrFlowDrift = errors.New("flow: flow or step changed")
	// ErrUnauthorized reports a missing principal or a policy denial.
	ErrUnauthorized = errors.New("flow: unauthorized")
	// ErrVerdict reports an approver's answer that is neither VerdictApprove nor
	// VerdictReject.
	ErrVerdict = errors.New("flow: unknown verdict")
)

// Status is the explicit outcome of a flow run.
type Status uint8

const (
	// Running is the zero value: the flow did not reach a terminal outcome.
	Running Status = iota
	// Suspended means an approval step stopped the flow.
	Suspended
	// Done means every step completed.
	Done
	// Rejected means an approver rejected the approval.
	Rejected
	// Expired means the approval window closed.
	Expired
	// Failed means a step returned an error.
	Failed
)

// String returns the tag name of the status.
func (s Status) String() string {
	switch s {
	case Running:
		return "running"
	case Suspended:
		return "suspended"
	case Done:
		return "done"
	case Rejected:
		return "rejected"
	case Expired:
		return "expired"
	case Failed:
		return "failed"
	default:
		return "unknown"
	}
}

// Verdict is an approver's answer to an approval card: VerdictApprove or
// VerdictReject. The zero value approves nothing. The name keeps it apart from
// the Gate's Decision and from the Approve step.
type Verdict uint8

const (
	// VerdictUnknown is the zero value. It never approves anything.
	VerdictUnknown Verdict = iota
	// VerdictApprove accepts the action.
	VerdictApprove
	// VerdictReject refuses the action. A rejection is final for this nonce.
	VerdictReject
)

// CursorFrame locates one node in the structured flow tree. The root list has
// an empty Container; a branch case list is named by the branch node ID and
// Case; a loop body list by the loop node ID and Iteration. Index is the node
// position in that list (or the next position for a durable checkpoint cursor).
type CursorFrame struct {
	Container string `json:"container,omitempty"`
	Index     int    `json:"index"`
	Case      string `json:"case,omitempty"`
	Iteration int    `json:"iteration,omitempty"`
}

// Suspension describes the approval a flow is waiting for. The application
// stores it server-side and returns only an opaque id to the client. There is no
// sealed bearer token, and the structure is not encrypted: Proof binds it to the
// flow that issued it, nothing more.
//
// Proof is an HMAC over every field, so a Resume cannot accept a suspension this
// process did not issue. Losing it, or editing any other field, is ErrFlowDrift.
type Suspension struct {
	Nonce string
	// Version is the flow version that issued this suspension. Resume rejects a
	// suspension from another version with ErrFlowDrift: stored state is
	// interpreted by the steps of the flow that runs now, and a changed set of
	// steps would read it under the wrong assumptions.
	Version   int
	RunID     string        `json:"run_id,omitempty"`
	Cursor    []CursorFrame `json:"cursor,omitempty"`
	Card      gobellim.ApprovalCard
	ExpiresAt time.Time
	Requester gobellim.Principal
	Proof     []byte
}

// Result is the outcome of Run, Resume or Continue. An error is returned
// separately, not hidden in Result, so a caller has one place to check. RunID is
// the flow run identity, stable across suspension and resume.
type Result[S any] struct {
	Status     Status
	State      S
	Suspension *Suspension
	RunID      string
}

type config struct {
	version       int
	policyVersion string
	authz         gobellim.Authorizer
	audit         gobellim.Sink
	store         gobellim.ClaimStore
	sealer        *gobellim.Sealer
	ttl           time.Duration
	maxWallTime   time.Duration
	now           func() time.Time
	runStore      RunStore
	runLeaseTTL   time.Duration
}

// Option configures a Flow.
type Option func(*config)

// Version sets the workflow version. A token from another version is rejected
// by ErrFlowDrift.
func Version(v int) Option { return func(c *config) { c.version = v } }

// WithPolicyVersion stamps audit events with the active policy version.
func WithPolicyVersion(v string) Option { return func(c *config) { c.policyVersion = v } }

// WithAuthorizer sets the RBAC/ACL adapter. It is required.
func WithAuthorizer(a gobellim.Authorizer) Option { return func(c *config) { c.authz = a } }

// WithAudit sets the audit sink. It is required.
func WithAudit(s gobellim.Sink) Option { return func(c *config) { c.audit = s } }

// WithStore sets the claim store that makes a resume single-use. The default is
// a bounded in-process store; use store/sql for cross-replica deployments.
func WithStore(s gobellim.ClaimStore) Option { return func(c *config) { c.store = s } }

// WithSealer signs the Suspension. A nil value generates a random per-process
// key, so a suspension escalated on one replica cannot be resumed on another.
// flow.FromEngine reuses the Engine's sealer, which is the intended wiring.
func WithSealer(s *gobellim.Sealer) Option { return func(c *config) { c.sealer = s } }

// WithTTL sets the default approval lifetime. The default is 1 hour.
func WithTTL(d time.Duration) Option { return func(c *config) { c.ttl = d } }

// WithMaxWallTime bounds one Run or Resume call.
func WithMaxWallTime(d time.Duration) Option { return func(c *config) { c.maxWallTime = d } }

// WithClock overrides the clock. It exists for tests.
func WithClock(fn func() time.Time) Option { return func(c *config) { c.now = fn } }

// WithRunStore enables durable checkpoints. Run, Resume and Continue acquire a
// lease with leaseTTL before executing or claiming; a write with an expired or
// superseded lease is ErrLeaseLost. RunStore is separate from WithStore: the
// claim store still makes each approval nonce single-use.
func WithRunStore(store RunStore, leaseTTL time.Duration) Option {
	return func(c *config) {
		c.runStore = store
		c.runLeaseTTL = leaseTTL
	}
}

type approve[S any] struct {
	when             func(ctx context.Context, p gobellim.Principal, s S) (bool, error)
	permission       string
	actionPermission string
	fourEyes         bool
	ttl              time.Duration
	card             func(ctx context.Context, p gobellim.Principal, s S) (gobellim.ApprovalCard, error)
	target           func(ctx context.Context, p gobellim.Principal, s S) (gobellim.Resource, error)
	// hasTarget separates "this approval is about an object" from "this
	// approval is about proceeding". Only the first form must bind a tenant.
	hasTarget bool
}

// ParallelBranch is one concurrent branch of a Parallel node. Run receives its
// own deep copy of the workflow state and returns the state to hand to merge.
type ParallelBranch[S any] struct {
	ID  string
	Run func(ctx context.Context, p gobellim.Principal, s S) (S, error)
}

type nodeKind uint8

const (
	nodeStep nodeKind = iota
	nodeApprove
	nodeBranch
	nodeLoop
	nodeParallel
)

type node[S any] struct {
	id   string
	kind nodeKind

	run     func(ctx context.Context, p gobellim.Principal, s *S) error
	approve *approve[S]

	route func(ctx context.Context, p gobellim.Principal, s S) (string, error)
	cases map[string][]*node[S]

	max   int
	until func(ctx context.Context, p gobellim.Principal, s S) (bool, error)
	body  []*node[S]

	branches []ParallelBranch[S]
	merge    func(ctx context.Context, p gobellim.Principal, s *S, results map[string]S) error
}

// Flow is a typed workflow tree: sequential steps, approvals, code-routed
// branches, bounded loops and explicit parallel branches. An approval step stops
// the flow; the application stores the Suspension and the state, then calls
// Resume after an approver decides.
type Flow[S any] struct {
	name   string
	cfg    config
	nodes  []*node[S]
	ids    map[string]struct{}
	err    error
	parent *Flow[S]
}

// New starts a flow. Configuration errors are returned immediately.
//
// New is the standalone constructor: the claim store and the approval key it
// creates are private to this process. That is fine for a flow that never calls
// a Task, and a trap for one that does -- the Task then approves with a
// different authorizer than the flow used. Use FromEngine when the flow runs a
// Task.
func New[S any](name string, opts ...Option) (*Flow[S], error) {
	cfg := config{
		version:     1,
		ttl:         time.Hour,
		maxWallTime: 60 * time.Second,
		now:         time.Now,
	}
	for _, o := range opts {
		o(&cfg)
	}
	if isNil(cfg.runStore) {
		cfg.runStore = nil
	}
	switch {
	case name == "":
		return nil, fmt.Errorf("%w: flow name is required", gobellim.ErrInvalidConfig)
	case isNil(cfg.authz):
		return nil, fmt.Errorf("%w: authorizer is required", gobellim.ErrInvalidConfig)
	case isNil(cfg.audit):
		return nil, fmt.Errorf("%w: audit sink is required", gobellim.ErrInvalidConfig)
	case cfg.version < 1:
		return nil, fmt.Errorf("%w: flow version must be positive", gobellim.ErrInvalidConfig)
	case cfg.ttl <= 0:
		return nil, fmt.Errorf("%w: TTL must be positive", gobellim.ErrInvalidConfig)
	case cfg.maxWallTime <= 0:
		return nil, fmt.Errorf("%w: max wall time must be positive", gobellim.ErrInvalidConfig)
	case cfg.sealer != nil && isNil(cfg.store):
		// A shared signing key lets another replica accept a Suspension, but the
		// default store is per-process: the same suspension could then resume once
		// on every replica. The pair belongs together.
		return nil, fmt.Errorf("%w: WithSealer needs WithStore: a shared signing key without a shared store allows one approval on every replica", gobellim.ErrInvalidConfig)
	case cfg.runStore != nil && cfg.runLeaseTTL <= 0:
		return nil, fmt.Errorf("%w: WithRunStore needs a positive lease TTL", gobellim.ErrInvalidConfig)
	case cfg.runStore == nil && cfg.runLeaseTTL > 0:
		return nil, fmt.Errorf("%w: a positive lease TTL requires WithRunStore", gobellim.ErrInvalidConfig)
	}
	if isNil(cfg.store) {
		store := NewMemStore()
		store.Now = cfg.now
		cfg.store = store
	}
	if cfg.sealer == nil {
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		sealer, err := gobellim.NewSealer(key)
		if err != nil {
			return nil, err
		}
		cfg.sealer = sealer
	}
	return &Flow[S]{name: name, cfg: cfg, ids: make(map[string]struct{})}, nil
}

// FromEngine builds a Flow that shares the Engine's authorizer, audit sink,
// claim store, clock and approval key. Use it whenever the flow executes a Task:
// a flow that authorizes an approver with a different adapter than the Task it
// resumes is a security gap, not a style choice. Explicit options still win.
// FromEngine does not enable a RunStore.
func FromEngine[S any](e *gobellim.Engine, name string, opts ...Option) (*Flow[S], error) {
	if e == nil {
		return nil, fmt.Errorf("%w: engine is required", gobellim.ErrInvalidConfig)
	}
	d := e.Deps()
	base := []Option{
		WithAuthorizer(d.Authorizer),
		WithAudit(d.Audit),
		WithStore(d.Claims),
		WithSealer(d.Sealer),
		WithClock(d.Now),
		WithTTL(d.ApprovalTTL),
	}
	return New[S](name, append(base, opts...)...)
}

func (f *Flow[S]) fail(err error) {
	for cur := f; cur != nil; cur = cur.parent {
		if cur.err == nil {
			cur.err = err
		}
	}
}

func (f *Flow[S]) child() *Flow[S] {
	return &Flow[S]{name: f.name, cfg: f.cfg, ids: f.ids, parent: f}
}

func (f *Flow[S]) addID(id string) bool {
	if _, dup := f.ids[id]; dup {
		f.fail(fmt.Errorf("%w: duplicate step id %q", gobellim.ErrInvalidConfig, id))
		return false
	}
	f.ids[id] = struct{}{}
	return true
}

// Step adds a deterministic step. A step must be idempotent up to the next
// approval boundary. Its context carries StepIDFrom and StepKeyFrom for retries.
func (f *Flow[S]) Step(id string, fn func(ctx context.Context, p gobellim.Principal, s *S) error) *Flow[S] {
	if f.err != nil {
		return f
	}
	if id == "" || fn == nil {
		f.fail(fmt.Errorf("%w: step id and function are required", gobellim.ErrInvalidConfig))
		return f
	}
	if !f.addID(id) {
		return f
	}
	f.nodes = append(f.nodes, &node[S]{id: id, kind: nodeStep, run: fn})
	return f
}

// Branch routes to one named case by code. An unknown route key is a runtime
// failure (Failed status with workflow.failed), not a no-op.
func (f *Flow[S]) Branch(id string, route func(ctx context.Context, p gobellim.Principal, s S) (string, error), cases map[string]func(*Flow[S])) *Flow[S] {
	if f.err != nil {
		return f
	}
	if id == "" || route == nil || len(cases) == 0 {
		f.fail(fmt.Errorf("%w: Branch needs an id, a route and at least one case", gobellim.ErrInvalidConfig))
		return f
	}
	keys := make([]string, 0, len(cases))
	for key, build := range cases {
		if key == "" || build == nil {
			f.fail(fmt.Errorf("%w: branch %s: case key and body are required", gobellim.ErrInvalidConfig, id))
			return f
		}
		keys = append(keys, key)
	}
	if !f.addID(id) {
		return f
	}
	sort.Strings(keys)
	n := &node[S]{id: id, kind: nodeBranch, route: route, cases: make(map[string][]*node[S], len(cases))}
	for _, key := range keys {
		child := f.child()
		cases[key](child)
		if child.err != nil {
			f.fail(child.err)
			return f
		}
		n.cases[key] = child.nodes
	}
	f.nodes = append(f.nodes, n)
	return f
}

// Loop runs its body at most max times. The body runs once per iteration, then
// until decides whether to stop; if it is still false after max iterations the
// run fails with an error wrapping gobellim.ErrMaxSteps.
func (f *Flow[S]) Loop(id string, max int, until func(ctx context.Context, p gobellim.Principal, s S) (bool, error), body func(*Flow[S])) *Flow[S] {
	if f.err != nil {
		return f
	}
	if id == "" || max <= 0 || until == nil || body == nil {
		f.fail(fmt.Errorf("%w: Loop needs an id, positive max, until and body", gobellim.ErrInvalidConfig))
		return f
	}
	if !f.addID(id) {
		return f
	}
	child := f.child()
	body(child)
	if child.err != nil {
		f.fail(child.err)
		return f
	}
	if len(child.nodes) == 0 {
		f.fail(fmt.Errorf("%w: loop %s body is empty", gobellim.ErrInvalidConfig, id))
		return f
	}
	f.nodes = append(f.nodes, &node[S]{id: id, kind: nodeLoop, max: max, until: until, body: child.nodes})
	return f
}

// Parallel runs its branches concurrently, each on its own JSON deep copy of
// the state and a deterministic step context with ID "<parallel>.<branch>". On
// the first branch error siblings are cancelled, merge is not called and the
// step fails. Merge is the explicit sequential step that may mutate the parent
// state.
func (f *Flow[S]) Parallel(id string, branches []ParallelBranch[S], merge func(ctx context.Context, p gobellim.Principal, s *S, results map[string]S) error) *Flow[S] {
	if f.err != nil {
		return f
	}
	if id == "" || len(branches) == 0 || merge == nil {
		f.fail(fmt.Errorf("%w: Parallel needs an id, branches and merge", gobellim.ErrInvalidConfig))
		return f
	}
	seen := make(map[string]struct{}, len(branches))
	for _, b := range branches {
		if b.ID == "" || b.Run == nil {
			f.fail(fmt.Errorf("%w: parallel %s: branch id and Run are required", gobellim.ErrInvalidConfig, id))
			return f
		}
		if _, dup := seen[b.ID]; dup {
			f.fail(fmt.Errorf("%w: parallel %s: duplicate branch id %q", gobellim.ErrInvalidConfig, id, b.ID))
			return f
		}
		seen[b.ID] = struct{}{}
	}
	if !f.addID(id) {
		return f
	}
	cp := make([]ParallelBranch[S], len(branches))
	copy(cp, branches)
	f.nodes = append(f.nodes, &node[S]{id: id, kind: nodeParallel, branches: cp, merge: merge})
	return f
}

// ApproveConfig configures an approval boundary. Card is required.
type ApproveConfig[S any] struct {
	// When skips the approval when it returns false.
	When func(ctx context.Context, p gobellim.Principal, s S) (bool, error)
	// Permission is the approver's permission. It defaults to
	// "approve:<flow>.<step>".
	Permission string
	// ActionPermission is the permission re-checked for the requester on resume.
	ActionPermission string
	// FourEyes requires the approver to differ from the requester.
	FourEyes bool
	// TTL overrides the flow's approval lifetime for this step.
	TTL time.Duration
	// Card builds the approval card from the workflow state. It must be
	// deterministic: Resume rebuilds it and compares the action digest.
	Card func(ctx context.Context, p gobellim.Principal, s S) (gobellim.ApprovalCard, error)
	// Target binds the approved action to an object and tenant.
	Target func(ctx context.Context, p gobellim.Principal, s S) (gobellim.Resource, error)
}

func noTarget[S any](context.Context, gobellim.Principal, S) (gobellim.Resource, error) {
	return gobellim.Resource{}, nil
}

// Approve adds an approval boundary. It does not execute anything: the next
// step runs only after a checked approval.
func (f *Flow[S]) Approve(id string, cfg ApproveConfig[S]) *Flow[S] {
	if f.err != nil {
		return f
	}
	if id == "" {
		f.fail(fmt.Errorf("%w: approve id is required", gobellim.ErrInvalidConfig))
		return f
	}
	if cfg.Card == nil {
		f.fail(fmt.Errorf("%w: approve %s: Card is required", gobellim.ErrInvalidConfig, id))
		return f
	}
	if !f.addID(id) {
		return f
	}
	permission := cfg.Permission
	if permission == "" {
		permission = "approve:" + f.name + "." + id
	}
	a := &approve[S]{
		when:             cfg.When,
		permission:       permission,
		actionPermission: cfg.ActionPermission,
		fourEyes:         cfg.FourEyes,
		ttl:              cfg.TTL,
		card:             cfg.Card,
		target:           noTarget[S],
		hasTarget:        cfg.Target != nil,
	}
	if cfg.Target != nil {
		a.target = cfg.Target
	}
	f.nodes = append(f.nodes, &node[S]{id: id, kind: nodeApprove, approve: a})
	return f
}

// resolveApprovalCursor validates a signed suspension cursor against the current
// tree and returns the approval node it points at. An empty cursor is accepted
// only for a top-level approval (the old linear format).
func (f *Flow[S]) resolveApprovalCursor(cursor []CursorFrame, step string) ([]CursorFrame, *approve[S], error) {
	if len(cursor) == 0 {
		for i, n := range f.nodes {
			if n.id != step {
				continue
			}
			if n.kind != nodeApprove || n.approve == nil {
				break
			}
			return []CursorFrame{{Container: "", Index: i}}, n.approve, nil
		}
		return nil, nil, fmt.Errorf("%w: step %q is not an approval boundary", ErrFlowDrift, step)
	}
	nodes := f.nodes
	listCtx := CursorFrame{}
	for depth, fr := range cursor {
		if fr.Index < 0 {
			return nil, nil, fmt.Errorf("%w: cursor index out of range", ErrFlowDrift)
		}
		if !sameList(fr, listCtx) {
			return nil, nil, fmt.Errorf("%w: cursor container does not match flow", ErrFlowDrift)
		}
		if fr.Index >= len(nodes) {
			return nil, nil, fmt.Errorf("%w: cursor index %d out of range", ErrFlowDrift, fr.Index)
		}
		n := nodes[fr.Index]
		if depth == len(cursor)-1 {
			if n.kind != nodeApprove || n.approve == nil || n.id != step {
				return nil, nil, fmt.Errorf("%w: step %q is not an approval boundary at the cursor", ErrFlowDrift, step)
			}
			return cloneFrames(cursor), n.approve, nil
		}
		next := cursor[depth+1]
		switch n.kind {
		case nodeBranch:
			if next.Container != n.id || next.Iteration != 0 {
				return nil, nil, fmt.Errorf("%w: cursor does not match branch %s", ErrFlowDrift, n.id)
			}
			body, ok := n.cases[next.Case]
			if !ok {
				return nil, nil, fmt.Errorf("%w: cursor names unknown branch case %q", ErrFlowDrift, next.Case)
			}
			nodes = body
			listCtx = CursorFrame{Container: n.id, Case: next.Case}
		case nodeLoop:
			if next.Container != n.id || next.Case != "" || next.Iteration < 0 || next.Iteration >= n.max {
				return nil, nil, fmt.Errorf("%w: cursor does not match loop %s", ErrFlowDrift, n.id)
			}
			nodes = n.body
			listCtx = CursorFrame{Container: n.id, Iteration: next.Iteration}
		default:
			return nil, nil, fmt.Errorf("%w: cursor enters non-container node %s", ErrFlowDrift, n.id)
		}
	}
	return nil, nil, fmt.Errorf("%w: invalid cursor", ErrFlowDrift)
}

func sameList(fr, list CursorFrame) bool {
	return fr.Container == list.Container && fr.Case == list.Case && fr.Iteration == list.Iteration
}

func nextCursorAfterApproval(cursor []CursorFrame) []CursorFrame {
	out := cloneFrames(cursor)
	if len(out) > 0 {
		out[len(out)-1].Index++
	}
	return out
}

// type approverKey carries the authenticated approver from Resume to the steps that
// run after the approval. It is a request-scoped fact, not configuration.
type approverKey struct{}

func withApprover(ctx context.Context, p gobellim.Principal) context.Context {
	return context.WithValue(ctx, approverKey{}, p)
}

// withoutApprover clears an approval carried from a previous boundary: a new
// approval step's callbacks must not see an approver before it has been decided.
func withoutApprover(ctx context.Context) context.Context {
	return context.WithValue(ctx, approverKey{}, nil)
}

// ApproverFrom returns the principal that approved the resume in flight. It is
// absent during Run and during the steps before an approval boundary.
func ApproverFrom(ctx context.Context) (gobellim.Principal, bool) {
	p, ok := ctx.Value(approverKey{}).(gobellim.Principal)
	return p, ok
}

type (
	runIDKey   struct{}
	stepIDKey  struct{}
	stepKeyKey struct{}
)

func withRunID(ctx context.Context, runID string) context.Context {
	return context.WithValue(ctx, runIDKey{}, runID)
}

func runIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(runIDKey{}).(string)
	return id
}

func withStepIdentity(ctx context.Context, stepID, path string) context.Context {
	key := stepKeyFor(runIDFrom(ctx), stepID, path)
	ctx = context.WithValue(ctx, stepIDKey{}, stepID)
	return context.WithValue(ctx, stepKeyKey{}, key)
}

// StepIDFrom returns the step identifier of the current callback: a step ID, an
// approval ID, "<parallel>.<branch>" for a parallel branch, or the container ID
// for a branch route, loop condition or parallel merge. It is empty outside a
// flow callback.
func StepIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(stepIDKey{}).(string)
	return id
}

// StepKeyFrom returns the deterministic idempotency key of the current callback:
// a hex SHA-256 of the run ID, the step ID and the step location (branch case,
// loop iteration and parallel branch). A retry of the same step after a crash
// receives the identical key, so an external effect can be deduplicated on it.
// Different loop iterations and branches receive different keys. It never
// contains secrets.
func StepKeyFrom(ctx context.Context) string {
	key, _ := ctx.Value(stepKeyKey{}).(string)
	return key
}

func stepKeyFor(runID, stepID, path string) string {
	h := sha256.New()
	for _, field := range []string{runID, stepID, path} {
		_, _ = h.Write([]byte(strconv.Itoa(len(field))))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(field))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cursorPath(frames []CursorFrame) string {
	var b strings.Builder
	for _, fr := range frames {
		b.WriteString(strconv.Itoa(len(fr.Container)))
		b.WriteByte(':')
		b.WriteString(fr.Container)
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(fr.Index))
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(len(fr.Case)))
		b.WriteByte(':')
		b.WriteString(fr.Case)
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(fr.Iteration))
		b.WriteByte(';')
	}
	return b.String()
}

func (f *Flow[S]) ttlFor(a *approve[S]) time.Duration {
	if a.ttl > 0 {
		return a.ttl
	}
	return f.cfg.ttl
}

func (f *Flow[S]) emit(ctx context.Context, e gobellim.Event) {
	e.Time = f.cfg.now()
	e.PolicyVersion = f.cfg.policyVersion
	f.cfg.audit.Emit(ctx, e)
}

// suspensionMessage is the canonical byte string a Suspension is signed over.
// Every field is included, because the card is what the approver decided on, the
// nonce is what makes the decision single-use, and RunID+Cursor bind the
// suspension to one run and one node of the flow tree. Strings are length-
// prefixed so no two different field values produce the same message.
func suspensionMessage(s *Suspension) []byte {
	b := make([]byte, 0, 512)
	add := func(v string) {
		b = strconv.AppendInt(b, int64(len(v)), 10)
		b = append(b, ':')
		b = append(b, v...)
		b = append(b, 0)
	}
	add(s.Nonce)
	b = strconv.AppendInt(b, int64(s.Version), 10)
	b = append(b, 0)
	add(s.RunID)
	add(s.Requester.UserID)
	add(s.Requester.Tenant)
	b = strconv.AppendInt(b, int64(len(s.Requester.Roles)), 10)
	b = append(b, 0)
	for _, r := range s.Requester.Roles {
		add(r)
	}
	c := s.Card
	for _, v := range []string{
		c.RunID, c.Flow, c.Step, c.Tool, c.Operation.String(), string(c.Args),
		c.Digest, c.Reason, c.RequiredPermission,
	} {
		add(v)
	}
	b = strconv.AppendBool(b, c.FourEyes)
	b = append(b, 0)
	b = strconv.AppendInt(b, c.ExpiresAt.UnixNano(), 10)
	b = append(b, 0)
	for _, p := range c.Provenance {
		add(p.Arg)
		add(p.Source)
		add(p.Integrity.String())
		add(p.Sensitivity.String())
	}
	b = strconv.AppendInt(b, int64(len(s.Cursor)), 10)
	b = append(b, 0)
	for _, fr := range s.Cursor {
		add(fr.Container)
		b = strconv.AppendInt(b, int64(fr.Index), 10)
		b = append(b, 0)
		add(fr.Case)
		b = strconv.AppendInt(b, int64(fr.Iteration), 10)
		b = append(b, 0)
	}
	return strconv.AppendInt(b, s.ExpiresAt.UnixNano(), 10)
}

func (f *Flow[S]) sign(s *Suspension) []byte {
	return f.cfg.sealer.Sign(suspensionMessage(s))
}

func (f *Flow[S]) signedByUs(s *Suspension) bool {
	return f.cfg.sealer.Verify(suspensionMessage(s), s.Proof)
}

func newID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// isNil reports whether v is nil or a nil value wrapped in an interface. A
// dependency declared as `var a *MyAuthorizer` is not nil as an interface, and
// without this check the mistake surfaces as a panic on the first Resume.
func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// Err reports the first configuration error recorded by Step or Approve. Run and
// Resume return it as well; the accessor lets a caller fail at startup instead
// of on the first request.
func (f *Flow[S]) Err() error { return f.err }
