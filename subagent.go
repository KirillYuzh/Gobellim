package gobellim

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
)

// SubagentConfig declares a nested Task exposed to a parent model as a tool.
//
// The nested Task runs on the parent Task's Engine: the same Principal, the same
// Authorizer, the same audit sink and the same Gate. A subagent cannot choose a
// principal and cannot bypass the parent's limits.
type SubagentConfig[Args, In any] struct {
	Name        string
	Description string
	// Operation must be OperationCompute or OperationRead. A subagent never
	// performs a Write, Send or Delete itself; its own tools still go through the
	// Gate.
	Operation Operation
	// Permission is the RBAC permission checked by the Authorizer. An empty
	// value defaults to "tool:<Name>" like Tool.Permission.
	Permission string
	// Target binds an OperationRead call to an object and tenant. It is required
	// for OperationRead; OperationCompute may leave it nil.
	Target func(p Principal, a Args) Resource
	// Input builds the subagent Task input from the parent Principal and the
	// already-gated arguments. It is required.
	Input func(ctx context.Context, p Principal, a Args) (In, error)
}

// NewSubagentTool wraps a Task as a ToolDef for a parent TaskConfig.Tools. The
// result is returned to the parent model as Untrusted, whatever label the child
// run carried; integrity never rises.
func NewSubagentTool[Args, In, Out any](task *Task[In, Out], cfg SubagentConfig[Args, In]) (ToolDef, error) {
	if task == nil {
		return nil, fmt.Errorf("%w: subagent task is required", ErrInvalidConfig)
	}
	if cfg.Name == "" {
		return nil, fmt.Errorf("%w: subagent tool name is required", ErrInvalidConfig)
	}
	if cfg.Operation != OperationCompute && cfg.Operation != OperationRead {
		return nil, fmt.Errorf("%w: subagent tool %s: operation must be compute or read, got %s", ErrInvalidConfig, cfg.Name, cfg.Operation)
	}
	if cfg.Input == nil {
		return nil, fmt.Errorf("%w: subagent tool %s: Input is required", ErrInvalidConfig, cfg.Name)
	}
	if cfg.Operation == OperationRead && cfg.Target == nil {
		return nil, fmt.Errorf("%w: subagent tool %s: Target is required for a read operation", ErrInvalidConfig, cfg.Name)
	}
	s := &subagentTool[Args, In, Out]{task: task, cfg: cfg}
	s.Tool = Tool[Args, Out]{
		Name:        cfg.Name,
		Description: cfg.Description,
		Operation:   cfg.Operation,
		Permission:  cfg.Permission,
		Target:      cfg.Target,
		Run: func(ctx context.Context, p Principal, a Args) (Out, error) {
			var zero Out
			out, _, err := s.call(ctx, p, a)
			if err != nil {
				return zero, err
			}
			return out, nil
		},
	}
	if err := s.check(); err != nil {
		return nil, err
	}
	return s, nil
}

// subagentTool embeds a Tool for its schema, gate preparation and result tag
// checks, and overrides execution so the child run's sensitivity label reaches
// the parent and the engine-binding check runs at NewTask.
type subagentTool[Args, In, Out any] struct {
	Tool[Args, Out]
	task *Task[In, Out]
	cfg  SubagentConfig[Args, In]
}

// checkEngine enforces that the subagent Task runs on the same Engine as the
// parent Task. A second Engine would mean a second authorizer, model, audit
// sink or claim store, and the subagent must never check a weaker ACL.
func (s *subagentTool[Args, In, Out]) checkEngine(e *Engine) error {
	if s.task == nil || s.task.engine != e {
		return fmt.Errorf("%w: subagent tool %s shares the parent's engine/Gate", ErrInvalidConfig, s.Name)
	}
	return nil
}

// prepare delegates schema handling to the embedded Tool and routes execution
// back through the wrapper, so the child run label is preserved and integrity is
// forced to Untrusted.
func (s *subagentTool[Args, In, Out]) prepare(ctx context.Context, p Principal, raw json.RawMessage, hs *handleSet, maxArgBytes int) (prepared, error) {
	prep, err := s.Tool.prepare(ctx, p, raw, hs, maxArgBytes)
	if err != nil {
		return prep, err
	}
	prep.tool = s
	return prep, nil
}

