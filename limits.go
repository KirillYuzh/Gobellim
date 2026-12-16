package gobellim

import (
	"fmt"
	"time"
)

// Limits are the deterministic budgets of one Task run. They are enforced by
// the runtime, not by the prompt.
type Limits struct {
	MaxInputBytes   int
	MaxOutputBytes  int
	MaxArgBytes     int
	MaxContextBytes int
	MaxToolCalls    int
	MaxModelCalls   int
	MaxContextItems int
	MaxWallTime     time.Duration
	// MaxSubagentDepth bounds nesting: the top-level run is depth 0, its
	// subagent is depth 1. A subagent cannot raise it.
	MaxSubagentDepth int
	// MaxSubagentCalls bounds the total number of nested Task calls in one run
	// tree, shared across every depth.
	MaxSubagentCalls int
}

const (
	defaultMaxInputBytes    = 32 << 10
	defaultMaxOutputBytes   = 16 << 10
	defaultMaxArgBytes      = 8 << 10
	defaultMaxContextBytes  = 128 << 10
	defaultMaxToolCalls     = 3
	defaultMaxModelCalls    = 4
	defaultMaxContextItems  = 16
	defaultMaxWallTime      = 60 * time.Second
	defaultMaxSubagentDepth = 2
	defaultMaxSubagentCalls = 3
)

// DefaultLimits returns the conservative defaults. The numbers are starting
// points; benchmark them before advertising them.
func DefaultLimits() Limits {
	return Limits{
		MaxInputBytes:    defaultMaxInputBytes,
		MaxOutputBytes:   defaultMaxOutputBytes,
		MaxArgBytes:      defaultMaxArgBytes,
		MaxContextBytes:  defaultMaxContextBytes,
		MaxToolCalls:     defaultMaxToolCalls,
		MaxModelCalls:    defaultMaxModelCalls,
		MaxContextItems:  defaultMaxContextItems,
		MaxWallTime:      defaultMaxWallTime,
		MaxSubagentDepth: defaultMaxSubagentDepth,
		MaxSubagentCalls: defaultMaxSubagentCalls,
	}
}

// withFallback fills every zero field from base: the engine passes DefaultLimits,
// a task passes the engine's limits so it can tighten one budget without
// restating the rest.
func (l Limits) withFallback(base Limits) Limits {
	if l.MaxInputBytes == 0 {
		l.MaxInputBytes = base.MaxInputBytes
	}
	if l.MaxOutputBytes == 0 {
		l.MaxOutputBytes = base.MaxOutputBytes
	}
	if l.MaxArgBytes == 0 {
		l.MaxArgBytes = base.MaxArgBytes
	}
	if l.MaxContextBytes == 0 {
		l.MaxContextBytes = base.MaxContextBytes
	}
	if l.MaxToolCalls == 0 {
		l.MaxToolCalls = base.MaxToolCalls
	}
	if l.MaxModelCalls == 0 {
		l.MaxModelCalls = base.MaxModelCalls
	}
	if l.MaxContextItems == 0 {
		l.MaxContextItems = base.MaxContextItems
	}
	if l.MaxWallTime == 0 {
		l.MaxWallTime = base.MaxWallTime
	}
	if l.MaxSubagentDepth == 0 {
		l.MaxSubagentDepth = base.MaxSubagentDepth
	}
	if l.MaxSubagentCalls == 0 {
		l.MaxSubagentCalls = base.MaxSubagentCalls
	}
	return l
}

// minLimits clamps child to parent field by field. A zero or negative value is
// treated as unset, so a partially populated struct cannot widen a budget. The
// child of a subagent run uses this so a Task configured with larger limits
// cannot exceed the parent's effective budgets.
func minLimits(child, parent Limits) Limits {
	return Limits{
		MaxInputBytes:    minPositive(child.MaxInputBytes, parent.MaxInputBytes),
		MaxOutputBytes:   minPositive(child.MaxOutputBytes, parent.MaxOutputBytes),
		MaxArgBytes:      minPositive(child.MaxArgBytes, parent.MaxArgBytes),
		MaxContextBytes:  minPositive(child.MaxContextBytes, parent.MaxContextBytes),
		MaxToolCalls:     minPositive(child.MaxToolCalls, parent.MaxToolCalls),
		MaxModelCalls:    minPositive(child.MaxModelCalls, parent.MaxModelCalls),
		MaxContextItems:  minPositive(child.MaxContextItems, parent.MaxContextItems),
		MaxWallTime:      minPositiveDuration(child.MaxWallTime, parent.MaxWallTime),
		MaxSubagentDepth: minPositive(child.MaxSubagentDepth, parent.MaxSubagentDepth),
		MaxSubagentCalls: minPositive(child.MaxSubagentCalls, parent.MaxSubagentCalls),
	}
}

func minPositive(a, b int) int {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	case a < b:
		return a
	default:
		return b
	}
}

func minPositiveDuration(a, b time.Duration) time.Duration {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	case a < b:
		return a
	default:
		return b
	}
}

func (l Limits) validate() error {
	switch {
	case l.MaxInputBytes < 0, l.MaxOutputBytes < 0, l.MaxArgBytes < 0, l.MaxContextBytes < 0,
		l.MaxToolCalls < 0, l.MaxModelCalls < 0, l.MaxContextItems < 0:
		return fmt.Errorf("%w: limits must not be negative", ErrInvalidConfig)
	case l.MaxWallTime < 0:
		return fmt.Errorf("%w: MaxWallTime must not be negative", ErrInvalidConfig)
	case l.MaxSubagentDepth < 0:
		return fmt.Errorf("%w: MaxSubagentDepth must not be negative", ErrInvalidConfig)
	case l.MaxSubagentCalls < 0:
		return fmt.Errorf("%w: MaxSubagentCalls must not be negative", ErrInvalidConfig)
	}
	return nil
}
