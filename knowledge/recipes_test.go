package knowledge

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
)

type rewriterFunc func(context.Context, string) (string, error)

func (f rewriterFunc) Rewrite(ctx context.Context, query string) (string, error) {
	return f(ctx, query)
}

type generatorFunc func(context.Context, string) (string, error)

func (f generatorFunc) Hypothesize(ctx context.Context, query string) (string, error) {
	return f(ctx, query)
}

type decomposerFunc func(context.Context, string) ([]string, error)

func (f decomposerFunc) Decompose(ctx context.Context, query string) ([]string, error) {
	return f(ctx, query)
}

type fetcherFunc func(context.Context, Query, []string) ([]Hit, error)

func (f fetcherFunc) FetchParents(ctx context.Context, q Query, parentIDs []string) ([]Hit, error) {
	return f(ctx, q, parentIDs)
}

func recipeQuery() Query {
	return Query{Text: "original", Collection: "kb", TopK: 5, Principal: testPrincipal()}
}

func queriesEqual(a, b Query) bool {
	return a.Text == b.Text && a.Collection == b.Collection && a.TopK == b.TopK &&
		a.Principal.UserID == b.Principal.UserID && a.Principal.Tenant == b.Principal.Tenant &&
		slices.Equal(a.Principal.Roles, b.Principal.Roles)
}

