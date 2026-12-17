package lab

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/KirillYuzh/Gobellim/knowledge"
)

var w2cRustAnchors = []string{
	"raw pointer types",
	"lifetime elision",
	"macro_rules repetition",
	"closure expressions",
	"match expressions",
	"trait objects",
	"undefined behavior",
	"modules and items",
	"operator expressions",
	"function signatures",
	"unsafe keyword",
	"type coercions",
}

func w2cIDs(hits []knowledge.Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.ChunkID)
	}
	return out
}

func w2cPaths(hits []knowledge.Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, w2cHitPath(h))
	}
	return out
}

func w2cAssertRealHits(t *testing.T, lab *Lab, hits []knowledge.Hit, chunkByID map[string]Chunk) {
	t.Helper()
	if len(hits) == 0 {
		t.Fatal("expected non-empty hits")
	}
	for _, h := range hits {
		path := w2cHitPath(h)
		if _, ok := lab.Doc(path); !ok {
			t.Fatalf("hit %q maps to unknown Rust doc path %q", h.ChunkID, path)
		}
		if _, ok := chunkByID[h.ChunkID]; !ok {
			t.Fatalf("hit %q is not a real leaf chunk", h.ChunkID)
		}
		if h.Source.ID != path {
			t.Fatalf("hit %q source id = %q, want %q", h.ChunkID, h.Source.ID, path)
		}
		if h.DocumentID != path {
			t.Fatalf("hit %q document id = %q, want %q", h.ChunkID, h.DocumentID, path)
		}
		if h.Sensitivity != knowledge.Public {
			t.Fatalf("hit %q sensitivity = %v, want Public", h.ChunkID, h.Sensitivity)
		}
	}
}

// Technique #4: RAPTOR hierarchical summary retrieval over real Rust docs.
func TestW2C_RaptorSummaryAndLeafRetrieval(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	raptor, summaries, err := w2cBuildRaptorRetriever(ctx, lab)
	if err != nil {
		t.Fatalf("build raptor retriever: %v", err)
	}
	if len(summaries) != len(lab.Docs()) || len(summaries) > 150 {
		t.Fatalf("summary chunks = %d, want one per doc (%d) and <= 150", len(summaries), len(lab.Docs()))
	}
	for _, s := range summaries {
		if _, ok := lab.Doc(s.Path); !ok {
			t.Fatalf("summary chunk %q path %q is not a real Rust doc", s.ID, s.Path)
		}
		if s.Metadata["raptor_level"] != "summary" || s.Metadata["path"] != s.Path || strings.TrimSpace(s.Text) == "" {
			t.Fatalf("bad summary chunk %q: %+v", s.ID, s)
		}
	}
	chunkByID := make(map[string]Chunk, len(lab.Chunks()))
	for _, c := range lab.Chunks() {
		chunkByID[c.ID] = c
	}

	broad := "Rust Reference Patterns chapter overview"
	summaryHits, err := lab.DenseRetriever().Retrieve(ctx, lab.query(broad, "w2c_raptor", 4))
	if err != nil {
		t.Fatalf("summary dense query: %v", err)
	}
	if len(summaryHits) == 0 {
		t.Fatal("summary retrieval returned no hits")
	}
	if !hitsContainPath(summaryHits, "patterns.md") {
		t.Fatalf("summary retrieval paths = %v, want patterns.md", w2cPaths(summaryHits))
	}
	for _, h := range summaryHits {
		if h.Metadata["raptor_level"] != "summary" {
			t.Fatalf("summary hit %q missing raptor_level", h.ChunkID)
		}
	}

	leafHits, err := raptor.Retrieve(ctx, lab.query(broad, "rust", 6))
	if err != nil {
		t.Fatalf("raptor retrieve: %v", err)
	}
	w2cAssertRealHits(t, lab, leafHits, chunkByID)
	if !hitsContainPath(leafHits, "patterns.md") {
		t.Fatalf("raptor leaf result paths = %v, want patterns.md", w2cPaths(leafHits))
	}
	summaryCollapsedSeen := false
	for _, h := range leafHits {
		if h.Metadata["w2c_raptor"] == "summary" {
			summaryCollapsedSeen = true
		}
	}
	if !summaryCollapsedSeen {
		t.Fatalf("raptor result did not include a collapsed summary hit: %v", leafHits)
	}

	sink := &w2cSink{}
	pipeline, err := knowledge.NewPipeline(raptor, sink, knowledge.WithTopK(5))
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	result, err := pipeline.Retrieve(ctx, lab.query(broad, "rust", 5))
	if err != nil {
		t.Fatalf("pipeline retrieve: %v", err)
	}
	if len(result.Citations) == 0 || len(result.Context.Blocks) != len(result.Citations) {
		t.Fatalf("citations=%d blocks=%d, want non-empty and equal", len(result.Citations), len(result.Context.Blocks))
	}
	for _, c := range result.Citations {
		if _, ok := lab.Doc(c.Source.ID); !ok {
			t.Fatalf("citation %q source %q is not a real Rust doc", c.ChunkID, c.Source.ID)
		}
		if _, ok := chunkByID[c.ChunkID]; !ok {
			t.Fatalf("citation %q is not a real leaf chunk", c.ChunkID)
		}
	}
	if len(sink.w2cEvents) != 1 || sink.w2cEvents[0].Kind != "knowledge.retrieved" {
		t.Fatalf("pipeline events = %+v, want one knowledge.retrieved", sink.w2cEvents)
	}
}

