package lab

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
	"github.com/KirillYuzh/Gobellim/memory"
)

// ---------------------------------------------------------------------------
// Citation-aware generation helpers
// ---------------------------------------------------------------------------

var w2dMarkerRE = regexp.MustCompile(`\[(\d+)\]`)

// w2dResolveMarkers maps [n] markers in a model answer to the citations the
// knowledge pipeline actually returned. A marker outside 1..len(res.Citations)
// is rejected: the model cannot invent a DocumentID or a source because the
// model only sees Context blocks and never the Citation structs (see
// knowledge.Pipeline.Retrieve). Duplicate markers collapse to one citation.
func w2dResolveMarkers(res knowledge.Result, answer string) ([]knowledge.Citation, error) {
	matches := w2dMarkerRE.FindAllStringSubmatch(answer, -1)
	out := make([]knowledge.Citation, 0, len(matches))
	seen := make(map[int]bool, len(matches))
	for _, m := range matches {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, fmt.Errorf("w2d: invalid citation marker %q: %w", m[0], err)
		}
		if n < 1 || n > len(res.Citations) {
			return nil, fmt.Errorf("w2d: citation marker [%d] has no retrieved hit (have %d)", n, len(res.Citations))
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, res.Citations[n-1])
	}
	return out, nil
}

// w2dCitationForDocument resolves a DocumentID against the retrieved citations
// only. An invented DocumentID is reported as not found.
func w2dCitationForDocument(res knowledge.Result, documentID string) (knowledge.Citation, bool) {
	for _, c := range res.Citations {
		if c.DocumentID == documentID {
			return c, true
		}
	}
	return knowledge.Citation{}, false
}

// w2dVerifyCitation checks that a citation produced from an answer maps back to
// an actual retrieved hit, an indexed chunk and a Rust Reference document. It
// is the offline guard against an invented DocumentID/version/source.
func w2dVerifyCitation(c knowledge.Citation, hits []knowledge.Hit, chunks map[string]Chunk, docs map[string]Document) error {
	if c.ChunkID == "" || c.DocumentID == "" || c.Version == "" || c.Source.Kind == "" || c.Source.ID == "" {
		return fmt.Errorf("w2d: incomplete citation %+v", c)
	}
	var matched *knowledge.Hit
	for i := range hits {
		if hits[i].ChunkID == c.ChunkID {
			matched = &hits[i]
			break
		}
	}
	if matched == nil {
		return fmt.Errorf("w2d: citation chunk %q is not a retrieved hit", c.ChunkID)
	}
	if c.DocumentID != matched.DocumentID || c.Version != matched.Version || c.Source != matched.Source {
		return fmt.Errorf("w2d: citation %+v does not match retrieved hit %+v", c, *matched)
	}
	if c.Version != "rust-reference-v1" {
		return fmt.Errorf("w2d: citation version %q is not the indexed corpus version", c.Version)
	}
	if c.Source.Kind != "rust-reference" || c.Source.ID != c.DocumentID {
		return fmt.Errorf("w2d: citation source %+v does not name document %q", c.Source, c.DocumentID)
	}
	chunk, ok := chunks[c.ChunkID]
	if !ok {
		return fmt.Errorf("w2d: citation chunk %q is not in the indexed corpus", c.ChunkID)
	}
	if chunk.DocumentID != c.DocumentID || chunk.Path != c.DocumentID {
		return fmt.Errorf("w2d: citation chunk metadata %q/%q does not match document %q", chunk.DocumentID, chunk.Path, c.DocumentID)
	}
	if _, ok := docs[c.DocumentID]; !ok {
		return fmt.Errorf("w2d: citation document %q is not a loaded Rust Reference document", c.DocumentID)
	}
	return nil
}

// w2dSecretRetriever injects one Secret hit in front of real lab hits. The
// pipeline must drop it before Context and Citations.
type w2dSecretRetriever struct {
	inner  knowledge.Retriever
	secret knowledge.Hit
}

func (r *w2dSecretRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	hits, err := r.inner.Retrieve(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]knowledge.Hit, 0, len(hits)+1)
	out = append(out, r.secret)
	out = append(out, hits...)
	return out, nil
}

// ---------------------------------------------------------------------------
// Gate / Authorizer helpers for the Agentic RAG test
// ---------------------------------------------------------------------------

