package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

const (
	defaultTopK              = 5
	maxTopK                  = 50
	defaultMaxContextBytes   = 32 << 10
	maxQueryFilterEntries    = 16
	maxQueryFilterKeyBytes   = 128
	maxQueryFilterValueBytes = 1024
)

// Pipeline enforces hit validation, filtering and the context budget, and
// emits retrieval audit events.
type Pipeline struct {
	retriever       Retriever
	reranker        Reranker
	sink            gobellim.Sink
	topK            int
	maxContextBytes int
}

type pipelineConfig struct {
	retriever       Retriever
	reranker        Reranker
	sink            gobellim.Sink
	topK            int
	maxContextBytes int
}

// Option configures a Pipeline.
type Option func(*pipelineConfig) error

// WithReranker enables reranking of non-secret hits.
func WithReranker(r Reranker) Option {
	return func(c *pipelineConfig) error {
		if r == nil {
			return fmt.Errorf("%w: reranker is required", ErrInvalidConfig)
		}
		c.reranker = r
		return nil
	}
}

// WithTopK sets the default result limit. Zero selects the default (5); the
// value must be between 1 and 50 otherwise.
func WithTopK(n int) Option {
	return func(c *pipelineConfig) error {
		if n < 0 || n > maxTopK {
			return fmt.Errorf("%w: top k must be between 1 and %d", ErrInvalidConfig, maxTopK)
		}
		if n == 0 {
			c.topK = defaultTopK
			return nil
		}
		c.topK = n
		return nil
	}
}

// WithMaxContextBytes sets a positive context budget override.
func WithMaxContextBytes(n int) Option {
	return func(c *pipelineConfig) error {
		if n <= 0 {
			return fmt.Errorf("%w: max context bytes must be positive", ErrInvalidConfig)
		}
		c.maxContextBytes = n
		return nil
	}
}

// NewPipeline builds a retrieval pipeline. Both a retriever and an audit sink
// are required; pass an explicit discard sink when audit is not wanted.
func NewPipeline(r Retriever, sink gobellim.Sink, opts ...Option) (*Pipeline, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if sink == nil {
		return nil, fmt.Errorf("%w: audit sink is required", ErrInvalidConfig)
	}
	cfg := pipelineConfig{
		retriever:       r,
		sink:            sink,
		topK:            defaultTopK,
		maxContextBytes: defaultMaxContextBytes,
	}
	for _, opt := range opts {
		if opt == nil {
			return nil, fmt.Errorf("%w: nil option", ErrInvalidConfig)
		}
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}
	return &Pipeline{
		retriever:       cfg.retriever,
		reranker:        cfg.reranker,
		sink:            cfg.sink,
		topK:            cfg.topK,
		maxContextBytes: cfg.maxContextBytes,
	}, nil
}

const (
	eventRetrieved gobellim.EventKind = "knowledge.retrieved"
	eventFailed    gobellim.EventKind = "knowledge.failed"
)

