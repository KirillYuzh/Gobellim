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

type ghTestExpanderFunc func(context.Context, string, []Hit) ([]Hit, error)

func (f ghTestExpanderFunc) Expand(ctx context.Context, query string, seeds []Hit) ([]Hit, error) {
	return f(ctx, query, seeds)
}

type ghTestEmbedderFunc func(context.Context, string) ([]float32, error)

func (f ghTestEmbedderFunc) Embed(ctx context.Context, text string) ([]float32, error) {
	return f(ctx, text)
}

type ghTestQueryerFunc func(context.Context, string, []float32) (string, error)

func (f ghTestQueryerFunc) QueryFromResidual(ctx context.Context, query string, residual []float32) (string, error) {
	return f(ctx, query, residual)
}

func ghTestIDsEqual(got []Hit, want ...string) bool {
	return slices.Equal(hitIDs(got), want)
}

func ghTestRetriever(hits ...Hit) Retriever {
	return retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return hits, nil
	})
}

func TestGraphRecipeFusesSeedsAndExpandedWithoutSecrets(t *testing.T) {
	a := hit("a", Public, "A")
	a.Metadata = map[string]string{"kind": "policy"}
	var gotQuery Query
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		gotQuery = q
		return []Hit{a, hit("b", Internal, "B"), hit("s", Secret, "SECRET-SEED")}, nil
	})
	var gotExpandQuery string
	var gotSeeds []Hit
	expander := ghTestExpanderFunc(func(_ context.Context, query string, seeds []Hit) ([]Hit, error) {
		gotExpandQuery = query
		gotSeeds = append([]Hit(nil), seeds...)
		return []Hit{
			hit("b", Public, "B-expanded"),
			hit("c", Public, "C"),
			hit("ds", Secret, "SECRET-EXPANDED"),
		}, nil
	})
	recipe, err := Graph(GraphConfig{Retriever: r, Expander: expander})
	if err != nil {
		t.Fatalf("Graph config: %v", err)
	}
	out, err := recipe.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatalf("Graph retrieve: %v", err)
	}
	if !ghTestIDsEqual(out, "b", "a", "c") {
		t.Fatalf("order = %v, want [b a c]", hitIDs(out))
	}
	if !queriesEqual(gotQuery, recipeQuery()) {
		t.Fatalf("retriever query = %+v, want original query preserved", gotQuery)
	}
	if gotExpandQuery != "original" {
		t.Fatalf("expander query = %q, want original", gotExpandQuery)
	}
	if !slices.Equal(hitIDs(gotSeeds), []string{"a", "b"}) {
		t.Fatalf("expander seeds = %v, want [a b] without secret", hitIDs(gotSeeds))
	}
	if out[1].Metadata["kind"] != "policy" {
		t.Fatalf("metadata lost: %+v", out[1].Metadata)
	}
	b := findHit(out, "b")
	if b.Sensitivity != Internal {
		t.Fatalf("b sensitivity = %v, want worst Internal", b.Sensitivity)
	}
	if b.Text != "B" {
		t.Fatalf("b text = %q, want first-seen text", b.Text)
	}
	if want := 1.0/62 + 1.0/61; math.Abs(b.Score-want) > 1e-12 {
		t.Fatalf("b score = %v, want %v", b.Score, want)
	}
	for _, h := range out {
		if h.ChunkID == "s" || h.ChunkID == "ds" || h.Sensitivity == Secret {
			t.Fatalf("secret hit leaked: %+v", h)
		}
	}
}

func TestGraphRecipeSecretOnlySeedsSkipExpander(t *testing.T) {
	for _, tc := range []struct {
		name string
		hits []Hit
	}{
		{name: "empty", hits: nil},
		{name: "secret only", hits: []Hit{hit("s", Secret, "SECRET")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			expander := ghTestExpanderFunc(func(context.Context, string, []Hit) ([]Hit, error) {
				calls++
				return []Hit{hit("e", Public, "E")}, nil
			})
			recipe, err := Graph(GraphConfig{Retriever: ghTestRetriever(tc.hits...), Expander: expander})
			if err != nil {
				t.Fatalf("Graph config: %v", err)
			}
			out, err := recipe.Retrieve(context.Background(), recipeQuery())
			if err != nil {
				t.Fatalf("Graph retrieve: %v", err)
			}
			if out != nil {
				t.Fatalf("out = %v, want nil", out)
			}
			if calls != 0 {
				t.Fatalf("expander calls = %d, want 0", calls)
			}
		})
	}
}

