package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

// w2bRetrieverFunc adapts a function to knowledge.Retriever.
type w2bRetrieverFunc func(context.Context, knowledge.Query) ([]knowledge.Hit, error)

func (f w2bRetrieverFunc) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	return f(ctx, q)
}

// w2bFetcherFunc adapts a function to knowledge.ParentFetcher.
type w2bFetcherFunc func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error)

func (f w2bFetcherFunc) FetchParents(ctx context.Context, q knowledge.Query, parentIDs []string) ([]knowledge.Hit, error) {
	return f(ctx, q, parentIDs)
}

// w2bCompressorFunc adapts a function to knowledge.Compressor.
type w2bCompressorFunc func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error)

func (f w2bCompressorFunc) Compress(ctx context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	return f(ctx, query, hits)
}

// w2bCountingFetcher wraps a ParentFetcher and records how often it was called.
type w2bCountingFetcher struct {
	inner knowledge.ParentFetcher
	calls int
	last  []string
}

func (f *w2bCountingFetcher) FetchParents(ctx context.Context, q knowledge.Query, parentIDs []string) ([]knowledge.Hit, error) {
	f.calls++
	f.last = append([]string(nil), parentIDs...)
	return f.inner.FetchParents(ctx, q, parentIDs)
}

// w2bSensitivityRetriever raises every returned hit to at least floor, without
// changing any other field.
type w2bSensitivityRetriever struct {
	inner knowledge.Retriever
	floor knowledge.Sensitivity
}

func (r *w2bSensitivityRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	hits, err := r.inner.Retrieve(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]knowledge.Hit, len(hits))
	for i, h := range hits {
		out[i] = h
		if out[i].Sensitivity < r.floor {
			out[i].Sensitivity = r.floor
		}
	}
	return out, nil
}

// w2bAppendRetriever returns the inner hits followed by extra hits.
type w2bAppendRetriever struct {
	inner knowledge.Retriever
	extra []knowledge.Hit
}

func (r *w2bAppendRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	hits, err := r.inner.Retrieve(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]knowledge.Hit, 0, len(hits)+len(r.extra))
	out = append(out, hits...)
	out = append(out, r.extra...)
	return out, nil
}

func w2bCloneMetadata(meta map[string]string) map[string]string {
	if meta == nil {
		return nil
	}
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		out[k] = v
	}
	return out
}

func w2bChunkHit(c Chunk, tenant string, sens knowledge.Sensitivity, score float64) knowledge.Hit {
	sourceID := c.Path
	if sourceID == "" {
		sourceID = c.DocumentID
	}
	return knowledge.Hit{
		ChunkID:     c.ID,
		DocumentID:  c.DocumentID,
		Version:     "rust-reference-v1",
		TenantID:    tenant,
		Text:        c.Text,
		Source:      gobellim.SourceRef{Kind: "rust-reference", ID: sourceID},
		Sensitivity: sens,
		Score:       score,
		Metadata:    w2bCloneMetadata(c.Metadata),
		ParentID:    c.ParentID,
	}
}

func w2bFindChunk(chunks []Chunk, path, sectionSuffix string) (Chunk, bool) {
	for _, c := range chunks {
		if c.Path == path && strings.HasSuffix(c.Section, sectionSuffix) {
			return c, true
		}
	}
	return Chunk{}, false
}

func w2bHitRankByID(hits []knowledge.Hit, id string) (int, float64, knowledge.Hit, bool) {
	for i, h := range hits {
		if h.ChunkID == id {
			return i + 1, h.Score, h, true
		}
	}
	return 0, 0, knowledge.Hit{}, false
}

// w2bProseSentences returns sentences from prose paragraphs only, skipping
// fenced code blocks and empty lines.
func w2bProseSentences(text string) []string {
	paras := splitParagraphs(text)
	prose := make([]string, 0, len(paras))
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "```") || strings.HasPrefix(p, "~~~") {
			continue
		}
		prose = append(prose, p)
	}
	if len(prose) == 0 {
		return nil
	}
	return splitSentences(strings.Join(prose, "\n\n"))
}