// Technique #5: GraphRAG over real Rust Reference links with knowledge.Graph.
func TestW2C_GraphRAGExpansion(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	graph := w2cGraphFromDocs(lab.Docs())
	expander := &w2cGraphExpander{
		w2cGraph:  graph,
		w2cLeaves: w2cFirstLeafByPath(lab),
	}
	recipe, err := knowledge.Graph(knowledge.GraphConfig{
		Retriever:   lab.DenseRetriever(),
		Expander:    expander,
		MaxExpanded: 32,
	})
	if err != nil {
		t.Fatalf("graph config: %v", err)
	}
	q := lab.query("patterns for match expressions and closures", "rust", 15)
	out, err := recipe.Retrieve(ctx, q)
	if err != nil {
		t.Fatalf("graph retrieve: %v", err)
	}
	if expander.w2cCalls != 1 {
		t.Fatalf("expander calls = %d, want 1", expander.w2cCalls)
	}
	if len(expander.w2cQueries) != 1 || expander.w2cQueries[0] != q.Text {
		t.Fatalf("expander queries = %v, want [%q]", expander.w2cQueries, q.Text)
	}
	if len(expander.w2cSeeds) != 1 || len(expander.w2cSeeds[0]) == 0 {
		t.Fatalf("expander seeds = %+v, want at least one seed", expander.w2cSeeds)
	}
	seedSet := make(map[string]bool)
	for _, p := range expander.w2cSeeds[0] {
		seedSet[p] = true
	}
	targets := expander.w2cExpanded[0]
	if len(targets) == 0 {
		t.Fatal("expander returned no linked targets")
	}
	linked := make(map[string]bool)
	for seed := range seedSet {
		for _, target := range graph[seed] {
			linked[target] = true
		}
	}
	for _, target := range targets {
		if !linked[target] {
			t.Fatalf("expanded target %q is not linked from any seed %v", target, expander.w2cSeeds[0])
		}
		if _, ok := lab.Doc(target); !ok {
			t.Fatalf("expanded target %q is not a real Rust doc", target)
		}
	}
	if !hitsContainPath(out, "patterns.md") {
		t.Fatalf("graph result lost seed patterns.md: %v", w2cPaths(out))
	}
	if !hitsContainPath(out, "expressions/closure-expr.md") {
		t.Fatalf("graph result lost seed closure-expr: %v", w2cPaths(out))
	}
	foundLink := false
	for _, target := range targets {
		if hitsContainPath(out, target) {
			foundLink = true
			break
		}
	}
	if !foundLink {
		t.Fatalf("graph result %v contains none of the linked targets %v", w2cPaths(out), targets)
	}
	outTargets := make(map[string]bool)
	for _, h := range out {
		outTargets[w2cHitPath(h)] = true
	}
	if len(outTargets) <= len(seedSet) {
		t.Fatalf("graph result has no new docs beyond seeds: result=%v seeds=%v", w2cPaths(out), expander.w2cSeeds[0])
	}
}