func TestGraphRecipeMaxExpandedBudget(t *testing.T) {
	expanded := make([]Hit, 0, 33)
	for i := 0; i < 33; i++ {
		expanded = append(expanded, hit("e"+string(rune('a'+i%26))+string(rune('0'+i/26)), Public, "E"))
	}
	expander := ghTestExpanderFunc(func(context.Context, string, []Hit) ([]Hit, error) {
		return expanded, nil
	})
	if _, err := Graph(GraphConfig{
		Retriever:   ghTestRetriever(hit("a", Public, "A")),
		Expander:    expander,
		MaxExpanded: 2,
	}); err != nil {
		t.Fatalf("Graph config: %v", err)
	}
	recipe, _ := Graph(GraphConfig{
		Retriever:   ghTestRetriever(hit("a", Public, "A")),
		Expander:    expander,
		MaxExpanded: 2,
	})
	if _, err := recipe.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("max expanded err = %v, want ErrBudget", err)
	}

	// Zero MaxExpanded defaults to 32.
	recipe, err := Graph(GraphConfig{Retriever: ghTestRetriever(hit("a", Public, "A")), Expander: expander})
	if err != nil {
		t.Fatalf("default Graph config: %v", err)
	}
	if _, err := recipe.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("default max expanded err = %v, want ErrBudget for 33 hits", err)
	}
	okExpander := ghTestExpanderFunc(func(context.Context, string, []Hit) ([]Hit, error) {
		return expanded[:32], nil
	})
	recipe, err = Graph(GraphConfig{Retriever: ghTestRetriever(hit("a", Public, "A")), Expander: okExpander})
	if err != nil {
		t.Fatalf("default Graph config: %v", err)
	}
	if _, err := recipe.Retrieve(context.Background(), recipeQuery()); err != nil {
		t.Fatalf("32 expanded hits rejected: %v", err)
	}

	// Secret expanded hits do not count against the budget.
	withSecret := append([]Hit{hit("es", Secret, "SECRET")}, expanded[:2]...)
	recipe, err = Graph(GraphConfig{
		Retriever:   ghTestRetriever(hit("a", Public, "A")),
		Expander:    ghTestExpanderFunc(func(context.Context, string, []Hit) ([]Hit, error) { return withSecret, nil }),
		MaxExpanded: 2,
	})
	if err != nil {
		t.Fatalf("Graph config: %v", err)
	}
	out, err := recipe.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatalf("secret should not count against budget: %v", err)
	}
	if findHit(out, "es").ChunkID != "" {
		t.Fatalf("secret expanded hit returned: %v", hitIDs(out))
	}
}

