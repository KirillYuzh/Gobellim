package knowledge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

type loopTestPlannerFunc func(context.Context, string, []Hit) (string, bool, error)

func (f loopTestPlannerFunc) NextQuery(ctx context.Context, query string, hits []Hit) (string, bool, error) {
	return f(ctx, query, hits)
}

type loopTestGraderFunc func(context.Context, string, []Hit) ([]string, error)

func (f loopTestGraderFunc) Grade(ctx context.Context, query string, hits []Hit) ([]string, error) {
	return f(ctx, query, hits)
}

func loopTestStopPlanner() FollowupPlanner {
	return loopTestPlannerFunc(func(context.Context, string, []Hit) (string, bool, error) {
		return "", false, nil
	})
}

func loopTestRewriteTo(target string) QueryRewriter {
	return rewriterFunc(func(context.Context, string) (string, error) {
		return target, nil
	})
}

func TestIterativeMultiHopFuseDedupWorstSensitivityAndPlannerInput(t *testing.T) {
	type plannerCall struct {
		query string
		hits  []Hit
	}
	var calls []plannerCall
	plan := []struct {
		next string
		more bool
	}{
		{next: "followup-1", more: true},
		{next: "followup-2", more: true},
		{more: false},
	}
	planIdx := 0
	planner := loopTestPlannerFunc(func(_ context.Context, query string, hits []Hit) (string, bool, error) {
		calls = append(calls, plannerCall{query: query, hits: append([]Hit(nil), hits...)})
		if planIdx >= len(plan) {
			t.Fatalf("unexpected planner call %d", planIdx)
		}
		step := plan[planIdx]
		planIdx++
		return step.next, step.more, nil
	})
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		switch q.Text {
		case "original":
			return []Hit{
				hit("a", Public, "A-first"),
				hit("b", Public, "B-first"),
				hit("s", Secret, "secret"),
			}, nil
		case "followup-1":
			return []Hit{
				hit("b", Internal, "B-second"),
				hit("c", Public, "C"),
			}, nil
		case "followup-2":
			return []Hit{
				hit("a", Patterns, "A-second"),
				hit("d", Public, "D"),
				hit("s2", Secret, "secret-2"),
			}, nil
		default:
			return nil, errors.New("unexpected query")
		}
	})
	r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 {
		t.Fatalf("planner calls = %d, want 3", len(calls))
	}
	for i, call := range calls {
		if call.query != "original" {
			t.Fatalf("planner call %d query = %q, want original", i, call.query)
		}
	}
	wantIDs := [][]string{
		{"a", "b"},
		{"a", "b", "c"},
		{"a", "b", "c", "d"},
	}
	for i, want := range wantIDs {
		if ids := hitIDs(calls[i].hits); !slices.Equal(ids, want) {
			t.Fatalf("planner call %d hits = %v, want %v", i, ids, want)
		}
	}
	if b := findHit(calls[1].hits, "b"); b.Sensitivity != Internal || b.Text != "B-first" {
		t.Fatalf("accumulated b = %+v, want Internal B-first", b)
	}
	if a := findHit(calls[2].hits, "a"); a.Sensitivity != Patterns || a.Text != "A-first" {
		t.Fatalf("accumulated a = %+v, want Patterns A-first", a)
	}

	if ids := hitIDs(got); !slices.Equal(ids, []string{"a", "b", "c", "d"}) {
		t.Fatalf("fused order = %v, want [a b c d]", ids)
	}
	k := 60.0
	wantScores := map[string]float64{
		"a": 1/(k+1) + 1/(k+1),
		"b": 1/(k+2) + 1/(k+1),
		"c": 1 / (k + 2),
		"d": 1 / (k + 2),
	}
	for id, want := range wantScores {
		if gotScore := findHit(got, id).Score; math.Abs(gotScore-want) > 1e-12 {
			t.Fatalf("%s score = %v, want %v", id, gotScore, want)
		}
	}
	if a := findHit(got, "a"); a.Sensitivity != Patterns || a.Text != "A-first" {
		t.Fatalf("fused a = %+v, want Patterns A-first", a)
	}
	if b := findHit(got, "b"); b.Sensitivity != Internal || b.Text != "B-first" {
		t.Fatalf("fused b = %+v, want Internal B-first", b)
	}
	for _, id := range []string{"s", "s2"} {
		if findHit(got, id).ChunkID != "" {
			t.Fatalf("secret hit %q leaked into result", id)
		}
	}
}

func TestIterativeStopsWhenMoreFalse(t *testing.T) {
	retrieverCalls := 0
	retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		retrieverCalls++
		return []Hit{hit("a", Public, "A"), hit("b", Internal, "B")}, nil
	})
	plannerCalls := 0
	var plannerHits []Hit
	planner := loopTestPlannerFunc(func(_ context.Context, query string, hits []Hit) (string, bool, error) {
		plannerCalls++
		if query != "original" {
			t.Fatalf("planner query = %q, want original", query)
		}
		plannerHits = append([]Hit(nil), hits...)
		return "", false, nil
	})
	r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if retrieverCalls != 1 || plannerCalls != 1 {
		t.Fatalf("calls = retriever %d planner %d, want 1 and 1", retrieverCalls, plannerCalls)
	}
	if ids := hitIDs(plannerHits); !slices.Equal(ids, []string{"a", "b"}) {
		t.Fatalf("planner hits = %v, want [a b]", ids)
	}
	if ids := hitIDs(got); !slices.Equal(ids, []string{"a", "b"}) {
		t.Fatalf("result = %v, want [a b]", ids)
	}
}