// Technique #5 security: hidden tenant, unclassified and secret hits.
func TestW2C_GraphRAGSecurityValidation(t *testing.T) {
	q := knowledge.Query{
		Text:       "original",
		Collection: "rust",
		TopK:       5,
		Principal:  labPrincipal(),
	}
	t.Run("secret seeds hidden from expander and secret expanded dropped", func(t *testing.T) {
		var expanderSeeds []knowledge.Hit
		var expanderQueries []string
		expander := w2cExpanderFunc(func(_ context.Context, query string, seeds []knowledge.Hit) ([]knowledge.Hit, error) {
			expanderQueries = append(expanderQueries, query)
			expanderSeeds = append(expanderSeeds, seeds...)
			return []knowledge.Hit{
				w2cHit("e1", knowledge.Public, labTenant, "expanded"),
				w2cHit("e-secret", knowledge.Secret, labTenant, "W2C-GRAPH-SECRET-EXPANDED"),
			}, nil
		})
		retriever := w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			return []knowledge.Hit{
				w2cHit("p1", knowledge.Public, labTenant, "public"),
				w2cHit("i1", knowledge.Internal, labTenant, "internal"),
				w2cHit("s-seed", knowledge.Secret, labTenant, "W2C-GRAPH-SECRET-SEED"),
			}, nil
		})
		recipe, err := knowledge.Graph(knowledge.GraphConfig{Retriever: retriever, Expander: expander})
		if err != nil {
			t.Fatal(err)
		}
		out, err := recipe.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatalf("graph retrieve: %v", err)
		}
		if len(expanderQueries) != 1 || expanderQueries[0] != "original" {
			t.Fatalf("expander queries = %v, want [original]", expanderQueries)
		}
		if got := w2cIDs(expanderSeeds); !slices.Equal(got, []string{"p1", "i1"}) {
			t.Fatalf("expander seeds = %v, want [p1 i1] without secret", got)
		}
		for _, h := range expanderSeeds {
			if h.Sensitivity == knowledge.Secret || strings.Contains(h.Text, "SECRET") {
				t.Fatalf("secret seed leaked to expander: %+v", h)
			}
		}
		gotIDs := w2cIDs(out)
		if !slices.Contains(gotIDs, "p1") || !slices.Contains(gotIDs, "e1") {
			t.Fatalf("result ids = %v, want p1 and e1", gotIDs)
		}
		for _, h := range out {
			if h.ChunkID == "s-seed" || h.ChunkID == "e-secret" || h.Sensitivity == knowledge.Secret ||
				strings.Contains(h.Text, "W2C-GRAPH-SECRET") {
				t.Fatalf("secret hit leaked into result: %+v", h)
			}
		}
	})

	t.Run("secret only seeds skip expander", func(t *testing.T) {
		expanderCalls := 0
		expander := w2cExpanderFunc(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
			expanderCalls++
			return []knowledge.Hit{w2cHit("e1", knowledge.Public, labTenant, "e")}, nil
		})
		recipe, err := knowledge.Graph(knowledge.GraphConfig{
			Retriever: w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return []knowledge.Hit{w2cHit("s", knowledge.Secret, labTenant, "secret")}, nil
			}),
			Expander: expander,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := recipe.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatalf("graph retrieve: %v", err)
		}
		if expanderCalls != 0 {
			t.Fatalf("expander calls = %d, want 0", expanderCalls)
		}
		if len(out) != 0 {
			t.Fatalf("result = %v, want empty", w2cIDs(out))
		}
	})

	validSeed := w2cHit("p1", knowledge.Public, labTenant, "public")
	cases := []struct {
		name     string
		seeds    []knowledge.Hit
		expanded []knowledge.Hit
		expErr   bool
		want     error
	}{
		{
			name:  "tenant mismatch seed",
			seeds: []knowledge.Hit{w2cHit("bad-tenant", knowledge.Public, "other", "x")},
			want:  knowledge.ErrTenantMismatch,
		},
		{
			name:  "tenant mismatch hidden as secret seed",
			seeds: []knowledge.Hit{w2cHit("bad-secret-tenant", knowledge.Secret, "other", "x")},
			want:  knowledge.ErrTenantMismatch,
		},
		{
			name:  "unclassified seed",
			seeds: []knowledge.Hit{w2cHit("bad-sens", knowledge.Unclassified, labTenant, "x")},
			want:  knowledge.ErrUnclassified,
		},
		{
			name:     "tenant mismatch expanded",
			seeds:    []knowledge.Hit{validSeed},
			expanded: []knowledge.Hit{w2cHit("bad-exp-tenant", knowledge.Public, "other", "x")},
			expErr:   true,
			want:     knowledge.ErrTenantMismatch,
		},
		{
			name:     "unclassified expanded",
			seeds:    []knowledge.Hit{validSeed},
			expanded: []knowledge.Hit{w2cHit("bad-exp-sens", knowledge.Unclassified, labTenant, "x")},
			expErr:   true,
			want:     knowledge.ErrUnclassified,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expanderCalls := 0
			var expanderErr error
			expander := w2cExpanderFunc(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
				expanderCalls++
				return tc.expanded, expanderErr
			})
			recipe, err := knowledge.Graph(knowledge.GraphConfig{
				Retriever: w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
					return tc.seeds, nil
				}),
				Expander: expander,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = recipe.Retrieve(context.Background(), q)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.expErr && expanderCalls != 1 {
				t.Fatalf("expander calls = %d, want 1", expanderCalls)
			}
			if !tc.expErr && expanderCalls != 0 {
				t.Fatalf("expander calls = %d, want 0 for invalid seeds", expanderCalls)
			}
		})
	}
}

// Technique #6: Self-RAG/CRAG. knowledge.Corrective is the CRAG loop with a
// relevance Grader port and a corrective QueryRewriter port; Self-RAG-style
// relevance grading maps onto the same HitGrader boundary. The grader sees the
// original query and non-secret hits, rewrites happen only when relevance is
// below MinRelevant, and Fallback is used only after retries are exhausted.
func TestW2C_CorrectiveRealCorpusSelfRAGCrag(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()
	var retrieverQueries []string
	retriever := w2cRetrieverFunc(func(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
		retrieverQueries = append(retrieverQueries, q.Text)
		return dense.Retrieve(ctx, q)
	})
	var graderQueries []string
	var graderPaths [][]string
	graderCalls := 0
	grader := w2cGraderFunc(func(_ context.Context, query string, hits []knowledge.Hit) ([]string, error) {
		graderCalls++
		graderQueries = append(graderQueries, query)
		graderPaths = append(graderPaths, w2cPaths(hits))
		var accepted []string
		for _, h := range hits {
			if h.Sensitivity == knowledge.Secret {
				t.Fatalf("grader received secret hit %q", h.ChunkID)
			}
			if w2cHitPath(h) == "lifetime-elision.md" {
				accepted = append(accepted, h.ChunkID)
			}
		}
		return accepted, nil
	})
	var rewriterQueries []string
	rewriter := w2cRewriterFunc(func(_ context.Context, query string) (string, error) {
		rewriterQueries = append(rewriterQueries, query)
		return "lifetime elision function parameters", nil
	})
	fallbackCalls := 0
	fallback := w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		fallbackCalls++
		t.Fatal("fallback must not run when corrective retrieval succeeds")
		return nil, nil
	})
	recipe, err := knowledge.Corrective(knowledge.CorrectiveConfig{
		Retriever:   retriever,
		Grader:      grader,
		Rewriter:    rewriter,
		Fallback:    fallback,
		MinRelevant: 1,
		MaxRetries:  1,
	})
	if err != nil {
		t.Fatalf("corrective config: %v", err)
	}
	out, err := recipe.Retrieve(ctx, lab.query("infer omitted lifetimes automatically", "rust", 1))
	if err != nil {
		t.Fatalf("corrective retrieve: %v", err)
	}
	if !slices.Equal(retrieverQueries, []string{
		"infer omitted lifetimes automatically",
		"lifetime elision function parameters",
	}) {
		t.Fatalf("retriever queries = %v", retrieverQueries)
	}
	if graderCalls != 2 || len(graderPaths) != 2 {
		t.Fatalf("grader calls = %d paths = %v, want 2", graderCalls, graderPaths)
	}
	if !slices.Equal(graderQueries, []string{
		"infer omitted lifetimes automatically",
		"infer omitted lifetimes automatically",
	}) {
		t.Fatalf("grader queries = %v, want original query on both attempts", graderQueries)
	}
	if len(graderPaths[0]) == 0 || slices.Contains(graderPaths[0], "lifetime-elision.md") {
		t.Fatalf("initial grader paths = %v, want insufficient retrieval without lifetime-elision.md", graderPaths[0])
	}
	if !slices.Contains(graderPaths[1], "lifetime-elision.md") {
		t.Fatalf("rewritten grader paths = %v, want lifetime-elision.md", graderPaths[1])
	}
	if !slices.Equal(rewriterQueries, []string{"infer omitted lifetimes automatically"}) {
		t.Fatalf("rewriter queries = %v, want original once", rewriterQueries)
	}
	if fallbackCalls != 0 {
		t.Fatalf("fallback calls = %d, want 0", fallbackCalls)
	}
	if !hitsContainPath(out, "lifetime-elision.md") {
		t.Fatalf("corrective result paths = %v, want lifetime-elision.md", w2cPaths(out))
	}
	for _, h := range out {
		if h.Sensitivity == knowledge.Secret {
			t.Fatalf("secret in corrective result: %+v", h)
		}
	}
}