func (s *subagentTool[Args, In, Out]) run(ctx context.Context, p Principal, args any) (any, error) {
	a, ok := args.(Args)
	if !ok {
		return nil, fmt.Errorf("%w: tool %s: argument type mismatch", ErrInvalidConfig, s.Name)
	}
	out, label, err := s.call(ctx, p, a)
	if err != nil {
		return nil, err
	}
	return subagentOutput{value: out, sensitivity: label.Sensitivity}, nil
}

func (s *subagentTool[Args, In, Out]) call(ctx context.Context, p Principal, a Args) (Out, Label, error) {
	var zero Out
	if err := ctx.Err(); err != nil {
		return zero, Label{}, err
	}
	scope, ok := subagentScopeFrom(ctx)
	if !ok {
		return zero, Label{}, fmt.Errorf("%w: subagent tool %s runs only inside a Task run", ErrInvalidConfig, s.Name)
	}
	if err := scope.budget.enter(scope.maxDepth, scope.depth+1); err != nil {
		return zero, Label{}, err
	}
	in, err := s.cfg.Input(ctx, p, a)
	if err != nil {
		return zero, Label{}, err
	}
	if err := ctx.Err(); err != nil {
		return zero, Label{}, err
	}
	childCtx := context.WithValue(ctx, subagentScopeKey{}, &subagentScope{
		budget:   scope.budget,
		depth:    scope.depth + 1,
		maxDepth: scope.maxDepth,
		limits:   scope.limits,
	})
	res, err := s.task.Run(childCtx, p, in)
	if err != nil {
		return zero, Label{}, err
	}
	if err := ctx.Err(); err != nil {
		return zero, Label{}, err
	}
	switch res.Status {
	case TaskCompleted:
		return res.Output, res.Label, nil
	case TaskApprovalRequired:
		// The nested action was not executed. Drop the PendingAction: a subagent
		// must not hand an approval to the parent, and an error stops the call.
		return zero, Label{}, fmt.Errorf("%w: subagent %s requires approval", ErrApprovalInvalid, s.cfg.Name)
	default:
		return zero, Label{}, fmt.Errorf("gobellim: subagent %s did not complete", s.cfg.Name)
	}
}

// subagentOutput carries the child run's sensitivity beside the value. The
// parent run unwraps it before redaction and merges the sensitivity; integrity
// always comes from redactResult as Untrusted.
type subagentOutput struct {
	value       any
	sensitivity Sensitivity
}

func (o subagentOutput) subagentValue() any               { return o.value }
func (o subagentOutput) subagentSensitivity() Sensitivity { return o.sensitivity }

// unwrapSubagentOutput returns the value behind a subagentOutput marker. Any
// other result is returned unchanged.
func unwrapSubagentOutput(v any) any {
	if o, ok := v.(interface{ subagentValue() any }); ok {
		return o.subagentValue()
	}
	return v
}

// engineBoundTool is implemented by a tool that can only be used with a
// particular Engine. NewTask calls checkEngine after def.check().
type engineBoundTool interface {
	checkEngine(*Engine) error
}

type subagentScopeKey struct{}

type subagentBudget struct {
	mu       sync.Mutex
	calls    int
	maxCalls int
}

// enter reserves one subagent call if both the depth and the shared call count
// stay within budget.
func (b *subagentBudget) tighten(maxCalls int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if maxCalls > 0 && maxCalls < b.maxCalls {
		b.maxCalls = maxCalls
	}
}

func (b *subagentBudget) enter(maxDepth, nextDepth int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if nextDepth > maxDepth {
		return fmt.Errorf("%w: subagent depth %d exceeds cap %d", ErrMaxSteps, nextDepth, maxDepth)
	}
	if b.calls+1 > b.maxCalls {
		return fmt.Errorf("%w: subagent calls %d exceed cap %d", ErrMaxSteps, b.calls+1, b.maxCalls)
	}
	b.calls++
	return nil
}

// subagentScope is the run tree's shared budget, current depth and the parent's
// effective limits. It travels in the context so a nested Task inherits it
// instead of creating a fresh budget.
type subagentScope struct {
	budget   *subagentBudget
	depth    int
	maxDepth int
	limits   Limits
}

func newSubagentScope(limits Limits) *subagentScope {
	return &subagentScope{
		budget:   &subagentBudget{maxCalls: limits.MaxSubagentCalls},
		maxDepth: limits.MaxSubagentDepth,
		limits:   limits,
	}
}

func subagentScopeFrom(ctx context.Context) (*subagentScope, bool) {
	s, ok := ctx.Value(subagentScopeKey{}).(*subagentScope)
	if !ok || s == nil || s.budget == nil {
		return nil, false
	}
	return s, true
}