func TestRewriteRecipeFusesOriginalAndRewritten(t *testing.T) {
	var gotQueries []Query
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		gotQueries = append(gotQueries, q)
		switch q.Text {
		case "original":
			return []Hit{hit("a", Public, "A"), hit("b", Public, "B")}, nil
		case "rewritten":
			return []Hit{hit("b", Internal, "B2"), hit("c", Public, "C")}, nil
		default:
			return nil, errors.New("unexpected query")
		}
	})
	rewriteCalls := 0
	rewriter := rewriterFunc(func(_ context.Context, query string) (string, error) {
		rewriteCalls++
		if query != "original" {
			t.Fatalf("rewriter query = %q, want original", query)
		}
		return "rewritten", nil
	})
	r, err := Rewrite(RewriteConfig{Retriever: retriever, Rewriter: rewriter, KeepOriginal: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if rewriteCalls != 1 {
		t.Fatalf("rewrite calls = %d, want 1", rewriteCalls)
	}
	if len(gotQueries) != 2 {
		t.Fatalf("retriever calls = %d, want 2", len(gotQueries))
	}
	if gotQueries[0].Text != "original" || gotQueries[1].Text != "rewritten" {
		t.Fatalf("retriever texts = %q, %q", gotQueries[0].Text, gotQueries[1].Text)
	}
	for _, q := range gotQueries {
		wantQ := recipeQuery()
		wantQ.Text = q.Text
		if !queriesEqual(q, wantQ) {
			t.Fatalf("retriever query changed = %+v", q)
		}
	}
	if gotIDs := hitIDs(got); !slices.Equal(gotIDs, []string{"b", "a", "c"}) {
		t.Fatalf("order = %v, want [b a c]", gotIDs)
	}
	k := 60.0
	want := map[string]float64{
		"b": 1/(k+2) + 1/(k+1),
		"a": 1 / (k + 1),
		"c": 1 / (k + 2),
	}
	for id, score := range want {
		if math.Abs(findHit(got, id).Score-score) > 1e-12 {
			t.Fatalf("%s score = %v, want %v", id, findHit(got, id).Score, score)
		}
	}
	if findHit(got, "b").Sensitivity != Internal {
		t.Fatalf("b sensitivity = %v, want Internal", findHit(got, "b").Sensitivity)
	}
}

func TestRewriteRecipeConfigAndValidation(t *testing.T) {
	retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	rewriter := rewriterFunc(func(context.Context, string) (string, error) { return "rewritten", nil })
	badConfigs := []RewriteConfig{
		{Rewriter: rewriter},
		{Retriever: retriever},
		{Retriever: retriever, Rewriter: rewriter, RRFK: -1},
		{Retriever: retriever, Rewriter: rewriter, MaxQueries: -1},
		{Retriever: retriever, Rewriter: rewriter, MaxQueryBytes: -1},
	}
	for i, cfg := range badConfigs {
		if _, err := Rewrite(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("config %d err = %v, want ErrInvalidConfig", i, err)
		}
	}

	var retrieverCalls, rewriterCalls int
	var gotTexts []string
	okRetriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		retrieverCalls++
		gotTexts = append(gotTexts, q.Text)
		return []Hit{hit("a", Public, "A")}, nil
	})
	okRewriter := rewriterFunc(func(_ context.Context, query string) (string, error) {
		rewriterCalls++
		return "rewritten", nil
	})

	// Without KeepOriginal only the rewritten query runs.
	r, err := Rewrite(RewriteConfig{Retriever: okRetriever, Rewriter: okRewriter})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotTexts, []string{"rewritten"}) || retrieverCalls != 1 {
		t.Fatalf("calls = %v (%d)", gotTexts, retrieverCalls)
	}

	// An identical rewrite is deduplicated and does not spend a second query.
	retrieverCalls, gotTexts = 0, nil
	same := rewriterFunc(func(context.Context, string) (string, error) { return "original", nil })
	r, err = Rewrite(RewriteConfig{
		Retriever: okRetriever, Rewriter: same, KeepOriginal: true, MaxQueries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); err != nil {
		t.Fatal(err)
	}
	if retrieverCalls != 1 || !slices.Equal(gotTexts, []string{"original"}) {
		t.Fatalf("dedupe calls = %v (%d)", gotTexts, retrieverCalls)
	}

	// KeepOriginal needs two query slots.
	retrieverCalls = 0
	r, err = Rewrite(RewriteConfig{
		Retriever: okRetriever, Rewriter: okRewriter, KeepOriginal: true, MaxQueries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("max queries err = %v, want ErrBudget", err)
	}
	if retrieverCalls != 0 {
		t.Fatalf("retriever calls = %d, want 0", retrieverCalls)
	}

	// Input query budget is checked before the port is called.
	rewriterCalls = 0
	r, err = Rewrite(RewriteConfig{Retriever: okRetriever, Rewriter: okRewriter, MaxQueryBytes: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("long input err = %v, want ErrBudget", err)
	}
	if rewriterCalls != 0 {
		t.Fatalf("rewriter calls = %d, want 0", rewriterCalls)
	}

	rewritePortErr := errors.New("port failed")
	tests := []struct {
		name     string
		rewriter QueryRewriter
		q        Query
		ctx      context.Context
		want     error
		wantErr  error
	}{
		{
			name: "port error", ctx: context.Background(), q: recipeQuery(), wantErr: rewritePortErr,
			rewriter: rewriterFunc(func(context.Context, string) (string, error) {
				return "", rewritePortErr
			}),
		},
		{
			name: "empty output", ctx: context.Background(), q: recipeQuery(), want: ErrInvalidQuery,
			rewriter: rewriterFunc(func(context.Context, string) (string, error) { return "  ", nil }),
		},
		{
			name: "output budget", ctx: context.Background(), q: recipeQuery(), want: ErrBudget,
			rewriter: rewriterFunc(func(context.Context, string) (string, error) {
				return strings.Repeat("x", 11), nil
			}),
		},
		{
			name: "nil context", ctx: nil, q: recipeQuery(), want: ErrInvalidQuery,
			rewriter: rewriterFunc(func(context.Context, string) (string, error) { return "ok", nil }),
		},
		{
			name: "blank query", ctx: context.Background(), q: Query{Text: " ", Collection: "kb", Principal: testPrincipal()}, want: ErrInvalidQuery,
			rewriter: rewriterFunc(func(context.Context, string) (string, error) { return "ok", nil }),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Rewrite(RewriteConfig{Retriever: okRetriever, Rewriter: tc.rewriter, MaxQueryBytes: 10})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Retrieve(tc.ctx, tc.q)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	// A failing retriever is reported, never swallowed.
	retrieverErr := errors.New("retriever failed")
	failing := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, retrieverErr })
	r, err = Rewrite(RewriteConfig{Retriever: failing, Rewriter: okRewriter})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, retrieverErr) {
		t.Fatalf("retriever err = %v, want wrapped retriever error", err)
	}
}

func TestHyDERecipeUsesHypotheticalDocumentWithBudget(t *testing.T) {
	var gotTexts []string
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		gotTexts = append(gotTexts, q.Text)
		if q.Text == "hypothetical" {
			return []Hit{hit("h", Internal, "H")}, nil
		}
		return []Hit{hit("o", Public, "O")}, nil
	})
	generatorCalls := 0
	generator := generatorFunc(func(_ context.Context, query string) (string, error) {
		generatorCalls++
		if query != "original" {
			t.Fatalf("generator query = %q", query)
		}
		return "hypothetical", nil
	})

	if _, err := HyDE(HyDEConfig{Generator: generator}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil retriever err = %v", err)
	}
	if _, err := HyDE(HyDEConfig{Retriever: retriever}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil generator err = %v", err)
	}
	if _, err := HyDE(HyDEConfig{Retriever: retriever, Generator: generator, RRFK: -1}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative rrf err = %v", err)
	}
	if _, err := HyDE(HyDEConfig{Retriever: retriever, Generator: generator, MaxDocumentBytes: -1}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative doc bytes err = %v", err)
	}

	r, err := HyDE(HyDEConfig{Retriever: retriever, Generator: generator, KeepOriginal: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if generatorCalls != 1 {
		t.Fatalf("generator calls = %d, want 1", generatorCalls)
	}
	if !slices.Equal(gotTexts, []string{"original", "hypothetical"}) {
		t.Fatalf("retriever texts = %v", gotTexts)
	}
	if len(got) != 2 {
		t.Fatalf("hits = %v, want 2", hitIDs(got))
	}

	// Without KeepOriginal only the hypothetical document is queried.
	gotTexts = nil
	r, err = HyDE(HyDEConfig{Retriever: retriever, Generator: generator})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotTexts, []string{"hypothetical"}) {
		t.Fatalf("retriever texts = %v, want [hypothetical]", gotTexts)
	}

	portErr := errors.New("generator failed")
	for _, tc := range []struct {
		name      string
		generator HypotheticalGenerator
		maxDoc    int
		query     Query
		ctx       context.Context
		want      error
	}{
		{name: "port error", generator: generatorFunc(func(context.Context, string) (string, error) { return "", portErr }), want: portErr, ctx: context.Background(), query: recipeQuery()},
		{name: "empty document", generator: generatorFunc(func(context.Context, string) (string, error) { return " ", nil }), want: ErrInvalidQuery, ctx: context.Background(), query: recipeQuery()},
		{name: "document budget", generator: generatorFunc(func(context.Context, string) (string, error) { return "12345", nil }), maxDoc: 4, want: ErrBudget, ctx: context.Background(), query: recipeQuery()},
		{name: "nil context", generator: generator, want: ErrInvalidQuery, ctx: nil, query: recipeQuery()},
		{name: "blank query", generator: generator, want: ErrInvalidQuery, ctx: context.Background(), query: Query{Text: " ", Collection: "kb", Principal: testPrincipal()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := HyDE(HyDEConfig{Retriever: retriever, Generator: tc.generator, MaxDocumentBytes: tc.maxDoc})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Retrieve(tc.ctx, tc.query)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDecomposeRecipeFusesSubqueries(t *testing.T) {
	var gotTexts []string
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		gotTexts = append(gotTexts, q.Text)
		return []Hit{hit(q.Text, Public, q.Text)}, nil
	})
	decomposeCalls := 0
	decomposer := decomposerFunc(func(_ context.Context, query string) ([]string, error) {
		decomposeCalls++
		if query != "original" {
			t.Fatalf("decomposer query = %q", query)
		}
		return []string{"sub1", "sub1", "sub2"}, nil
	})
	r, err := Decompose(DecomposeConfig{
		Retriever: retriever, Decomposer: decomposer, KeepOriginal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if decomposeCalls != 1 {
		t.Fatalf("decompose calls = %d, want 1", decomposeCalls)
	}
	if !slices.Equal(gotTexts, []string{"original", "sub1", "sub2"}) {
		t.Fatalf("retriever texts = %v", gotTexts)
	}
	if len(got) != 3 {
		t.Fatalf("hits = %v, want 3", hitIDs(got))
	}
	for _, id := range []string{"original", "sub1", "sub2"} {
		if findHit(got, id).ChunkID != id {
			t.Fatalf("missing fused hit %q in %v", id, hitIDs(got))
		}
	}

	gotTexts = nil
	noOriginal, err := Decompose(DecomposeConfig{Retriever: retriever, Decomposer: decomposer})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noOriginal.Retrieve(context.Background(), recipeQuery()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotTexts, []string{"sub1", "sub2"}) {
		t.Fatalf("retriever texts = %v, want [sub1 sub2]", gotTexts)
	}

	for _, cfg := range []DecomposeConfig{
		{Decomposer: decomposer},
		{Retriever: retriever},
		{Retriever: retriever, Decomposer: decomposer, RRFK: -1},
		{Retriever: retriever, Decomposer: decomposer, MaxSubqueries: -1},
		{Retriever: retriever, Decomposer: decomposer, MaxQueryBytes: -1},
	} {
		if _, err := Decompose(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("config err = %v, want ErrInvalidConfig", err)
		}
	}

	portErr := errors.New("decomposer failed")
	for _, tc := range []struct {
		name       string
		decomposer QueryDecomposer
		maxSubs    int
		maxQuery   int
		query      Query
		ctx        context.Context
		want       error
	}{
		{name: "port error", decomposer: decomposerFunc(func(context.Context, string) ([]string, error) { return nil, portErr }), want: portErr, ctx: context.Background(), query: recipeQuery()},
		{name: "no subqueries", decomposer: decomposerFunc(func(context.Context, string) ([]string, error) { return nil, nil }), want: ErrInvalidQuery, ctx: context.Background(), query: recipeQuery()},
		{name: "empty subquery", decomposer: decomposerFunc(func(context.Context, string) ([]string, error) { return []string{"sub1", " "}, nil }), want: ErrInvalidQuery, ctx: context.Background(), query: recipeQuery()},
		{name: "too many subqueries", decomposer: decomposerFunc(func(context.Context, string) ([]string, error) { return []string{"a", "b"}, nil }), maxSubs: 1, want: ErrBudget, ctx: context.Background(), query: recipeQuery()},
		{name: "subquery budget", decomposer: decomposerFunc(func(context.Context, string) ([]string, error) { return []string{"12345"}, nil }), maxQuery: 4, want: ErrBudget, ctx: context.Background(), query: recipeQuery()},
		{name: "nil context", decomposer: decomposer, want: ErrInvalidQuery, ctx: nil, query: recipeQuery()},
		{name: "blank query", decomposer: decomposer, want: ErrInvalidQuery, ctx: context.Background(), query: Query{Text: " ", Collection: "kb", Principal: testPrincipal()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Decompose(DecomposeConfig{
				Retriever: retriever, Decomposer: tc.decomposer,
				MaxSubqueries: tc.maxSubs, MaxQueryBytes: tc.maxQuery,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Retrieve(tc.ctx, tc.query)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRecipesValidateHitsAndNeverDowngradeSensitivity(t *testing.T) {
	recipes := []struct {
		name  string
		build func(Retriever) (Retriever, error)
	}{
		{
			name: "Rewrite",
			build: func(r Retriever) (Retriever, error) {
				return Rewrite(RewriteConfig{
					Retriever: r, KeepOriginal: true,
					Rewriter: rewriterFunc(func(context.Context, string) (string, error) { return "rewritten", nil }),
				})
			},
		},
		{
			name: "HyDE",
			build: func(r Retriever) (Retriever, error) {
				return HyDE(HyDEConfig{
					Retriever: r, KeepOriginal: true,
					Generator: generatorFunc(func(context.Context, string) (string, error) { return "doc", nil }),
				})
			},
		},
		{
			name: "Decompose",
			build: func(r Retriever) (Retriever, error) {
				return Decompose(DecomposeConfig{
					Retriever: r, KeepOriginal: true,
					Decomposer: decomposerFunc(func(context.Context, string) ([]string, error) { return []string{"sub"}, nil }),
				})
			},
		},
	}
	badHits := []struct {
		name string
		hits []Hit
		want error
	}{
		{name: "tenant mismatch", hits: []Hit{{ChunkID: "c1", TenantID: "t2", Text: "x", Sensitivity: Public}}, want: ErrTenantMismatch},
		{name: "unclassified", hits: []Hit{{ChunkID: "c1", TenantID: "t1", Text: "x"}}, want: ErrUnclassified},
		{name: "invalid sensitivity", hits: []Hit{{ChunkID: "c1", TenantID: "t1", Text: "x", Sensitivity: Secret + 1}}, want: ErrUnclassified},
		{name: "missing chunk id", hits: []Hit{{TenantID: "t1", Text: "x", Sensitivity: Public}}, want: ErrInvalidQuery},
	}
	for _, recipe := range recipes {
		for _, tc := range badHits {
			t.Run(recipe.name+"/"+tc.name, func(t *testing.T) {
				r, err := recipe.build(retrieverFunc(func(context.Context, Query) ([]Hit, error) { return tc.hits, nil }))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
		t.Run(recipe.name+"/secret never downgraded", func(t *testing.T) {
			r, err := recipe.build(retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
				if q.Text == "original" {
					return []Hit{hit("s", Secret, "secret")}, nil
				}
				return []Hit{hit("s", Public, "public duplicate")}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.Retrieve(context.Background(), recipeQuery())
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].ChunkID != "s" || got[0].Sensitivity != Secret {
				t.Fatalf("fused hits = %+v, want one Secret hit", got)
			}
		})
	}
}

func TestParentChildRecipeFetchesParentsOnceAndDeduplicates(t *testing.T) {
	children := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "child 1", Sensitivity: Public},
		{ChunkID: "c2", TenantID: "t1", Text: "child 2", Sensitivity: Public},
		{ChunkID: "c3", ParentID: "p2", TenantID: "t1", Text: "child 3", Sensitivity: Public},
		{ChunkID: "c4", ParentID: "p1", TenantID: "t1", Text: "child 4", Sensitivity: Public},
	}
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		if !queriesEqual(q, recipeQuery()) {
			t.Fatalf("retriever query = %+v", q)
		}
		return children, nil
	})
	var fetchCalls int
	var gotIDs []string
	var gotQuery Query
	fetcher := fetcherFunc(func(_ context.Context, q Query, ids []string) ([]Hit, error) {
		fetchCalls++
		gotQuery = q
		gotIDs = slices.Clone(ids)
		return []Hit{
			{ChunkID: "p2", TenantID: "t1", Text: "parent 2", Sensitivity: Public},
			{ChunkID: "p1", TenantID: "t1", Text: "parent 1", Sensitivity: Public},
		}, nil
	})
	r, err := ParentChild(ParentChildConfig{Retriever: retriever, Fetcher: fetcher})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if fetchCalls != 1 {
		t.Fatalf("fetch calls = %d, want 1", fetchCalls)
	}
	if !slices.Equal(gotIDs, []string{"p1", "p2"}) {
		t.Fatalf("requested parent ids = %v, want [p1 p2]", gotIDs)
	}
	if !queriesEqual(gotQuery, recipeQuery()) {
		t.Fatalf("fetcher query = %+v, want %+v", gotQuery, recipeQuery())
	}
	if gotIDsOut := hitIDs(got); !slices.Equal(gotIDsOut, []string{"p1", "c2", "p2"}) {
		t.Fatalf("hits = %v, want [p1 c2 p2]", gotIDsOut)
	}
	if findHit(got, "p1").Text != "parent 1" || findHit(got, "p2").Text != "parent 2" {
		t.Fatalf("parent texts = %+v", got)
	}

	// Hits without ParentID pass through without calling the fetcher.
	plain := []Hit{{ChunkID: "c1", TenantID: "t1", Text: "plain", Sensitivity: Internal}}
	notCalled := 0
	noParents, err := ParentChild(ParentChildConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return plain, nil }),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			notCalled++
			return nil, errors.New("must not be called")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err = noParents.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if notCalled != 0 {
		t.Fatalf("fetcher calls = %d, want 0", notCalled)
	}
	if len(got) != 1 || got[0].ChunkID != "c1" || got[0].Sensitivity != Internal {
		t.Fatalf("plain hits = %+v", got)
	}
}

func TestParentChildRecipeNeverLowersSensitivity(t *testing.T) {
	r, err := ParentChild(ParentChildConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return []Hit{
				{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "c1", Sensitivity: Internal},
				{ChunkID: "c2", ParentID: "p2", TenantID: "t1", Text: "c2", Sensitivity: Secret},
				{ChunkID: "c3", ParentID: "p3", TenantID: "t1", Text: "c3", Sensitivity: Public},
			}, nil
		}),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			return []Hit{
				{ChunkID: "p1", TenantID: "t1", Text: "p1", Sensitivity: Public},
				{ChunkID: "p2", TenantID: "t1", Text: "p2", Sensitivity: Public},
				{ChunkID: "p3", TenantID: "t1", Text: "p3", Sensitivity: Secret},
			}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Sensitivity{"p1": Internal, "p2": Secret, "p3": Secret}
	for id, sens := range want {
		if gotSens := findHit(got, id).Sensitivity; gotSens != sens {
			t.Fatalf("%s sensitivity = %v, want %v", id, gotSens, sens)
		}
	}
}

func TestParentChildRecipeErrorsAndBudgets(t *testing.T) {
	children := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "c1", Sensitivity: Public},
		{ChunkID: "c2", ParentID: "p2", TenantID: "t1", Text: "c2", Sensitivity: Public},
	}
	baseRetriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return children, nil })
	baseFetcher := fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
		return []Hit{
			{ChunkID: "p1", TenantID: "t1", Text: "parent 1", Sensitivity: Public},
			{ChunkID: "p2", TenantID: "t1", Text: "parent 2", Sensitivity: Public},
		}, nil
	})

	if _, err := ParentChild(ParentChildConfig{Fetcher: baseFetcher}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil retriever err = %v", err)
	}
	if _, err := ParentChild(ParentChildConfig{Retriever: baseRetriever}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil fetcher err = %v", err)
	}
	for _, cfg := range []ParentChildConfig{
		{Retriever: baseRetriever, Fetcher: baseFetcher, MaxParents: -1},
		{Retriever: baseRetriever, Fetcher: baseFetcher, MaxParentBytes: -1},
	} {
		if _, err := ParentChild(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("negative limit err = %v", err)
		}
	}

	retrieverErr := errors.New("retriever failed")
	r, err := ParentChild(ParentChildConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, retrieverErr }),
		Fetcher:   baseFetcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, retrieverErr) {
		t.Fatalf("retriever err = %v, want wrapped", err)
	}

	fetcherErr := errors.New("fetcher failed")
	r, err = ParentChild(ParentChildConfig{
		Retriever: baseRetriever,
		Fetcher:   fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) { return nil, fetcherErr }),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, fetcherErr) {
		t.Fatalf("fetcher err = %v, want wrapped", err)
	}

	// Too many parents fails before the fetcher is called.
	fetchCalls := 0
	r, err = ParentChild(ParentChildConfig{
		Retriever: baseRetriever,
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			fetchCalls++
			return baseFetcher(context.Background(), Query{}, nil)
		}),
		MaxParents: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("max parents err = %v, want ErrBudget", err)
	}
	if fetchCalls != 0 {
		t.Fatalf("fetcher calls = %d, want 0", fetchCalls)
	}

	r, err = ParentChild(ParentChildConfig{Retriever: baseRetriever, Fetcher: baseFetcher, MaxParentBytes: 15})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("parent bytes err = %v, want ErrBudget", err)
	}

	badChild := []Hit{{ChunkID: "c1", ParentID: "p1", TenantID: "t2", Text: "c1", Sensitivity: Public}}
	r, err = ParentChild(ParentChildConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return badChild, nil }),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			fetchCalls++
			return baseFetcher(context.Background(), Query{}, nil)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("child tenant err = %v, want ErrTenantMismatch", err)
	}
	if fetchCalls != 0 {
		t.Fatalf("fetcher called for invalid child: %d", fetchCalls)
	}

	singleChild := []Hit{{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "c1", Sensitivity: Public}}
	for _, tc := range []struct {
		name   string
		parent []Hit
		want   error
	}{
		{name: "missing parent", parent: nil, want: ErrInvalidQuery},
		{name: "unknown parent", parent: []Hit{{ChunkID: "p9", TenantID: "t1", Text: "p9", Sensitivity: Public}}, want: ErrInvalidQuery},
		{name: "duplicate parent", parent: []Hit{
			{ChunkID: "p1", TenantID: "t1", Text: "p1", Sensitivity: Public},
			{ChunkID: "p1", TenantID: "t1", Text: "p1 again", Sensitivity: Public},
		}, want: ErrInvalidQuery},
		{name: "foreign parent", parent: []Hit{{ChunkID: "p1", TenantID: "t2", Text: "p1", Sensitivity: Public}}, want: ErrTenantMismatch},
		{name: "unclassified parent", parent: []Hit{{ChunkID: "p1", TenantID: "t1", Text: "p1"}}, want: ErrUnclassified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ParentChild(ParentChildConfig{
				Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return singleChild, nil }),
				Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
					return tc.parent, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	r, err = ParentChild(ParentChildConfig{Retriever: baseRetriever, Fetcher: baseFetcher})
	if err != nil {
		t.Fatal(err)
	}
	var nilCtx context.Context
	if _, err := r.Retrieve(nilCtx, recipeQuery()); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("nil context err = %v, want ErrInvalidQuery", err)
	}
}

