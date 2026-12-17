package knowledge

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/KirillYuzh/Gobellim/testkit"
)

type qrTestExpanderFunc func(context.Context, string) ([]string, error)

func (f qrTestExpanderFunc) Expand(ctx context.Context, query string) ([]string, error) {
	return f(ctx, query)
}

type qrTestPlannerFunc func(context.Context, string) (QueryPlan, error)

func (f qrTestPlannerFunc) Plan(ctx context.Context, query string) (QueryPlan, error) {
	return f(ctx, query)
}

type qrTestRouterFunc func(context.Context, string) (string, error)

func (f qrTestRouterFunc) Route(ctx context.Context, query string) (string, error) {
	return f(ctx, query)
}

func qrTestQuery() Query {
	return Query{Text: "original", Collection: "kb", TopK: 5, Principal: testPrincipal()}
}

func TestMultiQueryFusesExpandedQueriesAndPreservesQuery(t *testing.T) {
	var got []Query
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		got = append(got, q)
		switch q.Text {
		case "original":
			return []Hit{hit("a", Public, "A"), hit("b", Public, "B")}, nil
		case "expanded-one":
			return []Hit{hit("b", Internal, "B2"), hit("c", Public, "C")}, nil
		case "expanded-two":
			return []Hit{hit("c", Public, "C2"), hit("d", Public, "D")}, nil
		default:
			return nil, errors.New("unexpected query " + q.Text)
		}
	})
	expandCalls := 0
	expander := qrTestExpanderFunc(func(_ context.Context, query string) ([]string, error) {
		expandCalls++
		if query != "original" {
			t.Fatalf("expander query = %q, want original", query)
		}
		return []string{"expanded-one", "expanded-two", "expanded-one"}, nil
	})
	rec, err := MultiQuery(MultiQueryConfig{Retriever: r, Expander: expander, KeepOriginal: true})
	if err != nil {
		t.Fatal(err)
	}
	q := qrTestQuery()
	q.Filter = map[string]string{"locale": "en"}
	hits, err := rec.Retrieve(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if expandCalls != 1 {
		t.Fatalf("expander calls = %d, want 1", expandCalls)
	}
	wantTexts := []string{"original", "expanded-one", "expanded-two"}
	if len(got) != len(wantTexts) {
		t.Fatalf("retriever calls = %d, want %d", len(got), len(wantTexts))
	}
	for i, rq := range got {
		if rq.Text != wantTexts[i] {
			t.Fatalf("retriever query %d text = %q, want %q", i, rq.Text, wantTexts[i])
		}
		want := q
		want.Text = rq.Text
		if !queriesEqual(rq, want) {
			t.Fatalf("retriever query %d changed = %+v", i, rq)
		}
		if !maps.Equal(rq.Filter, q.Filter) {
			t.Fatalf("retriever query %d filter = %v, want %v", i, rq.Filter, q.Filter)
		}
	}
	if ids := hitIDs(hits); !slices.Equal(ids, []string{"b", "c", "a", "d"}) {
		t.Fatalf("order = %v, want [b c a d]", ids)
	}
	k := 60.0
	for id, want := range map[string]float64{
		"b": 1/(k+1) + 1/(k+2),
		"c": 1/(k+2) + 1/(k+1),
		"a": 1 / (k + 1),
		"d": 1 / (k + 2),
	} {
		if diff := math.Abs(findHit(hits, id).Score - want); diff > 1e-12 {
			t.Fatalf("%s score diff = %v, score = %v, want %v", id, diff, findHit(hits, id).Score, want)
		}
	}
	if findHit(hits, "b").Sensitivity != Internal {
		t.Fatalf("b sensitivity = %v, want Internal", findHit(hits, "b").Sensitivity)
	}
}