// Technique #26: Corrective RAG standalone with Fallback, accepted-subset
// ordering, MinRelevant/MaxRetries and tenant/sensitivity validation.
func TestW2C_CorrectiveFallbackOrderAndValidation(t *testing.T) {
	query := func() knowledge.Query {
		q := labQueryForW2C("original", "rust", 5)
		q.Filter = map[string]string{"k": "v"}
		return q
	}

	t.Run("fallback only after retries, accepted subset order and secret hidden", func(t *testing.T) {
		var events []string
		var graderIDs [][]string
		graderCalls := 0
		grader := w2cGraderFunc(func(_ context.Context, _ string, hits []knowledge.Hit) ([]string, error) {
			events = append(events, "grade")
			graderCalls++
			ids := w2cIDs(hits)
			graderIDs = append(graderIDs, ids)
			for _, h := range hits {
				if h.Sensitivity == knowledge.Secret || h.ChunkID == "s" {
					t.Fatalf("secret reached grader: %+v", h)
				}
			}
			if graderCalls == 1 {
				return []string{"a"}, nil
			}
			return nil, nil
		})
		primary := w2cRetrieverFunc(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
			events = append(events, "primary")
			if q.Text == "original" {
				return []knowledge.Hit{
					w2cHit("a", knowledge.Public, labTenant, "A"),
					w2cHit("b", knowledge.Internal, labTenant, "B"),
					w2cHit("s", knowledge.Secret, labTenant, "W2C-SECRET"),
					w2cHit("c", knowledge.Public, labTenant, "C"),
				}, nil
			}
			return []knowledge.Hit{w2cHit("d", knowledge.Public, labTenant, "D")}, nil
		})
		rewriter := w2cRewriterFunc(func(_ context.Context, query string) (string, error) {
			events = append(events, "rewrite")
			if query != "original" {
				t.Fatalf("rewriter query = %q, want original", query)
			}
			return "rewrite-1", nil
		})
		var fallbackQueries []knowledge.Query
		fallback := w2cRetrieverFunc(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
			events = append(events, "fallback")
			fallbackQueries = append(fallbackQueries, q)
			return []knowledge.Hit{
				w2cHit("f1", knowledge.Public, labTenant, "F1"),
				w2cHit("f2", knowledge.Internal, labTenant, "F2"),
				w2cHit("fs", knowledge.Secret, labTenant, "W2C-FALLBACK-SECRET"),
			}, nil
		})
		recipe, err := knowledge.Corrective(knowledge.CorrectiveConfig{
			Retriever:   primary,
			Grader:      grader,
			Rewriter:    rewriter,
			Fallback:    fallback,
			MinRelevant: 2,
			MaxRetries:  1,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := recipe.Retrieve(context.Background(), query())
		if err != nil {
			t.Fatalf("corrective retrieve: %v", err)
		}
		wantEvents := []string{"primary", "grade", "rewrite", "primary", "grade", "fallback"}
		if !slices.Equal(events, wantEvents) {
			t.Fatalf("call order = %v, want %v", events, wantEvents)
		}
		if len(graderIDs) != 2 || !slices.Equal(graderIDs[0], []string{"a", "b", "c"}) ||
			!slices.Equal(graderIDs[1], []string{"d"}) {
			t.Fatalf("grader inputs = %v", graderIDs)
		}
		if len(fallbackQueries) != 1 {
			t.Fatalf("fallback queries = %d, want 1", len(fallbackQueries))
		}
		fbq := fallbackQueries[0]
		wantPrincipal := labPrincipal()
		if fbq.Text != "original" || fbq.Collection != "rust" || fbq.TopK != 5 ||
			fbq.Principal.UserID != wantPrincipal.UserID || fbq.Principal.Tenant != wantPrincipal.Tenant ||
			!slices.Equal(fbq.Principal.Roles, wantPrincipal.Roles) || fbq.Filter["k"] != "v" {
			t.Fatalf("fallback query changed: %+v", fbq)
		}
		if got := w2cIDs(out); !slices.Equal(got, []string{"f1", "f2"}) {
			t.Fatalf("fallback result = %v, want [f1 f2]", got)
		}
		if out[0].Sensitivity != knowledge.Public || out[1].Sensitivity != knowledge.Internal {
			t.Fatalf("fallback sensitivities = %v, %v", out[0].Sensitivity, out[1].Sensitivity)
		}
	})

	t.Run("grader accepted subset order and fallback not called", func(t *testing.T) {
		fallbackCalls := 0
		fallback := w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			fallbackCalls++
			return []knowledge.Hit{w2cHit("fb", knowledge.Public, labTenant, "FB")}, nil
		})
		rewriterCalls := 0
		rewriter := w2cRewriterFunc(func(context.Context, string) (string, error) {
			rewriterCalls++
			return "unexpected", nil
		})
		recipe, err := knowledge.Corrective(knowledge.CorrectiveConfig{
			Retriever: w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return []knowledge.Hit{
					w2cHit("a", knowledge.Public, labTenant, "A"),
					w2cHit("b", knowledge.Public, labTenant, "B"),
					w2cHit("c", knowledge.Public, labTenant, "C"),
				}, nil
			}),
			Grader: w2cGraderFunc(func(context.Context, string, []knowledge.Hit) ([]string, error) {
				return []string{"c", "a"}, nil
			}),
			Rewriter:    rewriter,
			Fallback:    fallback,
			MinRelevant: 2,
			MaxRetries:  1,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := recipe.Retrieve(context.Background(), query())
		if err != nil {
			t.Fatalf("corrective retrieve: %v", err)
		}
		if got := w2cIDs(out); !slices.Equal(got, []string{"c", "a"}) {
			t.Fatalf("result order = %v, want [c a]", got)
		}
		if fallbackCalls != 0 || rewriterCalls != 0 {
			t.Fatalf("fallback calls=%d rewriter calls=%d, want 0 and 0", fallbackCalls, rewriterCalls)
		}
	})

	t.Run("min relevant and max retries bound attempts", func(t *testing.T) {
		retrieverCalls := 0
		retriever := w2cRetrieverFunc(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
			retrieverCalls++
			return []knowledge.Hit{w2cHit(fmt.Sprintf("h%d", retrieverCalls-1), knowledge.Public, labTenant, q.Text)}, nil
		})
		var rewriterQueries []string
		rewriter := w2cRewriterFunc(func(_ context.Context, query string) (string, error) {
			rewriterQueries = append(rewriterQueries, query)
			return fmt.Sprintf("r%d", len(rewriterQueries)), nil
		})
		graderCalls := 0
		grader := w2cGraderFunc(func(_ context.Context, _ string, hits []knowledge.Hit) ([]string, error) {
			graderCalls++
			return w2cIDs(hits), nil
		})
		recipe, err := knowledge.Corrective(knowledge.CorrectiveConfig{
			Retriever:   retriever,
			Grader:      grader,
			Rewriter:    rewriter,
			MinRelevant: 2,
			MaxRetries:  2,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := recipe.Retrieve(context.Background(), query())
		if err != nil {
			t.Fatalf("corrective retrieve: %v", err)
		}
		if retrieverCalls != 3 || graderCalls != 3 || len(rewriterQueries) != 2 {
			t.Fatalf("calls retriever=%d grader=%d rewriter=%d, want 3, 3, 2",
				retrieverCalls, graderCalls, len(rewriterQueries))
		}
		if !slices.Equal(rewriterQueries, []string{"original", "r1"}) {
			t.Fatalf("rewriter queries = %v, want [original r1]", rewriterQueries)
		}
		if got := w2cIDs(out); !slices.Equal(got, []string{"h2"}) {
			t.Fatalf("last accepted = %v, want [h2]", got)
		}
	})

	t.Run("tenant and sensitivity validation", func(t *testing.T) {
		cases := []struct {
			name         string
			primaryHits  []knowledge.Hit
			fallbackHits []knowledge.Hit
			graderCalls  *int
			want         error
		}{
			{
				name:        "tenant mismatch primary",
				primaryHits: []knowledge.Hit{w2cHit("bad", knowledge.Public, "other", "x")},
				want:        knowledge.ErrTenantMismatch,
			},
			{
				name:        "unclassified primary",
				primaryHits: []knowledge.Hit{w2cHit("bad", knowledge.Unclassified, labTenant, "x")},
				want:        knowledge.ErrUnclassified,
			},
			{
				name:         "tenant mismatch fallback",
				primaryHits:  []knowledge.Hit{w2cHit("a", knowledge.Public, labTenant, "A")},
				fallbackHits: []knowledge.Hit{w2cHit("bad-fb", knowledge.Public, "other", "x")},
				want:         knowledge.ErrTenantMismatch,
			},
			{
				name:         "unclassified fallback",
				primaryHits:  []knowledge.Hit{w2cHit("a", knowledge.Public, labTenant, "A")},
				fallbackHits: []knowledge.Hit{w2cHit("bad-fb", knowledge.Unclassified, labTenant, "x")},
				want:         knowledge.ErrUnclassified,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				graderCalls := 0
				grader := w2cGraderFunc(func(context.Context, string, []knowledge.Hit) ([]string, error) {
					graderCalls++
					return nil, nil
				})
				recipe, err := knowledge.Corrective(knowledge.CorrectiveConfig{
					Retriever: w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
						return tc.primaryHits, nil
					}),
					Grader: grader,
					Rewriter: w2cRewriterFunc(func(context.Context, string) (string, error) {
						return "raw pointer types", nil
					}),
					Fallback: w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
						return tc.fallbackHits, nil
					}),
					MinRelevant: 2,
					MaxRetries:  1,
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = recipe.Retrieve(context.Background(), query())
				if !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
				if strings.Contains(tc.name, "primary") && graderCalls != 0 {
					t.Fatalf("grader calls = %d, want 0 when validation fails before grading", graderCalls)
				}
			})
		}
	})
}