func TestGraphRecipeValidationAndPortErrors(t *testing.T) {
	badTenant := hit("bad", Public, "X")
	badTenant.TenantID = "other"
	unclassified := hit("bad", Unclassified, "X")
	badSecretTenant := hit("bad", Secret, "X")
	badSecretTenant.TenantID = "other"
	boom := errors.New("boom")
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		retrieve func(context.Context, Query) ([]Hit, error)
		expand   func(context.Context, string, []Hit) ([]Hit, error)
		want     error
	}{
		{
			name: "seed tenant mismatch",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{badTenant}, nil
			},
			want: ErrTenantMismatch,
		},
		{
			name: "seed unclassified",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{unclassified}, nil
			},
			want: ErrUnclassified,
		},
		{
			name: "expanded tenant mismatch",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			},
			expand: func(context.Context, string, []Hit) ([]Hit, error) {
				return []Hit{badTenant}, nil
			},
			want: ErrTenantMismatch,
		},
		{
			name: "expanded secret tenant mismatch still validated",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			},
			expand: func(context.Context, string, []Hit) ([]Hit, error) {
				return []Hit{badSecretTenant}, nil
			},
			want: ErrTenantMismatch,
		},
		{
			name: "expanded unclassified",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			},
			expand: func(context.Context, string, []Hit) ([]Hit, error) {
				return []Hit{unclassified}, nil
			},
			want: ErrUnclassified,
		},
		{
			name: "retriever error wrapped",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return nil, boom
			},
			want: boom,
		},
		{
			name: "expander error wrapped",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			},
			expand: func(context.Context, string, []Hit) ([]Hit, error) {
				return nil, boom
			},
			want: boom,
		},
		{
			name: "nil context",
			ctx:  nil,
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			},
			want: ErrInvalidQuery,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recipe, err := Graph(GraphConfig{
				Retriever: retrieverFunc(tc.retrieve),
				Expander: ghTestExpanderFunc(func(ctx context.Context, q string, seeds []Hit) ([]Hit, error) {
					if tc.expand != nil {
						return tc.expand(ctx, q, seeds)
					}
					return nil, nil
				}),
			})
			if err != nil {
				t.Fatalf("Graph config: %v", err)
			}
			ctx := tc.ctx
			if ctx == nil && tc.name != "nil context" {
				ctx = context.Background()
			}
			if _, err := recipe.Retrieve(ctx, recipeQuery()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestGraphRecipeConfigErrorsAndTopK(t *testing.T) {
	r := ghTestRetriever(hit("a", Public, "A"))
	expander := ghTestExpanderFunc(func(context.Context, string, []Hit) ([]Hit, error) {
		return []Hit{hit("d", Public, "D")}, nil
	})
	for _, tc := range []struct {
		name string
		cfg  GraphConfig
	}{
		{name: "missing retriever", cfg: GraphConfig{Expander: expander}},
		{name: "missing expander", cfg: GraphConfig{Retriever: r}},
		{name: "negative rrf k", cfg: GraphConfig{Retriever: r, Expander: expander, RRFK: -1}},
		{name: "negative max expanded", cfg: GraphConfig{Retriever: r, Expander: expander, MaxExpanded: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Graph(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}

	recipe, err := Graph(GraphConfig{
		Retriever: ghTestRetriever(hit("a", Public, "A"), hit("b", Public, "B"), hit("c", Public, "C")),
		Expander:  expander,
	})
	if err != nil {
		t.Fatalf("Graph config: %v", err)
	}
	q := recipeQuery()
	q.TopK = 2
	out, err := recipe.Retrieve(context.Background(), q)
	if err != nil {
		t.Fatalf("Graph retrieve: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("len(out) = %d, want TopK 2", len(out))
	}
}

func ghTestLargeResidualVectors() map[string][]float32 {
	return map[string][]float32{
		"original": {1, 0},
		"A":        {0, 1},
		"B":        {0, 1},
		"C":        {0, 1},
	}
}

func ghTestValidHopfieldConfig() HopfieldConfig {
	return HopfieldConfig{
		Retriever:       ghTestRetriever(hit("a", Public, "A")),
		Embedder:        ghTestEmbedderFunc(func(context.Context, string) ([]float32, error) { return []float32{0, 1}, nil }),
		ResidualQueryer: ghTestQueryerFunc(func(context.Context, string, []float32) (string, error) { return "next", nil }),
	}
}

func TestHopfieldSmallResidualStopsWithoutQueryer(t *testing.T) {
	vectors := map[string][]float32{"original": {1, 0}, "A": {1, 0}}
	embedCalls := map[string]int{}
	queryerCalls := 0
	recipe, err := Hopfield(HopfieldConfig{
		Retriever: ghTestRetriever(hit("a", Public, "A")),
		Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
			embedCalls[text]++
			return vectors[text], nil
		}),
		ResidualQueryer: ghTestQueryerFunc(func(context.Context, string, []float32) (string, error) {
			queryerCalls++
			return "unexpected", nil
		}),
	})
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	out, err := recipe.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatalf("Hopfield retrieve: %v", err)
	}
	if !ghTestIDsEqual(out, "a") {
		t.Fatalf("ids = %v, want [a]", hitIDs(out))
	}
	if queryerCalls != 0 {
		t.Fatalf("queryer calls = %d, want 0", queryerCalls)
	}
	if embedCalls["original"] != 1 || embedCalls["A"] != 1 {
		t.Fatalf("embed calls = %v, want original and A once", embedCalls)
	}
}

func TestHopfieldLargeResidualQueriesThenFuses(t *testing.T) {
	vectors := map[string][]float32{
		"original": {1, 0},
		"A":        {0, 1},
		"B":        {1, 0},
	}
	var gotQueries []Query
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		gotQueries = append(gotQueries, q)
		switch q.Text {
		case "original":
			return []Hit{hit("a", Public, "A")}, nil
		case "followup":
			return []Hit{hit("b", Public, "B")}, nil
		default:
			return nil, errors.New("unexpected query")
		}
	})
	queryerCalls := 0
	var gotOriginal string
	var gotResidual []float32
	var gotDim int
	recipe, err := Hopfield(HopfieldConfig{
		Retriever: r,
		Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
			return vectors[text], nil
		}),
		ResidualQueryer: ghTestQueryerFunc(func(_ context.Context, query string, residual []float32) (string, error) {
			queryerCalls++
			gotOriginal = query
			gotResidual = append([]float32(nil), residual...)
			gotDim = len(residual)
			return "followup", nil
		}),
	})
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	out, err := recipe.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatalf("Hopfield retrieve: %v", err)
	}
	if !ghTestIDsEqual(out, "a", "b") {
		t.Fatalf("ids = %v, want [a b]", hitIDs(out))
	}
	if queryerCalls != 1 {
		t.Fatalf("queryer calls = %d, want 1", queryerCalls)
	}
	if gotOriginal != "original" {
		t.Fatalf("queryer query = %q, want original", gotOriginal)
	}
	if gotDim != 2 || len(gotResidual) != 2 {
		t.Fatalf("residual = %v (len %d), want dim 2", gotResidual, gotDim)
	}
	if math.Abs(float64(gotResidual[0])-1) > 1e-6 || math.Abs(float64(gotResidual[1])+1) > 1e-6 {
		t.Fatalf("residual = %v, want [1 -1]", gotResidual)
	}
	if len(gotQueries) != 2 || gotQueries[0].Text != "original" || gotQueries[1].Text != "followup" {
		t.Fatalf("retriever queries = %+v, want original then followup", gotQueries)
	}
	if !queriesEqual(gotQueries[1], Query{
		Text: "followup", Collection: "kb", TopK: 5, Principal: testPrincipal(),
	}) {
		t.Fatalf("followup query lost filter fields: %+v", gotQueries[1])
	}
}

