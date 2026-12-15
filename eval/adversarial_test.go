package eval_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/eval"
)

type namedScorer struct {
	name string
	fn   func(context.Context, eval.Trace) (eval.Score, error)
}

func (s namedScorer) Name() string { return s.name }

func (s namedScorer) Score(ctx context.Context, t eval.Trace) (eval.Score, error) {
	if s.fn == nil {
		return eval.Score{Passed: true, Value: 1}, nil
	}
	return s.fn(ctx, t)
}

func runOne(t *testing.T, tr eval.Trace, scorer eval.Scorer) eval.ScoreResult {
	t.Helper()
	rep := eval.Run(
		context.Background(),
		[]eval.Case{{ID: "c"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return tr, nil },
		[]eval.Scorer{scorer},
	)
	return rep.Cases[0].Results[0]
}

func TestRunRejectsNonFiniteScoreValues(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value float64
	}{
		{"nan", math.NaN()},
		{"+inf", math.Inf(1)},
		{"-inf", math.Inf(-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := eval.Run(
				context.Background(),
				[]eval.Case{{ID: "c"}},
				func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, nil },
				[]eval.Scorer{eval.ScorerFunc(func(context.Context, eval.Trace) (eval.Score, error) {
					return eval.Score{Passed: true, Value: tc.value, Reason: "ok"}, nil
				})},
			)
			res := rep.Cases[0].Results[0]
			if res.Passed || res.Value != 0 || res.Error == "" || res.Reason != "scorer error" {
				t.Fatalf("result = %+v, want failed non-finite scorer error", res)
			}
			if rep.Total != 1 || rep.Passed != 0 || rep.Failed != 1 || rep.PassRate != 0 {
				t.Fatalf("aggregates = %+v", rep)
			}
			if d := eval.Compare(rep, rep); !d.Empty() {
				t.Fatalf("identical reports compare non-empty: %+v", d)
			}
		})
	}
}

func TestCompareTreatsNaNValuesAsEqual(t *testing.T) {
	mk := func() eval.Report {
		return eval.Report{
			Cases: []eval.CaseReport{{
				ID:      "c",
				Passed:  true,
				Results: []eval.ScoreResult{{Scorer: "s", Score: eval.Score{Passed: true, Value: math.NaN()}}},
			}},
			Total: 1, Passed: 1,
		}
	}
	if d := eval.Compare(mk(), mk()); !d.Empty() {
		t.Fatalf("NaN-valued identical reports produced diff: %+v", d)
	}
}