func labQueryForW2C(text, collection string, topK int) knowledge.Query {
	return knowledge.Query{
		Text:       text,
		Collection: collection,
		TopK:       topK,
		Principal:  labPrincipal(),
	}
}

// Technique #14: iterative / multi-hop retrieval with knowledge.Iterative.
func TestW2C_IterativeMultiHop(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	secret := w2cHit("w2c-iter-secret", knowledge.Secret, labTenant, "W2C-ITER-SECRET-CANARY")
	rec := &w2cRecordingRetriever{
		w2cInner:  lab.DenseRetriever(),
		w2cSecret: &secret,
	}
	var plannerQueries []string
	var plannerHits [][]knowledge.Hit
	planner := w2cPlannerFunc(func(_ context.Context, query string, hits []knowledge.Hit) (string, bool, error) {
		plannerQueries = append(plannerQueries, query)
		plannerHits = append(plannerHits, append([]knowledge.Hit(nil), hits...))
		for _, h := range hits {
			if h.Sensitivity == knowledge.Secret || strings.Contains(h.Text, "CANARY") {
				t.Fatalf("planner received secret hit: %+v", h)
			}
		}
		if hitsContainPath(hits, "types/pointer.md") {
			return "", false, nil
		}
		return "raw pointer types", true, nil
	})
	recipe, err := knowledge.Iterative(knowledge.IterativeConfig{
		Retriever: rec,
		Planner:   planner,
		MaxHops:   3,
		RRFK:      60,
	})
	if err != nil {
		t.Fatalf("iterative config: %v", err)
	}
	out, err := recipe.Retrieve(ctx, lab.query("operator expressions", "rust", 3))
	if err != nil {
		t.Fatalf("iterative retrieve: %v", err)
	}
	if len(rec.w2cQueries) != 2 {
		t.Fatalf("retriever calls = %d, want 2 (initial + one follow-up)", len(rec.w2cQueries))
	}
	if rec.w2cQueries[0].Text != "operator expressions" || rec.w2cQueries[1].Text != "raw pointer types" {
		t.Fatalf("retriever queries = %q, %q", rec.w2cQueries[0].Text, rec.w2cQueries[1].Text)
	}
	if len(plannerQueries) != 2 {
		t.Fatalf("planner calls = %d, want 2", len(plannerQueries))
	}
	if !slices.Equal(plannerQueries, []string{"operator expressions", "operator expressions"}) {
		t.Fatalf("planner queries = %v, want original query on every call", plannerQueries)
	}
	if !slices.Contains(w2cPaths(plannerHits[0]), "expressions/operator-expr.md") {
		t.Fatalf("planner first hits paths = %v, want operator-expr.md", w2cPaths(plannerHits[0]))
	}
	if !slices.Contains(w2cPaths(plannerHits[1]), "types/pointer.md") {
		t.Fatalf("planner accumulated hits paths = %v, want types/pointer.md", w2cPaths(plannerHits[1]))
	}
	for _, list := range plannerHits {
		for _, h := range list {
			if h.ChunkID == secret.ChunkID || h.Sensitivity == knowledge.Secret || strings.Contains(h.Text, "CANARY") {
				t.Fatalf("secret leaked to planner: %+v", h)
			}
		}
	}
	if !hitsContainPath(out, "expressions/operator-expr.md") || !hitsContainPath(out, "types/pointer.md") {
		t.Fatalf("multi-hop result paths = %v, want operator-expr.md and types/pointer.md", w2cPaths(out))
	}
	for _, h := range out {
		if h.ChunkID == secret.ChunkID || h.Sensitivity == knowledge.Secret || strings.Contains(h.Text, "CANARY") {
			t.Fatalf("secret leaked into iterative result: %+v", h)
		}
	}
}