func TestIterativeFollowupQueryValidation(t *testing.T) {
	cases := []struct {
		name               string
		maxQueryBytes      int
		planned            func(call int) string
		want               error
		wantRetrieverCalls int
	}{
		{
			name:               "empty",
			planned:            func(int) string { return "   " },
			want:               ErrInvalidQuery,
			wantRetrieverCalls: 1,
		},
		{
			name:               "oversized",
			maxQueryBytes:      8,
			planned:            func(int) string { return strings.Repeat("x", 9) },
			want:               ErrBudget,
			wantRetrieverCalls: 1,
		},
		{
			name:               "repeated original",
			planned:            func(int) string { return "original" },
			want:               ErrInvalidQuery,
			wantRetrieverCalls: 1,
		},
		{
			name: "repeated followup",
			planned: func(call int) string {
				if call == 0 {
					return "next"
				}
				return "next"
			},
			want:               ErrInvalidQuery,
			wantRetrieverCalls: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			retrieverCalls := 0
			retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				retrieverCalls++
				return []Hit{hit("a", Public, "A")}, nil
			})
			plannerCalls := 0
			planner := loopTestPlannerFunc(func(context.Context, string, []Hit) (string, bool, error) {
				next := tc.planned(plannerCalls)
				plannerCalls++
				return next, true, nil
			})
			r, err := Iterative(IterativeConfig{
				Retriever: retriever, Planner: planner, MaxQueryBytes: tc.maxQueryBytes,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if retrieverCalls != tc.wantRetrieverCalls {
				t.Fatalf("retriever calls = %d, want %d", retrieverCalls, tc.wantRetrieverCalls)
			}
		})
	}
}

func TestIterativeMaxHopsLimit(t *testing.T) {
	t.Run("followup cap", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			id := fmt.Sprintf("h%d", retrieverCalls)
			retrieverCalls++
			return []Hit{hit(id, Public, "text")}, nil
		})
		plannerCalls := 0
		planner := loopTestPlannerFunc(func(context.Context, string, []Hit) (string, bool, error) {
			next := fmt.Sprintf("q%d", plannerCalls)
			plannerCalls++
			return next, true, nil
		})
		r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner, MaxHops: 2})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if retrieverCalls != 3 {
			t.Fatalf("retriever calls = %d, want 3 (initial + 2 hops)", retrieverCalls)
		}
		if plannerCalls != 2 {
			t.Fatalf("planner calls = %d, want 2", plannerCalls)
		}
		if len(got) != 3 {
			t.Fatalf("result len = %d, want 3", len(got))
		}
	})
	t.Run("initial only when planner stops", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			retrieverCalls++
			return []Hit{hit("a", Public, "A")}, nil
		})
		plannerCalls := 0
		planner := loopTestPlannerFunc(func(context.Context, string, []Hit) (string, bool, error) {
			plannerCalls++
			return "", false, nil
		})
		r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner, MaxHops: 1})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if retrieverCalls != 1 || plannerCalls != 1 {
			t.Fatalf("calls = retriever %d planner %d, want 1 and 1", retrieverCalls, plannerCalls)
		}
		if ids := hitIDs(got); !slices.Equal(ids, []string{"a"}) {
			t.Fatalf("result = %v, want [a]", ids)
		}
	})
}

func TestIterativeConfigAndQueryValidation(t *testing.T) {
	baseRetriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{hit("a", Public, "A")}, nil
	})
	basePlanner := loopTestStopPlanner()
	configCases := []struct {
		name string
		cfg  IterativeConfig
		want error
	}{
		{
			name: "missing retriever",
			cfg:  IterativeConfig{Planner: basePlanner},
			want: ErrInvalidConfig,
		},
		{
			name: "missing planner",
			cfg:  IterativeConfig{Retriever: baseRetriever},
			want: ErrInvalidConfig,
		},
		{
			name: "negative max hops",
			cfg:  IterativeConfig{Retriever: baseRetriever, Planner: basePlanner, MaxHops: -1},
			want: ErrInvalidConfig,
		},
		{
			name: "negative rrf k",
			cfg:  IterativeConfig{Retriever: baseRetriever, Planner: basePlanner, RRFK: -1},
			want: ErrInvalidConfig,
		},
		{
			name: "negative max query bytes",
			cfg:  IterativeConfig{Retriever: baseRetriever, Planner: basePlanner, MaxQueryBytes: -1},
			want: ErrInvalidConfig,
		},
	}
	for _, tc := range configCases {
		t.Run("config/"+tc.name, func(t *testing.T) {
			if _, err := Iterative(tc.cfg); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	queryCases := []struct {
		name          string
		ctx           context.Context
		maxQueryBytes int
		text          string
		want          error
	}{
		{
			name: "nil context",
			ctx:  nil,
			text: "original",
			want: ErrInvalidQuery,
		},
		{
			name: "empty query",
			ctx:  context.Background(),
			text: "  ",
			want: ErrInvalidQuery,
		},
		{
			name:          "oversized query",
			ctx:           context.Background(),
			maxQueryBytes: 4,
			text:          "12345",
			want:          ErrBudget,
		},
	}
	for _, tc := range queryCases {
		t.Run("query/"+tc.name, func(t *testing.T) {
			retrieverCalls := 0
			retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				retrieverCalls++
				return []Hit{hit("a", Public, "A")}, nil
			})
			r, err := Iterative(IterativeConfig{
				Retriever: retriever, Planner: loopTestStopPlanner(), MaxQueryBytes: tc.maxQueryBytes,
			})
			if err != nil {
				t.Fatal(err)
			}
			q := recipeQuery()
			q.Text = tc.text
			if _, err := r.Retrieve(tc.ctx, q); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if retrieverCalls != 0 {
				t.Fatalf("retriever calls = %d, want 0", retrieverCalls)
			}
		})
	}
}

