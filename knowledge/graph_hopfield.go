package knowledge

import (
	"context"
	"fmt"
	"math"
)

const (
	defaultGraphMaxExpanded      = 32
	defaultHopfieldMaxHops       = 2
	defaultHopfieldThreshold     = 0.25
	defaultHopfieldBeta          = 8.0
	defaultHopfieldMaxQueryBytes = 2048
)

// GraphExpander returns related hits for a set of seed hits. The application
// implements it, usually over a graph store; recipes never invoke a model
// themselves.
type GraphExpander interface {
	Expand(ctx context.Context, query string, seeds []Hit) ([]Hit, error)
}

// GraphConfig configures the GraphRAG expansion recipe.
type GraphConfig struct {
	Retriever     Retriever
	Expander      GraphExpander
	RRFK          int
	MaxExpanded   int
	MaxQueryBytes int
}

// Graph retrieves seed hits, expands them through Expander and fuses both
// lists with RRF. Secret hits are never passed to Expander and never returned,
// even if a later list reports the same chunk id as non-secret.
func Graph(cfg GraphConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Expander == nil {
		return nil, fmt.Errorf("%w: expander is required", ErrInvalidConfig)
	}
	k, err := resolveRRFK(cfg.RRFK)
	if err != nil {
		return nil, err
	}
	maxExpanded, err := resolveLimit("max expanded", cfg.MaxExpanded, defaultGraphMaxExpanded)
	if err != nil {
		return nil, err
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	return &graphRetriever{cfg: cfg, k: k, maxExpanded: maxExpanded, maxQueryBytes: maxQueryBytes}, nil
}

type graphRetriever struct {
	cfg           GraphConfig
	k             int
	maxExpanded   int
	maxQueryBytes int
}

func (g *graphRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, g.maxQueryBytes); err != nil {
		return nil, err
	}
	secretIDs := make(map[string]bool)
	hits, err := g.cfg.Retriever.Retrieve(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("knowledge: graph: %w", err)
	}
	seeds, err := selectNonSecretHits(hits, q, secretIDs)
	if err != nil {
		return nil, err
	}
	seeds = stripSecretIDs(seeds, secretIDs)
	if len(seeds) == 0 {
		return nil, nil
	}
	expanded, err := g.cfg.Expander.Expand(ctx, q.Text, cloneHitsMetadata(seeds))
	if err != nil {
		return nil, fmt.Errorf("knowledge: graph: %w", err)
	}
	expanded, err = selectNonSecretHits(expanded, q, secretIDs)
	if err != nil {
		return nil, err
	}
	seeds = stripSecretIDs(seeds, secretIDs)
	expanded = stripSecretIDs(expanded, secretIDs)
	if len(expanded) > g.maxExpanded {
		return nil, fmt.Errorf("%w: %d expanded hits exceed limit %d", ErrBudget, len(expanded), g.maxExpanded)
	}
	out, err := fuseRRF(g.k, q, [][]Hit{seeds, expanded})
	if err != nil {
		return nil, err
	}
	out = stripSecretIDs(out, secretIDs)
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// selectNonSecretHits validates every hit, including secret ones, and returns a
// copied slice without secret hits. Any chunk id observed as Secret is remembered
// in secretIDs and never returned as non-secret later in the same retrieval.
func selectNonSecretHits(hits []Hit, q Query, secretIDs map[string]bool) ([]Hit, error) {
	for _, h := range hits {
		if err := validateHit(h, q.Principal); err != nil {
			return nil, err
		}
		if h.Sensitivity == Secret {
			secretIDs[h.ChunkID] = true
		}
	}
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if h.Sensitivity == Secret || secretIDs[h.ChunkID] {
			continue
		}
		out = append(out, h)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// VectorEmbedder embeds one text into a dense vector. The application
// implements it; recipes never embed inside an adapter.
type VectorEmbedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// ResidualQueryer produces the next query for a residual state of the Hopfield
// associative memory. The application implements it, usually through a separate
// bounded Task.
type ResidualQueryer interface {
	QueryFromResidual(ctx context.Context, query string, residual []float32) (string, error)
}

// HopfieldConfig configures the nonparametric Modern Hopfield Network RAG
// recipe.
type HopfieldConfig struct {
	Retriever         Retriever
	Embedder          VectorEmbedder
	ResidualQueryer   ResidualQueryer
	MaxHops           int
	RRFK              int
	ResidualThreshold float64
	Beta              float64
	MaxQueryBytes     int
}

// Hopfield runs iterative retrieval driven by the residual between the query
// vector and its Hopfield associative reconstruction. Every hop is explicit:
// the ResidualQueryer is the only source of follow-up queries and MaxHops bounds
// the number of follow-up retrievals.
func Hopfield(cfg HopfieldConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Embedder == nil {
		return nil, fmt.Errorf("%w: embedder is required", ErrInvalidConfig)
	}
	if cfg.ResidualQueryer == nil {
		return nil, fmt.Errorf("%w: residual queryer is required", ErrInvalidConfig)
	}
	maxHops, err := resolveLimit("max hops", cfg.MaxHops, defaultHopfieldMaxHops)
	if err != nil {
		return nil, err
	}
	k, err := resolveRRFK(cfg.RRFK)
	if err != nil {
		return nil, err
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultHopfieldMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	threshold, err := resolveNonNegativeFloat("residual threshold", cfg.ResidualThreshold, defaultHopfieldThreshold)
	if err != nil {
		return nil, err
	}
	beta, err := resolveNonNegativeFloat("beta", cfg.Beta, defaultHopfieldBeta)
	if err != nil {
		return nil, err
	}
	return &hopfieldRetriever{
		cfg:               cfg,
		maxHops:           maxHops,
		k:                 k,
		maxQueryBytes:     maxQueryBytes,
		residualThreshold: threshold,
		beta:              beta,
	}, nil
}

func resolveNonNegativeFloat(name string, value, fallback float64) (float64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("%w: %s must be finite", ErrInvalidConfig, name)
	}
	if value < 0 {
		return 0, fmt.Errorf("%w: %s must not be negative", ErrInvalidConfig, name)
	}
	if value == 0 {
		return fallback, nil
	}
	return value, nil
}

type hopfieldRetriever struct {
	cfg               HopfieldConfig
	maxHops           int
	k                 int
	maxQueryBytes     int
	residualThreshold float64
	beta              float64
}

func (h *hopfieldRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, h.maxQueryBytes); err != nil {
		return nil, err
	}
	queryVec, err := h.cfg.Embedder.Embed(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("knowledge: hopfield: %w", err)
	}
	if err := checkHopfieldVector(queryVec, 0, "query embedding"); err != nil {
		return nil, err
	}
	dim := len(queryVec)
	queryNorm := hopfieldNorm(queryVec)
	if queryNorm == 0 {
		return nil, fmt.Errorf("%w: hopfield: zero query embedding", ErrInvalidQuery)
	}

	secretIDs := make(map[string]bool)
	embeddings := make(map[string][]float32)
	order := make([]Hit, 0)
	byID := make(map[string]int)
	addHits := func(hits []Hit) {
		for _, h := range hits {
			if secretIDs[h.ChunkID] {
				continue
			}
			if i, ok := byID[h.ChunkID]; ok {
				if h.Sensitivity > order[i].Sensitivity {
					order[i].Sensitivity = h.Sensitivity
				}
				continue
			}
			byID[h.ChunkID] = len(order)
			order = append(order, h)
		}
	}

	lists := make([][]Hit, 0, h.maxHops+1)
	// dropSecrets removes chunk ids observed as Secret in any hop, including
	// ones first seen as non-secret in an earlier list.
	dropSecrets := func() {
		if len(secretIDs) == 0 {
			return
		}
		kept := order[:0]
		for _, h := range order {
			if secretIDs[h.ChunkID] {
				continue
			}
			kept = append(kept, h)
		}
		order = kept
		byID = make(map[string]int, len(order))
		for i, h := range order {
			byID[h.ChunkID] = i
		}
		for i := range lists {
			lists[i] = stripSecretIDs(lists[i], secretIDs)
		}
	}
	initial, err := h.cfg.Retriever.Retrieve(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("knowledge: hopfield: %w", err)
	}
	initial, err = selectNonSecretHits(initial, q, secretIDs)
	if err != nil {
		return nil, err
	}
	dropSecrets()
	if len(initial) == 0 {
		return nil, nil
	}
	addHits(initial)
	lists = append(lists, initial)

	issued := map[string]bool{q.Text: true}
	for hop := 0; hop < h.maxHops; hop++ {
		if err := h.embedMissing(ctx, order, embeddings, dim); err != nil {
			return nil, err
		}
		assoc, err := h.associative(queryVec, order, embeddings, dim)
		if err != nil {
			return nil, err
		}
		residual := make([]float32, dim)
		residualNormSq := 0.0
		for i := 0; i < dim; i++ {
			value := float64(queryVec[i]) - assoc[i]
			residual[i] = float32(value)
			residualNormSq += value * value
		}
		relative := math.Sqrt(residualNormSq) / queryNorm
		if relative <= h.residualThreshold {
			break
		}
		next, err := h.cfg.ResidualQueryer.QueryFromResidual(ctx, q.Text, append([]float32(nil), residual...))
		if err != nil {
			return nil, fmt.Errorf("knowledge: hopfield: %w", err)
		}
		if err := validateGenerated("hopfield", "residual query", next, h.maxQueryBytes); err != nil {
			return nil, err
		}
		if issued[next] {
			return nil, fmt.Errorf("%w: hopfield: repeated residual query", ErrInvalidQuery)
		}
		issued[next] = true
		rq := q
		rq.Text = next
		hits, err := h.cfg.Retriever.Retrieve(ctx, rq)
		if err != nil {
			return nil, fmt.Errorf("knowledge: hopfield: %w", err)
		}
		hits, err = selectNonSecretHits(hits, q, secretIDs)
		if err != nil {
			return nil, err
		}
		dropSecrets()
		addHits(hits)
		lists = append(lists, hits)
	}
	if len(order) == 0 {
		return nil, nil
	}
	out, err := fuseRRF(h.k, q, lists)
	if err != nil {
		return nil, err
	}
	out = stripSecretIDs(out, secretIDs)
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func (h *hopfieldRetriever) embedMissing(ctx context.Context, hits []Hit, cache map[string][]float32, dim int) error {
	for _, hit := range hits {
		if _, ok := cache[hit.ChunkID]; ok {
			continue
		}
		vec, err := h.cfg.Embedder.Embed(ctx, hit.Text)
		if err != nil {
			return fmt.Errorf("knowledge: hopfield: %w", err)
		}
		if err := checkHopfieldVector(vec, dim, "hit embedding"); err != nil {
			return err
		}
		cache[hit.ChunkID] = vec
	}
	return nil
}

func (h *hopfieldRetriever) associative(queryVec []float32, hits []Hit, cache map[string][]float32, dim int) ([]float64, error) {
	if len(hits) == 0 {
		return nil, fmt.Errorf("%w: hopfield: no hits for association", ErrInvalidQuery)
	}
	scores := make([]float64, len(hits))
	maxScore := math.Inf(-1)
	for i, hit := range hits {
		vec := cache[hit.ChunkID]
		if len(vec) != dim {
			return nil, fmt.Errorf("%w: hopfield: hit embedding dimension %d, want %d", ErrInvalidQuery, len(vec), dim)
		}
		score := 0.0
		for d := 0; d < dim; d++ {
			score += float64(queryVec[d]) * float64(vec[d])
		}
		scores[i] = score
		if i == 0 || score > maxScore {
			maxScore = score
		}
	}
	sumW := 0.0
	assoc := make([]float64, dim)
	for i, hit := range hits {
		weight := math.Exp(h.beta * (scores[i] - maxScore))
		sumW += weight
		vec := cache[hit.ChunkID]
		for d := 0; d < dim; d++ {
			assoc[d] += weight * float64(vec[d])
		}
	}
	if sumW == 0 {
		return nil, fmt.Errorf("%w: hopfield: zero association weight", ErrInvalidQuery)
	}
	for d := 0; d < dim; d++ {
		assoc[d] /= sumW
	}
	return assoc, nil
}

func hopfieldNorm(vec []float32) float64 {
	sum := 0.0
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum)
}

func checkHopfieldVector(vec []float32, wantDim int, kind string) error {
	if len(vec) == 0 {
		return fmt.Errorf("%w: hopfield: empty %s", ErrInvalidQuery, kind)
	}
	if wantDim > 0 && len(vec) != wantDim {
		return fmt.Errorf("%w: hopfield: %s dimension %d, want %d", ErrInvalidQuery, kind, len(vec), wantDim)
	}
	for _, v := range vec {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return fmt.Errorf("%w: hopfield: non-finite %s", ErrInvalidQuery, kind)
		}
	}
	return nil
}