func TestW2C_IterativeBoundsAndRepeatedQuery(t *testing.T) {
	query := labQueryForW2C("original", "rust", 5)
	t.Run("max hops bound", func(t *testing.T) {
		var retrieverQueries []string
		retriever := w2cRetrieverFunc(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
			retrieverQueries = append(retrieverQueries, q.Text)
			return []knowledge.Hit{w2cHit("h-"+q.Text, knowledge.Public, labTenant, q.Text)}, nil
		})
		plannerCalls := 0
		var produced []string
		planner := w2cPlannerFunc(func(context.Context, string, []knowledge.Hit) (string, bool, error) {
			plannerCalls++
			next := fmt.Sprintf("hop%d", plannerCalls)
			produced = append(produced, next)
			return next, true, nil
		})
		recipe, err := knowledge.Iterative(knowledge.IterativeConfig{
			Retriever: retriever,
			Planner:   planner,
			MaxHops:   2,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := recipe.Retrieve(context.Background(), query)
		if err != nil {
			t.Fatalf("iterative retrieve: %v", err)
		}
		if plannerCalls != 2 {
			t.Fatalf("planner calls = %d, want 2 (MaxHops)", plannerCalls)
		}
		if !slices.Equal(retrieverQueries, []string{"original", "hop1", "hop2"}) {
			t.Fatalf("retriever queries = %v, want [original hop1 hop2]", retrieverQueries)
		}
		if slices.Contains(produced, "hop3") {
			t.Fatalf("planner produced beyond MaxHops: %v", produced)
		}
		if len(out) != 3 {
			t.Fatalf("fused result len = %d, want 3", len(out))
		}
	})

	t.Run("repeated query error", func(t *testing.T) {
		retrieverCalls := 0
		retriever := w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			retrieverCalls++
			return []knowledge.Hit{w2cHit("a", knowledge.Public, labTenant, "A")}, nil
		})
		plannerCalls := 0
		planner := w2cPlannerFunc(func(context.Context, string, []knowledge.Hit) (string, bool, error) {
			plannerCalls++
			if plannerCalls == 1 {
				return "hop1", true, nil
			}
			return "hop1", true, nil
		})
		recipe, err := knowledge.Iterative(knowledge.IterativeConfig{
			Retriever: retriever,
			Planner:   planner,
			MaxHops:   3,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = recipe.Retrieve(context.Background(), query)
		if !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("err = %v, want ErrInvalidQuery for repeated follow-up", err)
		}
		if retrieverCalls != 2 || plannerCalls != 2 {
			t.Fatalf("calls retriever=%d planner=%d, want 2 and 2", retrieverCalls, plannerCalls)
		}
	})

	t.Run("planner echoing original query is rejected", func(t *testing.T) {
		retrieverCalls := 0
		recipe, err := knowledge.Iterative(knowledge.IterativeConfig{
			Retriever: w2cRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				retrieverCalls++
				return []knowledge.Hit{w2cHit("a", knowledge.Public, labTenant, "A")}, nil
			}),
			Planner: w2cPlannerFunc(func(context.Context, string, []knowledge.Hit) (string, bool, error) {
				return "original", true, nil
			}),
			MaxHops: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = recipe.Retrieve(context.Background(), query)
		if !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("err = %v, want ErrInvalidQuery", err)
		}
		if retrieverCalls != 1 {
			t.Fatalf("retriever calls = %d, want 1", retrieverCalls)
		}
	})
}