type w2dAuthCall struct {
	Principal  gobellim.Principal
	Permission string
	Resource   gobellim.Resource
}

type w2dAuthorizer struct {
	mu     sync.Mutex
	calls  []w2dAuthCall
	decide func(w2dAuthCall) (bool, error)
}

func (a *w2dAuthorizer) Allowed(ctx context.Context, p gobellim.Principal, permission string, resource gobellim.Resource) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	call := w2dAuthCall{Principal: p, Permission: permission, Resource: resource}
	a.mu.Lock()
	a.calls = append(a.calls, call)
	a.mu.Unlock()
	if a.decide != nil {
		return a.decide(call)
	}
	return true, nil
}

func (a *w2dAuthorizer) Calls() []w2dAuthCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]w2dAuthCall(nil), a.calls...)
}

var _ gobellim.Authorizer = (*w2dAuthorizer)(nil)

// ---------------------------------------------------------------------------
// In-memory memory.Store + memory.Searcher for technique #30
// ---------------------------------------------------------------------------

// w2dMemoryStore is a small scope-isolated, TTL-aware Store+Searcher.
//
// Isolation is applied inside Load/Search/Delete, not by the caller: every
// query filters tenant, principal, and optional thread/resource before any
// scoring. Expired records are hidden by the adapter because memory.LoadContext
// and memory.SearchContext only enforce shape/scope (see docs/memory.md).
//
// Search uses token overlap when embed is nil and cosine similarity over the
// injected embedder when embed is set. Embeddings are cached by text.
type w2dMemoryStore struct {
	mu      sync.Mutex
	now     func() time.Time
	records []memory.Record
	embed   func(ctx context.Context, text string) ([]float32, error)
	cache   map[string][]float32
}

func w2dNewMemoryStore(now func() time.Time, embed func(ctx context.Context, text string) ([]float32, error)) *w2dMemoryStore {
	if now == nil {
		now = time.Now
	}
	return &w2dMemoryStore{
		now:   now,
		embed: embed,
		cache: make(map[string][]float32),
	}
}

func w2dCloneMemoryRecord(rec memory.Record) memory.Record {
	out := rec
	if rec.Metadata != nil {
		out.Metadata = make(map[string]string, len(rec.Metadata))
		for k, v := range rec.Metadata {
			out.Metadata[k] = v
		}
	}
	return out
}

func w2dMemoryScopeMatch(rec memory.Record, scope memory.Scope) bool {
	if rec.Scope.TenantID != scope.TenantID || rec.Scope.PrincipalID != scope.PrincipalID {
		return false
	}
	if scope.ThreadID != "" && rec.Scope.ThreadID != scope.ThreadID {
		return false
	}
	if scope.ResourceID != "" {
		if rec.Scope.ResourceID != scope.ResourceID {
			return false
		}
		if scope.ResourceType != "" && rec.Scope.ResourceType != scope.ResourceType {
			return false
		}
	}
	return true
}

func w2dMemoryVisible(rec memory.Record, scope memory.Scope, now time.Time) bool {
	if !w2dMemoryScopeMatch(rec, scope) {
		return false
	}
	if !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt) {
		return false
	}
	return true
}

func (m *w2dMemoryStore) Append(ctx context.Context, rec memory.Record) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", memory.ErrInvalidQuery)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, w2dCloneMemoryRecord(rec))
	return nil
}