func TestHopfieldResidualThresholdIsRelative(t *testing.T) {
	// q=[4,0], x=[3,1] => residual=[1,-1], relative=sqrt(2)/4 ≈ 0.3536.
	vectors := map[string][]float32{"original": {4, 0}, "A": {3, 1}}
	for _, tc := range []struct {
		name      string
		threshold float64
		wantCalls int
	}{
		{name: "high threshold stops", threshold: 0.5, wantCalls: 0},
		{name: "low threshold triggers", threshold: 0.25, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queryerCalls := 0
			r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
				if q.Text == "original" {
					return []Hit{hit("a", Public, "A")}, nil
				}
				return nil, nil
			})
			recipe, err := Hopfield(HopfieldConfig{
				Retriever: r,
				Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
					return vectors[text], nil
				}),
				ResidualQueryer: ghTestQueryerFunc(func(_ context.Context, query string, residual []float32) (string, error) {
					queryerCalls++
					if math.Abs(float64(residual[0])-1) > 1e-6 || math.Abs(float64(residual[1])+1) > 1e-6 {
						t.Fatalf("residual = %v, want [1 -1]", residual)
					}
					return "followup", nil
				}),
				MaxHops:           1,
				ResidualThreshold: tc.threshold,
			})
			if err != nil {
				t.Fatalf("Hopfield config: %v", err)
			}
			out, err := recipe.Retrieve(context.Background(), recipeQuery())
			if err != nil {
				t.Fatalf("Hopfield retrieve: %v", err)
			}
			if !ghTestIDsEqual(out, "a") {
				t.Fatalf("ids = %v, want [a]", hitIDs(out))
			}
			if queryerCalls != tc.wantCalls {
				t.Fatalf("queryer calls = %d, want %d", queryerCalls, tc.wantCalls)
			}
		})
	}
}

func TestHopfieldDefaultThresholdStopsSmallRelativeResidual(t *testing.T) {
	// q=[4,0], x=[3.5,0.5] => residual=[0.5,-0.5], relative ≈ 0.1768 < default 0.25.
	vectors := map[string][]float32{"original": {4, 0}, "A": {3.5, 0.5}}
	queryerCalls := 0
	recipe, err := Hopfield(HopfieldConfig{
		Retriever: ghTestRetriever(hit("a", Public, "A")),
		Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
			return vectors[text], nil
		}),
		ResidualQueryer: ghTestQueryerFunc(func(context.Context, string, []float32) (string, error) {
			queryerCalls++
			return "followup", nil
		}),
		MaxHops: 1,
	})
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	if _, err := recipe.Retrieve(context.Background(), recipeQuery()); err != nil {
		t.Fatalf("Hopfield retrieve: %v", err)
	}
	if queryerCalls != 0 {
		t.Fatalf("queryer calls = %d, want 0 with default threshold 0.25", queryerCalls)
	}
}