func TestRecipeLimitsAreDefaultsWhenZero(t *testing.T) {
	retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{hit("a", Public, "A")}, nil
	})
	if _, err := Rewrite(RewriteConfig{
		Retriever: retriever,
		Rewriter:  rewriterFunc(func(context.Context, string) (string, error) { return "rewritten", nil }),
	}); err != nil {
		t.Fatalf("default rewrite config rejected: %v", err)
	}
	if _, err := Decompose(DecomposeConfig{
		Retriever:  retriever,
		Decomposer: decomposerFunc(func(context.Context, string) ([]string, error) { return []string{"sub"}, nil }),
	}); err != nil {
		t.Fatalf("default decompose config rejected: %v", err)
	}
	if _, err := HyDE(HyDEConfig{
		Retriever: retriever,
		Generator: generatorFunc(func(context.Context, string) (string, error) { return "doc", nil }),
	}); err != nil {
		t.Fatalf("default hyde config rejected: %v", err)
	}
	if _, err := ParentChild(ParentChildConfig{
		Retriever: retriever,
		Fetcher:   fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) { return nil, nil }),
	}); err != nil {
		t.Fatalf("default parent-child config rejected: %v", err)
	}
	// Query text must not be silently trimmed by validation.
	if err := validateRecipeQuery(context.Background(), strings.Repeat("x", defaultMaxQueryBytes+1), defaultMaxQueryBytes); !errors.Is(err, ErrBudget) {
		t.Fatalf("default query byte limit err = %v", err)
	}
}