// w2bBuildSentenceWindowCollection builds sentence children whose ParentID
// points at a three-sentence window parent. Prose sentences are capped per doc
// so the collection stays small (well under 150 chunks).
func w2bBuildSentenceWindowCollection(lab *Lab, docPaths []string, maxSentencesPerDoc int) ([]Chunk, []ParentChunk, error) {
	if maxSentencesPerDoc <= 0 {
		maxSentencesPerDoc = 16
	}
	var chunks []Chunk
	var parents []ParentChunk
	for _, docPath := range docPaths {
		doc, ok := lab.Doc(docPath)
		if !ok {
			return nil, nil, fmt.Errorf("w2b: missing doc %q", docPath)
		}
		sections := parseSections(doc)
		usedDoc := 0
		for _, sec := range sections {
			if usedDoc >= maxSentencesPerDoc {
				break
			}
			own := cleanSectionText(sec.content)
			sentences := w2bProseSentences(own)
			if len(sentences) == 0 {
				continue
			}
			for i, sent := range sentences {
				if usedDoc >= maxSentencesPerDoc {
					break
				}
				start := i - 1
				if start < 0 {
					start = 0
				}
				end := i + 2
				if end > len(sentences) {
					end = len(sentences)
				}
				window := strings.Join(sentences[start:end], " ")
				key := fmt.Sprintf("%s|%s|%d", doc.Path, sec.section, i)
				parentID := "p-sw-" + shortHash(key)
				chunkID := "c-sw-" + shortHash(key)
				meta := map[string]string{
					"path":     doc.Path,
					"title":    doc.Title,
					"section":  sec.section,
					"heading":  sec.heading,
					"level":    strconv.Itoa(sec.level),
					"sentence": strconv.Itoa(i),
					"window":   fmt.Sprintf("%d-%d", start, end),
				}
				chunks = append(chunks, Chunk{
					ID:         chunkID,
					Path:       doc.Path,
					DocumentID: doc.Path,
					Title:      doc.Title,
					Section:    sec.section,
					Heading:    sec.heading,
					Level:      sec.level,
					Text:       sent,
					ParentID:   parentID,
					Metadata:   meta,
				})
				parents = append(parents, ParentChunk{
					ID:         parentID,
					DocumentID: doc.Path,
					Text:       window,
					Path:       doc.Path,
					Title:      doc.Title,
					Section:    sec.section,
				})
				usedDoc++
			}
		}
	}
	return chunks, parents, nil
}

func w2bLateStripSpecial(ids []int64, tok *e5Tokenizer) []int64 {
	if len(ids) >= 2 && ids[0] == tok.bosID && ids[len(ids)-1] == tok.eosID {
		return ids[1 : len(ids)-1]
	}
	if len(ids) >= 1 && ids[0] == tok.bosID {
		return ids[1:]
	}
	return ids
}