func TestMultiQueryWithoutOriginalAndDefaults(t *testing.T) {
	var texts []string
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		texts = append(texts, q.Text)
		return []Hit{hit("h", Public, "H")}, nil
	})
	expander := qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
		return []string{"q1", "q2"}, nil
	})
	rec, err := MultiQuery(MultiQueryConfig{Retriever: r, Expander: expander})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Retrieve(context.Background(), qrTestQuery()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(texts, []string{"q1", "q2"}) {
		t.Fatalf("retriever texts = %v, want [q1 q2]", texts)
	}

	// Default MaxQueries is 4.
	texts = nil
	expander4 := qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
		return []string{"q1", "q2", "q3", "q4"}, nil
	})
	rec4, err := MultiQuery(MultiQueryConfig{Retriever: r, Expander: expander4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rec4.Retrieve(context.Background(), qrTestQuery()); err != nil {
		t.Fatalf("four default queries rejected: %v", err)
	}
	if len(texts) != 4 {
		t.Fatalf("retriever calls = %d, want 4", len(texts))
	}

	expander5 := qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
		return []string{"q1", "q2", "q3", "q4", "q5"}, nil
	})
	rec5, err := MultiQuery(MultiQueryConfig{Retriever: r, Expander: expander5})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rec5.Retrieve(context.Background(), qrTestQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("five default queries err = %v, want ErrBudget", err)
	}

	// Default MaxQueryBytes is 2048.
	q := qrTestQuery()
	q.Text = strings.Repeat("x", 2049)
	if _, err := rec5.Retrieve(context.Background(), q); !errors.Is(err, ErrBudget) {
		t.Fatalf("oversized default query err = %v, want ErrBudget", err)
	}
}

func TestMultiQueryConfigErrors(t *testing.T) {
	r := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	expander := qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
		return []string{"expanded"}, nil
	})
	cases := []struct {
		name string
		cfg  MultiQueryConfig
	}{
		{name: "missing retriever", cfg: MultiQueryConfig{Expander: expander}},
		{name: "missing expander", cfg: MultiQueryConfig{Retriever: r}},
		{name: "negative rrf k", cfg: MultiQueryConfig{Retriever: r, Expander: expander, RRFK: -1}},
		{name: "negative max queries", cfg: MultiQueryConfig{Retriever: r, Expander: expander, MaxQueries: -1}},
		{name: "negative max query bytes", cfg: MultiQueryConfig{Retriever: r, Expander: expander, MaxQueryBytes: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := MultiQuery(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}
}

func TestMultiQueryRetrieveErrors(t *testing.T) {
	boom := errors.New("boom")
	validRetriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	validExpander := qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
		return []string{"expanded"}, nil
	})
	cases := []struct {
		name               string
		cfg                MultiQueryConfig
		query              Query
		ctx                context.Context
		want               error
		wantExpanderCalls  int
		wantRetrieverCalls int
	}{
		{
			name:  "nil context",
			cfg:   MultiQueryConfig{},
			query: qrTestQuery(),
			ctx:   nil,
			want:  ErrInvalidQuery,
		},
		{
			name:  "empty query",
			cfg:   MultiQueryConfig{},
			query: func() Query { q := qrTestQuery(); q.Text = "  "; return q }(),
			ctx:   context.Background(),
			want:  ErrInvalidQuery,
		},
		{
			name:  "oversized query",
			cfg:   MultiQueryConfig{MaxQueryBytes: 4},
			query: func() Query { q := qrTestQuery(); q.Text = "12345"; return q }(),
			ctx:   context.Background(),
			want:  ErrBudget,
		},
		{
			name: "expander error",
			cfg: MultiQueryConfig{Expander: qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
				return nil, boom
			})},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               boom,
			wantExpanderCalls:  1,
			wantRetrieverCalls: 0,
		},
		{
			name: "no expanded queries",
			cfg: MultiQueryConfig{Expander: qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
				return nil, nil
			})},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               ErrInvalidQuery,
			wantExpanderCalls:  1,
			wantRetrieverCalls: 0,
		},
		{
			name: "expanded count exceeds max",
			cfg: MultiQueryConfig{MaxQueries: 1, Expander: qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
				return []string{"a", "b"}, nil
			})},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               ErrBudget,
			wantExpanderCalls:  1,
			wantRetrieverCalls: 0,
		},
		{
			name: "empty generated query",
			cfg: MultiQueryConfig{Expander: qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
				return []string{""}, nil
			})},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               ErrInvalidQuery,
			wantExpanderCalls:  1,
			wantRetrieverCalls: 0,
		},
		{
			name: "oversized generated query",
			cfg: MultiQueryConfig{MaxQueryBytes: 4, Expander: qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
				return []string{"12345"}, nil
			})},
			query:              func() Query { q := qrTestQuery(); q.Text = "orig"; return q }(),
			ctx:                context.Background(),
			want:               ErrBudget,
			wantExpanderCalls:  1,
			wantRetrieverCalls: 0,
		},
		{
			name: "unique queries including original exceed max",
			cfg: MultiQueryConfig{KeepOriginal: true, MaxQueries: 2, Expander: qrTestExpanderFunc(func(context.Context, string) ([]string, error) {
				return []string{"a", "b"}, nil
			})},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               ErrBudget,
			wantExpanderCalls:  1,
			wantRetrieverCalls: 0,
		},
		{
			name: "retriever error",
			cfg: MultiQueryConfig{Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				return nil, boom
			})},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               boom,
			wantExpanderCalls:  1,
			wantRetrieverCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			baseR := cfg.Retriever
			if baseR == nil {
				baseR = validRetriever
			}
			baseE := cfg.Expander
			if baseE == nil {
				baseE = validExpander
			}
			eCalls, rCalls := 0, 0
			cfg.Retriever = retrieverFunc(func(ctx context.Context, q Query) ([]Hit, error) {
				rCalls++
				return baseR.Retrieve(ctx, q)
			})
			cfg.Expander = qrTestExpanderFunc(func(ctx context.Context, query string) ([]string, error) {
				eCalls++
				return baseE.Expand(ctx, query)
			})
			rec, err := MultiQuery(cfg)
			if err != nil {
				t.Fatalf("config rejected: %v", err)
			}
			_, err = rec.Retrieve(tc.ctx, tc.query)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if eCalls != tc.wantExpanderCalls {
				t.Fatalf("expander calls = %d, want %d", eCalls, tc.wantExpanderCalls)
			}
			if rCalls != tc.wantRetrieverCalls {
				t.Fatalf("retriever calls = %d, want %d", rCalls, tc.wantRetrieverCalls)
			}
		})
	}
}

