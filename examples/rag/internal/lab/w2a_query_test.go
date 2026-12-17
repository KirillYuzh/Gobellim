package lab

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
	"github.com/KirillYuzh/Gobellim/testkit"
)

// --- test ports and helpers -------------------------------------------------

type w2aRetrieverFunc func(context.Context, knowledge.Query) ([]knowledge.Hit, error)

func (f w2aRetrieverFunc) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	return f(ctx, q)
}

type w2aRewriterFunc func(context.Context, string) (string, error)

func (f w2aRewriterFunc) Rewrite(ctx context.Context, query string) (string, error) {
	return f(ctx, query)
}

type w2aGeneratorFunc func(context.Context, string) (string, error)

func (f w2aGeneratorFunc) Hypothesize(ctx context.Context, query string) (string, error) {
	return f(ctx, query)
}

type w2aDecomposerFunc func(context.Context, string) ([]string, error)

func (f w2aDecomposerFunc) Decompose(ctx context.Context, query string) ([]string, error) {
	return f(ctx, query)
}

type w2aExpanderFunc func(context.Context, string) ([]string, error)

func (f w2aExpanderFunc) Expand(ctx context.Context, query string) ([]string, error) {
	return f(ctx, query)
}

type w2aRouterFunc func(context.Context, string) (string, error)

func (f w2aRouterFunc) Route(ctx context.Context, query string) (string, error) {
	return f(ctx, query)
}

type w2aPlannerFunc func(context.Context, string) (knowledge.QueryPlan, error)

func (f w2aPlannerFunc) Plan(ctx context.Context, query string) (knowledge.QueryPlan, error) {
	return f(ctx, query)
}

type w2aRerankerFunc func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error)

func (f w2aRerankerFunc) Rerank(ctx context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	return f(ctx, query, hits)
}

type w2aSpyRetriever struct {
	base    knowledge.Retriever
	queries []knowledge.Query
}

func (s *w2aSpyRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	s.queries = append(s.queries, q)
	return s.base.Retrieve(ctx, q)
}

func (s *w2aSpyRetriever) calls() int { return len(s.queries) }

func (s *w2aSpyRetriever) texts() []string {
	out := make([]string, len(s.queries))
	for i, q := range s.queries {
		out[i] = q.Text
	}
	return out
}

type w2aFilterRetriever struct {
	base    knowledge.Retriever
	filter  map[string]string
	queries []knowledge.Query
}

func (r *w2aFilterRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	merged := make(map[string]string, len(q.Filter)+len(r.filter))
	for k, v := range q.Filter {
		merged[k] = v
	}
	for k, v := range r.filter {
		merged[k] = v
	}
	q.Filter = merged
	r.queries = append(r.queries, q)
	return r.base.Retrieve(ctx, q)
}

type w2aCrossFeatureReranker struct {
	seenIDs []string
}

func (r *w2aCrossFeatureReranker) Rerank(_ context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	terms := tokenizeWords(query)
	type scored struct {
		hit   knowledge.Hit
		score float64
	}
	ranked := make([]scored, 0, len(hits))
	for _, h := range hits {
		r.seenIDs = append(r.seenIDs, h.ChunkID)
		text := strings.ToLower(h.Text)
		title := strings.ToLower(h.Metadata["title"])
		path := strings.ToLower(h.Metadata["path"])
		var score float64
		for _, term := range terms {
			if strings.Contains(text, term) {
				score++
			}
			if strings.Contains(title, term) {
				score += 3
			}
			if strings.Contains(path, term) {
				score += 2
			}
		}
		ranked = append(ranked, scored{hit: h, score: score})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].hit.ChunkID < ranked[j].hit.ChunkID
	})
	out := make([]knowledge.Hit, len(ranked))
	for i := range ranked {
		out[i] = ranked[i].hit
	}
	return out, nil
}

func w2aHit(id string, sens knowledge.Sensitivity, text string) knowledge.Hit {
	return knowledge.Hit{
		ChunkID:     id,
		DocumentID:  "doc-" + id,
		Version:     "v1",
		TenantID:    labTenant,
		Text:        text,
		Sensitivity: sens,
	}
}

func w2aPathOf(h knowledge.Hit) string {
	if p := h.Metadata["path"]; p != "" {
		return p
	}
	if h.Source.ID != "" {
		return h.Source.ID
	}
	return h.DocumentID
}

func w2aPaths(hits []knowledge.Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = w2aPathOf(h)
	}
	return out
}

func w2aHasPath(hits []knowledge.Hit, path string) bool {
	for _, h := range hits {
		if w2aPathOf(h) == path {
			return true
		}
	}
	return false
}

func w2aHitIDs(hits []knowledge.Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ChunkID
	}
	return out
}

func w2aFindHit(hits []knowledge.Hit, id string) (knowledge.Hit, bool) {
	for _, h := range hits {
		if h.ChunkID == id {
			return h, true
		}
	}
	return knowledge.Hit{}, false
}

func w2aCitationPaths(res knowledge.Result) []string {
	out := make([]string, len(res.Citations))
	for i, c := range res.Citations {
		if c.Source.ID != "" {
			out[i] = c.Source.ID
		} else {
			out[i] = c.DocumentID
		}
	}
	return out
}

func w2aNear(a, b float64) bool { return math.Abs(a-b) <= 1e-12 }

func w2aQuery(text string) knowledge.Query {
	return labQuery(text, "rust", 5)
}

func w2aAllHitsHavePath(t *testing.T, hits []knowledge.Hit, path string) {
	t.Helper()
	if len(hits) == 0 {
		t.Fatalf("got no hits, want hits restricted to %q", path)
	}
	for i, h := range hits {
		if got := w2aPathOf(h); got != path {
			t.Fatalf("hit %d path = %q, want %q (metadata=%v)", i, got, path, h.Metadata)
		}
	}
}

// --- 7. Hybrid Retrieval (BM25 + dense) -------------------------------------

func TestW2A07HybridRetrieval(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	bm25, err := lab.BM25("rust")
	if err != nil {
		t.Fatal(err)
	}
	dense := lab.DenseRetriever()
	hybrid, err := knowledge.Hybrid(60, dense, bm25)
	if err != nil {
		t.Fatal(err)
	}

	const target = "expressions/operator-expr.md"
	q := w2aQuery("operator precedence arithmetic overflow")
	bmHits, err := bm25.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	denseHits, err := dense.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	hybHits, err := hybrid.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(bmHits) == 0 || len(denseHits) == 0 || len(hybHits) == 0 {
		t.Fatalf("empty results: bm25=%d dense=%d hybrid=%d", len(bmHits), len(denseHits), len(hybHits))
	}
	if w2aPathOf(bmHits[0]) == target {
		t.Fatalf("expected the BM25 arm to be weaker than the target on this query, top=%q", w2aPathOf(bmHits[0]))
	}
	if w2aPathOf(denseHits[0]) != target {
		t.Fatalf("dense top = %q, want %q", w2aPathOf(denseHits[0]), target)
	}
	if w2aPathOf(hybHits[0]) != target || !w2aHasPath(hybHits, target) {
		t.Fatalf("hybrid paths = %v, want target %q first", w2aPaths(hybHits), target)
	}
	maxRRF := 2.0 / (60.0 + 1.0)
	for _, h := range hybHits {
		if h.Score <= 0 || h.Score > maxRRF+1e-12 {
			t.Fatalf("hybrid score %v for %s is not an RRF score (max %v)", h.Score, h.ChunkID, maxRRF)
		}
	}

	// Raw backend scores must not affect fusion.
	extremeDense := w2aRetrieverFunc(func(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
		hits, err := dense.Retrieve(ctx, q)
		for i := range hits {
			hits[i].Score = 1e9 - float64(i)
		}
		return hits, err
	})
	extremeBM25 := w2aRetrieverFunc(func(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
		hits, err := bm25.Retrieve(ctx, q)
		for i := range hits {
			hits[i].Score = -1e9 + float64(i)
		}
		return hits, err
	})
	extremeHybrid, err := knowledge.Hybrid(60, extremeDense, extremeBM25)
	if err != nil {
		t.Fatal(err)
	}
	extremeHits, err := extremeHybrid.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w2aHitIDs(hybHits), w2aHitIDs(extremeHits)) {
		t.Fatalf("raw score changes altered order: %v vs %v", w2aHitIDs(hybHits), w2aHitIDs(extremeHits))
	}
	for i := range hybHits {
		if !w2aNear(hybHits[i].Score, extremeHits[i].Score) {
			t.Fatalf("raw score changes altered RRF score %s: %v vs %v", hybHits[i].ChunkID, hybHits[i].Score, extremeHits[i].Score)
		}
	}

	// Dedupe by ChunkID and keep the worst sensitivity.
	pub := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("dup", knowledge.Public, "public")}, nil
	})
	sec := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("dup", knowledge.Secret, "secret")}, nil
	})
	dedupe, err := knowledge.Hybrid(60, pub, sec)
	if err != nil {
		t.Fatal(err)
	}
	deduped, err := dedupe.Retrieve(ctx, w2aQuery("q"))
	if err != nil {
		t.Fatal(err)
	}
	if len(deduped) != 1 || deduped[0].ChunkID != "dup" {
		t.Fatalf("deduped hits = %+v, want one dup", deduped)
	}
	if deduped[0].Sensitivity != knowledge.Secret {
		t.Fatalf("deduped sensitivity = %v, want Secret (worst)", deduped[0].Sensitivity)
	}
	const twoRankOne = 1.0/(60.0+1.0) + 1.0/(60.0+1.0)
	if !w2aNear(deduped[0].Score, twoRankOne) {
		t.Fatalf("deduped score = %v, want %v", deduped[0].Score, twoRankOne)
	}
	sameList := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{
			w2aHit("x", knowledge.Public, "first"),
			w2aHit("x", knowledge.Secret, "second"),
		}, nil
	})
	sameDedupe, err := knowledge.Hybrid(60, sameList)
	if err != nil {
		t.Fatal(err)
	}
	sameHits, err := sameDedupe.Retrieve(ctx, w2aQuery("q"))
	if err != nil {
		t.Fatal(err)
	}
	if len(sameHits) != 1 || sameHits[0].Sensitivity != knowledge.Secret {
		t.Fatalf("same-list dedupe = %+v, want one Secret hit", sameHits)
	}

	// Foreign tenant hits are rejected, not silently fused.
	foreign := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		h := w2aHit("bad", knowledge.Public, "x")
		h.TenantID = "other"
		return []knowledge.Hit{h}, nil
	})
	badHybrid, err := knowledge.Hybrid(60, foreign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badHybrid.Retrieve(ctx, w2aQuery("q")); !errors.Is(err, knowledge.ErrTenantMismatch) {
		t.Fatalf("tenant mismatch err = %v, want ErrTenantMismatch", err)
	}
}