func TestIterativeErrorsWrappedAndSecretValidated(t *testing.T) {
	sentinel := errors.New("boom")
	t.Run("initial retriever error", func(t *testing.T) {
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return nil, sentinel
		})
		r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: loopTestStopPlanner()})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Retrieve(context.Background(), recipeQuery())
		if !errors.Is(err, sentinel) || err.Error() == sentinel.Error() {
			t.Fatalf("err = %v, want wrapped sentinel", err)
		}
	})
	t.Run("planner error", func(t *testing.T) {
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return []Hit{hit("a", Public, "A")}, nil
		})
		planner := loopTestPlannerFunc(func(context.Context, string, []Hit) (string, bool, error) {
			return "", false, sentinel
		})
		r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Retrieve(context.Background(), recipeQuery())
		if !errors.Is(err, sentinel) || err.Error() == sentinel.Error() {
			t.Fatalf("err = %v, want wrapped sentinel", err)
		}
	})
	t.Run("followup retriever error", func(t *testing.T) {
		retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
			if q.Text == "original" {
				return []Hit{hit("a", Public, "A")}, nil
			}
			return nil, sentinel
		})
		planner := loopTestPlannerFunc(func(context.Context, string, []Hit) (string, bool, error) {
			return "next", true, nil
		})
		r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Retrieve(context.Background(), recipeQuery())
		if !errors.Is(err, sentinel) || err.Error() == sentinel.Error() {
			t.Fatalf("err = %v, want wrapped sentinel", err)
		}
	})

	badHits := []struct {
		name     string
		followup bool
		bad      Hit
		want     error
	}{
		{
			name: "initial invalid secret sensitivity",
			bad:  Hit{ChunkID: "s", TenantID: "t1", Sensitivity: Secret + 1},
			want: ErrUnclassified,
		},
		{
			name: "initial secret tenant mismatch",
			bad:  Hit{ChunkID: "s", TenantID: "t2", Sensitivity: Secret},
			want: ErrTenantMismatch,
		},
		{
			name:     "followup secret tenant mismatch",
			followup: true,
			bad:      Hit{ChunkID: "s", TenantID: "t2", Sensitivity: Secret},
			want:     ErrTenantMismatch,
		},
	}
	for _, tc := range badHits {
		t.Run(tc.name, func(t *testing.T) {
			retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
				if tc.followup && q.Text != "original" {
					return []Hit{tc.bad}, nil
				}
				if !tc.followup {
					return []Hit{tc.bad}, nil
				}
				return []Hit{hit("a", Public, "A")}, nil
			})
			planner := loopTestPlannerFunc(func(context.Context, string, []Hit) (string, bool, error) {
				if tc.followup {
					return "next", true, nil
				}
				return "", false, nil
			})
			r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestIterativeSecretExcludedFromPlannerAndResult(t *testing.T) {
	var plannerHitIDs [][]string
	planner := loopTestPlannerFunc(func(_ context.Context, _ string, hits []Hit) (string, bool, error) {
		plannerHitIDs = append(plannerHitIDs, hitIDs(hits))
		if len(plannerHitIDs) == 1 {
			return "next", true, nil
		}
		return "", false, nil
	})
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		if q.Text == "original" {
			return []Hit{hit("s1", Secret, "secret-1")}, nil
		}
		return []Hit{hit("s2", Secret, "secret-2")}, nil
	})
	r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("result = %v, want empty", hitIDs(got))
	}
	if len(plannerHitIDs) != 2 {
		t.Fatalf("planner calls = %d, want 2", len(plannerHitIDs))
	}
	for i, ids := range plannerHitIDs {
		if len(ids) != 0 {
			t.Fatalf("planner call %d saw secret hits %v", i, ids)
		}
	}
}

