package knowledge

import (
	"context"
	"fmt"
	"strings"
)

const (
	defaultMaxQueries       = 2
	defaultMaxSubqueries    = 8
	defaultMaxDocumentBytes = 16 << 10
	defaultMaxParents       = 8
	defaultMaxParentBytes   = 32 << 10
)

// QueryRewriter rewrites one query. The application implements it, usually by
// calling a separate bounded Task; recipes never invoke a model themselves.
type QueryRewriter interface {
	Rewrite(ctx context.Context, query string) (string, error)
}

// HypotheticalGenerator produces a hypothetical document for a query. The
// application implements it through a separate bounded Task.
type HypotheticalGenerator interface {
	Hypothesize(ctx context.Context, query string) (string, error)
}

// QueryDecomposer splits one query into independent subqueries. The
// application implements it through a separate bounded Task.
type QueryDecomposer interface {
	Decompose(ctx context.Context, query string) ([]string, error)
}

// ParentFetcher returns parent chunks for child hits. FetchParents is called
// once per recipe call with unique IDs; every returned hit is validated like
// any other retrieval result.
type ParentFetcher interface {
	FetchParents(ctx context.Context, q Query, parentIDs []string) ([]Hit, error)
}

// RewriteConfig configures the query rewriting recipe.
type RewriteConfig struct {
	Retriever     Retriever
	Rewriter      QueryRewriter
	RRFK          int
	MaxQueries    int
	MaxQueryBytes int
	KeepOriginal  bool
}

// Rewrite retrieves for the rewritten query, optionally also for the original
// one, and fuses the ranked lists with RRF.
func Rewrite(cfg RewriteConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Rewriter == nil {
		return nil, fmt.Errorf("%w: rewriter is required", ErrInvalidConfig)
	}
	k, err := resolveRRFK(cfg.RRFK)
	if err != nil {
		return nil, err
	}
	maxQueries, err := resolveLimit("max queries", cfg.MaxQueries, defaultMaxQueries)
	if err != nil {
		return nil, err
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	return &rewriteRetriever{
		cfg: cfg, k: k, maxQueries: maxQueries, maxQueryBytes: maxQueryBytes,
	}, nil
}

type rewriteRetriever struct {
	cfg           RewriteConfig
	k             int
	maxQueries    int
	maxQueryBytes int
}

func (r *rewriteRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, r.maxQueryBytes); err != nil {
		return nil, err
	}
	rewritten, err := r.cfg.Rewriter.Rewrite(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("knowledge: rewrite: %w", err)
	}
	if err := validateGenerated("rewrite", "rewritten query", rewritten, r.maxQueryBytes); err != nil {
		return nil, err
	}
	queries := make([]string, 0, 2)
	if r.cfg.KeepOriginal {
		queries = appendUniqueQueries(queries, q.Text)
	}
	queries = appendUniqueQueries(queries, rewritten)
	if len(queries) > r.maxQueries {
		return nil, fmt.Errorf("%w: %d queries exceed limit %d", ErrBudget, len(queries), r.maxQueries)
	}
	return retrieveAndFuse(ctx, r.cfg.Retriever, q, queries, r.k, "rewrite")
}

// HyDEConfig configures the HyDE recipe.
type HyDEConfig struct {
	Retriever        Retriever
	Generator        HypotheticalGenerator
	RRFK             int
	MaxQueryBytes    int
	MaxDocumentBytes int
	KeepOriginal     bool
}

// HyDE retrieves for a hypothetical document produced by Generator, optionally
// also for the original query, and fuses the ranked lists with RRF.
func HyDE(cfg HyDEConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Generator == nil {
		return nil, fmt.Errorf("%w: generator is required", ErrInvalidConfig)
	}
	k, err := resolveRRFK(cfg.RRFK)
	if err != nil {
		return nil, err
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	maxDocumentBytes, err := resolveLimit("max document bytes", cfg.MaxDocumentBytes, defaultMaxDocumentBytes)
	if err != nil {
		return nil, err
	}
	return &hydeRetriever{
		cfg: cfg, k: k, maxQueryBytes: maxQueryBytes, maxDocumentBytes: maxDocumentBytes,
	}, nil
}

type hydeRetriever struct {
	cfg              HyDEConfig
	k                int
	maxQueryBytes    int
	maxDocumentBytes int
}

func (h *hydeRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, h.maxQueryBytes); err != nil {
		return nil, err
	}
	doc, err := h.cfg.Generator.Hypothesize(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("knowledge: hyde: %w", err)
	}
	if err := validateGenerated("hyde", "hypothetical document", doc, h.maxDocumentBytes); err != nil {
		return nil, err
	}
	queries := make([]string, 0, 2)
	if h.cfg.KeepOriginal {
		queries = appendUniqueQueries(queries, q.Text)
	}
	queries = appendUniqueQueries(queries, doc)
	return retrieveAndFuse(ctx, h.cfg.Retriever, q, queries, h.k, "hyde")
}