func TestHopfieldMaxHopsBoundsFollowUpRetrievals(t *testing.T) {
	// MaxHops 1: one follow-up retrieval after the initial one.
	retrieveCalls := 0
	queryerCalls := 0
	recipe, err := Hopfield(HopfieldConfig{
		Retriever: retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
			retrieveCalls++
			return []Hit{hit("a", Public, "A")}, nil
		}),
		Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
			if text == "original" {
				return []float32{1, 0}, nil
			}
			return []float32{0, 1}, nil
		}),
		ResidualQueryer: ghTestQueryerFunc(func(_ context.Context, query string, residual []float32) (string, error) {
			queryerCalls++
			if query != "original" {
				t.Fatalf("queryer query = %q, want original", query)
			}
			return "followup", nil
		}),
		MaxHops: 1,
	})
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	if _, err := recipe.Retrieve(context.Background(), recipeQuery()); err != nil {
		t.Fatalf("Hopfield retrieve: %v", err)
	}
	if queryerCalls != 1 || retrieveCalls != 2 {
		t.Fatalf("queryer calls = %d, retrieve calls = %d, want 1 and 2", queryerCalls, retrieveCalls)
	}
}

func TestHopfieldEmbeddingCachePerUniqueChunk(t *testing.T) {
	vectors := ghTestLargeResidualVectors()
	vectors["C"] = []float32{1, 0}
	embedCalls := map[string]int{}
	initial := []Hit{
		hit("a", Public, "A"),
		hit("a", Public, "A changed"),
		hit("b", Public, "B"),
	}
	followup := []Hit{
		hit("a", Internal, "A again"),
		hit("c", Public, "C"),
	}
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		if q.Text == "original" {
			return initial, nil
		}
		return followup, nil
	})
	recipe, err := Hopfield(HopfieldConfig{
		Retriever: r,
		Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
			embedCalls[text]++
			return vectors[text], nil
		}),
		ResidualQueryer: ghTestQueryerFunc(func(context.Context, string, []float32) (string, error) {
			return "followup", nil
		}),
		MaxHops: 2,
	})
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	out, err := recipe.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatalf("Hopfield retrieve: %v", err)
	}
	if !ghTestIDsEqual(out, "a", "b", "c") {
		t.Fatalf("ids = %v, want [a b c]", hitIDs(out))
	}
	a := findHit(out, "a")
	if a.Sensitivity != Internal {
		t.Fatalf("a sensitivity = %v, want worst Internal", a.Sensitivity)
	}
	if a.Text != "A" {
		t.Fatalf("a text = %q, want first-seen A", a.Text)
	}
	if embedCalls["original"] != 1 || embedCalls["A"] != 1 || embedCalls["B"] != 1 || embedCalls["C"] != 1 {
		t.Fatalf("embed calls = %v, want original/A/B/C once each", embedCalls)
	}
	if embedCalls["A changed"] != 0 || embedCalls["A again"] != 0 {
		t.Fatalf("duplicate chunk texts embedded: %v", embedCalls)
	}
	if want := 1.0/61 + 1.0/61; math.Abs(a.Score-want) > 1e-12 {
		t.Fatalf("a score = %v, want %v", a.Score, want)
	}
}

func TestHopfieldInvalidQueryEmbeddings(t *testing.T) {
	for _, tc := range []struct {
		name string
		vec  []float32
	}{
		{name: "empty", vec: nil},
		{name: "zero", vec: []float32{0, 0}},
		{name: "nan", vec: []float32{float32(math.NaN()), 1}},
		{name: "positive inf", vec: []float32{1, float32(math.Inf(1))}},
		{name: "negative inf", vec: []float32{1, float32(math.Inf(-1))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retrieveCalls := 0
			recipe, err := Hopfield(HopfieldConfig{
				Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) {
					retrieveCalls++
					return []Hit{hit("a", Public, "A")}, nil
				}),
				Embedder: ghTestEmbedderFunc(func(context.Context, string) ([]float32, error) {
					return tc.vec, nil
				}),
				ResidualQueryer: ghTestQueryerFunc(func(context.Context, string, []float32) (string, error) {
					return "next", nil
				}),
			})
			if err != nil {
				t.Fatalf("Hopfield config: %v", err)
			}
			if _, err := recipe.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("err = %v, want ErrInvalidQuery", err)
			}
			if retrieveCalls != 0 {
				t.Fatalf("retriever calls = %d, want 0", retrieveCalls)
			}
		})
	}
}