func TestScorerNamesStayUnique(t *testing.T) {
	scorers := []eval.Scorer{
		namedScorer{name: "dup"},
		namedScorer{name: "dup"},
		namedScorer{name: "dup#1"},
		namedScorer{name: ""},
	}
	rep := eval.Run(
		context.Background(),
		[]eval.Case{{ID: "c"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, nil },
		scorers,
	)
	if len(rep.Cases[0].Results) != len(scorers) {
		t.Fatalf("results = %d, want %d", len(rep.Cases[0].Results), len(scorers))
	}
	seen := make(map[string]bool, len(scorers))
	for _, r := range rep.Cases[0].Results {
		if r.Scorer == "" {
			t.Fatal("empty scorer label")
		}
		if seen[r.Scorer] {
			t.Fatalf("duplicate scorer label %q", r.Scorer)
		}
		seen[r.Scorer] = true
	}
}

func TestCompareKeepsDuplicateCaseAndScorerResults(t *testing.T) {
	boolValue := func(v bool) float64 {
		if v {
			return 1
		}
		return 0
	}
	mk := func(first, second bool) eval.Report {
		return eval.Report{
			Cases: []eval.CaseReport{
				{ID: "dup", Results: []eval.ScoreResult{{Scorer: "s", Score: eval.Score{Passed: first, Value: boolValue(first)}}}},
				{ID: "dup", Results: []eval.ScoreResult{{Scorer: "s", Score: eval.Score{Passed: second, Value: boolValue(second)}}}},
			},
			Total: 2,
		}
	}
	before := mk(true, false)
	after := mk(false, true)
	diff := eval.Compare(before, after)
	if len(diff.Changes) != 2 {
		t.Fatalf("changes = %d (%+v), want both duplicate occurrences", len(diff.Changes), diff)
	}
	for i, ch := range diff.Changes {
		if ch.Before == nil || ch.After == nil {
			t.Fatalf("change %d missing side: %+v", i, ch)
		}
		if ch.Before.Passed == ch.After.Passed {
			t.Fatalf("change %d did not detect flip: %+v", i, ch)
		}
	}
	if d := eval.Compare(before, before); !d.Empty() {
		t.Fatalf("identical duplicate reports compare non-empty: %+v", d)
	}

	run := eval.Run(
		context.Background(),
		[]eval.Case{{ID: "dup"}, {ID: "dup"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, nil },
		[]eval.Scorer{eval.ScorerFunc(func(context.Context, eval.Trace) (eval.Score, error) {
			return eval.Score{Passed: true, Value: 1}, nil
		})},
	)
	if len(run.Cases) != 2 || run.Total != 2 || run.Passed != 2 {
		t.Fatalf("run with duplicate case IDs = %+v", run)
	}
	if run.Cases[0].ID != "dup" || run.Cases[1].ID != "dup" {
		t.Fatalf("duplicate case IDs changed: %+v", run.Cases)
	}
}

func TestCompareDetectsScorerErrorChanges(t *testing.T) {
	mk := func(sr eval.ScoreResult) eval.Report {
		return eval.Report{Cases: []eval.CaseReport{{
			ID:      "c",
			Results: []eval.ScoreResult{sr},
		}}}
	}
	cleanFail := eval.ScoreResult{Scorer: "s", Score: eval.Score{Passed: false, Value: 0, Reason: "failed"}}
	scorerErr := eval.ScoreResult{Scorer: "s", Score: eval.Score{Passed: false, Value: 0, Reason: "scorer error"}, Error: "boom SECRET"}
	otherErr := scorerErr
	otherErr.Error = "other failure"

	if d := eval.Compare(mk(cleanFail), mk(scorerErr)); d.Empty() {
		t.Fatal("clean failure -> scorer error was not reported")
	} else if strings.Contains(d.String(), "boom") || strings.Contains(d.String(), "SECRET") {
		t.Fatalf("diff string leaked scorer error text: %q", d.String())
	}
	if d := eval.Compare(mk(scorerErr), mk(cleanFail)); d.Empty() {
		t.Fatal("scorer error -> clean failure was not reported")
	}
	if d := eval.Compare(mk(scorerErr), mk(otherErr)); d.Empty() {
		t.Fatal("scorer error message change was not reported")
	}
	if d := eval.Compare(mk(cleanFail), mk(cleanFail)); !d.Empty() {
		t.Fatalf("identical failures produced diff: %+v", d)
	}

	before := eval.Run(
		context.Background(),
		[]eval.Case{{ID: "c"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, nil },
		[]eval.Scorer{eval.ScorerFunc(func(context.Context, eval.Trace) (eval.Score, error) {
			return eval.Score{Passed: false, Value: 0, Reason: "policy failed"}, nil
		})},
	)
	after := eval.Run(
		context.Background(),
		[]eval.Case{{ID: "c"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, nil },
		[]eval.Scorer{eval.ScorerFunc(func(context.Context, eval.Trace) (eval.Score, error) {
			return eval.Score{}, errors.New("scorer configuration broke")
		})},
	)
	d := eval.Compare(before, after)
	if d.Empty() {
		t.Fatal("Run clean failure -> Run scorer error was not reported")
	}
	if strings.Contains(d.String(), "configuration") {
		t.Fatalf("diff string leaked error text: %q", d.String())
	}
}

func TestDiffStringIsLogSafeForControlCharacters(t *testing.T) {
	before := eval.Report{Cases: []eval.CaseReport{{
		ID:      "c\nforged",
		Results: []eval.ScoreResult{{Scorer: "s\r", Score: eval.Score{Passed: true, Value: 1}}},
	}}}
	after := eval.Report{Cases: []eval.CaseReport{{
		ID:      "c\nforged",
		Results: []eval.ScoreResult{{Scorer: "s\r", Score: eval.Score{Passed: false, Value: 0}}},
	}}}
	got := eval.Compare(before, after).String()
	if strings.Count(got, "\n") != 0 {
		t.Fatalf("diff string has unescaped newline: %q", got)
	}
	if !strings.Contains(got, `\n`) || !strings.Contains(got, `\r`) {
		t.Fatalf("diff string did not quote control characters: %q", got)
	}

	normalBefore := eval.Report{Cases: []eval.CaseReport{{
		ID:      "case-1",
		Results: []eval.ScoreResult{{Scorer: "s", Score: eval.Score{Passed: true, Value: 1}}},
	}}}
	normalAfter := eval.Report{Cases: []eval.CaseReport{{
		ID:      "case-1",
		Results: []eval.ScoreResult{{Scorer: "s", Score: eval.Score{Passed: false, Value: 0}}},
	}}}
	const want = "case-1/s: passed=true value=1 -> passed=false value=0"
	if diff := eval.Compare(normalBefore, normalAfter); diff.String() != want {
		t.Fatalf("diff string = %q, want %q", diff.String(), want)
	}
}

func TestScorerEdgeCases(t *testing.T) {
	tr := eval.Trace{Events: []gobellim.Event{{
		Kind:    gobellim.EventTaskCompleted,
		RuleIDs: []string{"", "r1"},
	}}}
	if res := runOne(t, tr, eval.RequireRule("missing")); res.Passed || res.Error != "" {
		t.Fatalf("require missing rule = %+v", res)
	}
	if res := runOne(t, tr, eval.RequireRule("r1")); !res.Passed || res.Error != "" {
		t.Fatalf("require existing rule = %+v", res)
	}
	if res := runOne(t, tr, eval.ForbidRule("missing")); !res.Passed || res.Error != "" {
		t.Fatalf("forbid missing rule = %+v", res)
	}
	if res := runOne(t, tr, eval.ForbidRule("r1")); res.Passed || res.Error != "" {
		t.Fatalf("forbid existing rule = %+v", res)
	}

	// No tool events: an empty ToolSequence/ToolSet matches, and an empty
	// ToolSequence rejects a single call.
	if res := runOne(t, eval.Trace{}, eval.ToolSequence()); !res.Passed || res.Error != "" {
		t.Fatalf("empty sequence = %+v", res)
	}
	if res := runOne(t, eval.Trace{}, eval.ToolSet()); !res.Passed || res.Error != "" {
		t.Fatalf("empty set = %+v", res)
	}
	withTools := eval.Trace{Events: []gobellim.Event{
		{Kind: gobellim.EventToolCompleted, Tool: "a"},
		{Kind: gobellim.EventToolCompleted, Tool: "a"},
		{Kind: gobellim.EventToolCompleted, Tool: "b"},
	}}
	if res := runOne(t, withTools, eval.ToolSequence()); res.Passed {
		t.Fatalf("empty sequence matched tool events: %+v", res)
	}
	if res := runOne(t, withTools, eval.ToolSet("b", "a", "a")); !res.Passed || res.Error != "" {
		t.Fatalf("tool set dedupe = %+v", res)
	}
	if res := runOne(t, withTools, eval.ToolSequence("a", "a", "b")); !res.Passed || res.Error != "" {
		t.Fatalf("tool sequence exact = %+v", res)
	}

	// Counters fall back to completed events when no event carries counters.
	counted := eval.Trace{Events: []gobellim.Event{
		{Kind: gobellim.EventModelCompleted},
		{Kind: gobellim.EventModelCompleted},
		{Kind: gobellim.EventToolCompleted, Tool: "a"},
		{Kind: gobellim.EventToolCompleted, Tool: "b"},
	}}
	if res := runOne(t, counted, eval.MaxModelCalls(1)); res.Passed {
		t.Fatalf("fallback model calls exceeded limit but passed: %+v", res)
	}
	if res := runOne(t, counted, eval.MaxModelCalls(2)); !res.Passed || res.Error != "" {
		t.Fatalf("fallback model calls within limit = %+v", res)
	}
	if res := runOne(t, counted, eval.MaxToolCalls(1)); res.Passed {
		t.Fatalf("fallback tool calls exceeded limit but passed: %+v", res)
	}
	if res := runOne(t, counted, eval.MaxToolCalls(2)); !res.Passed || res.Error != "" {
		t.Fatalf("fallback tool calls within limit = %+v", res)
	}

	// The largest carried counter wins over the event count.
	carried := eval.Trace{Events: []gobellim.Event{
		{Kind: gobellim.EventModelCompleted},
		{Kind: gobellim.EventModelCompleted},
		{Kind: gobellim.EventTaskCompleted, ModelCalls: 5, ToolCalls: 4},
	}}
	if res := runOne(t, carried, eval.MaxModelCalls(4)); res.Passed {
		t.Fatalf("carried model calls exceeded limit but passed: %+v", res)
	}
	if res := runOne(t, carried, eval.MaxModelCalls(5)); !res.Passed || res.Error != "" {
		t.Fatalf("carried model calls within limit = %+v", res)
	}
	if res := runOne(t, carried, eval.MaxToolCalls(3)); res.Passed {
		t.Fatalf("carried tool calls exceeded limit but passed: %+v", res)
	}

	// NoError/HasError accept either Trace.Err or EventTaskFailed.
	for _, tr := range []eval.Trace{
		{Err: errors.New("boom")},
		{Events: []gobellim.Event{{Kind: gobellim.EventTaskFailed}}},
	} {
		if res := runOne(t, tr, eval.NoError()); res.Passed || res.Error != "" {
			t.Fatalf("NoError on failed trace = %+v", res)
		}
		if res := runOne(t, tr, eval.HasError()); !res.Passed || res.Error != "" {
			t.Fatalf("HasError on failed trace = %+v", res)
		}
	}
	if res := runOne(t, eval.Trace{}, eval.NoError()); !res.Passed || res.Error != "" {
		t.Fatalf("NoError on clean trace = %+v", res)
	}
	if res := runOne(t, eval.Trace{}, eval.HasError()); res.Passed || res.Error != "" {
		t.Fatalf("HasError on clean trace = %+v", res)
	}

	// ValidJSON rejects empty output and accepts any valid JSON value.
	if res := runOne(t, eval.Trace{}, eval.ValidJSON()); res.Passed || res.Error != "" {
		t.Fatalf("ValidJSON empty = %+v", res)
	}
	for _, out := range []string{"null", "0", `{"a":1}`, " [1] \n"} {
		if res := runOne(t, eval.Trace{Output: out}, eval.ValidJSON()); !res.Passed || res.Error != "" {
			t.Fatalf("ValidJSON(%q) = %+v", out, res)
		}
	}
	if res := runOne(t, eval.Trace{Output: "{not json"}, eval.ValidJSON()); res.Passed || res.Error != "" {
		t.Fatalf("ValidJSON invalid = %+v", res)
	}

	// Gate event scorers only accept the three Gate kinds and are true
	// regardless of how many matching events exist.
	gate := eval.Trace{Events: []gobellim.Event{
		{Kind: gobellim.EventGateAllowed},
		{Kind: gobellim.EventGateAllowed},
	}}
	if res := runOne(t, gate, eval.RequireGateEvent(gobellim.EventGateAllowed)); !res.Passed || res.Error != "" {
		t.Fatalf("require multiple allowed = %+v", res)
	}
	if res := runOne(t, gate, eval.ForbidGateEvent(gobellim.EventGateAllowed)); res.Passed || res.Error != "" {
		t.Fatalf("forbid present allowed = %+v", res)
	}
	for _, kind := range []gobellim.EventKind{gobellim.EventTaskStarted, gobellim.EventTaskFailed, ""} {
		if res := runOne(t, eval.Trace{}, eval.RequireGateEvent(kind)); res.Passed || res.Error == "" {
			t.Fatalf("RequireGateEvent(%q) = %+v, want scorer error", kind, res)
		}
		if res := runOne(t, eval.Trace{}, eval.ForbidGateEvent(kind)); res.Passed || res.Error == "" {
			t.Fatalf("ForbidGateEvent(%q) = %+v, want scorer error", kind, res)
		}
	}
}

func TestRunNilAndEmptyInputs(t *testing.T) {
	rep := eval.Run(context.Background(), nil, nil, nil)
	if len(rep.Cases) != 0 || rep.Total != 0 || rep.Passed != 0 || rep.Failed != 0 || rep.PassRate != 0 {
		t.Fatalf("empty run = %+v", rep)
	}
	if !eval.Compare(rep, eval.Report{}).Empty() {
		t.Fatalf("empty run differs from zero report: %+v", eval.Compare(rep, eval.Report{}))
	}

	rep = eval.Run(
		context.Background(),
		[]eval.Case{{ID: ""}},
		nil,
		[]eval.Scorer{eval.NoError(), eval.HasError()},
	)
	if len(rep.Cases) != 1 || rep.Cases[0].ID != "" {
		t.Fatalf("nil target case = %+v", rep)
	}
	res := rep.Cases[0].Results
	if res[0].Passed || res[0].Error != "" {
		t.Fatalf("NoError with nil target = %+v", res[0])
	}
	if !res[1].Passed || res[1].Error != "" {
		t.Fatalf("HasError with nil target = %+v", res[1])
	}

	targetErr := errors.New("target failed")
	rep = eval.Run(
		context.Background(),
		[]eval.Case{{ID: "c"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, targetErr },
		[]eval.Scorer{eval.HasError()},
	)
	if !rep.Cases[0].Passed || !rep.Cases[0].Results[0].Passed {
		t.Fatalf("target error not visible as failed run: %+v", rep)
	}
}

func TestRunPropagatesContextAndCancellation(t *testing.T) {
	type ctxKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "marker"))
	cancel()

	var targetSawContext, scorerSawContext bool
	rep := eval.Run(
		ctx,
		[]eval.Case{{ID: "c"}},
		func(got context.Context, _ eval.Case) (eval.Trace, error) {
			targetSawContext = errors.Is(got.Err(), context.Canceled) && got.Value(ctxKey{}) == "marker"
			return eval.Trace{}, got.Err()
		},
		[]eval.Scorer{eval.ScorerFunc(func(got context.Context, tr eval.Trace) (eval.Score, error) {
			scorerSawContext = errors.Is(got.Err(), context.Canceled) &&
				got.Value(ctxKey{}) == "marker" &&
				errors.Is(tr.Err, context.Canceled)
			return eval.Score{Passed: tr.Err == nil}, nil
		})},
	)
	if !targetSawContext {
		t.Fatal("target did not receive the caller context")
	}
	if !scorerSawContext {
		t.Fatal("scorer did not receive the caller context and target error")
	}
	if rep.Cases[0].Results[0].Passed || rep.Passed != 0 || rep.Failed != 1 {
		t.Fatalf("canceled run = %+v", rep)
	}
}

func TestTargetAndScorerPanicsPropagate(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s panic was swallowed", name)
			}
		}()
		fn()
	}
	mustPanic("target", func() {
		eval.Run(
			context.Background(),
			[]eval.Case{{ID: "c"}},
			func(context.Context, eval.Case) (eval.Trace, error) { panic("target boom") },
			nil,
		)
	})
	mustPanic("scorer", func() {
		eval.Run(
			context.Background(),
			[]eval.Case{{ID: "c"}},
			func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, nil },
			[]eval.Scorer{eval.ScorerFunc(func(context.Context, eval.Trace) (eval.Score, error) {
				panic("scorer boom")
			})},
		)
	})
}