// DecomposeConfig configures the query decomposition recipe.
type DecomposeConfig struct {
	Retriever     Retriever
	Decomposer    QueryDecomposer
	RRFK          int
	MaxSubqueries int
	MaxQueryBytes int
	KeepOriginal  bool
}

// Decompose retrieves for each subquery, optionally also for the original
// query, and fuses the ranked lists with RRF.
func Decompose(cfg DecomposeConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Decomposer == nil {
		return nil, fmt.Errorf("%w: decomposer is required", ErrInvalidConfig)
	}
	k, err := resolveRRFK(cfg.RRFK)
	if err != nil {
		return nil, err
	}
	maxSubqueries, err := resolveLimit("max subqueries", cfg.MaxSubqueries, defaultMaxSubqueries)
	if err != nil {
		return nil, err
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	return &decomposeRetriever{
		cfg: cfg, k: k, maxSubqueries: maxSubqueries, maxQueryBytes: maxQueryBytes,
	}, nil
}

type decomposeRetriever struct {
	cfg           DecomposeConfig
	k             int
	maxSubqueries int
	maxQueryBytes int
}

func (d *decomposeRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, d.maxQueryBytes); err != nil {
		return nil, err
	}
	subs, err := d.cfg.Decomposer.Decompose(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("knowledge: decompose: %w", err)
	}
	if len(subs) == 0 {
		return nil, fmt.Errorf("%w: decomposer returned no subqueries", ErrInvalidQuery)
	}
	if len(subs) > d.maxSubqueries {
		return nil, fmt.Errorf("%w: %d subqueries exceed limit %d", ErrBudget, len(subs), d.maxSubqueries)
	}
	queries := make([]string, 0, len(subs)+1)
	if d.cfg.KeepOriginal {
		queries = appendUniqueQueries(queries, q.Text)
	}
	for _, sub := range subs {
		if err := validateGenerated("decompose", "subquery", sub, d.maxQueryBytes); err != nil {
			return nil, err
		}
		queries = appendUniqueQueries(queries, sub)
	}
	return retrieveAndFuse(ctx, d.cfg.Retriever, q, queries, d.k, "decompose")
}

// ParentChildConfig configures the parent-child retrieval recipe.
type ParentChildConfig struct {
	Retriever      Retriever
	Fetcher        ParentFetcher
	MaxParents     int
	MaxParentBytes int
}

// ParentChild replaces each child hit carrying ParentID with its fetched
// parent. Hits without ParentID pass through unchanged. Fetched parents must
// match the caller's tenant and sensitivity rules; a parent never becomes less
// sensitive than its children.
func ParentChild(cfg ParentChildConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Fetcher == nil {
		return nil, fmt.Errorf("%w: parent fetcher is required", ErrInvalidConfig)
	}
	maxParents, err := resolveLimit("max parents", cfg.MaxParents, defaultMaxParents)
	if err != nil {
		return nil, err
	}
	maxParentBytes, err := resolveLimit("max parent bytes", cfg.MaxParentBytes, defaultMaxParentBytes)
	if err != nil {
		return nil, err
	}
	return &parentChildRetriever{
		cfg: cfg, maxParents: maxParents, maxParentBytes: maxParentBytes,
	}, nil
}

type parentChildRetriever struct {
	cfg            ParentChildConfig
	maxParents     int
	maxParentBytes int
}