// Technique #24: FLARE active retrieval. The FLARE loop maps onto
// knowledge.Iterative + a confidence-driven FollowupPlanner: low confidence in
// the current hits (here the top dense score) triggers one active follow-up
// query; high confidence stops without another retrieval.
func TestW2C_FlareActiveRetrieval(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()
	runFlare := func(text, followup string, threshold float64) ([]knowledge.Hit, int, []float64, []string) {
		retrieverCalls := 0
		retriever := w2cRetrieverFunc(func(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
			retrieverCalls++
			return dense.Retrieve(ctx, q)
		})
		plannerCalls := 0
		var confidences []float64
		var followups []string
		planner := w2cPlannerFunc(func(_ context.Context, query string, hits []knowledge.Hit) (string, bool, error) {
			plannerCalls++
			if query != text {
				t.Fatalf("planner query = %q, want original %q", query, text)
			}
			confidence := 0.0
			for _, h := range hits {
				if h.Sensitivity == knowledge.Secret {
					t.Fatalf("FLARE planner saw secret hit: %+v", h)
				}
				if h.Score > confidence {
					confidence = h.Score
				}
			}
			confidences = append(confidences, confidence)
			if confidence < threshold {
				followups = append(followups, followup)
				return followup, true, nil
			}
			return "", false, nil
		})
		recipe, err := knowledge.Iterative(knowledge.IterativeConfig{
			Retriever: retriever,
			Planner:   planner,
			MaxHops:   2,
			RRFK:      60,
		})
		if err != nil {
			t.Fatalf("flare config: %v", err)
		}
		out, err := recipe.Retrieve(ctx, lab.query(text, "rust", 3))
		if err != nil {
			t.Fatalf("flare retrieve %q: %v", text, err)
		}
		if plannerCalls != len(confidences) {
			t.Fatalf("planner calls = %d confidences = %d", plannerCalls, len(confidences))
		}
		if retrieverCalls != plannerCalls {
			t.Fatalf("retriever calls = %d planner calls = %d, want equal", retrieverCalls, plannerCalls)
		}
		return out, retrieverCalls, confidences, followups
	}

	const threshold = 0.875
	lowOut, lowCalls, lowConf, lowFollowups := runFlare(
		"rules the compiler applies to signatures",
		"lifetime elision function signatures",
		threshold,
	)
	if len(lowConf) != 2 || len(lowFollowups) != 1 {
		t.Fatalf("low-confidence planner calls=%d followups=%v, want 2 calls and 1 follow-up", len(lowConf), lowFollowups)
	}
	if !(lowConf[0] < threshold && lowConf[1] >= threshold) {
		t.Fatalf("low-confidence sequence = %v, want first < %v, second >= %v", lowConf, threshold, threshold)
	}
	if lowCalls != 2 {
		t.Fatalf("low-confidence retriever calls = %d, want 2 (initial + active follow-up)", lowCalls)
	}
	if len(lowFollowups) != 1 || lowFollowups[0] != "lifetime elision function signatures" {
		t.Fatalf("followups = %v", lowFollowups)
	}
	if !hitsContainPath(lowOut, "lifetime-elision.md") {
		t.Fatalf("low-confidence FLARE result paths = %v, want lifetime-elision.md", w2cPaths(lowOut))
	}

	highOut, highCalls, highConf, highFollowups := runFlare(
		"lifetime elision rules",
		"should not run",
		threshold,
	)
	if len(highConf) != 1 || len(highFollowups) != 0 {
		t.Fatalf("high-confidence planner calls=%d followups=%v, want 1 call and no follow-up", len(highConf), highFollowups)
	}
	if highConf[0] < threshold {
		t.Fatalf("high-confidence value = %v, want >= %v", highConf[0], threshold)
	}
	if highCalls != 1 {
		t.Fatalf("high-confidence retriever calls = %d, want 1 (active retrieval must not trigger)", highCalls)
	}
	if !hitsContainPath(highOut, "lifetime-elision.md") {
		t.Fatalf("high-confidence FLARE result paths = %v, want lifetime-elision.md", w2cPaths(highOut))
	}
}

