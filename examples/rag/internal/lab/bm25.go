package lab

import (
	"context"
	"fmt"
	"math"
	"sort"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

type bm25Posting struct {
	doc int
	tf  int
}

type bm25Doc struct {
	Chunk
	length int
}

// BM25Index is a small in-memory Okapi BM25 lexical retriever over chunks.
type BM25Index struct {
	tenantID string
	docs     []bm25Doc
	postings map[string][]bm25Posting
	df       map[string]int
	avgDL    float64
	k1       float64
	b        float64
}

func BuildBM25(tenantID string, chunks []Chunk) *BM25Index {
	idx := &BM25Index{
		tenantID: tenantID,
		docs:     make([]bm25Doc, 0, len(chunks)),
		postings: make(map[string][]bm25Posting),
		df:       make(map[string]int),
		k1:       1.5,
		b:        0.75,
	}
	totalLen := 0
	for i, c := range chunks {
		tokens := tokenizeWords(c.Text)
		if len(tokens) == 0 {
			continue
		}
		tf := make(map[string]int, len(tokens))
		for _, tok := range tokens {
			tf[tok]++
		}
		idx.docs = append(idx.docs, bm25Doc{Chunk: cloneChunk(c), length: len(tokens)})
		docIndex := len(idx.docs) - 1
		for term, count := range tf {
			idx.postings[term] = append(idx.postings[term], bm25Posting{doc: docIndex, tf: count})
			idx.df[term]++
		}
		totalLen += len(tokens)
		_ = i
	}
	if len(idx.docs) > 0 {
		idx.avgDL = float64(totalLen) / float64(len(idx.docs))
	}
	return idx
}

func (b *BM25Index) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", knowledge.ErrInvalidQuery)
	}
	if b.tenantID == "" || q.Principal.Tenant != b.tenantID {
		return nil, fmt.Errorf("%w: index tenant does not match principal", knowledge.ErrTenantMismatch)
	}
	limit := q.TopK
	if limit <= 0 {
		limit = 5
	}
	tokens := tokenizeWords(q.Text)
	if len(tokens) == 0 || len(b.docs) == 0 {
		return nil, nil
	}
	N := float64(len(b.docs))
	scores := make(map[int]float64)
	for _, term := range tokens {
		idf := math.Log(1 + (N-float64(b.df[term])+0.5)/(float64(b.df[term])+0.5))
		for _, p := range b.postings[term] {
			doc := b.docs[p.doc]
			if q.Filter != nil && !metadataMatches(doc.Metadata, q.Filter) {
				continue
			}
			dl := float64(doc.length)
			denom := float64(p.tf) + b.k1*(1-b.b+b.b*dl/b.avgDL)
			scores[p.doc] += idf * (float64(p.tf) * (b.k1 + 1)) / denom
		}
	}
	type scored struct {
		doc   bm25Doc
		score float64
	}
	ranked := make([]scored, 0, len(scores))
	for i, score := range scores {
		ranked = append(ranked, scored{doc: b.docs[i], score: score})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].doc.ID < ranked[j].doc.ID
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	hits := make([]knowledge.Hit, 0, len(ranked))
	for _, item := range ranked {
		c := item.doc.Chunk
		sourceID := c.Path
		if sourceID == "" {
			sourceID = c.DocumentID
		}
		meta := make(map[string]string, len(c.Metadata))
		for k, v := range c.Metadata {
			meta[k] = v
		}
		sens := c.Sensitivity
		if sens < knowledge.Public || sens > knowledge.Secret {
			return nil, fmt.Errorf("%w: chunk %s has unclassified sensitivity", knowledge.ErrUnclassified, c.ID)
		}
		hits = append(hits, knowledge.Hit{
			ChunkID:     c.ID,
			DocumentID:  c.DocumentID,
			Version:     "rust-reference-v1",
			TenantID:    q.Principal.Tenant,
			Text:        c.Text,
			Source:      gobellim.SourceRef{Kind: "rust-reference", ID: sourceID},
			Sensitivity: sens,
			Score:       item.score,
			Metadata:    meta,
			ParentID:    c.ParentID,
		})
	}
	return hits, nil
}

func (b *BM25Index) vocabSize() int { return len(b.df) }

func (b *BM25Index) summary() string {
	return fmt.Sprintf("docs=%d terms=%d avgdl=%.1f", len(b.docs), len(b.df), b.avgDL)
}