func (p *parentChildRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", ErrInvalidQuery)
	}
	hits, err := p.cfg.Retriever.Retrieve(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("knowledge: parent-child: %w", err)
	}
	for _, h := range hits {
		if err := validateHit(h, q.Principal); err != nil {
			return nil, err
		}
	}

	parentIDs := make([]string, 0)
	worstByParent := make(map[string]Sensitivity)
	requested := make(map[string]bool)
	for _, h := range hits {
		if h.ParentID == "" {
			continue
		}
		if !requested[h.ParentID] {
			requested[h.ParentID] = true
			parentIDs = append(parentIDs, h.ParentID)
		}
		if h.Sensitivity > worstByParent[h.ParentID] {
			worstByParent[h.ParentID] = h.Sensitivity
		}
	}
	if len(parentIDs) == 0 {
		return hits, nil
	}
	if len(parentIDs) > p.maxParents {
		return nil, fmt.Errorf("%w: %d parents exceed limit %d", ErrBudget, len(parentIDs), p.maxParents)
	}

	parents, err := p.cfg.Fetcher.FetchParents(ctx, q, append([]string(nil), parentIDs...))
	if err != nil {
		return nil, fmt.Errorf("knowledge: parent-child: %w", err)
	}
	byID := make(map[string]Hit, len(parents))
	usedBytes := 0
	for _, ph := range parents {
		if err := validateHit(ph, q.Principal); err != nil {
			return nil, err
		}
		if !requested[ph.ChunkID] {
			return nil, fmt.Errorf("%w: fetcher returned unknown parent %q", ErrInvalidQuery, ph.ChunkID)
		}
		if _, dup := byID[ph.ChunkID]; dup {
			return nil, fmt.Errorf("%w: fetcher returned duplicate parent %q", ErrInvalidQuery, ph.ChunkID)
		}
		if len(ph.Text) > p.maxParentBytes-usedBytes {
			return nil, fmt.Errorf("%w: parent text exceeds %d bytes", ErrBudget, p.maxParentBytes)
		}
		usedBytes += len(ph.Text)
		if worst := worstByParent[ph.ChunkID]; ph.Sensitivity < worst {
			ph.Sensitivity = worst
		}
		byID[ph.ChunkID] = ph
	}
	for _, id := range parentIDs {
		if _, ok := byID[id]; !ok {
			return nil, fmt.Errorf("%w: parent %q not found", ErrInvalidQuery, id)
		}
	}

	out := make([]Hit, 0, len(hits))
	emittedParent := make(map[string]bool)
	for _, h := range hits {
		if h.ParentID == "" {
			out = append(out, h)
			continue
		}
		if emittedParent[h.ParentID] {
			continue
		}
		emittedParent[h.ParentID] = true
		out = append(out, byID[h.ParentID])
	}
	return out, nil
}

func resolveLimit(name string, value, fallback int) (int, error) {
	if value < 0 {
		return 0, fmt.Errorf("%w: %s must not be negative", ErrInvalidConfig, name)
	}
	if value == 0 {
		return fallback, nil
	}
	return value, nil
}

func validateRecipeQuery(ctx context.Context, text string, maxBytes int) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidQuery)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: query text is required", ErrInvalidQuery)
	}
	if len(text) > maxBytes {
		return fmt.Errorf("%w: query exceeds %d bytes", ErrBudget, maxBytes)
	}
	return nil
}

func validateGenerated(name, kind, value string, maxBytes int) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: %s returned an empty %s", ErrInvalidQuery, name, kind)
	}
	if len(value) > maxBytes {
		return fmt.Errorf("%w: %s %s exceeds %d bytes", ErrBudget, name, kind, maxBytes)
	}
	return nil
}

func appendUniqueQueries(queries []string, more ...string) []string {
	seen := make(map[string]bool, len(queries)+len(more))
	for _, q := range queries {
		seen[q] = true
	}
	for _, q := range more {
		if !seen[q] {
			seen[q] = true
			queries = append(queries, q)
		}
	}
	return queries
}

func retrieveAndFuse(ctx context.Context, r Retriever, q Query, queries []string, k int, name string) ([]Hit, error) {
	lists := make([][]Hit, 0, len(queries))
	for _, text := range queries {
		rq := q
		rq.Text = text
		hits, err := r.Retrieve(ctx, rq)
		if err != nil {
			return nil, fmt.Errorf("knowledge: %s: %w", name, err)
		}
		lists = append(lists, hits)
	}
	return fuseRRF(k, q, lists)
}