func (m *w2dMemoryStore) Load(ctx context.Context, scope memory.Scope, q memory.LoadQuery) ([]memory.Record, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", memory.ErrInvalidQuery)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	out := make([]memory.Record, 0)
	for _, rec := range m.records {
		if rec.Kind != q.Kind || !w2dMemoryVisible(rec, scope, now) {
			continue
		}
		out = append(out, w2dCloneMemoryRecord(rec))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (m *w2dMemoryStore) Delete(ctx context.Context, scope memory.Scope, ids []string) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", memory.ErrInvalidQuery)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	drop := make(map[string]bool, len(ids))
	for _, id := range ids {
		drop[id] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := make([]memory.Record, 0, len(m.records))
	for _, rec := range m.records {
		if drop[rec.ID] && w2dMemoryScopeMatch(rec, scope) {
			continue
		}
		kept = append(kept, rec)
	}
	m.records = kept
	return nil
}

func w2dCosine(a, b []float32) float64 {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		av, bv := float64(a[i]), float64(b[i])
		dot += av * bv
		na += av * av
		nb += bv * bv
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func (m *w2dMemoryStore) embedCached(ctx context.Context, text string) ([]float32, error) {
	m.mu.Lock()
	if vec, ok := m.cache[text]; ok {
		m.mu.Unlock()
		return vec, nil
	}
	m.mu.Unlock()
	vec, err := m.embed(ctx, text)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.cache[text] = vec
	m.mu.Unlock()
	return vec, nil
}

func (m *w2dMemoryStore) Search(ctx context.Context, scope memory.Scope, query string, topK int) ([]memory.Record, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", memory.ErrInvalidQuery)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("%w: query is required", memory.ErrInvalidQuery)
	}
	if topK <= 0 {
		topK = 5
	}
	m.mu.Lock()
	now := m.now()
	candidates := make([]memory.Record, 0)
	for _, rec := range m.records {
		if w2dMemoryVisible(rec, scope, now) {
			candidates = append(candidates, w2dCloneMemoryRecord(rec))
		}
	}
	embed := m.embed
	m.mu.Unlock()
	if len(candidates) == 0 {
		return nil, nil
	}

	type scored struct {
		rec   memory.Record
		score float64
	}
	scores := make([]scored, 0, len(candidates))
	if embed != nil {
		qvec, err := m.embedCached(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("w2d memory embed query: %w", err)
		}
		for _, rec := range candidates {
			dvec, err := m.embedCached(ctx, rec.Text)
			if err != nil {
				return nil, fmt.Errorf("w2d memory embed record %q: %w", rec.ID, err)
			}
			scores = append(scores, scored{rec: rec, score: w2dCosine(qvec, dvec)})
		}
	} else {
		qset := make(map[string]bool)
		for _, term := range tokenizeWords(query) {
			qset[term] = true
		}
		for _, rec := range candidates {
			dset := make(map[string]bool)
			for _, term := range tokenizeWords(rec.Text) {
				dset[term] = true
			}
			var score float64
			for term := range qset {
				if dset[term] {
					score++
				}
			}
			if score > 0 {
				scores = append(scores, scored{rec: rec, score: score})
			}
		}
	}
	sort.SliceStable(scores, func(i, j int) bool {
		if scores[i].score != scores[j].score {
			return scores[i].score > scores[j].score
		}
		return scores[i].rec.ID < scores[j].rec.ID
	})
	if len(scores) > topK {
		scores = scores[:topK]
	}
	out := make([]memory.Record, 0, len(scores))
	for _, s := range scores {
		out = append(out, w2dCloneMemoryRecord(s.rec))
	}
	return out, nil
}

var (
	_ memory.Store    = (*w2dMemoryStore)(nil)
	_ memory.Searcher = (*w2dMemoryStore)(nil)
)

// w2dLeakyMemoryStore returns every record it was given regardless of scope.
// memory.LoadContext/SearchContext must still reject a foreign record, so a
// buggy adapter cannot leak across scopes silently.
type w2dLeakyMemoryStore struct {
	records []memory.Record
}

func (s *w2dLeakyMemoryStore) Append(context.Context, memory.Record) error { return nil }
func (s *w2dLeakyMemoryStore) Load(context.Context, memory.Scope, memory.LoadQuery) ([]memory.Record, error) {
	return append([]memory.Record(nil), s.records...), nil
}
func (s *w2dLeakyMemoryStore) Delete(context.Context, memory.Scope, []string) error { return nil }

var _ memory.Store = (*w2dLeakyMemoryStore)(nil)

// ---------------------------------------------------------------------------
// ColBERT / late-interaction reranker for technique #28
// ---------------------------------------------------------------------------

// w2dLateInteraction implements knowledge.Reranker as a ColBERT-style MaxSim
// reranker over token-level E5 hidden states.
//
// Mapping to knowledge.Reranker:
//
//	Reranker.Rerank(ctx, query string, hits []knowledge.Hit) ([]knowledge.Hit, error)
//
// The pipeline hands it the non-secret candidate hits and only consumes the
// returned order/chunk IDs, keeping the original hit fields. Here the query is
// tokenized by E5Embedder.EmbedTokens into normalized token vectors Q; each
// passage becomes token vectors D. The late-interaction score is
//
//	MaxSim(Q, D) = sum_i max_j cosine(Q_i, D_j)
//
// and candidates are sorted by that score. Passage token embeddings are cached
// by text so a pipeline rerank and a direct rerank do not re-run ONNX. A hit
// with empty/whitespace text has no token vectors; it is kept (never dropped or
// panicked on) with score 0 and stable original order.
type w2dLateInteraction struct {
	embed func(ctx context.Context, text string) ([][]float32, error)

	mu    sync.Mutex
	cache map[string][][]float32
	calls int
}

func w2dNewLateInteraction(embed func(ctx context.Context, text string) ([][]float32, error)) (*w2dLateInteraction, error) {
	if embed == nil {
		return nil, errors.New("w2d: token embedder is required")
	}
	return &w2dLateInteraction{embed: embed, cache: make(map[string][][]float32)}, nil
}

func (r *w2dLateInteraction) tokenEmbeddings(ctx context.Context, text string) ([][]float32, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	r.mu.Lock()
	if vecs, ok := r.cache[text]; ok {
		r.mu.Unlock()
		return vecs, nil
	}
	r.mu.Unlock()
	vecs, err := r.embed(ctx, text)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.cache[text] = vecs
	r.calls++
	r.mu.Unlock()
	return vecs, nil
}

func (r *w2dLateInteraction) embedCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// w2dMaxSim computes sum over query tokens of the max cosine with a passage
// token vector. Vectors from E5Embedder.EmbedTokens are already L2-normalized,
// but computing cosine here keeps direct callers safe. An empty passage token
// set has zero interaction and returns 0 without error.
func w2dMaxSim(queryTokens, passageTokens [][]float32) (float64, error) {
	if len(queryTokens) == 0 {
		return 0, errors.New("w2d: query has no token vectors")
	}
	dim := len(queryTokens[0])
	if dim == 0 {
		return 0, errors.New("w2d: query token vector is empty")
	}
	for i, q := range queryTokens {
		if len(q) != dim {
			return 0, fmt.Errorf("w2d: query token %d has dimension %d, want %d", i, len(q), dim)
		}
	}
	if len(passageTokens) == 0 {
		return 0, nil
	}
	pNorms := make([]float64, len(passageTokens))
	for j, d := range passageTokens {
		if len(d) != dim {
			return 0, fmt.Errorf("w2d: passage token %d has dimension %d, want %d", j, len(d), dim)
		}
		var sum float64
		for _, x := range d {
			sum += float64(x) * float64(x)
		}
		pNorms[j] = math.Sqrt(sum)
	}
	var total float64
	for _, q := range queryTokens {
		var qNormSq float64
		for _, x := range q {
			qNormSq += float64(x) * float64(x)
		}
		qNorm := math.Sqrt(qNormSq)
		best := 0.0
		for j, d := range passageTokens {
			if qNorm == 0 || pNorms[j] == 0 {
				continue
			}
			var dot float64
			for k := range q {
				dot += float64(q[k]) * float64(d[k])
			}
			cos := dot / (qNorm * pNorms[j])
			if cos > best {
				best = cos
			}
		}
		total += best
	}
	return total, nil
}

func (r *w2dLateInteraction) Rerank(ctx context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	if ctx == nil {
		return nil, errors.New("w2d: context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	qTokens, err := r.tokenEmbeddings(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("w2d: query token embeddings: %w", err)
	}
	type scored struct {
		hit   knowledge.Hit
		score float64
		index int
	}
	items := make([]scored, len(hits))
	for i, h := range hits {
		pTokens, err := r.tokenEmbeddings(ctx, h.Text)
		if err != nil {
			return nil, fmt.Errorf("w2d: passage %q token embeddings: %w", h.ChunkID, err)
		}
		score, err := w2dMaxSim(qTokens, pTokens)
		if err != nil {
			return nil, fmt.Errorf("w2d: passage %q maxsim: %w", h.ChunkID, err)
		}
		items[i] = scored{hit: h, score: score, index: i}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].index < items[j].index
	})
	out := make([]knowledge.Hit, len(items))
	for i, item := range items {
		out[i] = item.hit
		out[i].Score = item.score
	}
	return out, nil
}

var _ knowledge.Reranker = (*w2dLateInteraction)(nil)
