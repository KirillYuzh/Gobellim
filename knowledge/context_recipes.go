package knowledge

import (
	"context"
	"fmt"
	"strings"
)

const (
	defaultCompressMaxHits = 50
	defaultMinChildren     = 2
)

// Compressor compresses or filters non-secret hits for a query. Only ChunkID
// and Text of the returned hits are used; every other field of the output hit
// is taken from the original retrieved hit.
type Compressor interface {
	Compress(ctx context.Context, query string, hits []Hit) ([]Hit, error)
}

// CompressConfig configures the compression recipe.
type CompressConfig struct {
	Retriever       Retriever
	Compressor      Compressor
	MaxHits         int
	MaxContextBytes int
}

// Compress retrieves hits, drops Secret hits before they reach the Compressor,
// and returns the Compressor's subset/reordering. The Compressor can only
// replace Text: tenant, sensitivity, source, score and metadata are preserved
// from the original hit.
func Compress(cfg CompressConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Compressor == nil {
		return nil, fmt.Errorf("%w: compressor is required", ErrInvalidConfig)
	}
	maxHits, err := resolveLimit("max hits", cfg.MaxHits, defaultCompressMaxHits)
	if err != nil {
		return nil, err
	}
	maxContextBytes, err := resolveLimit("max context bytes", cfg.MaxContextBytes, defaultMaxContextBytes)
	if err != nil {
		return nil, err
	}
	return &compressRetriever{
		cfg: cfg, maxHits: maxHits, maxContextBytes: maxContextBytes,
	}, nil
}

type compressRetriever struct {
	cfg             CompressConfig
	maxHits         int
	maxContextBytes int
}

func (c *compressRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, defaultMaxQueryBytes); err != nil {
		return nil, err
	}
	hits, err := c.cfg.Retriever.Retrieve(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("knowledge: compress: %w", err)
	}
	worstByID := make(map[string]Sensitivity, len(hits))
	for _, h := range hits {
		if err := validateHit(h, q.Principal); err != nil {
			return nil, err
		}
		if h.Sensitivity > worstByID[h.ChunkID] {
			worstByID[h.ChunkID] = h.Sensitivity
		}
	}
	visible := make([]Hit, 0, len(hits))
	for _, h := range hits {
		// Secret hits are dropped here and never reach the Compressor or the
		// result, including a non-secret duplicate under the same ChunkID.
		if worstByID[h.ChunkID] == Secret {
			continue
		}
		h = cloneHitMetadata(h)
		if h.Sensitivity < worstByID[h.ChunkID] {
			h.Sensitivity = worstByID[h.ChunkID]
		}
		visible = append(visible, h)
	}
	if len(visible) == 0 {
		return []Hit{}, nil
	}
	if len(visible) > c.maxHits {
		return nil, fmt.Errorf("%w: %d hits exceed limit %d", ErrBudget, len(visible), c.maxHits)
	}

	input := make([]Hit, len(visible))
	for i, h := range visible {
		input[i] = cloneHitMetadata(h)
	}
	compressed, err := c.cfg.Compressor.Compress(ctx, q.Text, input)
	if err != nil {
		return nil, fmt.Errorf("knowledge: compress: %w", err)
	}
	if len(compressed) > c.maxHits {
		return nil, fmt.Errorf("%w: compressor returned %d hits, limit %d", ErrBudget, len(compressed), c.maxHits)
	}

	byID := make(map[string]Hit, len(visible))
	for _, h := range visible {
		byID[h.ChunkID] = h
	}
	seen := make(map[string]bool, len(compressed))
	out := make([]Hit, 0, len(compressed))
	used := 0
	for _, ch := range compressed {
		orig, ok := byID[ch.ChunkID]
		if !ok {
			return nil, fmt.Errorf("%w: compressor returned unknown chunk id %q", ErrInvalidQuery, ch.ChunkID)
		}
		if seen[ch.ChunkID] {
			return nil, fmt.Errorf("%w: compressor returned duplicate chunk id %q", ErrInvalidQuery, ch.ChunkID)
		}
		if strings.TrimSpace(ch.Text) == "" {
			return nil, fmt.Errorf("%w: compressor returned empty text for %q", ErrInvalidQuery, ch.ChunkID)
		}
		if len(ch.Text) > c.maxContextBytes-used {
			return nil, fmt.Errorf("%w: context exceeds %d bytes", ErrBudget, c.maxContextBytes)
		}
		seen[ch.ChunkID] = true
		used += len(ch.Text)
		orig.Text = ch.Text
		out = append(out, orig)
	}
	return out, nil
}