func TestIterativeDefaults(t *testing.T) {
	t.Run("max hops default 3", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			id := fmt.Sprintf("h%d", retrieverCalls)
			retrieverCalls++
			return []Hit{hit(id, Public, "text")}, nil
		})
		plannerCalls := 0
		planner := loopTestPlannerFunc(func(context.Context, string, []Hit) (string, bool, error) {
			next := fmt.Sprintf("q%d", plannerCalls)
			plannerCalls++
			return next, true, nil
		})
		r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: planner})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if plannerCalls != 3 {
			t.Fatalf("planner calls = %d, want 3", plannerCalls)
		}
		if retrieverCalls != 4 {
			t.Fatalf("retriever calls = %d, want 4", retrieverCalls)
		}
		if len(got) != 4 {
			t.Fatalf("result len = %d, want 4", len(got))
		}
	})
	t.Run("rrf k default 60", func(t *testing.T) {
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return []Hit{hit("a", Public, "A"), hit("b", Public, "B")}, nil
		})
		r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: loopTestStopPlanner()})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(findHit(got, "a").Score-1/61.0) > 1e-12 {
			t.Fatalf("a score = %v, want 1/61", findHit(got, "a").Score)
		}
	})
	t.Run("max query bytes default", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			retrieverCalls++
			return []Hit{hit("a", Public, "A")}, nil
		})
		r, err := Iterative(IterativeConfig{Retriever: retriever, Planner: loopTestStopPlanner()})
		if err != nil {
			t.Fatal(err)
		}
		q := recipeQuery()
		q.Text = strings.Repeat("x", defaultMaxQueryBytes)
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatalf("at limit err = %v, want nil", err)
		}
		q.Text = strings.Repeat("x", defaultMaxQueryBytes+1)
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, ErrBudget) {
			t.Fatalf("over limit err = %v, want ErrBudget", err)
		}
		if retrieverCalls != 1 {
			t.Fatalf("retriever calls = %d, want 1", retrieverCalls)
		}
	})
}

func TestCorrectiveAcceptsGraderOrderPreservesFieldsAndHidesSecret(t *testing.T) {
	var gradeQueries []string
	var gradedIDs [][]string
	grader := loopTestGraderFunc(func(_ context.Context, query string, hits []Hit) ([]string, error) {
		gradeQueries = append(gradeQueries, query)
		gradedIDs = append(gradedIDs, hitIDs(hits))
		return []string{"c", "a"}, nil
	})
	retrieverCalls := 0
	retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		retrieverCalls++
		a := hit("a", Public, "A")
		a.Score = 0.5
		a.Metadata = map[string]string{"k": "v"}
		c := hit("c", Internal, "C")
		c.Score = 0.9
		c.Metadata = map[string]string{"m": "c"}
		return []Hit{a, c, hit("s", Secret, "secret")}, nil
	})
	rewriterCalls := 0
	rewriter := rewriterFunc(func(context.Context, string) (string, error) {
		rewriterCalls++
		return "should-not-run", nil
	})
	r, err := Corrective(CorrectiveConfig{Retriever: retriever, Grader: grader, Rewriter: rewriter})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if retrieverCalls != 1 || rewriterCalls != 0 {
		t.Fatalf("calls = retriever %d rewriter %d, want 1 and 0", retrieverCalls, rewriterCalls)
	}
	if len(gradeQueries) != 1 || gradeQueries[0] != "original" {
		t.Fatalf("grade queries = %v, want [original]", gradeQueries)
	}
	if len(gradedIDs) != 1 || !slices.Equal(gradedIDs[0], []string{"a", "c"}) {
		t.Fatalf("grader hits = %v, want [[a c]]", gradedIDs)
	}
	if ids := hitIDs(got); !slices.Equal(ids, []string{"c", "a"}) {
		t.Fatalf("result order = %v, want [c a]", ids)
	}
	ga := findHit(got, "a")
	if ga.Text != "A" || ga.Score != 0.5 || ga.Metadata["k"] != "v" ||
		ga.DocumentID != "doc-a" || ga.Version != "v1" || ga.Sensitivity != Public {
		t.Fatalf("hit a fields changed: %+v", ga)
	}
	gc := findHit(got, "c")
	if gc.Text != "C" || gc.Score != 0.9 || gc.Metadata["m"] != "c" ||
		gc.DocumentID != "doc-c" || gc.Version != "v1" || gc.Sensitivity != Internal {
		t.Fatalf("hit c fields changed: %+v", gc)
	}
}

func TestCorrectiveGraderOutputValidation(t *testing.T) {
	cases := []struct {
		name string
		ids  []string
		want error
	}{
		{name: "unknown id", ids: []string{"missing"}, want: ErrInvalidQuery},
		{name: "unknown after valid", ids: []string{"a", "missing"}, want: ErrInvalidQuery},
		{name: "duplicate id", ids: []string{"a", "a"}, want: ErrInvalidQuery},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			})
			grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
				return tc.ids, nil
			})
			rewriterCalls := 0
			rewriter := rewriterFunc(func(context.Context, string) (string, error) {
				rewriterCalls++
				return "rewritten", nil
			})
			r, err := Corrective(CorrectiveConfig{Retriever: retriever, Grader: grader, Rewriter: rewriter})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if rewriterCalls != 0 {
				t.Fatalf("rewriter calls = %d, want 0", rewriterCalls)
			}
		})
	}
}