// w2bLateChunkVectors implements late chunking over a per-chunk context
// window.
//
// Each chunk's context window contains up to two neighboring chunks on each
// side (closest neighbors first), trimmed to fit one 512-token E5 sequence with
// the "passage: " prefix, BOS and EOS. Token ids are built per chunk and
// concatenated (each chunk's encoding already starts with the SentencePiece
// "▁" word-boundary piece); the same window is run once through the ONNX
// encoder via runBatchRaw and cached for all chunks that select it. The
// last_hidden_state rows of the target chunk's token span are L2-normalized
// and mean-pooled, and the pooled vector is L2-normalized again. This is the
// token-level late pooling: a chunk vector is pooled from contextualized token
// states produced after the transformer attends across the neighboring chunks.
func w2bLateChunkVectors(ctx context.Context, emb *E5Embedder, chunks []Chunk) ([][]float32, error) {
	if ctx == nil {
		return nil, errors.New("w2b: context is required")
	}
	if emb == nil || emb.tok == nil {
		return nil, errors.New("w2b: embedder is required")
	}
	if len(chunks) == 0 {
		return nil, nil
	}
	tok := emb.tok
	dim := emb.dim
	const tokenBudget = e5MaxTokens - 16
	prefix := w2bLateStripSpecial(tok.Encode("passage: "), tok)
	encoded := make([][]int64, len(chunks))
	maxChunkTokens := tokenBudget - len(prefix) - 2
	if maxChunkTokens < 1 {
		maxChunkTokens = 1
	}
	for i, c := range chunks {
		toks := w2bLateStripSpecial(tok.Encode(c.Text), tok)
		if len(toks) == 0 {
			return nil, fmt.Errorf("w2b: empty encoding for chunk %s", c.ID)
		}
		if len(toks) > maxChunkTokens {
			toks = toks[:maxChunkTokens]
		}
		encoded[i] = toks
	}

	type windowKey struct{ start, end int }
	type windowRun struct {
		rows   []float32
		starts map[int]int
		ends   map[int]int
	}
	runs := make(map[windowKey]windowRun)
	out := make([][]float32, len(chunks))
	for i := range chunks {
		start, end := i, i+1
		used := len(prefix) + 2 + len(encoded[i])
		for l, r := i-1, i+1; l >= 0 || r < len(chunks); {
			progress := false
			if l >= 0 && i-l <= 2 && used+len(encoded[l]) <= tokenBudget {
				used += len(encoded[l])
				start = l
				l--
				progress = true
			}
			if r < len(chunks) && r-i <= 2 && used+len(encoded[r]) <= tokenBudget {
				used += len(encoded[r])
				end = r + 1
				r++
				progress = true
			}
			if !progress {
				break
			}
		}
		key := windowKey{start: start, end: end}
		run, ok := runs[key]
		if !ok {
			ids := make([]int64, 0, used)
			ids = append(ids, tok.bosID)
			ids = append(ids, prefix...)
			starts := make(map[int]int, end-start)
			ends := make(map[int]int, end-start)
			for j := start; j < end; j++ {
				starts[j] = len(ids)
				ids = append(ids, encoded[j]...)
				ends[j] = len(ids)
			}
			ids = append(ids, tok.eosID)
			if len(ids) > e5MaxTokens {
				return nil, fmt.Errorf("w2b: late window has %d tokens, limit %d", len(ids), e5MaxTokens)
			}
			rows, seq, lens, err := emb.runBatchRaw(ctx, [][]int64{ids})
			if err != nil {
				return nil, fmt.Errorf("w2b: late window run: %w", err)
			}
			if lens[0] != len(ids) || seq != len(ids) {
				return nil, fmt.Errorf("w2b: late window encoded %d tokens, got len=%d seq=%d", len(ids), lens[0], seq)
			}
			run = windowRun{rows: rows, starts: starts, ends: ends}
			runs[key] = run
		}
		s := run.starts[i]
		e := run.ends[i]
		if e <= s {
			return nil, fmt.Errorf("w2b: empty token span for chunk %s", chunks[i].ID)
		}
		acc := make([]float32, dim)
		for pos := s; pos < e; pos++ {
			row := make([]float32, dim)
			copy(row, run.rows[pos*dim:(pos+1)*dim])
			l2Normalize(row)
			for d := 0; d < dim; d++ {
				acc[d] += row[d]
			}
		}
		inv := float32(1) / float32(e-s)
		for d := range acc {
			acc[d] *= inv
		}
		l2Normalize(acc)
		out[i] = acc
	}
	return out, nil
}