func TestSelfQueryMergesPlannerFilterAndPreservesAppQuery(t *testing.T) {
	var got Query
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		got = q
		return []Hit{hit("h1", Public, "text")}, nil
	})
	planCalls := 0
	planner := qrTestPlannerFunc(func(_ context.Context, query string) (QueryPlan, error) {
		planCalls++
		if query != "original" {
			t.Fatalf("planner query = %q, want original", query)
		}
		return QueryPlan{Text: "refined", Filter: map[string]string{"lang": "en", "year": "2024"}}, nil
	})
	rec, err := SelfQuery(SelfQueryConfig{
		Retriever:      r,
		Planner:        planner,
		AllowedFilters: []string{"lang", "year"},
	})
	if err != nil {
		t.Fatal(err)
	}
	q := qrTestQuery()
	q.Filter = map[string]string{"app": "owned", "region": "eu"}
	hits, err := rec.Retrieve(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if planCalls != 1 {
		t.Fatalf("planner calls = %d, want 1", planCalls)
	}
	if got.Text != "refined" {
		t.Fatalf("retriever text = %q, want refined", got.Text)
	}
	if got.TopK != 5 || got.Collection != "kb" {
		t.Fatalf("retriever query changed = %+v", got)
	}
	wantFilter := map[string]string{"app": "owned", "region": "eu", "lang": "en", "year": "2024"}
	if !maps.Equal(got.Filter, wantFilter) {
		t.Fatalf("retriever filter = %v, want %v", got.Filter, wantFilter)
	}
	if len(q.Filter) != 2 || q.Filter["app"] != "owned" || q.Filter["region"] != "eu" {
		t.Fatalf("caller filter mutated = %v", q.Filter)
	}
	if len(hits) != 1 || hits[0].ChunkID != "h1" {
		t.Fatalf("hits = %+v, want h1", hits)
	}
}