func TestCorrectiveRetriesRewriteAndSucceeds(t *testing.T) {
	var gotQueries []Query
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		gotQueries = append(gotQueries, q)
		switch q.Text {
		case "original":
			return []Hit{hit("a", Public, "A-old")}, nil
		case "rewritten":
			return []Hit{hit("b", Public, "B-new"), hit("c", Internal, "C-new")}, nil
		default:
			return nil, errors.New("unexpected query")
		}
	})
	var gradeQueries []string
	var gradedIDs [][]string
	gradeCall := 0
	grader := loopTestGraderFunc(func(_ context.Context, query string, hits []Hit) ([]string, error) {
		gradeQueries = append(gradeQueries, query)
		gradedIDs = append(gradedIDs, hitIDs(hits))
		gradeCall++
		if gradeCall == 1 {
			return []string{}, nil
		}
		return []string{"b"}, nil
	})
	rewriterCalls := 0
	rewriter := rewriterFunc(func(_ context.Context, query string) (string, error) {
		rewriterCalls++
		if query != "original" {
			t.Fatalf("rewriter query = %q, want original", query)
		}
		return "rewritten", nil
	})
	r, err := Corrective(CorrectiveConfig{
		Retriever: retriever, Grader: grader, Rewriter: rewriter, MaxRetries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if len(gotQueries) != 2 {
		t.Fatalf("retriever calls = %d, want 2", len(gotQueries))
	}
	if gotQueries[0].Text != "original" || gotQueries[1].Text != "rewritten" {
		t.Fatalf("retriever texts = %q, %q", gotQueries[0].Text, gotQueries[1].Text)
	}
	for _, q := range gotQueries {
		want := recipeQuery()
		want.Text = q.Text
		if !queriesEqual(q, want) {
			t.Fatalf("retriever query changed = %+v", q)
		}
	}
	if !slices.Equal(gradeQueries, []string{"original", "original"}) {
		t.Fatalf("grade queries = %v, want [original original]", gradeQueries)
	}
	if len(gradedIDs) != 2 ||
		!slices.Equal(gradedIDs[0], []string{"a"}) ||
		!slices.Equal(gradedIDs[1], []string{"b", "c"}) {
		t.Fatalf("grader hits = %v, want [[a] [b c]]", gradedIDs)
	}
	if rewriterCalls != 1 {
		t.Fatalf("rewriter calls = %d, want 1", rewriterCalls)
	}
	if ids := hitIDs(got); !slices.Equal(ids, []string{"b"}) {
		t.Fatalf("result = %v, want [b]", ids)
	}
	if b := findHit(got, "b"); b.Text != "B-new" || b.Sensitivity != Public {
		t.Fatalf("result b = %+v, want Public B-new", b)
	}
}

func TestCorrectiveMinRelevantTwo(t *testing.T) {
	retrieverCalls := 0
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		retrieverCalls++
		if q.Text == "original" {
			return []Hit{hit("a", Public, "A"), hit("b", Public, "B"), hit("c", Public, "C")}, nil
		}
		return []Hit{hit("d", Public, "D"), hit("e", Public, "E")}, nil
	})
	gradeCall := 0
	grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
		gradeCall++
		if gradeCall == 1 {
			return []string{"a"}, nil
		}
		return []string{"e", "d"}, nil
	})
	rewriterCalls := 0
	rewriter := rewriterFunc(func(context.Context, string) (string, error) {
		rewriterCalls++
		return "rewritten", nil
	})
	r, err := Corrective(CorrectiveConfig{
		Retriever: retriever, Grader: grader, Rewriter: rewriter,
		MinRelevant: 2, MaxRetries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if retrieverCalls != 2 || rewriterCalls != 1 {
		t.Fatalf("calls = retriever %d rewriter %d, want 2 and 1", retrieverCalls, rewriterCalls)
	}
	if ids := hitIDs(got); !slices.Equal(ids, []string{"e", "d"}) {
		t.Fatalf("result = %v, want [e d]", ids)
	}
}

func TestCorrectiveRetryExhaustionReturnsLastAccepted(t *testing.T) {
	retrieverCalls := 0
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		retrieverCalls++
		switch q.Text {
		case "original":
			return []Hit{hit("a", Public, "A-0")}, nil
		case "r1":
			return []Hit{hit("b", Public, "B-1")}, nil
		case "r2":
			return []Hit{hit("c", Public, "C-2")}, nil
		default:
			return nil, errors.New("unexpected query")
		}
	})
	graderCalls := 0
	grader := loopTestGraderFunc(func(_ context.Context, _ string, hits []Hit) ([]string, error) {
		graderCalls++
		return hitIDs(hits), nil
	})
	rewriterCalls := 0
	rewriter := rewriterFunc(func(_ context.Context, query string) (string, error) {
		rewriterCalls++
		switch query {
		case "original":
			return "r1", nil
		case "r1":
			return "r2", nil
		default:
			return "", errors.New("unexpected query")
		}
	})
	r, err := Corrective(CorrectiveConfig{
		Retriever: retriever, Grader: grader, Rewriter: rewriter,
		MinRelevant: 2, MaxRetries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if retrieverCalls != 3 || rewriterCalls != 2 || graderCalls != 3 {
		t.Fatalf("calls = retriever %d rewriter %d grader %d, want 3, 2, 3",
			retrieverCalls, rewriterCalls, graderCalls)
	}
	if ids := hitIDs(got); !slices.Equal(ids, []string{"c"}) {
		t.Fatalf("result = %v, want [c]", ids)
	}
	if c := findHit(got, "c"); c.Text != "C-2" {
		t.Fatalf("result c = %+v, want C-2", c)
	}
}

func TestCorrectiveFallback(t *testing.T) {
	t.Run("used after retries preserves order and excludes secret", func(t *testing.T) {
		var fallbackQueries []Query
		fallback := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
			fallbackQueries = append(fallbackQueries, q)
			return []Hit{
				hit("fb1", Public, "F1"),
				hit("fb2", Internal, "F2"),
				hit("fb1", Patterns, "F1-dup"),
				hit("secret", Secret, "S"),
			}, nil
		})
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			retrieverCalls++
			return []Hit{hit("a", Public, "A")}, nil
		})
		graderCalls := 0
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			graderCalls++
			return nil, nil
		})
		rewriterCalls := 0
		rewriter := rewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return fmt.Sprintf("r%d", rewriterCalls), nil
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retriever, Grader: grader, Rewriter: rewriter,
			Fallback: fallback, MaxRetries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if retrieverCalls != 2 || graderCalls != 2 || rewriterCalls != 1 {
			t.Fatalf("calls = retriever %d grader %d rewriter %d, want 2, 2, 1",
				retrieverCalls, graderCalls, rewriterCalls)
		}
		if len(fallbackQueries) != 1 || !queriesEqual(fallbackQueries[0], recipeQuery()) {
			t.Fatalf("fallback queries = %+v, want original query", fallbackQueries)
		}
		if ids := hitIDs(got); !slices.Equal(ids, []string{"fb1", "fb2", "fb1"}) {
			t.Fatalf("fallback order = %v, want [fb1 fb2 fb1]", ids)
		}
		if got[0].Sensitivity != Public || got[1].Sensitivity != Internal ||
			got[2].Sensitivity != Patterns || got[2].Text != "F1-dup" {
			t.Fatalf("fallback hits changed = %+v", got)
		}
	})
	t.Run("not called on success", func(t *testing.T) {
		fallback := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			t.Fatal("fallback must not be called on success")
			return nil, nil
		})
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return []Hit{hit("a", Public, "A")}, nil
		})
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			return []string{"a"}, nil
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retriever, Grader: grader, Rewriter: loopTestRewriteTo("rewritten"),
			Fallback: fallback,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if ids := hitIDs(got); !slices.Equal(ids, []string{"a"}) {
			t.Fatalf("result = %v, want [a]", ids)
		}
	})
	t.Run("invalid fallback secret hit is validated", func(t *testing.T) {
		fallback := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return []Hit{{ChunkID: "bad", TenantID: "t2", Sensitivity: Secret}}, nil
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			}),
			Grader: loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
				return nil, nil
			}),
			Rewriter: loopTestRewriteTo("rewritten"),
			Fallback: fallback, MaxRetries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrTenantMismatch) {
			t.Fatalf("err = %v, want ErrTenantMismatch", err)
		}
	})
	t.Run("fallback error wrapped", func(t *testing.T) {
		sentinel := errors.New("fallback boom")
		fallback := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return nil, sentinel
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			}),
			Grader: loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
				return nil, nil
			}),
			Rewriter: loopTestRewriteTo("rewritten"),
			Fallback: fallback, MaxRetries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Retrieve(context.Background(), recipeQuery())
		if !errors.Is(err, sentinel) || err.Error() == sentinel.Error() {
			t.Fatalf("err = %v, want wrapped sentinel", err)
		}
	})
}

