package replay

import (
	"fmt"
	"slices"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// CompareGateEvents compares the Gate decisions in two audit streams by Kind,
// Tool, Operation, Decision, RuleIDs, ArgsDigest and Integrity. RuleIDs are
// compared as a multiset (nil and an empty list both mean no rules). It ignores
// timestamps, latency, non-Gate events and all other fields. It returns nil
// when the Gate decisions match and a field-by-field diff otherwise.
func CompareGateEvents(got, want []gobellim.Event) error {
	g := filterGateEvents(got)
	w := filterGateEvents(want)

	var diffs []string
	if len(g) != len(w) {
		diffs = append(diffs, fmt.Sprintf("gate event count: got %d, want %d", len(g), len(w)))
	}
	for i := 0; i < min(len(g), len(w)); i++ {
		diffs = append(diffs, compareGateEvent(i, g[i], w[i])...)
	}
	if len(diffs) > 0 {
		return fmt.Errorf("replay: gate decisions differ:\n%s", strings.Join(diffs, "\n"))
	}
	return nil
}

func filterGateEvents(events []gobellim.Event) []gobellim.Event {
	out := make([]gobellim.Event, 0, len(events))
	for _, e := range events {
		switch e.Kind {
		case gobellim.EventGateAllowed, gobellim.EventGateDenied, gobellim.EventGateEscalated:
			out = append(out, e)
		}
	}
	return out
}

func compareGateEvent(i int, got, want gobellim.Event) []string {
	var diffs []string
	add := func(field, g, w string) {
		if g != w {
			diffs = append(diffs, fmt.Sprintf("gate event %d %s: got %q, want %q", i, field, g, w))
		}
	}
	add("Kind", string(got.Kind), string(want.Kind))
	add("Tool", got.Tool, want.Tool)
	add("Operation", got.Operation.String(), want.Operation.String())
	add("Decision", got.Decision.String(), want.Decision.String())
	if !equalRuleIDs(got.RuleIDs, want.RuleIDs) {
		diffs = append(diffs, fmt.Sprintf("gate event %d RuleIDs: got %q, want %q", i, got.RuleIDs, want.RuleIDs))
	}
	add("ArgsDigest", got.ArgsDigest, want.ArgsDigest)
	add("Integrity", got.Integrity.String(), want.Integrity.String())
	return diffs
}

func equalRuleIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	as := slices.Clone(a)
	bs := slices.Clone(b)
	slices.Sort(as)
	slices.Sort(bs)
	return slices.Equal(as, bs)
}
