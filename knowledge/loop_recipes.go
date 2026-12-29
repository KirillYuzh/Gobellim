package knowledge

import (
	"context"
	"fmt"
)

const (
	defaultMaxHops     = 3
	defaultMinRelevant = 1
	defaultMaxRetries  = 1
)

// FollowupPlanner decides whether another retrieval round is needed.
// query is the ORIGINAL user query. hits are all non-secret hits collected so
// far, deduplicated by ChunkID in first-seen order (worst sensitivity
// retained). more=false stops; when more=true next must be non-empty and
// within MaxQueryBytes.
type FollowupPlanner interface {
	NextQuery(ctx context.Context, query string, hits []Hit) (string, bool, error)
}

// IterativeConfig configures the iterative retrieval recipe.
type IterativeConfig struct {
	Retriever     Retriever
	Planner       FollowupPlanner
	MaxHops       int
	RRFK          int
	MaxQueryBytes int
}

// Iterative runs an initial retrieval, asks a FollowupPlanner for up to
// MaxHops follow-up queries, and fuses every retrieved list with RRF.
//
// The same recipe mechanism serves multi-hop / iterative retrieval and
// FLARE-style active retrieval: the application supplies a FollowupPlanner
// backed by a bounded Task that decides whether to retrieve again from the
// accumulated context. There is no separate FLARE entry point.
func Iterative(cfg IterativeConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Planner == nil {
		return nil, fmt.Errorf("%w: planner is required", ErrInvalidConfig)
	}
	k, err := resolveRRFK(cfg.RRFK)
	if err != nil {
		return nil, err
	}
	maxHops, err := resolveLimit("max hops", cfg.MaxHops, defaultMaxHops)
	if err != nil {
		return nil, err
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	return &iterativeRetriever{
		cfg: cfg, k: k, maxHops: maxHops, maxQueryBytes: maxQueryBytes,
	}, nil
}

type iterativeRetriever struct {
	cfg           IterativeConfig
	k             int
	maxHops       int
	maxQueryBytes int
}

func (r *iterativeRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, r.maxQueryBytes); err != nil {
		return nil, err
	}
	issued := map[string]bool{q.Text: true}
	secretIDs := make(map[string]bool)
	lists := make([][]Hit, 0, r.maxHops+1)
	seen := make(map[string]int)
	var accumulated []Hit

	rq := q
	hits, err := r.cfg.Retriever.Retrieve(ctx, rq)
	if err != nil {
		return nil, fmt.Errorf("knowledge: iterative: %w", err)
	}
	visible, err := filterLoopHits(hits, q, secretIDs)
	if err != nil {
		return nil, err
	}
	lists = append(lists, visible)
	accumulated = mergeLoopAccumulated(accumulated, seen, visible)
	accumulated = stripSecretIDs(accumulated, secretIDs)
	seen = reindexHits(accumulated)

	for hop := 0; hop < r.maxHops; hop++ {
		plannerHits := stripSecretIDs(cloneHitsMetadata(accumulated), secretIDs)
		next, more, err := r.cfg.Planner.NextQuery(ctx, q.Text, plannerHits)
		if err != nil {
			return nil, fmt.Errorf("knowledge: iterative: %w", err)
		}
		if !more {
			break
		}
		if err := validateGenerated("iterative", "followup query", next, r.maxQueryBytes); err != nil {
			return nil, err
		}
		if issued[next] {
			return nil, fmt.Errorf("%w: iterative planner repeated its query", ErrInvalidQuery)
		}
		issued[next] = true

		rq := q
		rq.Text = next
		hits, err := r.cfg.Retriever.Retrieve(ctx, rq)
		if err != nil {
			return nil, fmt.Errorf("knowledge: iterative: %w", err)
		}
		visible, err := filterLoopHits(hits, q, secretIDs)
		if err != nil {
			return nil, err
		}
		lists = append(lists, visible)
		accumulated = stripSecretIDs(mergeLoopAccumulated(accumulated, seen, visible), secretIDs)
		seen = reindexHits(accumulated)
	}
	if len(accumulated) == 0 {
		return nil, nil
	}
	out, err := fuseRRF(r.k, q, lists)
	if err != nil {
		return nil, err
	}
	out = stripSecretIDs(out, secretIDs)
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// HitGrader selects the relevant chunk IDs from a list of hits. The
// application implements it, usually through a separate bounded Task.
type HitGrader interface {
	Grade(ctx context.Context, query string, hits []Hit) ([]string, error)
}

// CorrectiveConfig configures the corrective retrieval recipe.
type CorrectiveConfig struct {
	Retriever     Retriever
	Grader        HitGrader
	Rewriter      QueryRewriter
	Fallback      Retriever
	MinRelevant   int
	MaxRetries    int
	MaxQueryBytes int
}

// Corrective retrieves, grades the hits, and on too few relevant hits rewrites
// the query and retries. After the retry budget is exhausted it uses Fallback
// when configured, otherwise it returns the last accepted hits.
//
// The same recipe mechanism serves Corrective RAG and Self-RAG-style retrieval
// grading: the application supplies a HitGrader that decides relevance and a
// QueryRewriter for the corrective round. There is no separate SelfRAG entry
// point.
func Corrective(cfg CorrectiveConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Grader == nil {
		return nil, fmt.Errorf("%w: grader is required", ErrInvalidConfig)
	}
	if cfg.Rewriter == nil {
		return nil, fmt.Errorf("%w: query rewriter is required", ErrInvalidConfig)
	}
	minRelevant, err := resolveLimit("min relevant", cfg.MinRelevant, defaultMinRelevant)
	if err != nil {
		return nil, err
	}
	maxRetries, err := resolveLimit("max retries", cfg.MaxRetries, defaultMaxRetries)
	if err != nil {
		return nil, err
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	return &correctiveRetriever{
		cfg: cfg, minRelevant: minRelevant, maxRetries: maxRetries, maxQueryBytes: maxQueryBytes,
	}, nil
}

type correctiveRetriever struct {
	cfg           CorrectiveConfig
	minRelevant   int
	maxRetries    int
	maxQueryBytes int
}

func (r *correctiveRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, r.maxQueryBytes); err != nil {
		return nil, err
	}
	issued := map[string]bool{q.Text: true}
	secretIDs := make(map[string]bool)
	currentQuery := q.Text
	var lastAccepted []Hit

	for attempt := 0; ; attempt++ {
		rq := q
		rq.Text = currentQuery
		hits, err := r.cfg.Retriever.Retrieve(ctx, rq)
		if err != nil {
			return nil, fmt.Errorf("knowledge: corrective: %w", err)
		}
		visible, err := filterLoopHits(hits, q, secretIDs)
		if err != nil {
			return nil, err
		}
		graderHits := stripSecretIDs(cloneHitsMetadata(visible), secretIDs)
		graded, err := r.cfg.Grader.Grade(ctx, q.Text, graderHits)
		if err != nil {
			return nil, fmt.Errorf("knowledge: corrective: %w", err)
		}
		byID := make(map[string]Hit, len(visible))
		for _, h := range visible {
			if secretIDs[h.ChunkID] {
				continue
			}
			byID[h.ChunkID] = h
		}
		seen := make(map[string]bool, len(graded))
		accepted := make([]Hit, 0, len(graded))
		for _, id := range graded {
			if seen[id] {
				return nil, fmt.Errorf("%w: grader returned duplicate chunk id %q", ErrInvalidQuery, id)
			}
			orig, ok := byID[id]
			if !ok {
				return nil, fmt.Errorf("%w: grader returned unknown chunk id %q", ErrInvalidQuery, id)
			}
			seen[id] = true
			accepted = append(accepted, orig)
		}
		lastAccepted = stripSecretIDs(accepted, secretIDs)
		if len(lastAccepted) >= r.minRelevant {
			return lastAccepted, nil
		}
		if attempt >= r.maxRetries {
			break
		}
		rewritten, err := r.cfg.Rewriter.Rewrite(ctx, currentQuery)
		if err != nil {
			return nil, fmt.Errorf("knowledge: corrective: %w", err)
		}
		if err := validateGenerated("corrective", "rewritten query", rewritten, r.maxQueryBytes); err != nil {
			return nil, err
		}
		if issued[rewritten] {
			return nil, fmt.Errorf("%w: corrective rewriter repeated its query", ErrInvalidQuery)
		}
		issued[rewritten] = true
		currentQuery = rewritten
	}

	if r.cfg.Fallback != nil {
		hits, err := r.cfg.Fallback.Retrieve(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("knowledge: corrective: %w", err)
		}
		out, err := filterLoopHits(hits, q, secretIDs)
		if err != nil {
			return nil, err
		}
		out = stripSecretIDs(out, secretIDs)
		if len(out) == 0 {
			return nil, nil
		}
		return out, nil
	}
	lastAccepted = stripSecretIDs(lastAccepted, secretIDs)
	if len(lastAccepted) == 0 {
		return nil, nil
	}
	return lastAccepted, nil
}

func filterLoopHits(hits []Hit, q Query, secretIDs map[string]bool) ([]Hit, error) {
	for _, h := range hits {
		if err := validateHit(h, q.Principal); err != nil {
			return nil, err
		}
		if h.Sensitivity == Secret {
			secretIDs[h.ChunkID] = true
		}
	}
	visible := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if h.Sensitivity == Secret || secretIDs[h.ChunkID] {
			continue
		}
		visible = append(visible, h)
	}
	if len(visible) == 0 {
		return nil, nil
	}
	return visible, nil
}

func stripSecretIDs(hits []Hit, secretIDs map[string]bool) []Hit {
	if len(secretIDs) == 0 {
		return hits
	}
	out := hits[:0]
	for _, h := range hits {
		if secretIDs[h.ChunkID] {
			continue
		}
		out = append(out, h)
	}
	return out
}

func cloneHitsMetadata(hits []Hit) []Hit {
	out := make([]Hit, len(hits))
	for i, h := range hits {
		out[i] = cloneHitMetadata(h)
	}
	return out
}

func mergeLoopAccumulated(acc []Hit, index map[string]int, hits []Hit) []Hit {
	for _, h := range hits {
		if i, ok := index[h.ChunkID]; ok {
			if i < len(acc) && acc[i].ChunkID == h.ChunkID {
				if h.Sensitivity > acc[i].Sensitivity {
					acc[i].Sensitivity = h.Sensitivity
				}
				continue
			}
		}
		index[h.ChunkID] = len(acc)
		acc = append(acc, h)
	}
	return acc
}

func reindexHits(hits []Hit) map[string]int {
	index := make(map[string]int, len(hits))
	for i, h := range hits {
		index[h.ChunkID] = i
	}
	return index
}