// Technique #31: nonparametric Modern Hopfield Network RAG with the e5
// knowledge.VectorEmbedder adapter, cached concept-anchor residual queryer and
// real corpus dense retrieval.
func TestW2C_HopfieldResidualRAG(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	secretMarker := "W2C-HOPFIELD-TOP-SECRET-CANARY"
	secret := w2cHit("w2c-hopfield-secret", knowledge.Secret, labTenant, secretMarker)
	rec := &w2cRecordingRetriever{
		w2cInner:  lab.DenseRetriever(),
		w2cSecret: &secret,
	}
	recEmbed := &w2cRecordingEmbedder{w2cInner: lab.Embedder()}
	queryer := &w2cAnchorQueryer{
		w2cEmbedder: recEmbed,
		w2cAnchors:  w2cRustAnchors,
	}
	recipe, err := knowledge.Hopfield(knowledge.HopfieldConfig{
		Retriever:         rec,
		Embedder:          recEmbed,
		ResidualQueryer:   queryer,
		MaxHops:           2,
		RRFK:              60,
		ResidualThreshold: 0.25,
		Beta:              8,
	})
	if err != nil {
		t.Fatalf("hopfield config: %v", err)
	}
	const original = "patterns for match expressions"
	out, err := recipe.Retrieve(ctx, lab.query(original, "rust", 3))
	if err != nil {
		t.Fatalf("hopfield retrieve: %v", err)
	}
	if len(queryer.w2cCalls) == 0 {
		t.Fatal("residual threshold did not trigger a follow-up hop")
	}
	if len(queryer.w2cCalls) > 2 {
		t.Fatalf("queryer calls = %d, want <= MaxHops 2", len(queryer.w2cCalls))
	}
	if len(rec.w2cQueries) != len(queryer.w2cCalls)+1 {
		t.Fatalf("retriever calls = %d queryer calls = %d, want retriever = queryer + 1",
			len(rec.w2cQueries), len(queryer.w2cCalls))
	}
	if len(rec.w2cQueries) > 3 {
		t.Fatalf("retriever calls = %d, want <= 1 + MaxHops = 3", len(rec.w2cQueries))
	}
	if rec.w2cQueries[0].Text != original {
		t.Fatalf("first retrieval query = %q, want %q", rec.w2cQueries[0].Text, original)
	}
	for i, call := range queryer.w2cCalls {
		if call.w2cQuery != original {
			t.Fatalf("queryer call %d query = %q, want original %q", i, call.w2cQuery, original)
		}
		if len(call.w2cResidual) != 384 {
			t.Fatalf("queryer call %d residual dim = %d, want 384", i, len(call.w2cResidual))
		}
		if w2cVectorNorm(call.w2cResidual) <= 1e-6 {
			t.Fatalf("queryer call %d residual is zero: %v", i, call.w2cResidual)
		}
	}
	if hitsContainPath(rec.w2cHits[0], "expressions/closure-expr.md") {
		t.Fatalf("initial retrieval already contained closure-expr, cannot prove hop improvement: %v", w2cPaths(rec.w2cHits[0]))
	}
	followupQuery := rec.w2cQueries[1].Text
	if followupQuery == original || !strings.Contains(followupQuery, "closure expressions") {
		t.Fatalf("follow-up query = %q, want original plus residual-selected anchor closure expressions", followupQuery)
	}
	if !hitsContainPath(rec.w2cHits[1], "expressions/closure-expr.md") {
		t.Fatalf("second-hop hits = %v, want expressions/closure-expr.md", w2cPaths(rec.w2cHits[1]))
	}
	if !hitsContainPath(out, "expressions/closure-expr.md") {
		t.Fatalf("hopfield result paths = %v, want expressions/closure-expr.md", w2cPaths(out))
	}
	if !hitsContainPath(out, "patterns.md") {
		t.Fatalf("hopfield result paths = %v, want seed patterns.md retained", w2cPaths(out))
	}
	for _, h := range out {
		if h.ChunkID == secret.ChunkID || h.Sensitivity == knowledge.Secret || strings.Contains(h.Text, secretMarker) {
			t.Fatalf("secret leaked into hopfield result: %+v", h)
		}
	}
	for _, text := range recEmbed.w2cTexts {
		if strings.Contains(text, secretMarker) {
			t.Fatalf("secret text was embedded by hopfield: %q", text)
		}
	}
	for _, call := range queryer.w2cCalls {
		if strings.Contains(call.w2cQuery, secretMarker) {
			t.Fatalf("secret reached queryer query: %q", call.w2cQuery)
		}
	}

	// Anchor embeddings are cached: every anchor embedded at most once, and a
	// second queryer call with the same residual embeds no new text.
	for _, anchor := range w2cRustAnchors {
		if recEmbed.w2cCounts[anchor] > 1 {
			t.Fatalf("anchor %q embedded %d times, want cached once", anchor, recEmbed.w2cCounts[anchor])
		}
	}
	before := len(recEmbed.w2cTexts)
	next, err := queryer.QueryFromResidual(ctx, original, queryer.w2cCalls[0].w2cResidual)
	if err != nil {
		t.Fatalf("second queryer call: %v", err)
	}
	if next == "" || next == original {
		t.Fatalf("second queryer call returned %q", next)
	}
	if len(recEmbed.w2cTexts) != before {
		t.Fatalf("anchor cache missed: %d new embed calls on repeat queryer call", len(recEmbed.w2cTexts)-before)
	}
}