func TestSelfQueryDefaults(t *testing.T) {
	r := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	allowed := []string{"k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8"}
	entries8 := make(map[string]string, 8)
	for _, key := range allowed[:8] {
		entries8[key] = "v"
	}
	rec, err := SelfQuery(SelfQueryConfig{
		Retriever: r,
		Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
			return QueryPlan{Text: "planned", Filter: entries8}, nil
		}),
		AllowedFilters: allowed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Retrieve(context.Background(), qrTestQuery()); err != nil {
		t.Fatalf("eight default filters rejected: %v", err)
	}

	entries9 := maps.Clone(entries8)
	entries9["k8"] = "v"
	rec9, err := SelfQuery(SelfQueryConfig{
		Retriever: r,
		Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
			return QueryPlan{Text: "planned", Filter: entries9}, nil
		}),
		AllowedFilters: allowed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rec9.Retrieve(context.Background(), qrTestQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("nine default filters err = %v, want ErrBudget", err)
	}

	testValue := func(value string, wantErr error) {
		t.Helper()
		rec, err := SelfQuery(SelfQueryConfig{
			Retriever: r,
			Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
				return QueryPlan{Text: "planned", Filter: map[string]string{"k": value}}, nil
			}),
			AllowedFilters: []string{"k"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = rec.Retrieve(context.Background(), qrTestQuery())
		if wantErr == nil && err != nil {
			t.Fatalf("value length %d rejected: %v", len(value), err)
		}
		if wantErr != nil && !errors.Is(err, wantErr) {
			t.Fatalf("value length %d err = %v, want %v", len(value), err, wantErr)
		}
	}
	testValue(strings.Repeat("v", 1024), nil)
	testValue(strings.Repeat("v", 1025), ErrBudget)

	testText := func(text string, wantErr error) {
		t.Helper()
		rec, err := SelfQuery(SelfQueryConfig{
			Retriever: r,
			Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
				return QueryPlan{Text: text}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = rec.Retrieve(context.Background(), qrTestQuery())
		if wantErr == nil && err != nil {
			t.Fatalf("plan text length %d rejected: %v", len(text), err)
		}
		if wantErr != nil && !errors.Is(err, wantErr) {
			t.Fatalf("plan text length %d err = %v, want %v", len(text), err, wantErr)
		}
	}
	testText(strings.Repeat("x", 2048), nil)
	testText(strings.Repeat("x", 2049), ErrBudget)
}

func TestSelfQueryConfigErrors(t *testing.T) {
	r := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	planner := qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
		return QueryPlan{Text: "planned"}, nil
	})
	cases := []struct {
		name string
		cfg  SelfQueryConfig
	}{
		{name: "missing retriever", cfg: SelfQueryConfig{Planner: planner}},
		{name: "missing planner", cfg: SelfQueryConfig{Retriever: r}},
		{name: "negative max query bytes", cfg: SelfQueryConfig{Retriever: r, Planner: planner, MaxQueryBytes: -1}},
		{name: "negative max filter entries", cfg: SelfQueryConfig{Retriever: r, Planner: planner, MaxFilterEntries: -1}},
		{name: "negative max filter value bytes", cfg: SelfQueryConfig{Retriever: r, Planner: planner, MaxFilterValueBytes: -1}},
		{name: "empty allowed filter", cfg: SelfQueryConfig{Retriever: r, Planner: planner, AllowedFilters: []string{""}}},
		{name: "long allowed filter", cfg: SelfQueryConfig{Retriever: r, Planner: planner, AllowedFilters: []string{strings.Repeat("f", 65)}}},
		{name: "duplicate allowed filter", cfg: SelfQueryConfig{Retriever: r, Planner: planner, AllowedFilters: []string{"lang", "lang"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := SelfQuery(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}
}

func TestSelfQueryRetrieveErrors(t *testing.T) {
	boom := errors.New("boom")
	validRetriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	validPlanner := qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
		return QueryPlan{Text: "planned"}, nil
	})
	cases := []struct {
		name               string
		cfg                SelfQueryConfig
		query              Query
		ctx                context.Context
		want               error
		wantPlannerCalls   int
		wantRetrieverCalls int
	}{
		{
			name:  "nil context",
			query: qrTestQuery(),
			ctx:   nil,
			want:  ErrInvalidQuery,
		},
		{
			name:  "empty query",
			query: func() Query { q := qrTestQuery(); q.Text = " "; return q }(),
			ctx:   context.Background(),
			want:  ErrInvalidQuery,
		},
		{
			name:  "oversized query",
			cfg:   SelfQueryConfig{MaxQueryBytes: 4},
			query: func() Query { q := qrTestQuery(); q.Text = "12345"; return q }(),
			ctx:   context.Background(),
			want:  ErrBudget,
		},
		{
			name: "planner error",
			cfg: SelfQueryConfig{Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
				return QueryPlan{}, boom
			})},
			query:            qrTestQuery(),
			ctx:              context.Background(),
			want:             boom,
			wantPlannerCalls: 1,
		},
		{
			name: "empty planned query",
			cfg: SelfQueryConfig{Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
				return QueryPlan{Text: "  "}, nil
			})},
			query:            qrTestQuery(),
			ctx:              context.Background(),
			want:             ErrInvalidQuery,
			wantPlannerCalls: 1,
		},
		{
			name: "oversized planned query",
			cfg: SelfQueryConfig{MaxQueryBytes: 4, Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
				return QueryPlan{Text: "12345"}, nil
			})},
			query:            func() Query { q := qrTestQuery(); q.Text = "orig"; return q }(),
			ctx:              context.Background(),
			want:             ErrBudget,
			wantPlannerCalls: 1,
		},
		{
			name: "too many planner filters",
			cfg: SelfQueryConfig{
				AllowedFilters:   []string{"a", "b"},
				MaxFilterEntries: 1,
				Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
					return QueryPlan{Text: "planned", Filter: map[string]string{"a": "1", "b": "2"}}, nil
				}),
			},
			query:            qrTestQuery(),
			ctx:              context.Background(),
			want:             ErrBudget,
			wantPlannerCalls: 1,
		},
		{
			name: "unknown planner filter",
			cfg: SelfQueryConfig{
				AllowedFilters: []string{"a"},
				Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
					return QueryPlan{Text: "planned", Filter: map[string]string{"other": "1"}}, nil
				}),
			},
			query:            qrTestQuery(),
			ctx:              context.Background(),
			want:             ErrInvalidQuery,
			wantPlannerCalls: 1,
		},
		{
			name: "empty allowed filters rejects planner filter",
			cfg: SelfQueryConfig{Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
				return QueryPlan{Text: "planned", Filter: map[string]string{"x": "y"}}, nil
			})},
			query:            qrTestQuery(),
			ctx:              context.Background(),
			want:             ErrInvalidQuery,
			wantPlannerCalls: 1,
		},
		{
			name: "empty planner filter value",
			cfg: SelfQueryConfig{
				AllowedFilters: []string{"a"},
				Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
					return QueryPlan{Text: "planned", Filter: map[string]string{"a": ""}}, nil
				}),
			},
			query:            qrTestQuery(),
			ctx:              context.Background(),
			want:             ErrInvalidQuery,
			wantPlannerCalls: 1,
		},
		{
			name: "oversized planner filter value",
			cfg: SelfQueryConfig{
				AllowedFilters:      []string{"a"},
				MaxFilterValueBytes: 4,
				Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
					return QueryPlan{Text: "planned", Filter: map[string]string{"a": "12345"}}, nil
				}),
			},
			query:            qrTestQuery(),
			ctx:              context.Background(),
			want:             ErrBudget,
			wantPlannerCalls: 1,
		},
		{
			name: "planner filter collides with same value",
			cfg: SelfQueryConfig{
				AllowedFilters: []string{"a"},
				Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
					return QueryPlan{Text: "planned", Filter: map[string]string{"a": "same"}}, nil
				}),
			},
			query:            func() Query { q := qrTestQuery(); q.Filter = map[string]string{"a": "same"}; return q }(),
			ctx:              context.Background(),
			want:             ErrInvalidQuery,
			wantPlannerCalls: 1,
		},
		{
			name: "planner filter collides with different value",
			cfg: SelfQueryConfig{
				AllowedFilters: []string{"a"},
				Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
					return QueryPlan{Text: "planned", Filter: map[string]string{"a": "planner"}}, nil
				}),
			},
			query:            func() Query { q := qrTestQuery(); q.Filter = map[string]string{"a": "app"}; return q }(),
			ctx:              context.Background(),
			want:             ErrInvalidQuery,
			wantPlannerCalls: 1,
		},
		{
			name: "retriever error",
			cfg: SelfQueryConfig{Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				return nil, boom
			})},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               boom,
			wantPlannerCalls:   1,
			wantRetrieverCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			baseR := cfg.Retriever
			if baseR == nil {
				baseR = validRetriever
			}
			baseP := cfg.Planner
			if baseP == nil {
				baseP = validPlanner
			}
			pCalls, rCalls := 0, 0
			cfg.Retriever = retrieverFunc(func(ctx context.Context, q Query) ([]Hit, error) {
				rCalls++
				return baseR.Retrieve(ctx, q)
			})
			cfg.Planner = qrTestPlannerFunc(func(ctx context.Context, query string) (QueryPlan, error) {
				pCalls++
				return baseP.Plan(ctx, query)
			})
			rec, err := SelfQuery(cfg)
			if err != nil {
				t.Fatalf("config rejected: %v", err)
			}
			_, err = rec.Retrieve(tc.ctx, tc.query)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if pCalls != tc.wantPlannerCalls {
				t.Fatalf("planner calls = %d, want %d", pCalls, tc.wantPlannerCalls)
			}
			if rCalls != tc.wantRetrieverCalls {
				t.Fatalf("retriever calls = %d, want %d", rCalls, tc.wantRetrieverCalls)
			}
		})
	}
}

