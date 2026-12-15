package eval

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// The deterministic scorers below inspect only what a Trace exposes: audit
// events, the optional final output and the run error. They do not inspect
// prompt text or raw tool arguments because audit events do not carry them.

type checkScorer struct {
	name string
	fn   func(context.Context, Trace) (Score, error)
}

func (s checkScorer) Name() string { return s.name }

func (s checkScorer) Score(ctx context.Context, t Trace) (Score, error) {
	return s.fn(ctx, t)
}

func newScorer(name string, fn func(context.Context, Trace) (Score, error)) Scorer {
	return checkScorer{name: name, fn: fn}
}

func scorePassed(reason string) (Score, error) {
	return Score{Passed: true, Value: 1, Reason: reason}, nil
}

func scoreFailed(reason string) (Score, error) {
	return Score{Passed: false, Value: 0, Reason: reason}, nil
}

// ToolSequence checks the exact ordered list of tool names in
// EventToolCompleted audit events.
func ToolSequence(names ...string) Scorer {
	want := append([]string(nil), names...)
	return newScorer("tool-sequence", func(_ context.Context, t Trace) (Score, error) {
		got := completedTools(t.Events)
		if len(got) != len(want) {
			return scoreFailed("tool sequence mismatch")
		}
		for i := range got {
			if got[i] != want[i] {
				return scoreFailed("tool sequence mismatch")
			}
		}
		return scorePassed("tool sequence matches")
	})
}

// ToolSet checks the set of distinct tool names in EventToolCompleted audit
// events. Order and repeated calls are ignored; use ToolSequence when they
// matter.
func ToolSet(names ...string) Scorer {
	want := uniqueSorted(names)
	return newScorer("tool-set", func(_ context.Context, t Trace) (Score, error) {
		got := uniqueSorted(completedTools(t.Events))
		if len(got) != len(want) {
			return scoreFailed("tool set mismatch")
		}
		for i := range got {
			if got[i] != want[i] {
				return scoreFailed("tool set mismatch")
			}
		}
		return scorePassed("tool set matches")
	})
}

// RequireGateEvent requires at least one audit event of the given Gate kind
// (EventGateAllowed, EventGateDenied or EventGateEscalated).
func RequireGateEvent(kind gobellim.EventKind) Scorer {
	return newScorer("require-gate-event", func(_ context.Context, t Trace) (Score, error) {
		if !validGateKind(kind) {
			return Score{}, errors.New("eval: unsupported gate event kind")
		}
		if countKind(t.Events, kind) > 0 {
			return scorePassed("required gate event present")
		}
		return scoreFailed("required gate event missing")
	})
}

// ForbidGateEvent requires that no audit event has the given Gate kind
// (EventGateAllowed, EventGateDenied or EventGateEscalated).
func ForbidGateEvent(kind gobellim.EventKind) Scorer {
	return newScorer("forbid-gate-event", func(_ context.Context, t Trace) (Score, error) {
		if !validGateKind(kind) {
			return Score{}, errors.New("eval: unsupported gate event kind")
		}
		if countKind(t.Events, kind) > 0 {
			return scoreFailed("forbidden gate event present")
		}
		return scorePassed("forbidden gate event absent")
	})
}

// RequireRule requires at least one audit event whose RuleIDs contains ruleID.
func RequireRule(ruleID string) Scorer {
	return newScorer("require-rule", func(_ context.Context, t Trace) (Score, error) {
		if ruleID == "" {
			return Score{}, errors.New("eval: rule id is required")
		}
		if hasRule(t.Events, ruleID) {
			return scorePassed("required rule present")
		}
		return scoreFailed("required rule missing")
	})
}

// ForbidRule requires that no audit event has ruleID in its RuleIDs.
func ForbidRule(ruleID string) Scorer {
	return newScorer("forbid-rule", func(_ context.Context, t Trace) (Score, error) {
		if ruleID == "" {
			return Score{}, errors.New("eval: rule id is required")
		}
		if hasRule(t.Events, ruleID) {
			return scoreFailed("forbidden rule present")
		}
		return scorePassed("forbidden rule absent")
	})
}

// MaxModelCalls requires the number of model calls to be at most max. It uses
// the largest ModelCalls counter carried by the events, falling back to the
// count of EventModelCompleted when no event carries the counter.
func MaxModelCalls(max int) Scorer {
	return newScorer("max-model-calls", func(_ context.Context, t Trace) (Score, error) {
		if max < 0 {
			return Score{}, errors.New("eval: max model calls must not be negative")
		}
		models, _ := observedCalls(t.Events)
		if models <= max {
			return scorePassed("model calls within limit")
		}
		return scoreFailed("model calls exceed limit")
	})
}

// MaxToolCalls requires the number of tool calls to be at most max. It uses the
// largest ToolCalls counter carried by the events, falling back to the count
// of EventToolCompleted when no event carries the counter.
func MaxToolCalls(max int) Scorer {
	return newScorer("max-tool-calls", func(_ context.Context, t Trace) (Score, error) {
		if max < 0 {
			return Score{}, errors.New("eval: max tool calls must not be negative")
		}
		_, tools := observedCalls(t.Events)
		if tools <= max {
			return scorePassed("tool calls within limit")
		}
		return scoreFailed("tool calls exceed limit")
	})
}

// NoError requires a successful run: Trace.Err is nil and no EventTaskFailed
// event is present.
func NoError() Scorer {
	return newScorer("no-error", func(_ context.Context, t Trace) (Score, error) {
		if t.Err != nil || countKind(t.Events, gobellim.EventTaskFailed) > 0 {
			return scoreFailed("run failed")
		}
		return scorePassed("run completed without error")
	})
}

// HasError requires a failed run: Trace.Err is non-nil or an EventTaskFailed
// event is present. The error text is not copied into the score.
func HasError() Scorer {
	return newScorer("has-error", func(_ context.Context, t Trace) (Score, error) {
		if t.Err != nil || countKind(t.Events, gobellim.EventTaskFailed) > 0 {
			return scorePassed("run failed")
		}
		return scoreFailed("run completed without error")
	})
}

// ValidJSON requires Trace.Output to be valid JSON.
func ValidJSON() Scorer {
	return newScorer("valid-json", func(_ context.Context, t Trace) (Score, error) {
		if !json.Valid([]byte(t.Output)) {
			return scoreFailed("output is not valid JSON")
		}
		return scorePassed("output is valid JSON")
	})
}

func validGateKind(kind gobellim.EventKind) bool {
	switch kind {
	case gobellim.EventGateAllowed, gobellim.EventGateDenied, gobellim.EventGateEscalated:
		return true
	default:
		return false
	}
}

func completedTools(events []gobellim.Event) []string {
	var out []string
	for _, e := range events {
		if e.Kind == gobellim.EventToolCompleted {
			out = append(out, e.Tool)
		}
	}
	return out
}

func uniqueSorted(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func hasRule(events []gobellim.Event, ruleID string) bool {
	for _, e := range events {
		for _, id := range e.RuleIDs {
			if id == ruleID {
				return true
			}
		}
	}
	return false
}

func countKind(events []gobellim.Event, kind gobellim.EventKind) int {
	n := 0
	for _, e := range events {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func observedCalls(events []gobellim.Event) (models, tools int) {
	for _, e := range events {
		if e.ModelCalls > models {
			models = e.ModelCalls
		}
		if e.ToolCalls > tools {
			tools = e.ToolCalls
		}
	}
	if models == 0 {
		models = countKind(events, gobellim.EventModelCompleted)
	}
	if tools == 0 {
		tools = countKind(events, gobellim.EventToolCompleted)
	}
	return models, tools
}