// --- 27. Fusion Retrieval (RRF) ---------------------------------------------

func TestW2A27FusionRetrievalRRFMathOrderAndTies(t *testing.T) {
	ctx := context.Background()
	r1 := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		a := w2aHit("a", knowledge.Public, "A")
		a.Score = 0.001
		b := w2aHit("b", knowledge.Public, "B")
		b.Score = 1000
		return []knowledge.Hit{a, b}, nil
	})
	r2 := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		b := w2aHit("b", knowledge.Public, "B-dup")
		b.Score = -1000
		c := w2aHit("c", knowledge.Public, "C")
		c.Score = 999999
		return []knowledge.Hit{b, c}, nil
	})
	h, err := knowledge.Hybrid(60, r1, r2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.Retrieve(ctx, w2aQuery("q"))
	if err != nil {
		t.Fatal(err)
	}
	if ids := w2aHitIDs(got); !slices.Equal(ids, []string{"b", "a", "c"}) {
		t.Fatalf("RRF order = %v, want [b a c]", ids)
	}
	const k = 60.0
	wantScores := map[string]float64{
		"b": 1/(k+2) + 1/(k+1),
		"a": 1 / (k + 1),
		"c": 1 / (k + 2),
	}
	for id, want := range wantScores {
		hit, ok := w2aFindHit(got, id)
		if !ok {
			t.Fatalf("missing hit %s", id)
		}
		if !w2aNear(hit.Score, want) {
			t.Fatalf("%s RRF score = %v, want %v", id, hit.Score, want)
		}
	}

	trimmed, err := h.Retrieve(ctx, knowledge.Query{
		Text: "q", Collection: "rust", TopK: 2, Principal: labPrincipal(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if ids := w2aHitIDs(trimmed); !slices.Equal(ids, []string{"b", "a"}) {
		t.Fatalf("TopK=2 order = %v, want [b a]", ids)
	}

	// Deterministic tie behavior: equal RRF scores sort by ChunkID ascending.
	tieA := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("b", knowledge.Public, "B")}, nil
	})
	tieB := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("a", knowledge.Public, "A")}, nil
	})
	tieHybrid, err := knowledge.Hybrid(0, tieA, tieB) // 0 selects default k=60
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		gotTie, err := tieHybrid.Retrieve(ctx, w2aQuery("q"))
		if err != nil {
			t.Fatal(err)
		}
		if ids := w2aHitIDs(gotTie); !slices.Equal(ids, []string{"a", "b"}) {
			t.Fatalf("iteration %d tie order = %v, want [a b]", i, ids)
		}
		if !w2aNear(gotTie[0].Score, 1/(k+1)) || !w2aNear(gotTie[1].Score, 1/(k+1)) {
			t.Fatalf("tie scores = %v, %v, want %v", gotTie[0].Score, gotTie[1].Score, 1/(k+1))
		}
	}

	// Config validation.
	if _, err := knowledge.Hybrid(-1, r1); !errors.Is(err, knowledge.ErrInvalidConfig) {
		t.Fatalf("negative k err = %v, want ErrInvalidConfig", err)
	}
	if _, err := knowledge.Hybrid(60); !errors.Is(err, knowledge.ErrInvalidConfig) {
		t.Fatalf("no retrievers err = %v, want ErrInvalidConfig", err)
	}
	if _, err := knowledge.Hybrid(60, nil); !errors.Is(err, knowledge.ErrInvalidConfig) {
		t.Fatalf("nil retriever err = %v, want ErrInvalidConfig", err)
	}
	if _, err := h.Retrieve(nil, w2aQuery("q")); !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("nil context err = %v, want ErrInvalidQuery", err)
	}
}

// Reproducer for knowledge/hybrid.go:66-68: "Each list is deduplicated by
// ChunkID before scoring". The current implementation skips duplicate score
// additions but still consumes the duplicate's rank slot for later hits.
func TestW2A27RRFDuplicateWithinListDedupeBeforeScoring(t *testing.T) {
	ctx := context.Background()
	r := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{
			w2aHit("a", knowledge.Public, "A"),
			w2aHit("a", knowledge.Public, "A duplicate"),
			w2aHit("b", knowledge.Public, "B"),
		}, nil
	})
	h, err := knowledge.Hybrid(60, r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.Retrieve(ctx, w2aQuery("q"))
	if err != nil {
		t.Fatal(err)
	}
	b, ok := w2aFindHit(got, "b")
	if !ok {
		t.Fatalf("missing hit b: %+v", got)
	}
	wantB := 1.0 / (60.0 + 2.0)
	if !w2aNear(b.Score, wantB) {
		t.Fatalf("duplicate in one list: b score = %v, want %v (deduplicated list [a,b] before scoring, knowledge/hybrid.go:66-68); hits=%v scores: a=%v b=%v",
			b.Score, wantB, w2aHitIDs(got), got[0].Score, b.Score)
	}
}

// --- 8. Re-Ranking (cross-encoder) ------------------------------------------

func TestW2A08RerankCrossEncoder(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	bm25, err := lab.BM25("rust")
	if err != nil {
		t.Fatal(err)
	}
	const target = "expressions/operator-expr.md"
	q := w2aQuery("operator precedence arithmetic overflow")

	basePipe, err := knowledge.NewPipeline(bm25, testkit.DiscardAudit(), knowledge.WithTopK(5))
	if err != nil {
		t.Fatal(err)
	}
	baseRes, err := basePipe.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	basePaths := w2aCitationPaths(baseRes)
	if len(basePaths) == 0 {
		t.Fatal("baseline returned no citations")
	}
	if basePaths[0] == target {
		t.Fatalf("test assumption failed: BM25 baseline already ranks %q first", target)
	}

	rr := &w2aCrossFeatureReranker{}
	rerankedPipe, err := knowledge.NewPipeline(
		bm25, testkit.DiscardAudit(),
		knowledge.WithTopK(5),
		knowledge.WithReranker(rr),
	)
	if err != nil {
		t.Fatal(err)
	}
	rerankedRes, err := rerankedPipe.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	rerankedPaths := w2aCitationPaths(rerankedRes)
	if len(rerankedPaths) == 0 {
		t.Fatal("reranked pipeline returned no citations")
	}
	if rerankedPaths[0] != target {
		t.Fatalf("reranked top = %q, want %q; paths=%v", rerankedPaths[0], target, rerankedPaths)
	}
	if rerankedPaths[0] == basePaths[0] {
		t.Fatalf("reranker did not change the top citation: %q", rerankedPaths[0])
	}
	if len(rr.seenIDs) == 0 {
		t.Fatal("reranker was not called")
	}

	// Secret hits never reach the reranker or output.
	var rerankSeen []string
	captureRR := w2aRerankerFunc(func(_ context.Context, _ string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
		for _, h := range hits {
			rerankSeen = append(rerankSeen, h.ChunkID)
		}
		return append([]knowledge.Hit(nil), hits...), nil
	})
	fakeHits := []knowledge.Hit{
		w2aHit("pub", knowledge.Public, "public text"),
		w2aHit("sec", knowledge.Secret, "SECRET-TEXT"),
		w2aHit("int", knowledge.Internal, "internal text"),
	}
	fakeRet := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return append([]knowledge.Hit(nil), fakeHits...), nil
	})
	secretPipe, err := knowledge.NewPipeline(
		fakeRet, testkit.DiscardAudit(),
		knowledge.WithReranker(captureRR),
	)
	if err != nil {
		t.Fatal(err)
	}
	secretRes, err := secretPipe.Retrieve(ctx, w2aQuery("secret check"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rerankSeen, []string{"pub", "int"}) {
		t.Fatalf("reranker saw %v, want [pub int] (no secret hits)", rerankSeen)
	}
	if len(secretRes.Context.Blocks) != 2 {
		t.Fatalf("context blocks = %d, want 2", len(secretRes.Context.Blocks))
	}
	for _, b := range secretRes.Context.Blocks {
		if strings.Contains(b.Text, "SECRET-TEXT") {
			t.Fatalf("secret text leaked into context: %+v", b)
		}
	}
	for _, c := range secretRes.Citations {
		if c.ChunkID == "sec" {
			t.Fatalf("secret citation leaked: %+v", c)
		}
	}

	// Reranker cannot inject unknown chunk IDs or duplicates.
	unknownRR := w2aRerankerFunc(func(_ context.Context, _ string, _ []knowledge.Hit) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("ghost", knowledge.Public, "ghost")}, nil
	})
	badUnknown, err := knowledge.NewPipeline(fakeRet, testkit.DiscardAudit(), knowledge.WithReranker(unknownRR))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badUnknown.Retrieve(ctx, w2aQuery("q")); !errors.Is(err, knowledge.ErrRerank) {
		t.Fatalf("unknown reranker id err = %v, want ErrRerank", err)
	}
	dupRR := w2aRerankerFunc(func(_ context.Context, _ string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
		return []knowledge.Hit{hits[0], hits[0]}, nil
	})
	badDup, err := knowledge.NewPipeline(fakeRet, testkit.DiscardAudit(), knowledge.WithReranker(dupRR))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badDup.Retrieve(ctx, w2aQuery("q")); !errors.Is(err, knowledge.ErrRerank) {
		t.Fatalf("duplicate reranker id err = %v, want ErrRerank", err)
	}
	portErr := errors.New("rerank failed")
	errRR := w2aRerankerFunc(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
		return nil, portErr
	})
	failing, err := knowledge.NewPipeline(fakeRet, testkit.DiscardAudit(), knowledge.WithReranker(errRR))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := failing.Retrieve(ctx, w2aQuery("q")); !errors.Is(err, knowledge.ErrRerank) || !errors.Is(err, portErr) {
		t.Fatalf("reranker error = %v, want ErrRerank wrapping port error", err)
	}
	if _, err := knowledge.NewPipeline(fakeRet, testkit.DiscardAudit(), knowledge.WithReranker(nil)); !errors.Is(err, knowledge.ErrInvalidConfig) {
		t.Fatalf("nil reranker config err = %v, want ErrInvalidConfig", err)
	}
}