func TestSelfQueryValidatesHits(t *testing.T) {
	boom := errors.New("bad hit")
	cases := []struct {
		name string
		hit  Hit
		want error
	}{
		{
			name: "tenant mismatch",
			hit:  func() Hit { h := hit("h1", Public, "text"); h.TenantID = "other"; return h }(),
			want: ErrTenantMismatch,
		},
		{
			name: "unclassified sensitivity",
			hit:  hit("h1", Unclassified, "text"),
			want: ErrUnclassified,
		},
		{
			name: "empty chunk id",
			hit:  hit("", Public, "text"),
			want: ErrInvalidQuery,
		},
		{
			name: "retriever error",
			hit:  Hit{},
			want: boom,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				if errors.Is(tc.want, boom) {
					return nil, boom
				}
				return []Hit{tc.hit}, nil
			})
			rec, err := SelfQuery(SelfQueryConfig{
				Retriever: r,
				Planner: qrTestPlannerFunc(func(context.Context, string) (QueryPlan, error) {
					return QueryPlan{Text: "planned"}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rec.Retrieve(context.Background(), qrTestQuery()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRouteSelectsRouteAndPreservesQuery(t *testing.T) {
	var salesQ Query
	salesCalls, supportCalls, routeCalls := 0, 0, 0
	sales := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		salesCalls++
		salesQ = q
		return []Hit{hit("s1", Public, "S")}, nil
	})
	support := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		supportCalls++
		return []Hit{hit("p1", Public, "P")}, nil
	})
	router := qrTestRouterFunc(func(_ context.Context, query string) (string, error) {
		routeCalls++
		if query != "original" {
			t.Fatalf("router query = %q, want original", query)
		}
		return "sales", nil
	})
	routes := map[string]Retriever{"sales": sales, "support": support}
	rec, err := Route(RouteConfig{Routes: routes, Router: router, Default: "support"})
	if err != nil {
		t.Fatal(err)
	}
	q := qrTestQuery()
	q.Filter = map[string]string{"locale": "en"}
	hits, err := rec.Retrieve(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if routeCalls != 1 || salesCalls != 1 || supportCalls != 0 {
		t.Fatalf("calls route=%d sales=%d support=%d, want 1,1,0", routeCalls, salesCalls, supportCalls)
	}
	if !queriesEqual(salesQ, q) || !maps.Equal(salesQ.Filter, q.Filter) {
		t.Fatalf("routed query = %+v, want %+v", salesQ, q)
	}
	if len(hits) != 1 || hits[0].ChunkID != "s1" {
		t.Fatalf("hits = %+v, want s1", hits)
	}

	routes["sales"] = retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		t.Error("routes map was not copied at construction")
		return nil, nil
	})
	if _, err := rec.Retrieve(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if salesCalls != 2 {
		t.Fatalf("sales calls after map mutation = %d, want 2", salesCalls)
	}
}

func TestRouteDefaultsAndFallback(t *testing.T) {
	salesCalled, supportCalled := 0, 0
	sales := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		salesCalled++
		return []Hit{hit("s1", Public, "S")}, nil
	})
	support := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		supportCalled++
		return []Hit{hit("p1", Public, "P")}, nil
	})
	rec, err := Route(RouteConfig{
		Routes: map[string]Retriever{"sales": sales, "support": support},
		Router: qrTestRouterFunc(func(context.Context, string) (string, error) {
			return "missing", nil
		}),
		Default: "support",
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := rec.Retrieve(context.Background(), qrTestQuery())
	if err != nil {
		t.Fatal(err)
	}
	if salesCalled != 0 || supportCalled != 1 {
		t.Fatalf("calls sales=%d support=%d, want 0,1", salesCalled, supportCalled)
	}
	if len(hits) != 1 || hits[0].ChunkID != "p1" {
		t.Fatalf("hits = %+v, want p1", hits)
	}

	// Default MaxQueryBytes is 2048.
	recMax, err := Route(RouteConfig{
		Routes: map[string]Retriever{"sales": retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return nil, nil
		})},
		Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "sales", nil }),
	})
	if err != nil {
		t.Fatal(err)
	}
	q := qrTestQuery()
	q.Text = strings.Repeat("x", 2048)
	if _, err := recMax.Retrieve(context.Background(), q); err != nil {
		t.Fatalf("default max query bytes rejected 2048: %v", err)
	}
	q.Text = strings.Repeat("x", 2049)
	if _, err := recMax.Retrieve(context.Background(), q); !errors.Is(err, ErrBudget) {
		t.Fatalf("oversized default query err = %v, want ErrBudget", err)
	}
}

