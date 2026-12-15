// Package eval provides a small development and CI evaluation harness for
// gobellim scenarios.
//
// It is not an enforcement mechanism. Scorers inspect audit events after a run
// and their results never flow into the Gate, an Engine, or a Task. A Trace is
// kept in memory for scoring only and is never placed in a Report, so a Report
// does not carry prompt text, tool arguments, free-form model text or run error
// text. Case IDs, scorer labels, Score.Reason and ScoreResult.Error are supplied
// by the caller (a dataset, a Scorer.Name or a scorer's error) and are copied
// into a Report verbatim; keep them free of secrets.
package eval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// Trace is the observable result of one scenario run.
//
// Events are audit events emitted by gobellim; they carry metadata and
// digests, not prompts or raw tool arguments. Output is the optional final
// answer text or JSON. Err is the run error, if any. Trace is an in-memory
// development artifact: unlike an audit Event, Output may contain model text
// and Err may contain an application error message. Never pass a Trace to the
// Gate or ship it to a production audit sink.
type Trace struct {
	Events []gobellim.Event
	Output string
	Err    error
}

// Case is one dataset item. ID labels the case in a Report and should be unique
// within a run. Data is opaque to eval and is only passed back to Target; it is
// never stored in a Report.
type Case struct {
	ID   string
	Data any
}

// Target runs one scenario for a Case and returns its observable Trace.
type Target func(ctx context.Context, c Case) (Trace, error)

// Score is a deterministic scorer result.
//
// Value must be finite; Run records a non-finite Value as a scorer error.
// Reason must be a short fixed string, optionally naming a tool or a rule ID.
// It must never contain prompts, raw tool arguments, secrets or model text.
type Score struct {
	Passed bool
	Value  float64
	Reason string
}

// Scorer grades one Trace. It is a development/CI tool; gobellim never consults
// a Scorer while enforcing policy.
type Scorer interface {
	Score(ctx context.Context, t Trace) (Score, error)
}

// NamedScorer is an optional Scorer extension. Run uses Name as the stable
// label of the scorer in Report and Compare.
type NamedScorer interface {
	Scorer
	Name() string
}

// ScorerFunc adapts a function to a Scorer.
type ScorerFunc func(ctx context.Context, t Trace) (Score, error)

// Score calls f. A nil function returns an error instead of a passing score.
func (f ScorerFunc) Score(ctx context.Context, t Trace) (Score, error) {
	if f == nil {
		return Score{}, errors.New("eval: nil scorer function")
	}
	return f(ctx, t)
}

// ScoreResult is one scorer's outcome for one case. Error is non-empty when
// the scorer failed; a failed scorer is never reported as passed.
type ScoreResult struct {
	Scorer string
	Score
	Error string
}

// CaseReport is one case outcome with scorer results in the order the scorers
// were supplied to Run.
type CaseReport struct {
	ID      string
	Results []ScoreResult
	Passed  bool
}

// Report is the deterministic outcome of Run. It deliberately excludes traces,
// model output and run error text.
type Report struct {
	Cases    []CaseReport
	Total    int
	Passed   int
	Failed   int
	PassRate float64
}

// Run executes target for every case in the supplied order and grades every
// Trace with every scorer in the supplied order. A target error is stored on
// the Trace for that case. A scorer error, a nil scorer or a non-finite
// Score.Value is recorded in ScoreResult.Error with Passed=false and Value=0.
// ctx is passed through to every target and scorer call. Panics in a target or
// a scorer propagate to the caller; Run does not recover them.
func Run(ctx context.Context, cases []Case, target Target, scorers []Scorer) Report {
	names := scorerNames(scorers)
	report := Report{Cases: make([]CaseReport, 0, len(cases))}
	for _, c := range cases {
		var trace Trace
		if target == nil {
			trace.Err = errors.New("eval: nil target")
		} else {
			t, err := target(ctx, c)
			trace = t
			if err != nil {
				trace.Err = err
			}
		}

		cr := CaseReport{
			ID:      c.ID,
			Results: make([]ScoreResult, 0, len(scorers)),
			Passed:  true,
		}
		for i, s := range scorers {
			res := ScoreResult{Scorer: names[i]}
			if s == nil {
				res.Score = Score{Passed: false, Value: 0, Reason: "scorer error"}
				res.Error = "eval: nil scorer"
			} else {
				score, err := s.Score(ctx, trace)
				if err != nil {
					res.Score = Score{Passed: false, Value: 0, Reason: "scorer error"}
					res.Error = err.Error()
				} else if math.IsNaN(score.Value) || math.IsInf(score.Value, 0) {
					res.Score = Score{Passed: false, Value: 0, Reason: "scorer error"}
					res.Error = "eval: non-finite score value"
				} else {
					res.Score = score
				}
			}
			if !res.Passed || res.Error != "" {
				cr.Passed = false
			}
			cr.Results = append(cr.Results, res)
			report.Total++
			if res.Passed && res.Error == "" {
				report.Passed++
			}
		}
		report.Cases = append(report.Cases, cr)
	}
	report.Failed = report.Total - report.Passed
	if report.Total > 0 {
		report.PassRate = float64(report.Passed) / float64(report.Total)
	}
	return report
}