func TestCorrectiveRewriterValidationErrors(t *testing.T) {
	sentinel := errors.New("rewrite boom")
	cases := []struct {
		name               string
		maxQueryBytes      int
		maxRetries         int
		rewrite            func(call int) (string, error)
		want               error
		wantRetrieverCalls int
	}{
		{
			name:               "rewriter error",
			rewrite:            func(int) (string, error) { return "", sentinel },
			want:               sentinel,
			wantRetrieverCalls: 1,
		},
		{
			name:               "empty rewrite",
			rewrite:            func(int) (string, error) { return "   ", nil },
			want:               ErrInvalidQuery,
			wantRetrieverCalls: 1,
		},
		{
			name:               "oversized rewrite",
			maxQueryBytes:      8,
			rewrite:            func(int) (string, error) { return strings.Repeat("x", 9), nil },
			want:               ErrBudget,
			wantRetrieverCalls: 1,
		},
		{
			name:               "repeated original query",
			rewrite:            func(int) (string, error) { return "original", nil },
			want:               ErrInvalidQuery,
			wantRetrieverCalls: 1,
		},
		{
			name:               "repeated earlier rewrite",
			maxRetries:         2,
			rewrite:            func(int) (string, error) { return "rewrite-1", nil },
			want:               ErrInvalidQuery,
			wantRetrieverCalls: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			retrieverCalls := 0
			retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				retrieverCalls++
				return []Hit{hit("a", Public, "A")}, nil
			})
			grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
				return nil, nil
			})
			rewriterCalls := 0
			rewriter := rewriterFunc(func(context.Context, string) (string, error) {
				call := rewriterCalls
				rewriterCalls++
				return tc.rewrite(call)
			})
			r, err := Corrective(CorrectiveConfig{
				Retriever: retriever, Grader: grader, Rewriter: rewriter,
				MaxRetries: tc.maxRetries, MaxQueryBytes: tc.maxQueryBytes, MinRelevant: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Retrieve(context.Background(), recipeQuery())
			if errors.Is(tc.want, sentinel) {
				if !errors.Is(err, sentinel) || err.Error() == sentinel.Error() {
					t.Fatalf("err = %v, want wrapped sentinel", err)
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if retrieverCalls != tc.wantRetrieverCalls {
				t.Fatalf("retriever calls = %d, want %d", retrieverCalls, tc.wantRetrieverCalls)
			}
		})
	}
}