func TestRouteConfigErrors(t *testing.T) {
	r := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	router := qrTestRouterFunc(func(context.Context, string) (string, error) { return "sales", nil })
	cases := []struct {
		name string
		cfg  RouteConfig
	}{
		{name: "missing router", cfg: RouteConfig{Routes: map[string]Retriever{"sales": r}}},
		{name: "no routes", cfg: RouteConfig{Router: router}},
		{name: "nil retriever", cfg: RouteConfig{Routes: map[string]Retriever{"sales": nil}, Router: router}},
		{name: "empty route name", cfg: RouteConfig{Routes: map[string]Retriever{"": r}, Router: router}},
		{name: "long route name", cfg: RouteConfig{Routes: map[string]Retriever{strings.Repeat("r", 129): r}, Router: router}},
		{name: "missing default", cfg: RouteConfig{Routes: map[string]Retriever{"sales": r}, Router: router, Default: "other"}},
		{name: "negative max query bytes", cfg: RouteConfig{Routes: map[string]Retriever{"sales": r}, Router: router, MaxQueryBytes: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Route(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}
}

func TestRouteRetrieveErrors(t *testing.T) {
	boom := errors.New("boom")
	ok := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	cases := []struct {
		name               string
		cfg                RouteConfig
		query              Query
		ctx                context.Context
		want               error
		wantRouterCalls    int
		wantRetrieverCalls int
	}{
		{
			name:  "nil context",
			cfg:   RouteConfig{Routes: map[string]Retriever{"sales": ok}, Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "sales", nil })},
			query: qrTestQuery(),
			ctx:   nil,
			want:  ErrInvalidQuery,
		},
		{
			name:  "empty query",
			cfg:   RouteConfig{Routes: map[string]Retriever{"sales": ok}, Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "sales", nil })},
			query: func() Query { q := qrTestQuery(); q.Text = ""; return q }(),
			ctx:   context.Background(),
			want:  ErrInvalidQuery,
		},
		{
			name:  "oversized query",
			cfg:   RouteConfig{Routes: map[string]Retriever{"sales": ok}, Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "sales", nil }), MaxQueryBytes: 4},
			query: func() Query { q := qrTestQuery(); q.Text = "12345"; return q }(),
			ctx:   context.Background(),
			want:  ErrBudget,
		},
		{
			name: "router error",
			cfg: RouteConfig{
				Routes: map[string]Retriever{"sales": ok},
				Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "", boom }),
			},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               boom,
			wantRouterCalls:    1,
			wantRetrieverCalls: 0,
		},
		{
			name: "empty route",
			cfg: RouteConfig{
				Routes: map[string]Retriever{"sales": ok},
				Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "", nil }),
			},
			query:           qrTestQuery(),
			ctx:             context.Background(),
			want:            ErrInvalidQuery,
			wantRouterCalls: 1,
		},
		{
			name: "oversized route name",
			cfg: RouteConfig{
				Routes: map[string]Retriever{"sales": ok},
				Router: qrTestRouterFunc(func(context.Context, string) (string, error) {
					return strings.Repeat("r", 129), nil
				}),
			},
			query:           qrTestQuery(),
			ctx:             context.Background(),
			want:            ErrInvalidQuery,
			wantRouterCalls: 1,
		},
		{
			name: "unknown route without default",
			cfg: RouteConfig{
				Routes: map[string]Retriever{"sales": ok},
				Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "missing", nil }),
			},
			query:           qrTestQuery(),
			ctx:             context.Background(),
			want:            ErrInvalidQuery,
			wantRouterCalls: 1,
		},
		{
			name: "whitespace route is not trimmed",
			cfg: RouteConfig{
				Routes: map[string]Retriever{"sales": ok},
				Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return " sales ", nil }),
			},
			query:           qrTestQuery(),
			ctx:             context.Background(),
			want:            ErrInvalidQuery,
			wantRouterCalls: 1,
		},
		{
			name: "unknown route uses default",
			cfg: RouteConfig{
				Routes:  map[string]Retriever{"sales": ok, "support": ok},
				Router:  qrTestRouterFunc(func(context.Context, string) (string, error) { return "missing", nil }),
				Default: "support",
			},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               nil,
			wantRouterCalls:    1,
			wantRetrieverCalls: 1,
		},
		{
			name: "retriever error",
			cfg: RouteConfig{
				Routes: map[string]Retriever{"sales": retrieverFunc(func(context.Context, Query) ([]Hit, error) {
					return nil, boom
				})},
				Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "sales", nil }),
			},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               boom,
			wantRouterCalls:    1,
			wantRetrieverCalls: 1,
		},
		{
			name: "tenant mismatch hit",
			cfg: RouteConfig{
				Routes: map[string]Retriever{"sales": retrieverFunc(func(context.Context, Query) ([]Hit, error) {
					h := hit("h1", Public, "text")
					h.TenantID = "other"
					return []Hit{h}, nil
				})},
				Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "sales", nil }),
			},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               ErrTenantMismatch,
			wantRouterCalls:    1,
			wantRetrieverCalls: 1,
		},
		{
			name: "unclassified hit",
			cfg: RouteConfig{
				Routes: map[string]Retriever{"sales": retrieverFunc(func(context.Context, Query) ([]Hit, error) {
					return []Hit{hit("h1", Unclassified, "text")}, nil
				})},
				Router: qrTestRouterFunc(func(context.Context, string) (string, error) { return "sales", nil }),
			},
			query:              qrTestQuery(),
			ctx:                context.Background(),
			want:               ErrUnclassified,
			wantRouterCalls:    1,
			wantRetrieverCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			routes := make(map[string]Retriever, len(cfg.Routes))
			rCalls := 0
			for name, r := range cfg.Routes {
				base := r
				routes[name] = retrieverFunc(func(ctx context.Context, q Query) ([]Hit, error) {
					rCalls++
					return base.Retrieve(ctx, q)
				})
			}
			cfg.Routes = routes
			routerCalls := 0
			baseRouter := cfg.Router
			cfg.Router = qrTestRouterFunc(func(ctx context.Context, query string) (string, error) {
				routerCalls++
				return baseRouter.Route(ctx, query)
			})
			rec, err := Route(cfg)
			if err != nil {
				t.Fatalf("config rejected: %v", err)
			}
			_, err = rec.Retrieve(tc.ctx, tc.query)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if routerCalls != tc.wantRouterCalls {
				t.Fatalf("router calls = %d, want %d", routerCalls, tc.wantRouterCalls)
			}
			if rCalls != tc.wantRetrieverCalls {
				t.Fatalf("retriever calls = %d, want %d", rCalls, tc.wantRetrieverCalls)
			}
		})
	}
}