// w2bReplaceCollection stores chunks with caller-supplied late-chunked
// embeddings into PostgreSQL, replacing that collection atomically.
func w2bReplaceCollection(ctx context.Context, store *LabStore, collection string, chunks []Chunk, vectors [][]float32) error {
	if ctx == nil {
		return errors.New("w2b: context is required")
	}
	if store == nil || store.pool == nil {
		return errors.New("w2b: store is required")
	}
	if len(chunks) != len(vectors) {
		return fmt.Errorf("w2b: %d chunks and %d vectors", len(chunks), len(vectors))
	}
	fp := collectionFingerprint(chunks, nil)
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("w2b: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM rag_chunks WHERE collection=$1`, collection); err != nil {
		return fmt.Errorf("w2b: clear chunks: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM rag_parents WHERE collection=$1`, collection); err != nil {
		return fmt.Errorf("w2b: clear parents: %w", err)
	}
	batch := &pgx.Batch{}
	const insertChunk = `INSERT INTO rag_chunks
		(tenant_id, collection, chunk_id, document_id, version, text, source_kind, source_id, sensitivity, embedding, metadata, parent_id)
		VALUES ($1,$2,$3,$4,$5,$6,'rust-reference',$7,'public',$8::vector,$9::jsonb,$10)`
	for i, c := range chunks {
		if len(vectors[i]) != e5Dimensions {
			return fmt.Errorf("w2b: chunk %s vector dim %d, want %d", c.ID, len(vectors[i]), e5Dimensions)
		}
		meta := map[string]string{}
		for k, v := range c.Metadata {
			meta[k] = v
		}
		if _, ok := meta["path"]; !ok && c.Path != "" {
			meta["path"] = c.Path
		}
		if _, ok := meta["title"]; !ok && c.Title != "" {
			meta["title"] = c.Title
		}
		if _, ok := meta["section"]; !ok && c.Section != "" {
			meta["section"] = c.Section
		}
		rawMeta, err := json.Marshal(meta)
		if err != nil {
			return fmt.Errorf("w2b: marshal metadata: %w", err)
		}
		sourceID := c.Path
		if sourceID == "" {
			sourceID = c.DocumentID
		}
		batch.Queue(insertChunk, labTenant, collection, c.ID, c.DocumentID, "rust-reference-v1", c.Text,
			sourceID, vectorLiteral(vectors[i]), string(rawMeta), c.ParentID)
	}
	if batch.Len() > 0 {
		br := tx.SendBatch(ctx, batch)
		for i := 0; i < batch.Len(); i++ {
			if _, err := br.Exec(); err != nil {
				_ = br.Close()
				return fmt.Errorf("w2b: insert late chunk: %w", err)
			}
		}
		if err := br.Close(); err != nil {
			return fmt.Errorf("w2b: insert late batch: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO rag_index_state
		(collection, fingerprint, chunk_count, parent_count, model, updated_at)
		VALUES ($1,$2,$3,$4,$5,now())
		ON CONFLICT (collection) DO UPDATE SET
			fingerprint=EXCLUDED.fingerprint, chunk_count=EXCLUDED.chunk_count,
			parent_count=EXCLUDED.parent_count, model=EXCLUDED.model, updated_at=now()`,
		collection, fp, len(chunks), 0, labModelTag); err != nil {
		return fmt.Errorf("w2b: update index state: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("w2b: commit: %w", err)
	}
	return nil
}

// w2bRecursiveStats records bounded recursion behavior of a Retrieve call.
type w2bRecursiveStats struct {
	Depth    int
	Queries  int
	RootDocs []string
	Sections []string
}

// w2bRecursiveRetriever implements coarse-to-fine recursive retrieval:
// depth 0 selects documents from a coarse dense query, then each depth drills
// one metadata level (path at depth 1, section at depth 2) with an exact
// metadata filter until maxDepth. Every level is bounded by branch.
type w2bRecursiveRetriever struct {
	retriever knowledge.Retriever
	maxDepth  int
	branch    int
	stats     w2bRecursiveStats
}

func w2bNewRecursiveRetriever(r knowledge.Retriever, maxDepth, branch int) (*w2bRecursiveRetriever, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: retriever is required", knowledge.ErrInvalidConfig)
	}
	if maxDepth < 1 {
		return nil, fmt.Errorf("%w: max depth must be at least 1", knowledge.ErrInvalidConfig)
	}
	if branch < 1 {
		return nil, fmt.Errorf("%w: branch must be at least 1", knowledge.ErrInvalidConfig)
	}
	return &w2bRecursiveRetriever{retriever: r, maxDepth: maxDepth, branch: branch}, nil
}

func (r *w2bRecursiveRetriever) Stats() w2bRecursiveStats {
	s := r.stats
	s.RootDocs = append([]string(nil), s.RootDocs...)
	s.Sections = append([]string(nil), s.Sections...)
	return s
}

type w2bRecursiveNode struct {
	docID   string
	section string
}

func w2bCheckTenant(hits []knowledge.Hit, q knowledge.Query) error {
	for _, h := range hits {
		if h.ChunkID == "" || h.TenantID == "" || h.TenantID != q.Principal.Tenant {
			return fmt.Errorf("%w: hit tenant does not match principal", knowledge.ErrTenantMismatch)
		}
		if h.Sensitivity == knowledge.Unclassified || h.Sensitivity > knowledge.Secret {
			return fmt.Errorf("%w: hit sensitivity is invalid", knowledge.ErrUnclassified)
		}
	}
	return nil
}

func (r *w2bRecursiveRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", knowledge.ErrInvalidQuery)
	}
	if strings.TrimSpace(q.Text) == "" {
		return nil, fmt.Errorf("%w: query text is required", knowledge.ErrInvalidQuery)
	}
	if q.Principal.Tenant == "" {
		return nil, fmt.Errorf("%w: tenant is required", knowledge.ErrInvalidQuery)
	}
	r.stats = w2bRecursiveStats{}
	rootTopK := q.TopK * 4
	if rootTopK < 20 {
		rootTopK = 20
	}
	if rootTopK > 50 {
		rootTopK = 50
	}
	rootQuery := q
	rootQuery.TopK = rootTopK
	rootHits, err := r.retriever.Retrieve(ctx, rootQuery)
	if err != nil {
		return nil, fmt.Errorf("w2b: recursive root: %w", err)
	}
	if err := w2bCheckTenant(rootHits, q); err != nil {
		return nil, err
	}
	r.stats.Queries++
	var nodes []w2bRecursiveNode
	seenDocs := map[string]bool{}
	for _, h := range rootHits {
		if h.DocumentID == "" || seenDocs[h.DocumentID] {
			continue
		}
		seenDocs[h.DocumentID] = true
		r.stats.RootDocs = append(r.stats.RootDocs, h.DocumentID)
		nodes = append(nodes, w2bRecursiveNode{docID: h.DocumentID})
		if len(nodes) >= r.branch {
			break
		}
	}
	if len(nodes) == 0 {
		return nil, nil
	}
	var finalHits []knowledge.Hit
	for depth := 1; depth <= r.maxDepth; depth++ {
		r.stats.Depth = depth
		var nextNodes []w2bRecursiveNode
		seenNext := map[string]bool{}
		for _, node := range nodes {
			if basePath, ok := q.Filter["path"]; ok && basePath != "" && basePath != node.docID {
				continue
			}
			if baseSection, ok := q.Filter["section"]; ok && baseSection != "" && node.section != "" && baseSection != node.section {
				continue
			}
			filter := map[string]string{}
			for k, v := range q.Filter {
				filter[k] = v
			}
			filter["path"] = node.docID
			if node.section != "" {
				filter["section"] = node.section
			}
			rq := q
			rq.Filter = filter
			rq.TopK = 5
			hits, err := r.retriever.Retrieve(ctx, rq)
			if err != nil {
				return nil, fmt.Errorf("w2b: recursive depth %d: %w", depth, err)
			}
			r.stats.Queries++
			if err := w2bCheckTenant(hits, q); err != nil {
				return nil, err
			}
			if depth == r.maxDepth {
				finalHits = append(finalHits, hits...)
				continue
			}
			for _, h := range hits {
				sec := h.Metadata["section"]
				if sec == "" {
					continue
				}
				key := node.docID + "|" + sec
				if seenNext[key] {
					continue
				}
				seenNext[key] = true
				nextNodes = append(nextNodes, w2bRecursiveNode{docID: node.docID, section: sec})
				r.stats.Sections = append(r.stats.Sections, sec)
				if countForDoc(nextNodes, node.docID) >= r.branch {
					break
				}
			}
		}
		if depth == r.maxDepth {
			break
		}
		if len(nextNodes) == 0 {
			return nil, nil
		}
		nodes = nextNodes
	}
	seenHits := map[string]bool{}
	deduped := make([]knowledge.Hit, 0, len(finalHits))
	for _, h := range finalHits {
		if seenHits[h.ChunkID] {
			continue
		}
		seenHits[h.ChunkID] = true
		deduped = append(deduped, h)
	}
	sort.Slice(deduped, func(i, j int) bool {
		if deduped[i].Score != deduped[j].Score {
			return deduped[i].Score > deduped[j].Score
		}
		return deduped[i].ChunkID < deduped[j].ChunkID
	})
	if q.TopK > 0 && len(deduped) > q.TopK {
		deduped = deduped[:q.TopK]
	}
	return deduped, nil
}

func countForDoc(nodes []w2bRecursiveNode, docID string) int {
	n := 0
	for _, node := range nodes {
		if node.docID == docID {
			n++
		}
	}
	return n
}

// w2bCompressRelevantSentences is a deterministic compressor: it keeps only
// sentences containing one of the query's lowercased key terms (substring
// match), joins them with a space, and omits a hit if no sentence matches.
func w2bCompressRelevantSentences(_ context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	stop := map[string]bool{
		"a": true, "an": true, "and": true, "does": true, "for": true, "how": true,
		"in": true, "is": true, "of": true, "on": true, "the": true, "to": true,
		"what": true, "with": true,
	}
	terms := make([]string, 0)
	for _, tok := range tokenizeWords(query) {
		if stop[tok] || len(tok) < 3 {
			continue
		}
		terms = append(terms, tok)
	}
	if len(terms) == 0 {
		for _, tok := range tokenizeWords(query) {
			if !stop[tok] {
				terms = append(terms, tok)
			}
		}
	}
	out := make([]knowledge.Hit, 0, len(hits))
	for _, h := range hits {
		sentences := splitSentences(h.Text)
		kept := make([]string, 0, len(sentences))
		for _, s := range sentences {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				continue
			}
			lower := strings.ToLower(trimmed)
			for _, term := range terms {
				if strings.Contains(lower, term) {
					kept = append(kept, trimmed)
					break
				}
			}
		}
		if len(kept) == 0 {
			continue
		}
		compressed := strings.Join(kept, " ")
		if strings.TrimSpace(compressed) == "" {
			continue
		}
		out = append(out, knowledge.Hit{ChunkID: h.ChunkID, Text: compressed})
	}
	return out, nil
}

func w2bHitsEqualFieldsExceptText(a, b knowledge.Hit) bool {
	if a.ChunkID != b.ChunkID || a.DocumentID != b.DocumentID || a.Version != b.Version ||
		a.TenantID != b.TenantID || a.Source != b.Source || a.Sensitivity != b.Sensitivity ||
		a.Score != b.Score || a.ParentID != b.ParentID {
		return false
	}
	if len(a.Metadata) != len(b.Metadata) {
		return false
	}
	for k, v := range a.Metadata {
		if b.Metadata[k] != v {
			return false
		}
	}
	return true
}

func w2bHitIDs(hits []knowledge.Hit) []string {
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ChunkID)
	}
	return ids
}