func TestHopfieldInvalidHitEmbeddings(t *testing.T) {
	for _, tc := range []struct {
		name string
		vec  []float32
	}{
		{name: "empty", vec: nil},
		{name: "dimension mismatch", vec: []float32{1, 0, 0}},
		{name: "nan", vec: []float32{float32(math.NaN()), 0}},
		{name: "inf", vec: []float32{0, float32(math.Inf(1))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queryerCalls := 0
			recipe, err := Hopfield(HopfieldConfig{
				Retriever: ghTestRetriever(hit("a", Public, "A")),
				Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
					if text == "original" {
						return []float32{1, 0}, nil
					}
					return tc.vec, nil
				}),
				ResidualQueryer: ghTestQueryerFunc(func(context.Context, string, []float32) (string, error) {
					queryerCalls++
					return "next", nil
				}),
			})
			if err != nil {
				t.Fatalf("Hopfield config: %v", err)
			}
			if _, err := recipe.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("err = %v, want ErrInvalidQuery", err)
			}
			if queryerCalls != 0 {
				t.Fatalf("queryer calls = %d, want 0", queryerCalls)
			}
		})
	}
}

func TestHopfieldFollowUpQueryValidation(t *testing.T) {
	vectors := ghTestLargeResidualVectors()
	for _, tc := range []struct {
		name      string
		maxHops   int
		maxBytes  int
		queryer   func(call int) string
		wantError error
	}{
		{
			name: "repeated original query",
			queryer: func(int) string {
				return "original"
			},
			wantError: ErrInvalidQuery,
		},
		{
			name: "repeated follow-up query",
			queryer: func(int) string {
				return "followup"
			},
			wantError: ErrInvalidQuery,
		},
		{
			name: "empty follow-up",
			queryer: func(int) string {
				return "   "
			},
			wantError: ErrInvalidQuery,
		},
		{
			name:     "oversized follow-up",
			maxBytes: 8,
			queryer: func(int) string {
				return strings.Repeat("x", 9)
			},
			wantError: ErrBudget,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queryerCalls := 0
			recipe, err := Hopfield(HopfieldConfig{
				Retriever: ghTestRetriever(hit("a", Public, "A")),
				Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
					return vectors[text], nil
				}),
				ResidualQueryer: ghTestQueryerFunc(func(context.Context, string, []float32) (string, error) {
					queryerCalls++
					return tc.queryer(queryerCalls), nil
				}),
				MaxHops:       tc.maxHops,
				MaxQueryBytes: tc.maxBytes,
			})
			if err != nil {
				t.Fatalf("Hopfield config: %v", err)
			}
			if _, err := recipe.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, tc.wantError) {
				t.Fatalf("err = %v, want %v", err, tc.wantError)
			}
		})
	}
}