// Retrieve runs the configured retriever and returns the filtered, bounded
// context. It emits knowledge.retrieved or knowledge.failed on every call.
func (p *Pipeline) Retrieve(ctx context.Context, q Query) (Result, error) {
	start := time.Now()
	emitCtx := ctx
	if emitCtx == nil {
		emitCtx = context.Background()
	}
	base := gobellim.Event{
		Tool:        "knowledge.retrieve",
		PrincipalID: q.Principal.UserID,
		Tenant:      q.Principal.Tenant,
		Collection:  q.Collection,
		ArgsDigest:  digestText(q.Text),
		Integrity:   gobellim.Untrusted,
		Sensitivity: gobellim.Public,
	}
	fail := func(err error) (Result, error) {
		e := base
		e.Kind = eventFailed
		e.Time = time.Now()
		e.Latency = time.Since(start)
		e.Error = "retrieval-failed"
		p.sink.Emit(emitCtx, e)
		return Result{}, err
	}

	if ctx == nil {
		return fail(fmt.Errorf("%w: context is required", ErrInvalidQuery))
	}
	if q.Collection == "" {
		return fail(fmt.Errorf("%w: collection is required", ErrInvalidQuery))
	}
	if strings.TrimSpace(q.Text) == "" {
		return fail(fmt.Errorf("%w: query text is required", ErrInvalidQuery))
	}
	if err := q.Principal.Validate(); err != nil {
		return fail(fmt.Errorf("%w: %w", ErrInvalidQuery, err))
	}
	if err := validatePipelineFilter(q.Filter); err != nil {
		return fail(err)
	}
	topK := p.topK
	if q.TopK != 0 {
		if q.TopK < 0 || q.TopK > maxTopK {
			return fail(fmt.Errorf("%w: top k must be between 1 and %d", ErrInvalidQuery, maxTopK))
		}
		topK = q.TopK
	}

	rq := q
	rq.TopK = topK
	hits, err := p.retriever.Retrieve(ctx, rq)
	if err != nil {
		return fail(fmt.Errorf("knowledge: retrieve: %w", err))
	}
	worstByID := make(map[string]Sensitivity, len(hits))
	for _, h := range hits {
		if err := validateHit(h, q.Principal); err != nil {
			return fail(err)
		}
		if h.Sensitivity > worstByID[h.ChunkID] {
			worstByID[h.ChunkID] = h.Sensitivity
		}
	}

	visible := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if worstByID[h.ChunkID] == Secret {
			continue
		}
		if h.Sensitivity < worstByID[h.ChunkID] {
			h.Sensitivity = worstByID[h.ChunkID]
		}
		visible = append(visible, h)
	}
	if p.reranker != nil {
		rerankInput := cloneHitsMetadata(visible)
		reranked, err := p.reranker.Rerank(ctx, q.Text, rerankInput)
		if err != nil {
			return fail(fmt.Errorf("%w: %w", ErrRerank, err))
		}
		byID := make(map[string]Hit, len(visible))
		for _, h := range visible {
			byID[h.ChunkID] = h
		}
		seen := make(map[string]bool, len(reranked))
		ordered := make([]Hit, 0, len(reranked))
		for _, rh := range reranked {
			if seen[rh.ChunkID] {
				return fail(fmt.Errorf("%w: reranker returned a duplicate chunk id", ErrRerank))
			}
			orig, ok := byID[rh.ChunkID]
			if !ok {
				return fail(fmt.Errorf("%w: reranker returned an unknown chunk id", ErrRerank))
			}
			seen[rh.ChunkID] = true
			ordered = append(ordered, orig)
		}
		visible = ordered
	}
	if len(visible) > topK {
		visible = visible[:topK]
	}

	blocks := make([]gobellim.ContextBlock, 0, len(visible))
	citations := make([]Citation, 0, len(visible))
	worst := gobellim.Public
	used := 0
	for _, h := range visible {
		if len(h.Text) > p.maxContextBytes-used {
			return fail(fmt.Errorf("%w: context exceeds %d bytes", ErrBudget, p.maxContextBytes))
		}
		used += len(h.Text)
		source := h.Source
		if source == (gobellim.SourceRef{}) {
			source = gobellim.SourceRef{Kind: "knowledge", ID: h.ChunkID}
		}
		blocks = append(blocks, gobellim.ContextBlock{
			Text:        h.Text,
			Source:      source,
			Sensitivity: h.Sensitivity.core(),
		})
		citations = append(citations, Citation{
			ChunkID:    h.ChunkID,
			DocumentID: h.DocumentID,
			Version:    h.Version,
			Source:     source,
		})
		if s := h.Sensitivity.core(); s > worst {
			worst = s
		}
	}

	e := base
	e.Kind = eventRetrieved
	e.Time = time.Now()
	e.Hits = len(blocks)
	e.Sensitivity = worst
	e.Latency = time.Since(start)
	p.sink.Emit(ctx, e)
	return Result{
		Context:   gobellim.Context{Blocks: blocks},
		Citations: citations,
	}, nil
}

func validatePipelineFilter(filter map[string]string) error {
	if len(filter) > maxQueryFilterEntries {
		return fmt.Errorf("%w: filter has %d entries, limit %d", ErrInvalidQuery, len(filter), maxQueryFilterEntries)
	}
	for key, value := range filter {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("%w: filter key is required", ErrInvalidQuery)
		}
		if len(key) > maxQueryFilterKeyBytes {
			return fmt.Errorf("%w: filter key exceeds %d bytes", ErrInvalidQuery, maxQueryFilterKeyBytes)
		}
		if len(value) > maxQueryFilterValueBytes {
			return fmt.Errorf("%w: filter value exceeds %d bytes", ErrInvalidQuery, maxQueryFilterValueBytes)
		}
	}
	return nil
}

func digestText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