func scorerNames(scorers []Scorer) []string {
	names := make([]string, len(scorers))
	used := make(map[string]bool, len(scorers))
	for i, s := range scorers {
		base := "nil-scorer"
		if s != nil {
			if n, ok := s.(NamedScorer); ok && n.Name() != "" {
				base = n.Name()
			} else {
				base = fmt.Sprintf("%T", s)
			}
		}
		name := base
		for suffix := 1; used[name]; suffix++ {
			name = fmt.Sprintf("%s#%d", base, suffix)
		}
		used[name] = true
		names[i] = name
	}
	return names
}

// Diff is the stable difference between two Reports. Changes are sorted by
// case ID and scorer name.
type Diff struct {
	Changes []Change
}

// Empty reports whether the two runs produced the same passed/value outcomes
// for every case and scorer.
func (d Diff) Empty() bool { return len(d.Changes) == 0 }

// Change is one case+scorer outcome that differs between two reports, or that
// exists in only one of them. A nil Before or After means the case+scorer is
// absent from that report.
type Change struct {
	Case   string
	Scorer string
	Before *ScoreResult
	After  *ScoreResult
}

// Compare reports changes in Passed, Value or Error for each case+scorer between
// two runs. Added or removed case+scorer results are changes too. Duplicate
// case IDs or scorer labels are paired in report order instead of overwriting
// each other. Reasons are not compared, and the result contains no Trace or
// model text.
func Compare(before, after Report) Diff {
	bm := indexReport(before)
	am := indexReport(after)
	merged := make(map[resultKey]struct{}, len(bm)+len(am))
	for k := range bm {
		merged[k] = struct{}{}
	}
	for k := range am {
		merged[k] = struct{}{}
	}
	keys := make([]resultKey, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].caseID != keys[j].caseID {
			return keys[i].caseID < keys[j].caseID
		}
		return keys[i].scorer < keys[j].scorer
	})

	var changes []Change
	for _, k := range keys {
		bs := bm[k]
		as := am[k]
		n := len(bs)
		if len(as) > n {
			n = len(as)
		}
		for i := 0; i < n; i++ {
			ch := Change{Case: k.caseID, Scorer: k.scorer}
			if i < len(bs) {
				bb := bs[i]
				ch.Before = &bb
			}
			if i < len(as) {
				aa := as[i]
				ch.After = &aa
			}
			if ch.Before != nil && ch.After != nil && sameOutcome(*ch.Before, *ch.After) {
				continue
			}
			changes = append(changes, ch)
		}
	}
	return Diff{Changes: changes}
}

func sameOutcome(a, b ScoreResult) bool {
	if a.Passed != b.Passed || a.Error != b.Error {
		return false
	}
	return a.Value == b.Value || (math.IsNaN(a.Value) && math.IsNaN(b.Value))
}

// String renders the diff in a deterministic, log-safe form. It includes only
// case IDs, scorer labels and passed/value numbers, never score reasons or
// error text. Labels containing control characters are quoted so one change
// always stays on one line.
func (d Diff) String() string {
	if len(d.Changes) == 0 {
		return "no changes"
	}
	var b strings.Builder
	for i, c := range d.Changes {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(formatLabel(c.Case))
		b.WriteByte('/')
		b.WriteString(formatLabel(c.Scorer))
		b.WriteString(": ")
		b.WriteString(formatSide(c.Before))
		b.WriteString(" -> ")
		b.WriteString(formatSide(c.After))
	}
	return b.String()
}

func formatLabel(s string) string {
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return strconv.Quote(s)
		}
	}
	return s
}

func formatSide(s *ScoreResult) string {
	if s == nil {
		return "absent"
	}
	return fmt.Sprintf("passed=%t value=%g", s.Passed, s.Value)
}

type resultKey struct {
	caseID string
	scorer string
}

func indexReport(r Report) map[resultKey][]ScoreResult {
	out := make(map[resultKey][]ScoreResult)
	for _, c := range r.Cases {
		for _, sr := range c.Results {
			k := resultKey{caseID: c.ID, scorer: sr.Scorer}
			out[k] = append(out[k], sr)
		}
	}
	return out
}