func TestHopfieldPortErrorsWrapped(t *testing.T) {
	boom := errors.New("boom")
	vectors := ghTestLargeResidualVectors()
	for _, tc := range []struct {
		name     string
		retrieve func(context.Context, Query) ([]Hit, error)
		embed    func(context.Context, string) ([]float32, error)
		query    func(context.Context, string, []float32) (string, error)
	}{
		{
			name: "query embed error",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			},
			embed: func(_ context.Context, text string) ([]float32, error) {
				if text == "original" {
					return nil, boom
				}
				return vectors[text], nil
			},
			query: func(context.Context, string, []float32) (string, error) { return "next", nil },
		},
		{
			name: "hit embed error",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			},
			embed: func(_ context.Context, text string) ([]float32, error) {
				if text != "original" {
					return nil, boom
				}
				return vectors[text], nil
			},
			query: func(context.Context, string, []float32) (string, error) { return "next", nil },
		},
		{
			name: "initial retriever error",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return nil, boom
			},
			embed: func(_ context.Context, text string) ([]float32, error) {
				return vectors[text], nil
			},
			query: func(context.Context, string, []float32) (string, error) { return "next", nil },
		},
		{
			name: "follow-up retriever error",
			retrieve: func(_ context.Context, q Query) ([]Hit, error) {
				if q.Text == "original" {
					return []Hit{hit("a", Public, "A")}, nil
				}
				return nil, boom
			},
			embed: func(_ context.Context, text string) ([]float32, error) {
				return vectors[text], nil
			},
			query: func(context.Context, string, []float32) (string, error) { return "followup", nil },
		},
		{
			name: "queryer error",
			retrieve: func(context.Context, Query) ([]Hit, error) {
				return []Hit{hit("a", Public, "A")}, nil
			},
			embed: func(_ context.Context, text string) ([]float32, error) {
				return vectors[text], nil
			},
			query: func(context.Context, string, []float32) (string, error) { return "", boom },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recipe, err := Hopfield(HopfieldConfig{
				Retriever:       retrieverFunc(tc.retrieve),
				Embedder:        ghTestEmbedderFunc(tc.embed),
				ResidualQueryer: ghTestQueryerFunc(tc.query),
			})
			if err != nil {
				t.Fatalf("Hopfield config: %v", err)
			}
			if _, err := recipe.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, boom) {
				t.Fatalf("err = %v, want wrapped boom", err)
			}
		})
	}
}

func TestHopfieldConfigErrorsAndDefaults(t *testing.T) {
	base := ghTestValidHopfieldConfig()
	cases := []struct {
		name   string
		mutate func(*HopfieldConfig)
	}{
		{name: "missing retriever", mutate: func(c *HopfieldConfig) { c.Retriever = nil }},
		{name: "missing embedder", mutate: func(c *HopfieldConfig) { c.Embedder = nil }},
		{name: "missing queryer", mutate: func(c *HopfieldConfig) { c.ResidualQueryer = nil }},
		{name: "negative max hops", mutate: func(c *HopfieldConfig) { c.MaxHops = -1 }},
		{name: "negative rrf k", mutate: func(c *HopfieldConfig) { c.RRFK = -1 }},
		{name: "negative max query bytes", mutate: func(c *HopfieldConfig) { c.MaxQueryBytes = -1 }},
		{name: "negative threshold", mutate: func(c *HopfieldConfig) { c.ResidualThreshold = -0.1 }},
		{name: "nan threshold", mutate: func(c *HopfieldConfig) { c.ResidualThreshold = math.NaN() }},
		{name: "inf threshold", mutate: func(c *HopfieldConfig) { c.ResidualThreshold = math.Inf(1) }},
		{name: "negative inf threshold", mutate: func(c *HopfieldConfig) { c.ResidualThreshold = math.Inf(-1) }},
		{name: "negative beta", mutate: func(c *HopfieldConfig) { c.Beta = -0.1 }},
		{name: "nan beta", mutate: func(c *HopfieldConfig) { c.Beta = math.NaN() }},
		{name: "inf beta", mutate: func(c *HopfieldConfig) { c.Beta = math.Inf(1) }},
		{name: "negative inf beta", mutate: func(c *HopfieldConfig) { c.Beta = math.Inf(-1) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if _, err := Hopfield(cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}

	t.Run("zero defaults max hops and rrf k", func(t *testing.T) {
		vectors := ghTestLargeResidualVectors()
		retrieveCalls := 0
		queryerCalls := 0
		recipe, err := Hopfield(HopfieldConfig{
			Retriever: retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
				retrieveCalls++
				return []Hit{hit("a", Public, "A")}, nil
			}),
			Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
				return vectors[text], nil
			}),
			ResidualQueryer: ghTestQueryerFunc(func(_ context.Context, query string, residual []float32) (string, error) {
				queryerCalls++
				if query != "original" {
					t.Fatalf("queryer query = %q, want original on every hop", query)
				}
				return fmt.Sprintf("followup-%d", queryerCalls), nil
			}),
		})
		if err != nil {
			t.Fatalf("default Hopfield config rejected: %v", err)
		}
		out, err := recipe.Retrieve(context.Background(), recipeQuery())
		if err != nil {
			t.Fatalf("Hopfield retrieve: %v", err)
		}
		if queryerCalls != 2 || retrieveCalls != 3 {
			t.Fatalf("queryer calls = %d, retrieve calls = %d, want default MaxHops 2 and 3 retrievals", queryerCalls, retrieveCalls)
		}
		if len(out) != 1 || out[0].ChunkID != "a" {
			t.Fatalf("out = %v, want [a]", hitIDs(out))
		}
		if want := 3.0 / 61; math.Abs(out[0].Score-want) > 1e-12 {
			t.Fatalf("score = %v, want %v (default rrf k 60)", out[0].Score, want)
		}
	})
}