func TestPipelineFilterValidationAndPassThrough(t *testing.T) {
	var got Query
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		got = q
		return []Hit{hit("h1", Public, "text")}, nil
	})
	p, err := NewPipeline(r, testkit.DiscardAudit())
	if err != nil {
		t.Fatal(err)
	}

	validFilters := []struct {
		name   string
		filter map[string]string
	}{
		{name: "nil filter", filter: nil},
		{name: "empty value", filter: map[string]string{"key": ""}},
		{name: "max key bytes", filter: map[string]string{strings.Repeat("k", 128): "v"}},
		{name: "max value bytes", filter: map[string]string{"key": strings.Repeat("v", 1024)}},
		{name: "max entries", filter: func() map[string]string {
			f := make(map[string]string, 16)
			for i := 0; i < 16; i++ {
				f["k"+string(rune('a'+i))] = "v"
			}
			return f
		}()},
	}
	for _, tc := range validFilters {
		t.Run(tc.name, func(t *testing.T) {
			got = Query{}
			q := Query{Text: "q", Collection: "kb", Principal: testPrincipal(), Filter: tc.filter}
			res, err := p.Retrieve(context.Background(), q)
			if err != nil {
				t.Fatalf("valid filter rejected: %v", err)
			}
			if len(res.Context.Blocks) != 1 {
				t.Fatalf("blocks = %d, want 1", len(res.Context.Blocks))
			}
			if !maps.Equal(got.Filter, tc.filter) {
				t.Fatalf("retriever filter = %v, want %v", got.Filter, tc.filter)
			}
		})
	}

	invalidFilters := []struct {
		name   string
		filter map[string]string
	}{
		{name: "too many entries", filter: func() map[string]string {
			f := make(map[string]string, 17)
			for i := 0; i < 17; i++ {
				f["k"+string(rune('a'+i))] = "v"
			}
			return f
		}()},
		{name: "empty key", filter: map[string]string{"": "v"}},
		{name: "blank key", filter: map[string]string{"  ": "v"}},
		{name: "long key", filter: map[string]string{strings.Repeat("k", 129): "v"}},
		{name: "long value", filter: map[string]string{"key": strings.Repeat("v", 1025)}},
	}
	for _, tc := range invalidFilters {
		t.Run(tc.name, func(t *testing.T) {
			q := Query{Text: "q", Collection: "kb", Principal: testPrincipal(), Filter: tc.filter}
			if _, err := p.Retrieve(context.Background(), q); !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("err = %v, want ErrInvalidQuery", err)
			}
		})
	}
}