func cloneHitMetadata(h Hit) Hit {
	if h.Metadata == nil {
		return h
	}
	meta := make(map[string]string, len(h.Metadata))
	for k, v := range h.Metadata {
		meta[k] = v
	}
	h.Metadata = meta
	return h
}

// AutoMergeConfig configures the auto-merging parent-child recipe.
type AutoMergeConfig struct {
	Retriever      Retriever
	Fetcher        ParentFetcher
	MinChildren    int
	MaxParents     int
	MaxParentBytes int
}

// AutoMerge merges children sharing a ParentID once at least MinChildren of
// them were retrieved. MinChildren defaults to 2; 1 is allowed and effectively
// replaces each child with its parent. Parent IDs below the threshold pass
// through unchanged.
func AutoMerge(cfg AutoMergeConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Fetcher == nil {
		return nil, fmt.Errorf("%w: parent fetcher is required", ErrInvalidConfig)
	}
	minChildren, err := resolveLimit("min children", cfg.MinChildren, defaultMinChildren)
	if err != nil {
		return nil, err
	}
	maxParents, err := resolveLimit("max parents", cfg.MaxParents, defaultMaxParents)
	if err != nil {
		return nil, err
	}
	maxParentBytes, err := resolveLimit("max parent bytes", cfg.MaxParentBytes, defaultMaxParentBytes)
	if err != nil {
		return nil, err
	}
	return &autoMergeRetriever{
		cfg:            cfg,
		minChildren:    minChildren,
		maxParents:     maxParents,
		maxParentBytes: maxParentBytes,
	}, nil
}

type autoMergeRetriever struct {
	cfg            AutoMergeConfig
	minChildren    int
	maxParents     int
	maxParentBytes int
}

func (a *autoMergeRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, defaultMaxQueryBytes); err != nil {
		return nil, err
	}
	hits, err := a.cfg.Retriever.Retrieve(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("knowledge: auto-merge: %w", err)
	}
	for _, h := range hits {
		if err := validateHit(h, q.Principal); err != nil {
			return nil, err
		}
	}

	counts := make(map[string]int)
	order := make([]string, 0)
	worstByParent := make(map[string]Sensitivity)
	for _, h := range hits {
		if h.ParentID == "" {
			continue
		}
		if counts[h.ParentID] == 0 {
			order = append(order, h.ParentID)
		}
		counts[h.ParentID]++
		if h.Sensitivity > worstByParent[h.ParentID] {
			worstByParent[h.ParentID] = h.Sensitivity
		}
	}
	selected := make([]string, 0, len(order))
	merge := make(map[string]bool)
	for _, id := range order {
		if counts[id] >= a.minChildren {
			selected = append(selected, id)
			merge[id] = true
		}
	}
	if len(selected) == 0 {
		return append([]Hit(nil), hits...), nil
	}
	if len(selected) > a.maxParents {
		return nil, fmt.Errorf("%w: %d parents exceed limit %d", ErrBudget, len(selected), a.maxParents)
	}

	parents, err := a.cfg.Fetcher.FetchParents(ctx, q, append([]string(nil), selected...))
	if err != nil {
		return nil, fmt.Errorf("knowledge: auto-merge: %w", err)
	}
	requested := make(map[string]bool, len(selected))
	for _, id := range selected {
		requested[id] = true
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
		if len(ph.Text) > a.maxParentBytes-usedBytes {
			return nil, fmt.Errorf("%w: parent text exceeds %d bytes", ErrBudget, a.maxParentBytes)
		}
		usedBytes += len(ph.Text)
		if worst := worstByParent[ph.ChunkID]; ph.Sensitivity < worst {
			ph.Sensitivity = worst
		}
		byID[ph.ChunkID] = ph
	}
	for _, id := range selected {
		if _, ok := byID[id]; !ok {
			return nil, fmt.Errorf("%w: parent %q not found", ErrInvalidQuery, id)
		}
	}

	out := make([]Hit, 0, len(hits))
	emitted := make(map[string]bool)
	for _, h := range hits {
		if h.ParentID == "" || !merge[h.ParentID] {
			out = append(out, h)
			continue
		}
		if emitted[h.ParentID] {
			continue
		}
		emitted[h.ParentID] = true
		out = append(out, byID[h.ParentID])
	}
	return out, nil
}