func TestHopfieldSecretsNeverEmbeddedOrReturned(t *testing.T) {
	vectors := map[string][]float32{
		"original": {1, 0},
		"A":        {0, 1},
		"B":        {0, 1},
	}
	secretEmbedded := false
	embedCalls := map[string]int{}
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		if q.Text == "original" {
			return []Hit{hit("a", Public, "A"), hit("s1", Secret, "SECRET-1")}, nil
		}
		return []Hit{hit("s2", Secret, "SECRET-2"), hit("b", Public, "B")}, nil
	})
	recipe, err := Hopfield(HopfieldConfig{
		Retriever: r,
		Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
			embedCalls[text]++
			if strings.HasPrefix(text, "SECRET") {
				secretEmbedded = true
			}
			return vectors[text], nil
		}),
		ResidualQueryer: ghTestQueryerFunc(func(context.Context, string, []float32) (string, error) {
			return "followup", nil
		}),
		MaxHops: 1,
	})
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	out, err := recipe.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatalf("Hopfield retrieve: %v", err)
	}
	if secretEmbedded {
		t.Fatalf("secret text was embedded: %v", embedCalls)
	}
	for _, text := range []string{"SECRET-1", "SECRET-2"} {
		if embedCalls[text] != 0 {
			t.Fatalf("secret %q embedded", text)
		}
	}
	if !ghTestIDsEqual(out, "a", "b") {
		t.Fatalf("ids = %v, want [a b]", hitIDs(out))
	}
	for _, h := range out {
		if h.Sensitivity == Secret || strings.HasPrefix(h.ChunkID, "s") {
			t.Fatalf("secret hit leaked: %+v", h)
		}
	}
}

func TestHopfieldDoesNotMutateInternalResidual(t *testing.T) {
	vectors := map[string][]float32{
		"original": {1, 0},
		"A":        {0, 1},
	}
	queryerCalls := 0
	recipe, err := Hopfield(HopfieldConfig{
		Retriever: ghTestRetriever(hit("a", Public, "A")),
		Embedder: ghTestEmbedderFunc(func(_ context.Context, text string) ([]float32, error) {
			return vectors[text], nil
		}),
		ResidualQueryer: ghTestQueryerFunc(func(_ context.Context, _ string, residual []float32) (string, error) {
			queryerCalls++
			for i := range residual {
				residual[i] = 999
			}
			return "followup", nil
		}),
		MaxHops: 2,
	})
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	if _, err := recipe.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrInvalidQuery) {
		// Second hop sees the same residual, calls the queryer again and gets a
		// repeated follow-up query. Mutation of the first copy must not change
		// the internal query vector or residual.
		t.Fatalf("err = %v, want ErrInvalidQuery for repeated query", err)
	}
	if queryerCalls != 2 {
		t.Fatalf("queryer calls = %d, want 2", queryerCalls)
	}
}

func TestHopfieldNilContextAndQueryValidation(t *testing.T) {
	cfg := ghTestValidHopfieldConfig()
	recipe, err := Hopfield(cfg)
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	var nilCtx context.Context
	if _, err := recipe.Retrieve(nilCtx, recipeQuery()); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("nil context err = %v, want ErrInvalidQuery", err)
	}
	q := recipeQuery()
	q.Text = "   "
	if _, err := recipe.Retrieve(context.Background(), q); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("empty query err = %v, want ErrInvalidQuery", err)
	}
	budgetRecipe, err := Hopfield(HopfieldConfig{
		Retriever:       cfg.Retriever,
		Embedder:        cfg.Embedder,
		ResidualQueryer: cfg.ResidualQueryer,
		MaxQueryBytes:   4,
	})
	if err != nil {
		t.Fatalf("Hopfield config: %v", err)
	}
	q = recipeQuery()
	q.Text = "12345"
	if _, err := budgetRecipe.Retrieve(context.Background(), q); !errors.Is(err, ErrBudget) {
		t.Fatalf("oversized query err = %v, want ErrBudget", err)
	}
}