func TestCorrectiveGraderAndRetrieverErrorsWrapped(t *testing.T) {
	sentinel := errors.New("boom")
	t.Run("initial retriever error", func(t *testing.T) {
		graderCalls := 0
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			graderCalls++
			return nil, nil
		})
		rewriterCalls := 0
		rewriter := rewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return "rewritten", nil
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				return nil, sentinel
			}),
			Grader: grader, Rewriter: rewriter,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Retrieve(context.Background(), recipeQuery())
		if !errors.Is(err, sentinel) || err.Error() == sentinel.Error() || !strings.Contains(err.Error(), "knowledge: corrective:") {
			t.Fatalf("err = %v, want wrapped sentinel", err)
		}
		if graderCalls != 0 || rewriterCalls != 0 {
			t.Fatalf("calls = grader %d rewriter %d, want 0 and 0", graderCalls, rewriterCalls)
		}
	})
	t.Run("retry retriever error", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			retrieverCalls++
			if retrieverCalls == 1 {
				return []Hit{hit("a", Public, "A")}, nil
			}
			return nil, sentinel
		})
		graderCalls := 0
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			graderCalls++
			return nil, nil
		})
		rewriterCalls := 0
		rewriter := rewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return "rewritten", nil
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retriever, Grader: grader, Rewriter: rewriter, MaxRetries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Retrieve(context.Background(), recipeQuery())
		if !errors.Is(err, sentinel) || err.Error() == sentinel.Error() || !strings.Contains(err.Error(), "knowledge: corrective:") {
			t.Fatalf("err = %v, want wrapped sentinel", err)
		}
		if retrieverCalls != 2 || graderCalls != 1 || rewriterCalls != 1 {
			t.Fatalf("calls = retriever %d grader %d rewriter %d, want 2, 1, 1",
				retrieverCalls, graderCalls, rewriterCalls)
		}
	})
	t.Run("grader error", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			retrieverCalls++
			return []Hit{hit("a", Public, "A")}, nil
		})
		graderCalls := 0
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			graderCalls++
			return nil, sentinel
		})
		rewriterCalls := 0
		rewriter := rewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return "rewritten", nil
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retriever, Grader: grader, Rewriter: rewriter,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Retrieve(context.Background(), recipeQuery())
		if !errors.Is(err, sentinel) || err.Error() == sentinel.Error() || !strings.Contains(err.Error(), "knowledge: corrective:") {
			t.Fatalf("err = %v, want wrapped sentinel", err)
		}
		if retrieverCalls != 1 || graderCalls != 1 || rewriterCalls != 0 {
			t.Fatalf("calls = retriever %d grader %d rewriter %d, want 1, 1, 0",
				retrieverCalls, graderCalls, rewriterCalls)
		}
	})
}

func TestCorrectiveSecretAndValidation(t *testing.T) {
	t.Run("secret never given to grader and not in result", func(t *testing.T) {
		var gradedIDs [][]string
		grader := loopTestGraderFunc(func(_ context.Context, _ string, hits []Hit) ([]string, error) {
			gradedIDs = append(gradedIDs, hitIDs(hits))
			for _, h := range hits {
				if h.Sensitivity == Secret {
					t.Fatalf("grader received secret hit %q", h.ChunkID)
				}
			}
			return []string{"p"}, nil
		})
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return []Hit{hit("s", Secret, "secret"), hit("p", Public, "public")}, nil
		})
		rewriterCalls := 0
		rewriter := rewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return "rewritten", nil
		})
		r, err := Corrective(CorrectiveConfig{Retriever: retriever, Grader: grader, Rewriter: rewriter})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if len(gradedIDs) != 1 || !slices.Equal(gradedIDs[0], []string{"p"}) {
			t.Fatalf("grader hits = %v, want [[p]]", gradedIDs)
		}
		if ids := hitIDs(got); !slices.Equal(ids, []string{"p"}) {
			t.Fatalf("result = %v, want [p]", ids)
		}
		if rewriterCalls != 0 {
			t.Fatalf("rewriter calls = %d, want 0", rewriterCalls)
		}
	})
	t.Run("invalid secret hit is validated before grading", func(t *testing.T) {
		graderCalls := 0
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			graderCalls++
			return nil, nil
		})
		rewriterCalls := 0
		rewriter := rewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return "rewritten", nil
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				return []Hit{{ChunkID: "s", TenantID: "t2", Sensitivity: Secret}}, nil
			}),
			Grader: grader, Rewriter: rewriter,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrTenantMismatch) {
			t.Fatalf("err = %v, want ErrTenantMismatch", err)
		}
		if graderCalls != 0 || rewriterCalls != 0 {
			t.Fatalf("calls = grader %d rewriter %d, want 0 and 0", graderCalls, rewriterCalls)
		}
	})
}