// --- 9. Query Expansion / Transformation ------------------------------------

func TestW2A09QueryExpansionRewrite(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()
	const target = "lifetime-elision.md"
	const original = "How are lifetime annotations omitted from function signatures when returning references?"
	const rewritten = "lifetime elision function signatures"

	spy := &w2aSpyRetriever{base: dense}
	var rewriteInputs []string
	rewriter := w2aRewriterFunc(func(_ context.Context, query string) (string, error) {
		rewriteInputs = append(rewriteInputs, query)
		return rewritten, nil
	})
	rec, err := knowledge.Rewrite(knowledge.RewriteConfig{
		Retriever: spy, Rewriter: rewriter, KeepOriginal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := rec.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rewriteInputs, []string{original}) {
		t.Fatalf("rewriter inputs = %v, want [%q]", rewriteInputs, original)
	}
	if !slices.Equal(spy.texts(), []string{original, rewritten}) {
		t.Fatalf("retriever texts = %v, want [original rewritten]", spy.texts())
	}
	if !w2aHasPath(hits, target) {
		t.Fatalf("rewritten retrieval paths = %v, want %q", w2aPaths(hits), target)
	}
	for _, rq := range spy.queries {
		if rq.Collection != "rust" || rq.TopK != 5 || rq.Principal.Tenant != labTenant {
			t.Fatalf("internal query changed app fields: %+v", rq)
		}
	}

	// Without KeepOriginal only the rewritten query runs.
	spy2 := &w2aSpyRetriever{base: dense}
	rewriteInputs = nil
	rec2, err := knowledge.Rewrite(knowledge.RewriteConfig{Retriever: spy2, Rewriter: rewriter})
	if err != nil {
		t.Fatal(err)
	}
	hits2, err := rec2.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(spy2.texts(), []string{rewritten}) {
		t.Fatalf("retriever texts = %v, want [rewritten]", spy2.texts())
	}
	if !w2aHasPath(hits2, target) {
		t.Fatalf("retrieval paths = %v, want %q", w2aPaths(hits2), target)
	}

	// Config errors.
	base := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil })
	okRW := w2aRewriterFunc(func(context.Context, string) (string, error) { return rewritten, nil })
	for i, cfg := range []knowledge.RewriteConfig{
		{Rewriter: okRW},
		{Retriever: base},
		{Retriever: base, Rewriter: okRW, RRFK: -1},
		{Retriever: base, Rewriter: okRW, MaxQueries: -1},
		{Retriever: base, Rewriter: okRW, MaxQueryBytes: -1},
	} {
		if _, err := knowledge.Rewrite(cfg); !errors.Is(err, knowledge.ErrInvalidConfig) {
			t.Fatalf("config %d err = %v, want ErrInvalidConfig", i, err)
		}
	}

	// Budget errors and port validation.
	capSpy := &w2aSpyRetriever{base: base}
	capRec, err := knowledge.Rewrite(knowledge.RewriteConfig{
		Retriever: capSpy, Rewriter: okRW, KeepOriginal: true, MaxQueries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := capRec.Retrieve(ctx, w2aQuery(original)); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("MaxQueries=1 with KeepOriginal err = %v, want ErrBudget", err)
	}
	if capSpy.calls() != 0 {
		t.Fatalf("retriever calls = %d, want 0 on budget error", capSpy.calls())
	}

	rewriteCalls := 0
	countingRW := w2aRewriterFunc(func(context.Context, string) (string, error) {
		rewriteCalls++
		return rewritten, nil
	})
	longRec, err := knowledge.Rewrite(knowledge.RewriteConfig{
		Retriever: base, Rewriter: countingRW, MaxQueryBytes: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := longRec.Retrieve(ctx, w2aQuery("12345")); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("long input err = %v, want ErrBudget", err)
	}
	if rewriteCalls != 0 {
		t.Fatalf("rewriter calls = %d, want 0 when input over budget", rewriteCalls)
	}
	portErr := errors.New("rewriter down")
	for _, tc := range []struct {
		name string
		port knowledge.QueryRewriter
		max  int
		want error
	}{
		{name: "port error", port: w2aRewriterFunc(func(context.Context, string) (string, error) { return "", portErr }), want: portErr},
		{name: "blank rewrite", port: w2aRewriterFunc(func(context.Context, string) (string, error) { return " ", nil }), want: knowledge.ErrInvalidQuery},
		{name: "oversized rewrite", port: w2aRewriterFunc(func(context.Context, string) (string, error) { return "12345", nil }), max: 4, want: knowledge.ErrBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := knowledge.Rewrite(knowledge.RewriteConfig{Retriever: base, Rewriter: tc.port, MaxQueryBytes: tc.max})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rec.Retrieve(ctx, w2aQuery("ok")); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	// Application filter is preserved for every internal query.
	filterSpy := &w2aSpyRetriever{base: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("h1", knowledge.Public, "H")}, nil
	})}
	filterRec, err := knowledge.Rewrite(knowledge.RewriteConfig{
		Retriever: filterSpy, Rewriter: okRW, KeepOriginal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fq := w2aQuery(original)
	fq.Filter = map[string]string{"path": "expressions/operator-expr.md"}
	if _, err := filterRec.Retrieve(ctx, fq); err != nil {
		t.Fatal(err)
	}
	if len(filterSpy.queries) != 2 {
		t.Fatalf("internal queries = %d, want 2", len(filterSpy.queries))
	}
	wantFilter := map[string]string{"path": "expressions/operator-expr.md"}
	for _, rq := range filterSpy.queries {
		if !maps.Equal(rq.Filter, wantFilter) {
			t.Fatalf("internal query filter = %v, want %v", rq.Filter, wantFilter)
		}
	}
	if !maps.Equal(fq.Filter, wantFilter) {
		t.Fatalf("caller filter mutated: %v", fq.Filter)
	}
}

// --- 10. Multi-Query ---------------------------------------------------------

func TestW2A10MultiQuery(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()
	const target = "lifetime-elision.md"
	const original = "How are lifetimes inferred for returned references?"
	variant1 := "lifetime elision function signatures"
	variant2 := "lifetime elision trait object default bounds"

	spy := &w2aSpyRetriever{base: dense}
	var expandInputs []string
	expander := w2aExpanderFunc(func(_ context.Context, query string) ([]string, error) {
		expandInputs = append(expandInputs, query)
		return []string{variant1, variant2, variant1}, nil
	})
	rec, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
		Retriever: spy, Expander: expander, KeepOriginal: true, MaxQueries: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := rec.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(expandInputs, []string{original}) {
		t.Fatalf("expander inputs = %v, want [%q]", expandInputs, original)
	}
	wantTexts := []string{original, variant1, variant2}
	if !slices.Equal(spy.texts(), wantTexts) {
		t.Fatalf("retriever texts = %v, want %v (duplicate variant deduped)", spy.texts(), wantTexts)
	}
	if !w2aHasPath(hits, target) {
		t.Fatalf("multi-query paths = %v, want %q", w2aPaths(hits), target)
	}

	// Query cap enforced before any retrieval.
	capSpy := &w2aSpyRetriever{base: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("h", knowledge.Public, "H")}, nil
	})}
	capExpander := w2aExpanderFunc(func(context.Context, string) ([]string, error) {
		return []string{"q1", "q2"}, nil
	})
	capRec, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
		Retriever: capSpy, Expander: capExpander, MaxQueries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := capRec.Retrieve(ctx, w2aQuery("original")); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("expanded queries > MaxQueries err = %v, want ErrBudget", err)
	}
	if capSpy.calls() != 0 {
		t.Fatalf("retriever calls = %d, want 0 on query cap error", capSpy.calls())
	}
	capRec2, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
		Retriever: capSpy,
		Expander: w2aExpanderFunc(func(context.Context, string) ([]string, error) {
			return []string{"q1"}, nil
		}),
		KeepOriginal: true, MaxQueries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := capRec2.Retrieve(ctx, w2aQuery("original")); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("KeepOriginal unique queries > MaxQueries err = %v, want ErrBudget", err)
	}
	if capSpy.calls() != 0 {
		t.Fatalf("retriever calls = %d, want 0", capSpy.calls())
	}

	// Dedupe expanded queries that repeat the original or each other.
	dedupeSpy := &w2aSpyRetriever{base: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("h", knowledge.Public, "H")}, nil
	})}
	dedupeRec, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
		Retriever: dedupeSpy,
		Expander: w2aExpanderFunc(func(context.Context, string) ([]string, error) {
			return []string{"original", variant1, variant1, "original"}, nil
		}),
		KeepOriginal: true, MaxQueries: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dedupeRec.Retrieve(ctx, w2aQuery("original")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dedupeSpy.texts(), []string{"original", variant1}) {
		t.Fatalf("deduped retriever texts = %v, want [original %s]", dedupeSpy.texts(), variant1)
	}

	// Validation and config errors.
	for i, cfg := range []knowledge.MultiQueryConfig{
		{Expander: capExpander},
		{Retriever: capSpy},
		{Retriever: capSpy, Expander: capExpander, RRFK: -1},
		{Retriever: capSpy, Expander: capExpander, MaxQueries: -1},
		{Retriever: capSpy, Expander: capExpander, MaxQueryBytes: -1},
	} {
		if _, err := knowledge.MultiQuery(cfg); !errors.Is(err, knowledge.ErrInvalidConfig) {
			t.Fatalf("config %d err = %v, want ErrInvalidConfig", i, err)
		}
	}
	portErr := errors.New("expander down")
	for _, tc := range []struct {
		name string
		port knowledge.QueryExpander
		max  int
		want error
	}{
		{name: "port error", port: w2aExpanderFunc(func(context.Context, string) ([]string, error) { return nil, portErr }), want: portErr},
		{name: "empty expansion", port: w2aExpanderFunc(func(context.Context, string) ([]string, error) { return nil, nil }), want: knowledge.ErrInvalidQuery},
		{name: "blank variant", port: w2aExpanderFunc(func(context.Context, string) ([]string, error) { return []string{"q1", " "}, nil }), want: knowledge.ErrInvalidQuery},
		{name: "oversized variant", port: w2aExpanderFunc(func(context.Context, string) ([]string, error) { return []string{"12345"}, nil }), max: 4, want: knowledge.ErrBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
				Retriever: capSpy, Expander: tc.port, MaxQueryBytes: tc.max,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rec.Retrieve(ctx, w2aQuery("ok")); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// Reproducer for knowledge/query_recipes.go:33-35: "MaxQueries counts the
// unique queries sent to Retriever". The implementation checks the raw
// expanded slice length at line 81 before deduplicating.
func TestW2A10MultiQueryDuplicateCapCountsUnique(t *testing.T) {
	ctx := context.Background()
	calls := 0
	r := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		calls++
		return []knowledge.Hit{w2aHit("h", knowledge.Public, "H")}, nil
	})
	rec, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
		Retriever: r,
		Expander: w2aExpanderFunc(func(context.Context, string) ([]string, error) {
			return []string{"q1", "q1"}, nil
		}),
		MaxQueries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := rec.Retrieve(ctx, w2aQuery("original"))
	if err != nil {
		t.Fatalf("unique expanded queries = 1 <= MaxQueries=1, but Retrieve failed: %v (knowledge/query_recipes.go:81 checks raw len before dedupe)", err)
	}
	if calls != 1 {
		t.Fatalf("retriever calls = %d, want 1", calls)
	}
	if len(hits) != 1 || hits[0].ChunkID != "h" {
		t.Fatalf("hits = %+v, want [h]", hits)
	}
}

