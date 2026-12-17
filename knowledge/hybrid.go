package knowledge

import (
	"context"
	"fmt"
	"sort"
)

const defaultRRFK = 60

// Hybrid combines several retrievers with reciprocal rank fusion. Raw backend
// scores are ignored; only each hit's rank in its retriever's list counts.
func Hybrid(rrfK int, retrievers ...Retriever) (Retriever, error) {
	rrfK, err := resolveRRFK(rrfK)
	if err != nil {
		return nil, err
	}
	if len(retrievers) == 0 {
		return nil, fmt.Errorf("%w: at least one retriever is required", ErrInvalidConfig)
	}
	copied := make([]Retriever, len(retrievers))
	for i, r := range retrievers {
		if r == nil {
			return nil, fmt.Errorf("%w: retriever %d is nil", ErrInvalidConfig, i)
		}
		copied[i] = r
	}
	return &hybridRetriever{k: rrfK, retrievers: copied}, nil
}

type hybridRetriever struct {
	k          int
	retrievers []Retriever
}

type fusedHit struct {
	hit   Hit
	score float64
}

func (h *hybridRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", ErrInvalidQuery)
	}
	lists := make([][]Hit, 0, len(h.retrievers))
	for _, r := range h.retrievers {
		hits, err := r.Retrieve(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("knowledge: hybrid: %w", err)
		}
		lists = append(lists, hits)
	}
	return fuseRRF(h.k, q, lists)
}

func resolveRRFK(rrfK int) (int, error) {
	if rrfK < 0 {
		return 0, fmt.Errorf("%w: rrf k must not be negative", ErrInvalidConfig)
	}
	if rrfK == 0 {
		return defaultRRFK, nil
	}
	return rrfK, nil
}

// fuseRRF merges ranked hit lists with reciprocal rank fusion. Each list is
// deduplicated by ChunkID before scoring, duplicate hits keep the worst
// sensitivity, and every hit is validated against q.Principal.
func fuseRRF(k int, q Query, lists [][]Hit) ([]Hit, error) {
	fused := make(map[string]*fusedHit)
	for _, hits := range lists {
		seen := make(map[string]bool, len(hits))
		rank := 0
		for _, hit := range hits {
			if err := validateHit(hit, q.Principal); err != nil {
				return nil, err
			}
			if seen[hit.ChunkID] {
				if cur, ok := fused[hit.ChunkID]; ok && cur != nil && hit.Sensitivity > cur.hit.Sensitivity {
					cur.hit.Sensitivity = hit.Sensitivity
				}
				continue
			}
			seen[hit.ChunkID] = true
			rank++
			contrib := 1 / (float64(k) + float64(rank))
			if cur, ok := fused[hit.ChunkID]; ok {
				cur.score += contrib
				if hit.Sensitivity > cur.hit.Sensitivity {
					cur.hit.Sensitivity = hit.Sensitivity
				}
				continue
			}
			fused[hit.ChunkID] = &fusedHit{hit: hit, score: contrib}
		}
	}
	out := make([]Hit, 0, len(fused))
	for _, f := range fused {
		hit := f.hit
		hit.Score = f.score
		out = append(out, hit)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].ChunkID < out[j].ChunkID
	})
	if q.TopK > 0 && len(out) > q.TopK {
		out = out[:q.TopK]
	}
	return out, nil
}