func TestCorrectiveConfigErrorsAndDefaults(t *testing.T) {
	baseRetriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{hit("a", Public, "A")}, nil
	})
	baseGrader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
		return []string{"a"}, nil
	})
	baseRewriter := loopTestRewriteTo("rewritten")
	configCases := []struct {
		name string
		cfg  CorrectiveConfig
		want error
	}{
		{
			name: "missing retriever",
			cfg:  CorrectiveConfig{Grader: baseGrader, Rewriter: baseRewriter},
			want: ErrInvalidConfig,
		},
		{
			name: "missing grader",
			cfg:  CorrectiveConfig{Retriever: baseRetriever, Rewriter: baseRewriter},
			want: ErrInvalidConfig,
		},
		{
			name: "missing rewriter",
			cfg:  CorrectiveConfig{Retriever: baseRetriever, Grader: baseGrader},
			want: ErrInvalidConfig,
		},
		{
			name: "negative min relevant",
			cfg: CorrectiveConfig{
				Retriever: baseRetriever, Grader: baseGrader, Rewriter: baseRewriter, MinRelevant: -1,
			},
			want: ErrInvalidConfig,
		},
		{
			name: "negative max retries",
			cfg: CorrectiveConfig{
				Retriever: baseRetriever, Grader: baseGrader, Rewriter: baseRewriter, MaxRetries: -1,
			},
			want: ErrInvalidConfig,
		},
		{
			name: "negative max query bytes",
			cfg: CorrectiveConfig{
				Retriever: baseRetriever, Grader: baseGrader, Rewriter: baseRewriter, MaxQueryBytes: -1,
			},
			want: ErrInvalidConfig,
		},
	}
	for _, tc := range configCases {
		t.Run("config/"+tc.name, func(t *testing.T) {
			if _, err := Corrective(tc.cfg); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	t.Run("defaults/min relevant is 1", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
			retrieverCalls++
			if q.Text == "original" {
				return []Hit{hit("a", Public, "A")}, nil
			}
			return []Hit{hit("b", Public, "B")}, nil
		})
		gradeCall := 0
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			gradeCall++
			if gradeCall == 1 {
				return nil, nil
			}
			return []string{"b"}, nil
		})
		rewriterCalls := 0
		rewriter := rewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return "rewritten", nil
		})
		r, err := Corrective(CorrectiveConfig{Retriever: retriever, Grader: grader, Rewriter: rewriter})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if retrieverCalls != 2 || rewriterCalls != 1 {
			t.Fatalf("calls = retriever %d rewriter %d, want 2 and 1", retrieverCalls, rewriterCalls)
		}
		if ids := hitIDs(got); !slices.Equal(ids, []string{"b"}) {
			t.Fatalf("result = %v, want [b]", ids)
		}
	})
	t.Run("defaults/max retries is 1", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			retrieverCalls++
			return []Hit{hit("a", Public, "A")}, nil
		})
		graderCalls := 0
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			graderCalls++
			return nil, nil
		})
		rewriterCalls := 0
		rewriter := rewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return "rewritten", nil
		})
		r, err := Corrective(CorrectiveConfig{Retriever: retriever, Grader: grader, Rewriter: rewriter})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatal(err)
		}
		if retrieverCalls != 2 || graderCalls != 2 || rewriterCalls != 1 {
			t.Fatalf("calls = retriever %d grader %d rewriter %d, want 2, 2, 1",
				retrieverCalls, graderCalls, rewriterCalls)
		}
		if len(got) != 0 {
			t.Fatalf("result = %v, want empty", hitIDs(got))
		}
	})
	t.Run("defaults/max query bytes is 2048", func(t *testing.T) {
		retrieverCalls := 0
		retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			retrieverCalls++
			return []Hit{hit("a", Public, "A")}, nil
		})
		grader := loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
			return []string{"a"}, nil
		})
		r, err := Corrective(CorrectiveConfig{
			Retriever: retriever, Grader: grader, Rewriter: loopTestRewriteTo("rewritten"),
		})
		if err != nil {
			t.Fatal(err)
		}
		q := recipeQuery()
		q.Text = strings.Repeat("x", defaultMaxQueryBytes)
		got, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatalf("at limit err = %v, want nil", err)
		}
		if ids := hitIDs(got); !slices.Equal(ids, []string{"a"}) {
			t.Fatalf("result = %v, want [a]", ids)
		}
		q.Text = strings.Repeat("x", defaultMaxQueryBytes+1)
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, ErrBudget) {
			t.Fatalf("over limit err = %v, want ErrBudget", err)
		}
		if retrieverCalls != 1 {
			t.Fatalf("retriever calls = %d, want 1", retrieverCalls)
		}
	})
}

func TestCorrectiveNilContextAndQueryValidation(t *testing.T) {
	cases := []struct {
		name          string
		ctx           context.Context
		maxQueryBytes int
		text          string
		want          error
	}{
		{
			name: "nil context",
			ctx:  nil,
			text: "original",
			want: ErrInvalidQuery,
		},
		{
			name: "empty query",
			ctx:  context.Background(),
			text: "",
			want: ErrInvalidQuery,
		},
		{
			name: "whitespace query",
			ctx:  context.Background(),
			text: "   ",
			want: ErrInvalidQuery,
		},
		{
			name:          "oversized query",
			ctx:           context.Background(),
			maxQueryBytes: 4,
			text:          "12345",
			want:          ErrBudget,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			retrieverCalls := 0
			retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				retrieverCalls++
				return []Hit{hit("a", Public, "A")}, nil
			})
			r, err := Corrective(CorrectiveConfig{
				Retriever: retriever,
				Grader: loopTestGraderFunc(func(context.Context, string, []Hit) ([]string, error) {
					return nil, nil
				}),
				Rewriter:      loopTestRewriteTo("rewritten"),
				MaxQueryBytes: tc.maxQueryBytes,
			})
			if err != nil {
				t.Fatal(err)
			}
			q := recipeQuery()
			q.Text = tc.text
			if _, err := r.Retrieve(tc.ctx, q); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if retrieverCalls != 0 {
				t.Fatalf("retriever calls = %d, want 0", retrieverCalls)
			}
		})
	}
}