// --- 11. HyDE ----------------------------------------------------------------

func TestW2A11HyDE(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()
	const target = "lifetime-elision.md"
	const original = "How can a function return a reference without writing a lifetime annotation?"
	const hypothetical = "Lifetime elision rules allow lifetime parameters to be omitted in function signatures. " +
		"Each elided lifetime in the parameters becomes a distinct lifetime parameter, and if exactly one lifetime " +
		"is used in the parameters it is assigned to all elided output lifetimes."

	spy := &w2aSpyRetriever{base: dense}
	var genInputs []string
	gen := w2aGeneratorFunc(func(_ context.Context, query string) (string, error) {
		genInputs = append(genInputs, query)
		return hypothetical, nil
	})
	rec, err := knowledge.HyDE(knowledge.HyDEConfig{
		Retriever: spy, Generator: gen, KeepOriginal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := rec.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(genInputs, []string{original}) {
		t.Fatalf("generator inputs = %v, want [%q]", genInputs, original)
	}
	if !slices.Equal(spy.texts(), []string{original, hypothetical}) {
		t.Fatalf("retriever texts = %v, want [original hypothetical]", spy.texts())
	}
	if !w2aHasPath(hits, target) {
		t.Fatalf("HyDE paths = %v, want %q", w2aPaths(hits), target)
	}

	// Without KeepOriginal only the hypothetical passage is retrieved.
	spy2 := &w2aSpyRetriever{base: dense}
	genInputs = nil
	rec2, err := knowledge.HyDE(knowledge.HyDEConfig{Retriever: spy2, Generator: gen})
	if err != nil {
		t.Fatal(err)
	}
	hits2, err := rec2.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(spy2.texts(), []string{hypothetical}) {
		t.Fatalf("retriever texts = %v, want [hypothetical]", spy2.texts())
	}
	if !w2aHasPath(hits2, target) {
		t.Fatalf("HyDE paths = %v, want %q", w2aPaths(hits2), target)
	}

	// Identical hypothetical and original are deduplicated.
	dedupeSpy := &w2aSpyRetriever{base: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("h", knowledge.Public, "H")}, nil
	})}
	sameGen := w2aGeneratorFunc(func(_ context.Context, query string) (string, error) { return query, nil })
	dedupeRec, err := knowledge.HyDE(knowledge.HyDEConfig{Retriever: dedupeSpy, Generator: sameGen, KeepOriginal: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dedupeRec.Retrieve(ctx, w2aQuery("same")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dedupeSpy.texts(), []string{"same"}) {
		t.Fatalf("deduped texts = %v, want [same]", dedupeSpy.texts())
	}

	// Config and runtime errors.
	base := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil })
	okGen := w2aGeneratorFunc(func(context.Context, string) (string, error) { return hypothetical, nil })
	for i, cfg := range []knowledge.HyDEConfig{
		{Generator: okGen},
		{Retriever: base},
		{Retriever: base, Generator: okGen, RRFK: -1},
		{Retriever: base, Generator: okGen, MaxQueryBytes: -1},
		{Retriever: base, Generator: okGen, MaxDocumentBytes: -1},
	} {
		if _, err := knowledge.HyDE(cfg); !errors.Is(err, knowledge.ErrInvalidConfig) {
			t.Fatalf("config %d err = %v, want ErrInvalidConfig", i, err)
		}
	}
	genCalls := 0
	countingGen := w2aGeneratorFunc(func(context.Context, string) (string, error) {
		genCalls++
		return hypothetical, nil
	})
	longRec, err := knowledge.HyDE(knowledge.HyDEConfig{Retriever: base, Generator: countingGen, MaxQueryBytes: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := longRec.Retrieve(ctx, w2aQuery("12345")); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("long input err = %v, want ErrBudget", err)
	}
	if genCalls != 0 {
		t.Fatalf("generator calls = %d, want 0", genCalls)
	}
	portErr := errors.New("generator down")
	for _, tc := range []struct {
		name     string
		gen      knowledge.HypotheticalGenerator
		maxDoc   int
		ctx      context.Context
		query    knowledge.Query
		want     error
		wantPort error
	}{
		{name: "port error", gen: w2aGeneratorFunc(func(context.Context, string) (string, error) { return "", portErr }), ctx: ctx, query: w2aQuery("q"), wantPort: portErr},
		{name: "blank document", gen: w2aGeneratorFunc(func(context.Context, string) (string, error) { return " ", nil }), ctx: ctx, query: w2aQuery("q"), want: knowledge.ErrInvalidQuery},
		{name: "document budget", gen: w2aGeneratorFunc(func(context.Context, string) (string, error) { return "12345", nil }), maxDoc: 4, ctx: ctx, query: w2aQuery("q"), want: knowledge.ErrBudget},
		{name: "nil context", gen: okGen, ctx: nil, query: w2aQuery("q"), want: knowledge.ErrInvalidQuery},
		{name: "blank query", gen: okGen, ctx: ctx, query: w2aBlankQuery(), want: knowledge.ErrInvalidQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := knowledge.HyDE(knowledge.HyDEConfig{Retriever: base, Generator: tc.gen, MaxDocumentBytes: tc.maxDoc})
			if err != nil {
				t.Fatal(err)
			}
			_, err = rec.Retrieve(tc.ctx, tc.query)
			if tc.wantPort != nil {
				if !errors.Is(err, tc.wantPort) {
					t.Fatalf("err = %v, want wrapped %v", err, tc.wantPort)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func w2aBlankQuery() knowledge.Query {
	q := w2aQuery(" ")
	return q
}

// --- 12. Step-back Prompting ------------------------------------------------

func TestW2A12StepBackPrompting(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()
	const target = "lifetime-elision.md"
	const original = "How do I avoid a dangling reference when returning a reference from a function with one argument?"
	const stepBack = "lifetime elision rules in function signatures"

	directOriginal, err := dense.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	if w2aHasPath(directOriginal, target) {
		t.Fatalf("test assumption changed: original dense paths = %v already contain %q", w2aPaths(directOriginal), target)
	}
	directStepBack, err := dense.Retrieve(ctx, w2aQuery(stepBack))
	if err != nil {
		t.Fatal(err)
	}
	if !w2aHasPath(directStepBack, target) {
		t.Fatalf("step-back dense paths = %v, want %q", w2aPaths(directStepBack), target)
	}

	spy := &w2aSpyRetriever{base: dense}
	var inputs []string
	stepBackPort := w2aRewriterFunc(func(_ context.Context, query string) (string, error) {
		inputs = append(inputs, query)
		if query != original {
			t.Errorf("step-back input = %q, want original", query)
		}
		return stepBack, nil
	})
	rec, err := knowledge.Rewrite(knowledge.RewriteConfig{
		Retriever: spy, Rewriter: stepBackPort, KeepOriginal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := rec.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inputs, []string{original}) {
		t.Fatalf("step-back inputs = %v, want [original]", inputs)
	}
	if !slices.Equal(spy.texts(), []string{original, stepBack}) {
		t.Fatalf("retriever texts = %v, want [original stepBack]", spy.texts())
	}
	if !w2aHasPath(hits, target) {
		t.Fatalf("step-back fused paths = %v, want broad target %q", w2aPaths(hits), target)
	}
	if !w2aHasPath(hits, "items/functions.md") {
		t.Fatalf("fused paths = %v, want original-query contribution items/functions.md kept beside step-back", w2aPaths(hits))
	}

	// Fused score combines ranks from original and step-back for a shared hit.
	shared := w2aRetrieverFunc(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
		if q.Text == original {
			return []knowledge.Hit{w2aHit("shared", knowledge.Public, "S")}, nil
		}
		return []knowledge.Hit{w2aHit("shared", knowledge.Public, "S")}, nil
	})
	fusedRec, err := knowledge.Rewrite(knowledge.RewriteConfig{
		Retriever: shared,
		Rewriter: w2aRewriterFunc(func(context.Context, string) (string, error) {
			return stepBack, nil
		}),
		KeepOriginal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fusedHits, err := fusedRec.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	if h, ok := w2aFindHit(fusedHits, "shared"); !ok {
		t.Fatalf("shared hit missing from fused result: %+v", fusedHits)
	} else if want := 2.0 / (60.0 + 1.0); !w2aNear(h.Score, want) {
		t.Fatalf("shared hit score = %v, want %v (both original and step-back lists)", h.Score, want)
	}
}

// --- 13. Sub-question Decomposition -----------------------------------------

func TestW2A13SubQuestionDecomposition(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()
	const target1 = "lifetime-elision.md"
	const target2 = "expressions/operator-expr.md"
	const original = "What are the lifetime elision rules in function signatures, and how do integer operators overflow and panic in debug mode?"
	const sub1 = "lifetime elision function signatures"
	const sub2 = "operator overflow debug mode"

	spy := &w2aSpyRetriever{base: dense}
	var inputs []string
	decomposer := w2aDecomposerFunc(func(_ context.Context, query string) ([]string, error) {
		inputs = append(inputs, query)
		return []string{sub1, sub2}, nil
	})
	rec, err := knowledge.Decompose(knowledge.DecomposeConfig{
		Retriever: spy, Decomposer: decomposer, MaxSubqueries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	q := labQuery(original, "rust", 10)
	hits, err := rec.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inputs, []string{original}) {
		t.Fatalf("decomposer inputs = %v, want [%q]", inputs, original)
	}
	if !slices.Equal(spy.texts(), []string{sub1, sub2}) {
		t.Fatalf("retriever texts = %v, want [sub1 sub2]", spy.texts())
	}
	if !w2aHasPath(hits, target1) {
		t.Fatalf("fused paths = %v, want subquery target %q", w2aPaths(hits), target1)
	}
	if !w2aHasPath(hits, target2) {
		t.Fatalf("fused paths = %v, want subquery target %q", w2aPaths(hits), target2)
	}

	// MaxSubqueries enforced before retrieval.
	capSpy := &w2aSpyRetriever{base: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("h", knowledge.Public, "H")}, nil
	})}
	capRec, err := knowledge.Decompose(knowledge.DecomposeConfig{
		Retriever: capSpy, Decomposer: decomposer, MaxSubqueries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := capRec.Retrieve(ctx, w2aQuery(original)); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("MaxSubqueries=1 err = %v, want ErrBudget", err)
	}
	if capSpy.calls() != 0 {
		t.Fatalf("retriever calls = %d, want 0 on MaxSubqueries error", capSpy.calls())
	}

	// Duplicate subqueries dedupe and KeepOriginal adds the original once.
	dedupeSpy := &w2aSpyRetriever{base: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{w2aHit("h", knowledge.Public, "H")}, nil
	})}
	dedupeRec, err := knowledge.Decompose(knowledge.DecomposeConfig{
		Retriever: dedupeSpy,
		Decomposer: w2aDecomposerFunc(func(context.Context, string) ([]string, error) {
			return []string{sub1, sub1, sub2, original}, nil
		}),
		KeepOriginal: true, MaxSubqueries: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dedupeRec.Retrieve(ctx, w2aQuery(original)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dedupeSpy.texts(), []string{original, sub1, sub2}) {
		t.Fatalf("deduped retriever texts = %v, want [original sub1 sub2]", dedupeSpy.texts())
	}

	// Config and runtime errors.
	base := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil })
	okDec := w2aDecomposerFunc(func(context.Context, string) ([]string, error) { return []string{sub1}, nil })
	for i, cfg := range []knowledge.DecomposeConfig{
		{Decomposer: okDec},
		{Retriever: base},
		{Retriever: base, Decomposer: okDec, RRFK: -1},
		{Retriever: base, Decomposer: okDec, MaxSubqueries: -1},
		{Retriever: base, Decomposer: okDec, MaxQueryBytes: -1},
	} {
		if _, err := knowledge.Decompose(cfg); !errors.Is(err, knowledge.ErrInvalidConfig) {
			t.Fatalf("config %d err = %v, want ErrInvalidConfig", i, err)
		}
	}
	portErr := errors.New("decomposer down")
	for _, tc := range []struct {
		name string
		port knowledge.QueryDecomposer
		max  int
		want error
	}{
		{name: "port error", port: w2aDecomposerFunc(func(context.Context, string) ([]string, error) { return nil, portErr }), want: portErr},
		{name: "no subqueries", port: w2aDecomposerFunc(func(context.Context, string) ([]string, error) { return nil, nil }), want: knowledge.ErrInvalidQuery},
		{name: "blank subquery", port: w2aDecomposerFunc(func(context.Context, string) ([]string, error) { return []string{sub1, " "}, nil }), want: knowledge.ErrInvalidQuery},
		{name: "oversized subquery", port: w2aDecomposerFunc(func(context.Context, string) ([]string, error) { return []string{"12345"}, nil }), max: 4, want: knowledge.ErrBudget},
		{name: "too many subqueries", port: w2aDecomposerFunc(func(context.Context, string) ([]string, error) { return []string{"a", "b"}, nil }), want: knowledge.ErrBudget, max: -999},
		{name: "nil context", port: okDec, want: knowledge.ErrInvalidQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := knowledge.DecomposeConfig{Retriever: base, Decomposer: tc.port, MaxQueryBytes: tc.max}
			if tc.max == -999 {
				cfg.MaxQueryBytes = 0
				cfg.MaxSubqueries = 1
			}
			rec, err := knowledge.Decompose(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctxArg := ctx
			if tc.name == "nil context" {
				ctxArg = nil
			}
			_, err = rec.Retrieve(ctxArg, w2aQuery("ok"))
			if tc.want == portErr {
				if !errors.Is(err, portErr) {
					t.Fatalf("err = %v, want wrapped %v", err, portErr)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// --- 15. Adaptive / Modular RAG ---------------------------------------------

func TestW2A15AdaptiveModularRAG(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	bm25, err := lab.BM25("rust")
	if err != nil {
		t.Fatal(err)
	}
	dense := lab.DenseRetriever()

	lexicalSpy := &w2aSpyRetriever{base: bm25}
	semanticSpy := &w2aSpyRetriever{base: dense}
	scopedBaseSpy := &w2aSpyRetriever{base: bm25}
	scoped := &w2aFilterRetriever{
		base:   scopedBaseSpy,
		filter: map[string]string{"path": "expressions/operator-expr.md"},
	}
	var routed []string
	router := w2aRouterFunc(func(_ context.Context, query string) (string, error) {
		routed = append(routed, query)
		q := strings.ToLower(query)
		switch {
		case strings.Contains(q, "grammar") || strings.Contains(q, "syntax"):
			return "lexical", nil
		case strings.Contains(q, "explain") || strings.Contains(q, "meaning"):
			return "semantic", nil
		case strings.Contains(q, "only"):
			return "scoped", nil
		default:
			return "missing", nil
		}
	})
	rec, err := knowledge.Route(knowledge.RouteConfig{
		Routes: map[string]knowledge.Retriever{
			"lexical":  lexicalSpy,
			"semantic": semanticSpy,
			"scoped":   scoped,
		},
		Router: router,
	})
	if err != nil {
		t.Fatal(err)
	}

	q1 := w2aQuery("grammar syntax operator expression")
	h1, err := rec.Retrieve(ctx, q1)
	if err != nil {
		t.Fatal(err)
	}
	direct1, err := bm25.Retrieve(ctx, q1)
	if err != nil {
		t.Fatal(err)
	}
	if lexicalSpy.calls() != 1 || semanticSpy.calls() != 0 || scopedBaseSpy.calls() != 0 {
		t.Fatalf("lexical route calls = lexical:%d semantic:%d scoped:%d, want 1,0,0",
			lexicalSpy.calls(), semanticSpy.calls(), scopedBaseSpy.calls())
	}
	if !slices.Equal(w2aHitIDs(h1), w2aHitIDs(direct1)) {
		t.Fatalf("lexical route result %v != direct BM25 %v", w2aHitIDs(h1), w2aHitIDs(direct1))
	}
	if len(h1) == 0 || w2aPathOf(h1[0]) != "expressions/operator-expr.md" {
		t.Fatalf("lexical top = %v, want operator-expr.md", w2aPaths(h1))
	}

	q2 := w2aQuery("explain what lifetimes mean for references")
	h2, err := rec.Retrieve(ctx, q2)
	if err != nil {
		t.Fatal(err)
	}
	direct2, err := dense.Retrieve(ctx, q2)
	if err != nil {
		t.Fatal(err)
	}
	if lexicalSpy.calls() != 1 || semanticSpy.calls() != 1 || scopedBaseSpy.calls() != 0 {
		t.Fatalf("semantic route calls = lexical:%d semantic:%d scoped:%d, want 1,1,0",
			lexicalSpy.calls(), semanticSpy.calls(), scopedBaseSpy.calls())
	}
	if !slices.Equal(w2aHitIDs(h2), w2aHitIDs(direct2)) {
		t.Fatalf("semantic route result %v != direct dense %v", w2aHitIDs(h2), w2aHitIDs(direct2))
	}
	if len(h2) == 0 {
		t.Fatal("semantic route returned no hits")
	}
	if slices.Equal(w2aPaths(h1), w2aPaths(h2)) {
		t.Fatalf("adaptive routes returned identical docs: %v", w2aPaths(h1))
	}

	q3 := w2aQuery("only operator overflow")
	h3, err := rec.Retrieve(ctx, q3)
	if err != nil {
		t.Fatal(err)
	}
	if lexicalSpy.calls() != 1 || semanticSpy.calls() != 1 || scopedBaseSpy.calls() != 1 {
		t.Fatalf("scoped route calls = lexical:%d semantic:%d scoped:%d, want 1,1,1",
			lexicalSpy.calls(), semanticSpy.calls(), scopedBaseSpy.calls())
	}
	w2aAllHitsHavePath(t, h3, "expressions/operator-expr.md")
	if len(scopedBaseSpy.queries) != 1 || scopedBaseSpy.queries[0].Filter["path"] != "expressions/operator-expr.md" {
		t.Fatalf("scoped route query filter = %+v, want path=expressions/operator-expr.md", scopedBaseSpy.queries)
	}
	if !slices.Equal(routed, []string{q1.Text, q2.Text, q3.Text}) {
		t.Fatalf("router inputs = %v, want original query texts", routed)
	}
}

// --- 21. Metadata Filtering --------------------------------------------------

func TestW2A21MetadataFiltering(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	bm25, err := lab.BM25("rust")
	if err != nil {
		t.Fatal(err)
	}
	dense := lab.DenseRetriever()
	const targetPath = "expressions/operator-expr.md"
	const targetTitle = "Operator expressions"

	// Dense/pgvector exact filter.
	qDense := w2aQuery("lifetime elision function signatures")
	qDense.Filter = map[string]string{"path": targetPath}
	denseHits, err := dense.Retrieve(ctx, qDense)
	if err != nil {
		t.Fatal(err)
	}
	w2aAllHitsHavePath(t, denseHits, targetPath)
	for _, h := range denseHits {
		if h.TenantID != labTenant {
			t.Fatalf("dense hit tenant = %q, want %q", h.TenantID, labTenant)
		}
		if h.Metadata["path"] != targetPath {
			t.Fatalf("dense hit metadata filter not preserved: %v", h.Metadata)
		}
	}

	// BM25 exact filter.
	qBM := w2aQuery("operator overflow")
	qBM.Filter = map[string]string{"path": targetPath}
	bmHits, err := bm25.Retrieve(ctx, qBM)
	if err != nil {
		t.Fatal(err)
	}
	w2aAllHitsHavePath(t, bmHits, targetPath)
	for _, h := range bmHits {
		if h.Metadata["path"] != targetPath {
			t.Fatalf("BM25 hit metadata filter not preserved: %v", h.Metadata)
		}
	}

	// Multiple exact metadata restrictions.
	qMulti := w2aQuery("lifetime elision function signatures")
	qMulti.Filter = map[string]string{"path": targetPath, "title": targetTitle}
	multiHits, err := dense.Retrieve(ctx, qMulti)
	if err != nil {
		t.Fatal(err)
	}
	w2aAllHitsHavePath(t, multiHits, targetPath)
	for _, h := range multiHits {
		if h.Metadata["title"] != targetTitle {
			t.Fatalf("multi-filter hit title = %q, want %q", h.Metadata["title"], targetTitle)
		}
	}

	// Nonexistent metadata match returns empty, not an error.
	for _, tc := range []struct {
		name      string
		retriever knowledge.Retriever
		text      string
		filter    map[string]string
	}{
		{name: "dense missing path", retriever: dense, text: "lifetime elision function signatures", filter: map[string]string{"path": "missing/nowhere.md"}},
		{name: "bm25 missing path", retriever: bm25, text: "operator overflow", filter: map[string]string{"path": "missing/nowhere.md"}},
		{name: "dense unknown key", retriever: dense, text: "lifetime elision function signatures", filter: map[string]string{"nosuchkey": "value"}},
		{name: "bm25 unknown key", retriever: bm25, text: "operator overflow", filter: map[string]string{"nosuchkey": "value"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := w2aQuery(tc.text)
			q.Filter = tc.filter
			hits, err := tc.retriever.Retrieve(ctx, q)
			if err != nil {
				t.Fatalf("err = %v, want nil for empty filter result", err)
			}
			if len(hits) != 0 {
				t.Fatalf("hits = %v, want empty for unmatched filter", w2aPaths(hits))
			}
		})
	}

	// Cross-tenant isolation: foreign tenant gets no demo rows; BM25 rejects.
	qForeign := w2aQuery("operator overflow")
	qForeign.Principal = gobellim.Principal{UserID: "mallory", Tenant: "other"}
	qForeign.Filter = map[string]string{"path": targetPath}
	foreignDense, err := dense.Retrieve(ctx, qForeign)
	if err != nil {
		t.Fatalf("dense foreign tenant err = %v, want empty result without leakage", err)
	}
	if len(foreignDense) != 0 {
		t.Fatalf("cross-tenant leakage through dense filter: %v", w2aPaths(foreignDense))
	}
	if _, err := bm25.Retrieve(ctx, qForeign); !errors.Is(err, knowledge.ErrTenantMismatch) {
		t.Fatalf("BM25 foreign tenant err = %v, want ErrTenantMismatch", err)
	}

	// Pipeline validates filters and passes valid filters to the retriever.
	var captured []knowledge.Query
	fakeBase := w2aRetrieverFunc(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
		captured = append(captured, q)
		return []knowledge.Hit{w2aHit("c1", knowledge.Public, "text")}, nil
	})
	pipe, err := knowledge.NewPipeline(fakeBase, testkit.DiscardAudit())
	if err != nil {
		t.Fatal(err)
	}
	validQ := w2aQuery("query")
	validQ.Filter = map[string]string{"path": targetPath}
	if _, err := pipe.Retrieve(ctx, validQ); err != nil {
		t.Fatal(err)
	}
	if len(captured) != 1 || !maps.Equal(captured[0].Filter, validQ.Filter) {
		t.Fatalf("pipeline did not pass filter through: %+v", captured)
	}
	manyEntries := make(map[string]string, 17)
	for i := 0; i < 17; i++ {
		manyEntries[string(rune('a'+i))] = "v"
	}
	for _, tc := range []struct {
		name   string
		filter map[string]string
	}{
		{name: "too many entries", filter: manyEntries},
		{name: "empty key", filter: map[string]string{" ": "v"}},
		{name: "long key", filter: map[string]string{strings.Repeat("k", 129): "v"}},
		{name: "long value", filter: map[string]string{"path": strings.Repeat("v", 1025)}},
	} {
		t.Run("pipeline "+tc.name, func(t *testing.T) {
			before := len(captured)
			badQ := w2aQuery("query")
			badQ.Filter = tc.filter
			if _, err := pipe.Retrieve(ctx, badQ); !errors.Is(err, knowledge.ErrInvalidQuery) {
				t.Fatalf("err = %v, want ErrInvalidQuery", err)
			}
			if len(captured) != before {
				t.Fatalf("retriever called on invalid filter")
			}
		})
	}

	// End-to-end pipeline keeps filter restriction into citations.
	realPipe, err := knowledge.NewPipeline(dense, testkit.DiscardAudit(), knowledge.WithTopK(5))
	if err != nil {
		t.Fatal(err)
	}
	realRes, err := realPipe.Retrieve(ctx, qDense)
	if err != nil {
		t.Fatal(err)
	}
	if len(realRes.Citations) == 0 {
		t.Fatal("pipeline returned no citations for filtered query")
	}
	for i, path := range w2aCitationPaths(realRes) {
		if path != targetPath {
			t.Fatalf("pipeline citation %d path = %q, want %q", i, path, targetPath)
		}
	}
}

// --- 23. Routing RAG --------------------------------------------------------

func TestW2A23RoutingRAG(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	bm25, err := lab.BM25("rust")
	if err != nil {
		t.Fatal(err)
	}
	const opPath = "expressions/operator-expr.md"
	const lifePath = "lifetime-elision.md"

	opSpy := &w2aSpyRetriever{base: bm25}
	lifeSpy := &w2aSpyRetriever{base: bm25}
	operators := &w2aFilterRetriever{base: opSpy, filter: map[string]string{"path": opPath}}
	lifetimes := &w2aFilterRetriever{base: lifeSpy, filter: map[string]string{"path": lifePath}}
	router := w2aRouterFunc(func(_ context.Context, query string) (string, error) {
		q := strings.ToLower(query)
		switch {
		case strings.Contains(q, "lifetime"):
			return "lifetimes", nil
		case strings.Contains(q, "operator"):
			return "operators", nil
		default:
			return "missing", nil
		}
	})
	rec, err := knowledge.Route(knowledge.RouteConfig{
		Routes: map[string]knowledge.Retriever{
			"operators": operators,
			"lifetimes": lifetimes,
		},
		Router: router,
	})
	if err != nil {
		t.Fatal(err)
	}

	hLife, err := rec.Retrieve(ctx, w2aQuery("lifetime elision"))
	if err != nil {
		t.Fatal(err)
	}
	w2aAllHitsHavePath(t, hLife, lifePath)
	if lifeSpy.calls() != 1 || opSpy.calls() != 0 {
		t.Fatalf("lifetime route calls = life:%d op:%d, want 1,0", lifeSpy.calls(), opSpy.calls())
	}
	hOp, err := rec.Retrieve(ctx, w2aQuery("operator overflow"))
	if err != nil {
		t.Fatal(err)
	}
	w2aAllHitsHavePath(t, hOp, opPath)
	if lifeSpy.calls() != 1 || opSpy.calls() != 1 {
		t.Fatalf("operator route calls = life:%d op:%d, want 1,1", lifeSpy.calls(), opSpy.calls())
	}
	if slices.Equal(w2aHitIDs(hLife), w2aHitIDs(hOp)) {
		t.Fatalf("different routes returned identical docs: %v", w2aHitIDs(hLife))
	}

	// Unknown route fails closed without Default.
	if _, err := rec.Retrieve(ctx, w2aQuery("unmatched topic")); !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("unknown route err = %v, want ErrInvalidQuery", err)
	}
	if lifeSpy.calls() != 1 || opSpy.calls() != 1 {
		t.Fatalf("retriever called for unknown route: life:%d op:%d", lifeSpy.calls(), opSpy.calls())
	}

	// Default route fallback when configured.
	defLifeSpy := &w2aSpyRetriever{base: bm25}
	defOpSpy := &w2aSpyRetriever{base: bm25}
	defRec, err := knowledge.Route(knowledge.RouteConfig{
		Routes: map[string]knowledge.Retriever{
			"operators": &w2aFilterRetriever{base: defOpSpy, filter: map[string]string{"path": opPath}},
			"lifetimes": &w2aFilterRetriever{base: defLifeSpy, filter: map[string]string{"path": lifePath}},
		},
		Router:  w2aRouterFunc(func(context.Context, string) (string, error) { return "missing", nil }),
		Default: "lifetimes",
	})
	if err != nil {
		t.Fatal(err)
	}
	hFallback, err := defRec.Retrieve(ctx, w2aQuery("lifetime elision"))
	if err != nil {
		t.Fatal(err)
	}
	w2aAllHitsHavePath(t, hFallback, lifePath)
	if defLifeSpy.calls() != 1 || defOpSpy.calls() != 0 {
		t.Fatalf("default fallback calls = life:%d op:%d, want 1,0", defLifeSpy.calls(), defOpSpy.calls())
	}

	// Config validation.
	ok := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil })
	okRouter := w2aRouterFunc(func(context.Context, string) (string, error) { return "r", nil })
	for i, cfg := range []knowledge.RouteConfig{
		{Routes: map[string]knowledge.Retriever{"r": ok}},
		{Router: okRouter},
		{Routes: map[string]knowledge.Retriever{"r": nil}, Router: okRouter},
		{Routes: map[string]knowledge.Retriever{"": ok}, Router: okRouter},
		{Routes: map[string]knowledge.Retriever{strings.Repeat("r", 129): ok}, Router: okRouter},
		{Routes: map[string]knowledge.Retriever{"r": ok}, Router: okRouter, Default: "other"},
		{Routes: map[string]knowledge.Retriever{"r": ok}, Router: okRouter, MaxQueryBytes: -1},
	} {
		if _, err := knowledge.Route(cfg); !errors.Is(err, knowledge.ErrInvalidConfig) {
			t.Fatalf("config %d err = %v, want ErrInvalidConfig", i, err)
		}
	}

	// Runtime route name and query validation.
	routeCalls := 0
	baseRet := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		routeCalls++
		return []knowledge.Hit{w2aHit("h", knowledge.Public, "H")}, nil
	})
	portErr := errors.New("router down")
	for _, tc := range []struct {
		name     string
		router   knowledge.QueryRouter
		query    knowledge.Query
		ctx      context.Context
		maxQuery int
		want     error
	}{
		{name: "empty route", router: w2aRouterFunc(func(context.Context, string) (string, error) { return "", nil }), query: w2aQuery("q"), ctx: ctx, want: knowledge.ErrInvalidQuery},
		{name: "oversized route", router: w2aRouterFunc(func(context.Context, string) (string, error) { return strings.Repeat("r", 129), nil }), query: w2aQuery("q"), ctx: ctx, want: knowledge.ErrInvalidQuery},
		{name: "router error", router: w2aRouterFunc(func(context.Context, string) (string, error) { return "", portErr }), query: w2aQuery("q"), ctx: ctx, want: portErr},
		{name: "oversized query", router: w2aRouterFunc(func(context.Context, string) (string, error) { return "r", nil }), query: w2aQuery("12345"), ctx: ctx, maxQuery: 4, want: knowledge.ErrBudget},
		{name: "nil context", router: w2aRouterFunc(func(context.Context, string) (string, error) { return "r", nil }), query: w2aQuery("q"), ctx: nil, want: knowledge.ErrInvalidQuery},
		{name: "blank query", router: w2aRouterFunc(func(context.Context, string) (string, error) { return "r", nil }), query: w2aQuery(" "), ctx: ctx, want: knowledge.ErrInvalidQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routeCalls = 0
			rec, err := knowledge.Route(knowledge.RouteConfig{
				Routes:        map[string]knowledge.Retriever{"r": baseRet},
				Router:        tc.router,
				MaxQueryBytes: tc.maxQuery,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = rec.Retrieve(tc.ctx, tc.query)
			if tc.want == portErr {
				if !errors.Is(err, portErr) {
					t.Fatalf("err = %v, want wrapped %v", err, portErr)
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if routeCalls != 0 {
				t.Fatalf("route retriever calls = %d, want 0", routeCalls)
			}
		})
	}

	// Boundary: exactly 128-byte route name is accepted.
	name128 := strings.Repeat("r", 128)
	boundaryRec, err := knowledge.Route(knowledge.RouteConfig{
		Routes: map[string]knowledge.Retriever{name128: baseRet},
		Router: w2aRouterFunc(func(context.Context, string) (string, error) { return name128, nil }),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := boundaryRec.Retrieve(ctx, w2aQuery("q")); err != nil {
		t.Fatalf("128-byte route name rejected: %v", err)
	}
}

// --- 25. Self-Querying Retrieval --------------------------------------------

func TestW2A25SelfQuerying(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()
	const original = "Where are integer overflow rules documented?"
	const plannedText = "integer operator overflow debug assertions"
	const targetPath = "expressions/operator-expr.md"
	const targetTitle = "Operator expressions"

	spy := &w2aSpyRetriever{base: dense}
	var plannerInputs []string
	planner := w2aPlannerFunc(func(_ context.Context, query string) (knowledge.QueryPlan, error) {
		plannerInputs = append(plannerInputs, query)
		return knowledge.QueryPlan{
			Text:   plannedText,
			Filter: map[string]string{"path": targetPath},
		}, nil
	})
	rec, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
		Retriever: spy, Planner: planner, AllowedFilters: []string{"path", "title"},
	})
	if err != nil {
		t.Fatal(err)
	}
	q := w2aQuery(original)
	q.Filter = map[string]string{"title": targetTitle}
	hits, err := rec.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plannerInputs, []string{original}) {
		t.Fatalf("planner inputs = %v, want [%q]", plannerInputs, original)
	}
	if spy.calls() != 1 {
		t.Fatalf("retriever calls = %d, want 1", spy.calls())
	}
	gotQ := spy.queries[0]
	if gotQ.Text != plannedText {
		t.Fatalf("retriever text = %q, want planned %q", gotQ.Text, plannedText)
	}
	wantFilter := map[string]string{"title": targetTitle, "path": targetPath}
	if !maps.Equal(gotQ.Filter, wantFilter) {
		t.Fatalf("retriever filter = %v, want merged %v", gotQ.Filter, wantFilter)
	}
	if !maps.Equal(q.Filter, map[string]string{"title": targetTitle}) {
		t.Fatalf("caller app filter mutated: %v", q.Filter)
	}
	if gotQ.Collection != "rust" || gotQ.TopK != 5 || gotQ.Principal.Tenant != labTenant {
		t.Fatalf("application query fields changed: %+v", gotQ)
	}
	if len(hits) == 0 {
		t.Fatal("self-query returned no hits")
	}
	for i, h := range hits {
		if h.Metadata["path"] != targetPath || h.Metadata["title"] != targetTitle {
			t.Fatalf("hit %d not restricted to planned filter: %v", i, h.Metadata)
		}
		if h.TenantID != labTenant {
			t.Fatalf("hit tenant = %q, want %q", h.TenantID, labTenant)
		}
	}

	// Planner filter is rejected when not whitelisted; retriever not called.
	for _, allowed := range [][]string{nil, {}, {"title"}} {
		fakeCalls := 0
		rec, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
			Retriever: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				fakeCalls++
				return nil, nil
			}),
			Planner:        planner,
			AllowedFilters: allowed,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rec.Retrieve(ctx, w2aQuery(original)); !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("allowed=%v err = %v, want ErrInvalidQuery", allowed, err)
		}
		if fakeCalls != 0 {
			t.Fatalf("retriever called %d times despite disallowed filter", fakeCalls)
		}
	}

	// Planner cannot override an application-owned filter, even with same value.
	for _, plannerValue := range []string{"Patterns", targetTitle} {
		fakeCalls := 0
		overridePlanner := w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) {
			return knowledge.QueryPlan{
				Text:   plannedText,
				Filter: map[string]string{"title": plannerValue},
			}, nil
		})
		rec, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
			Retriever: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				fakeCalls++
				return nil, nil
			}),
			Planner:        overridePlanner,
			AllowedFilters: []string{"title"},
		})
		if err != nil {
			t.Fatal(err)
		}
		appQ := w2aQuery(original)
		appQ.Filter = map[string]string{"title": targetTitle}
		if _, err := rec.Retrieve(ctx, appQ); !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("planner override %q err = %v, want ErrInvalidQuery", plannerValue, err)
		}
		if fakeCalls != 0 {
			t.Fatalf("retriever called despite app filter collision")
		}
	}

	// Result restricted to metadata filter without an app filter.
	spy2 := &w2aSpyRetriever{base: dense}
	rec2, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
		Retriever: spy2, Planner: planner, AllowedFilters: []string{"path"},
	})
	if err != nil {
		t.Fatal(err)
	}
	hits2, err := rec2.Retrieve(ctx, w2aQuery(original))
	if err != nil {
		t.Fatal(err)
	}
	w2aAllHitsHavePath(t, hits2, targetPath)

	// Config errors.
	okPlanner := w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) {
		return knowledge.QueryPlan{Text: plannedText}, nil
	})
	base := w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil })
	for i, cfg := range []knowledge.SelfQueryConfig{
		{Planner: okPlanner},
		{Retriever: base},
		{Retriever: base, Planner: okPlanner, MaxQueryBytes: -1},
		{Retriever: base, Planner: okPlanner, MaxFilterEntries: -1},
		{Retriever: base, Planner: okPlanner, MaxFilterValueBytes: -1},
		{Retriever: base, Planner: okPlanner, AllowedFilters: []string{""}},
		{Retriever: base, Planner: okPlanner, AllowedFilters: []string{strings.Repeat("f", 65)}},
		{Retriever: base, Planner: okPlanner, AllowedFilters: []string{"path", "path"}},
	} {
		if _, err := knowledge.SelfQuery(cfg); !errors.Is(err, knowledge.ErrInvalidConfig) {
			t.Fatalf("config %d err = %v, want ErrInvalidConfig", i, err)
		}
	}

	// Planner runtime validation, budgets and hit validation.
	portErr := errors.New("planner down")
	for _, tc := range []struct {
		name        string
		planner     knowledge.QueryPlanner
		cfg         knowledge.SelfQueryConfig
		query       knowledge.Query
		ctx         context.Context
		want        error
		wantPort    error
		wantPlaners int
	}{
		{name: "planner error", planner: w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) { return knowledge.QueryPlan{}, portErr }), query: w2aQuery("q"), ctx: ctx, wantPort: portErr, wantPlaners: 1},
		{name: "blank planned text", planner: w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) { return knowledge.QueryPlan{Text: " "}, nil }), query: w2aQuery("q"), ctx: ctx, want: knowledge.ErrInvalidQuery, wantPlaners: 1},
		{name: "planned text budget", planner: w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) {
			return knowledge.QueryPlan{Text: "12345"}, nil
		}), cfg: knowledge.SelfQueryConfig{MaxQueryBytes: 4}, query: w2aQuery("q"), ctx: ctx, want: knowledge.ErrBudget, wantPlaners: 1},
		{name: "too many planner filters", planner: w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) {
			return knowledge.QueryPlan{Text: "ok", Filter: map[string]string{"a": "1", "b": "2"}}, nil
		}), cfg: knowledge.SelfQueryConfig{AllowedFilters: []string{"a", "b"}, MaxFilterEntries: 1}, query: w2aQuery("q"), ctx: ctx, want: knowledge.ErrBudget, wantPlaners: 1},
		{name: "planner filter value budget", planner: w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) {
			return knowledge.QueryPlan{Text: "ok", Filter: map[string]string{"a": "12345"}}, nil
		}), cfg: knowledge.SelfQueryConfig{AllowedFilters: []string{"a"}, MaxFilterValueBytes: 4}, query: w2aQuery("q"), ctx: ctx, want: knowledge.ErrBudget, wantPlaners: 1},
		{name: "empty planner filter value", planner: w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) {
			return knowledge.QueryPlan{Text: "ok", Filter: map[string]string{"a": ""}}, nil
		}), cfg: knowledge.SelfQueryConfig{AllowedFilters: []string{"a"}}, query: w2aQuery("q"), ctx: ctx, want: knowledge.ErrInvalidQuery, wantPlaners: 1},
		{name: "empty planner filter key", planner: w2aPlannerFunc(func(context.Context, string) (knowledge.QueryPlan, error) {
			return knowledge.QueryPlan{Text: "ok", Filter: map[string]string{"": "v"}}, nil
		}), query: w2aQuery("q"), ctx: ctx, want: knowledge.ErrInvalidQuery, wantPlaners: 1},
		{name: "oversized original query", planner: okPlanner, cfg: knowledge.SelfQueryConfig{MaxQueryBytes: 4}, query: w2aQuery("12345"), ctx: ctx, want: knowledge.ErrBudget, wantPlaners: 0},
		{name: "nil context", planner: okPlanner, query: w2aQuery("q"), ctx: nil, want: knowledge.ErrInvalidQuery, wantPlaners: 0},
		{name: "blank query", planner: okPlanner, query: w2aQuery(" "), ctx: ctx, want: knowledge.ErrInvalidQuery, wantPlaners: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planCalls := 0
			countingPlanner := w2aPlannerFunc(func(c context.Context, query string) (knowledge.QueryPlan, error) {
				planCalls++
				return tc.planner.Plan(c, query)
			})
			cfg := tc.cfg
			cfg.Retriever = base
			cfg.Planner = countingPlanner
			rec, err := knowledge.SelfQuery(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = rec.Retrieve(tc.ctx, tc.query)
			if tc.wantPort != nil {
				if !errors.Is(err, tc.wantPort) {
					t.Fatalf("err = %v, want wrapped %v", err, tc.wantPort)
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if planCalls != tc.wantPlaners {
				t.Fatalf("planner calls = %d, want %d", planCalls, tc.wantPlaners)
			}
		})
	}

	// Hits are validated like every other recipe.
	for _, tc := range []struct {
		name string
		hit  knowledge.Hit
		want error
	}{
		{name: "tenant mismatch", hit: func() knowledge.Hit { h := w2aHit("bad", knowledge.Public, "x"); h.TenantID = "other"; return h }(), want: knowledge.ErrTenantMismatch},
		{name: "unclassified", hit: w2aHit("bad", knowledge.Unclassified, "x"), want: knowledge.ErrUnclassified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
				Retriever: w2aRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
					return []knowledge.Hit{tc.hit}, nil
				}),
				Planner: okPlanner,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rec.Retrieve(ctx, w2aQuery("q")); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// --- optional live GigaChat checks ------------------------------------------

func TestW2AOptionalLiveRecipes(t *testing.T) {
	if !liveEnabled() {
		t.Skip("set GIGACHAT_LIVE=1 and GIGACHAT_AUTH_KEY to run live GigaChat checks")
	}
	lab := mustLab(t)
	ctx := context.Background()
	dense := lab.DenseRetriever()

	t.Run("hyde live hypothetical", func(t *testing.T) {
		gen := w2aGeneratorFunc(func(ctx context.Context, query string) (string, error) {
			return liveChat(ctx, "Write one short Rust Reference paragraph that answers the question. Do not use markdown fences.", query)
		})
		rec, err := knowledge.HyDE(knowledge.HyDEConfig{Retriever: dense, Generator: gen, KeepOriginal: true})
		if err != nil {
			t.Fatal(err)
		}
		hits, err := rec.Retrieve(ctx, w2aQuery("How does lifetime elision work in function signatures?"))
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == 0 {
			t.Fatal("live HyDE returned no hits")
		}
	})

	t.Run("stepback live rewrite", func(t *testing.T) {
		rewriter := w2aRewriterFunc(func(ctx context.Context, query string) (string, error) {
			out, err := liveChat(ctx, "Rewrite the question as a broader step-back Rust language question. Return only the rewritten question.", query)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(out) == "" {
				return query, nil
			}
			return out, nil
		})
		rec, err := knowledge.Rewrite(knowledge.RewriteConfig{Retriever: dense, Rewriter: rewriter, KeepOriginal: true})
		if err != nil {
			t.Fatal(err)
		}
		hits, err := rec.Retrieve(ctx, w2aQuery("Why can a function return a reference without a lifetime annotation?"))
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == 0 {
			t.Fatal("live step-back returned no hits")
		}
	})

	t.Run("selfquery live planner", func(t *testing.T) {
		planner := w2aPlannerFunc(func(ctx context.Context, query string) (knowledge.QueryPlan, error) {
			out, err := liveChat(ctx,
				"Rewrite this into a concise Rust Reference search query. Mention only the Rust topic; return only the query text.",
				query)
			if err != nil {
				return knowledge.QueryPlan{}, err
			}
			out = strings.TrimSpace(out)
			if out == "" {
				out = query
			}
			plan := knowledge.QueryPlan{Text: out}
			for _, path := range []string{
				"expressions/operator-expr.md",
				"lifetime-elision.md",
				"expressions/match-expr.md",
				"types/pointer.md",
				"unsafe-keyword.md",
			} {
				if strings.Contains(out, path) || strings.Contains(strings.ToLower(out), strings.TrimSuffix(w2aPathBase(path), ".md")) {
					if strings.Contains(out, path) {
						plan.Filter = map[string]string{"path": path}
					}
					break
				}
			}
			return plan, nil
		})
		rec, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
			Retriever: dense, Planner: planner, AllowedFilters: []string{"path"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rec.Retrieve(ctx, w2aQuery("Where are integer overflow rules documented?")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rerank live", func(t *testing.T) {
		bm25, err := lab.BM25("rust")
		if err != nil {
			t.Fatal(err)
		}
		rr := w2aRerankerFunc(func(ctx context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
			if len(hits) == 0 {
				return hits, nil
			}
			var b strings.Builder
			for i, h := range hits {
				b.WriteString(h.ChunkID)
				b.WriteString(": ")
				b.WriteString(w2aPathOf(h))
				b.WriteString("\n")
				_ = i
			}
			out, err := liveChat(ctx, "Return the single chunk id from the list that best answers the query. Return only the id.", query+"\n"+b.String())
			if err != nil {
				return nil, err
			}
			chosen := strings.TrimSpace(out)
			if idx := strings.IndexByte(chosen, '\n'); idx >= 0 {
				chosen = strings.TrimSpace(chosen[:idx])
			}
			for i, h := range hits {
				if h.ChunkID == chosen {
					outHits := append([]knowledge.Hit(nil), hits...)
					outHits[0], outHits[i] = outHits[i], outHits[0]
					return outHits, nil
				}
			}
			return hits, nil
		})
		pipe, err := knowledge.NewPipeline(bm25, testkit.DiscardAudit(), knowledge.WithTopK(5), knowledge.WithReranker(rr))
		if err != nil {
			t.Fatal(err)
		}
		res, err := pipe.Retrieve(ctx, w2aQuery("operator precedence arithmetic overflow"))
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Context.Blocks) == 0 {
			t.Fatal("live reranker returned no blocks")
		}
	})
}

func w2aPathBase(p string) string {
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}
