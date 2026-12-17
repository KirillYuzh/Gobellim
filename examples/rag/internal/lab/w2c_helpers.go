package lab

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

const w2cVersion = "rust-reference-v1"

var w2cStopwords = map[string]bool{
	"about": true, "after": true, "also": true, "and": true, "any": true,
	"are": true, "but": true, "can": true, "for": true, "from": true,
	"has": true, "have": true, "into": true, "its": true, "may": true,
	"not": true, "one": true, "only": true, "that": true, "the": true,
	"their": true, "then": true, "there": true, "these": true, "this": true,
	"than": true, "they": true, "use": true, "used": true, "when": true,
	"where": true, "which": true, "with": true, "will": true, "would": true,
	"must": true, "should": true, "such": true, "some": true, "same": true,
	"other": true, "more": true, "most": true, "each": true, "being": true,
	"both": true, "does": true, "here": true, "over": true, "under": true,
	"unless": true, "until": true, "while": true, "within": true, "without": true,
}

type w2cRetrieverFunc func(context.Context, knowledge.Query) ([]knowledge.Hit, error)

func (f w2cRetrieverFunc) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	return f(ctx, q)
}

type w2cExpanderFunc func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error)

func (f w2cExpanderFunc) Expand(ctx context.Context, query string, seeds []knowledge.Hit) ([]knowledge.Hit, error) {
	return f(ctx, query, seeds)
}

type w2cPlannerFunc func(context.Context, string, []knowledge.Hit) (string, bool, error)

func (f w2cPlannerFunc) NextQuery(ctx context.Context, query string, hits []knowledge.Hit) (string, bool, error) {
	return f(ctx, query, hits)
}

type w2cGraderFunc func(context.Context, string, []knowledge.Hit) ([]string, error)

func (f w2cGraderFunc) Grade(ctx context.Context, query string, hits []knowledge.Hit) ([]string, error) {
	return f(ctx, query, hits)
}

type w2cRewriterFunc func(context.Context, string) (string, error)

func (f w2cRewriterFunc) Rewrite(ctx context.Context, query string) (string, error) {
	return f(ctx, query)
}

type w2cSink struct {
	w2cEvents []gobellim.Event
}

func (s *w2cSink) Emit(_ context.Context, e gobellim.Event) {
	s.w2cEvents = append(s.w2cEvents, e)
}

func w2cHit(id string, sens knowledge.Sensitivity, tenant, text string) knowledge.Hit {
	path := "doc-" + id
	return knowledge.Hit{
		ChunkID:     id,
		DocumentID:  path,
		Version:     "v1",
		TenantID:    tenant,
		Text:        text,
		Source:      gobellim.SourceRef{Kind: "rust-reference", ID: path},
		Sensitivity: sens,
		Metadata:    map[string]string{"path": path},
	}
}

func w2cCloneMeta(meta map[string]string) map[string]string {
	out := make(map[string]string, len(meta)+2)
	for k, v := range meta {
		out[k] = v
	}
	return out
}

func w2cHitPath(h knowledge.Hit) string {
	if p := h.Metadata["path"]; p != "" {
		return p
	}
	if h.Source.ID != "" {
		return h.Source.ID
	}
	return h.DocumentID
}

func w2cHitFromChunk(c Chunk, tenant string, sens knowledge.Sensitivity) knowledge.Hit {
	meta := w2cCloneMeta(c.Metadata)
	path := c.Path
	if path == "" {
		path = meta["path"]
	}
	if path == "" {
		path = c.DocumentID
	}
	if meta["path"] == "" {
		meta["path"] = path
	}
	sourceID := path
	if sourceID == "" {
		sourceID = c.DocumentID
	}
	return knowledge.Hit{
		ChunkID:     c.ID,
		DocumentID:  c.DocumentID,
		Version:     w2cVersion,
		TenantID:    tenant,
		Text:        c.Text,
		Source:      gobellim.SourceRef{Kind: "rust-reference", ID: sourceID},
		Sensitivity: sens,
		Metadata:    meta,
		ParentID:    c.ParentID,
	}
}

func w2cFirstLeafByPath(lab *Lab) map[string]Chunk {
	out := make(map[string]Chunk)
	for _, c := range lab.Chunks() {
		path := c.Path
		if path == "" {
			path = c.Metadata["path"]
		}
		if path == "" {
			continue
		}
		if _, ok := out[path]; !ok {
			out[path] = c
		}
	}
	return out
}

func w2cDocChunkIndex(lab *Lab) map[string]bool {
	out := make(map[string]bool, len(lab.Chunks()))
	for _, c := range lab.Chunks() {
		out[c.ID] = true
	}
	return out
}

// w2cSummaryChunks builds one deterministic RAPTOR-style summary chunk per
// Rust Reference document: headings, representative sentences and keywords.
func w2cSummaryChunks(lab *Lab) []Chunk {
	docs := lab.Docs()
	out := make([]Chunk, 0, len(docs))
	for _, doc := range docs {
		text := w2cSummaryText(doc)
		out = append(out, Chunk{
			ID:         "raptor-" + shortHash("summary|"+doc.Path),
			Path:       doc.Path,
			DocumentID: doc.Path,
			Title:      doc.Title,
			Section:    "RAPTOR summary",
			Heading:    doc.Title,
			Level:      0,
			Text:       text,
			Metadata: map[string]string{
				"path":         doc.Path,
				"title":        doc.Title,
				"section":      "RAPTOR summary",
				"raptor_level": "summary",
			},
		})
	}
	return out
}

func w2cSummaryText(doc Document) string {
	sections := parseSections(doc)
	var headings []string
	seenHeading := make(map[string]bool)
	for _, sec := range sections {
		h := cleanInline(sec.heading)
		if h == "" || seenHeading[h] {
			continue
		}
		seenHeading[h] = true
		headings = append(headings, h)
		if len(headings) >= 10 {
			break
		}
	}
	summaryParts := w2cRepresentativeSentences(doc.Text, 2, 260)
	keywords := w2cKeywords(doc.Title+" "+strings.Join(headings, " ")+" "+strings.Join(summaryParts, " "), 10)
	var b strings.Builder
	fmt.Fprintf(&b, "Title: %s\nPath: %s\n", doc.Title, doc.Path)
	fmt.Fprintf(&b, "Headings: %s\n", strings.Join(headings, "; "))
	fmt.Fprintf(&b, "Keywords: %s\n", strings.Join(keywords, ", "))
	fmt.Fprintf(&b, "Summary: %s", strings.Join(summaryParts, " "))
	return b.String()
}

func w2cRepresentativeSentences(text string, maxSentences, maxBytes int) []string {
	var out []string
	used := 0
	for _, para := range splitParagraphs(text) {
		p := strings.TrimSpace(para)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "#") || strings.HasPrefix(p, "```") ||
			strings.HasPrefix(p, "~~~") || strings.HasPrefix(p, "r[") ||
			strings.HasPrefix(p, "<!--") || strings.HasPrefix(p, ">") ||
			strings.HasPrefix(p, "|") || strings.HasPrefix(p, "[^") {
			continue
		}
		cleaned := cleanInline(p)
		for _, sent := range splitSentences(cleaned) {
			sent = strings.TrimSpace(sent)
			if len(sent) < 20 {
				continue
			}
			if maxBytes > 0 && used+len(sent) > maxBytes {
				if len(out) == 0 && len(sent) > maxBytes {
					sent = sent[:maxBytes]
				} else {
					return out
				}
			}
			out = append(out, sent)
			used += len(sent)
			if len(out) >= maxSentences {
				return out
			}
		}
	}
	return out
}

func w2cKeywords(text string, limit int) []string {
	counts := make(map[string]int)
	for _, tok := range tokenizeWords(text) {
		if len(tok) < 4 || w2cStopwords[tok] || strings.HasPrefix(tok, "r") && strings.Contains(tok, "[") {
			continue
		}
		counts[tok]++
	}
	terms := make([]string, 0, len(counts))
	for term := range counts {
		terms = append(terms, term)
	}
	sort.Slice(terms, func(i, j int) bool {
		if counts[terms[i]] != counts[terms[j]] {
			return counts[terms[i]] > counts[terms[j]]
		}
		return terms[i] < terms[j]
	})
	if len(terms) > limit {
		terms = terms[:limit]
	}
	return terms
}

type w2cRaptorSummaryCollapsed struct {
	w2cSummary knowledge.Retriever
	w2cLeaves  map[string]Chunk
}

func (r *w2cRaptorSummaryCollapsed) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	sq := q
	sq.Collection = "w2c_raptor"
	if sq.TopK < 3 {
		sq.TopK = 3
	}
	if sq.TopK > 8 {
		sq.TopK = 8
	}
	hits, err := r.w2cSummary.Retrieve(ctx, sq)
	if err != nil {
		return nil, err
	}
	out := make([]knowledge.Hit, 0, len(hits))
	seen := make(map[string]bool, len(hits))
	for _, sh := range hits {
		path := w2cHitPath(sh)
		leaf, ok := r.w2cLeaves[path]
		if !ok || seen[leaf.ID] {
			continue
		}
		seen[leaf.ID] = true
		hit := w2cHitFromChunk(leaf, q.Principal.Tenant, knowledge.Public)
		hit.Score = sh.Score
		hit.Metadata["w2c_raptor"] = "summary"
		hit.Metadata["w2c_raptor_summary_id"] = sh.ChunkID
		out = append(out, hit)
	}
	return out, nil
}

// w2cBuildRaptorRetriever indexes per-document summaries in w2c_raptor and
// returns a RAPTOR retriever that fuses summary-collapsed leaves with leaf
// hybrid retrieval.
func w2cBuildRaptorRetriever(ctx context.Context, lab *Lab) (knowledge.Retriever, []Chunk, error) {
	summaries := w2cSummaryChunks(lab)
	if err := lab.EnsureCollection(ctx, "w2c_raptor", summaries, nil); err != nil {
		return nil, nil, fmt.Errorf("w2c: index raptor summaries: %w", err)
	}
	collapsed := &w2cRaptorSummaryCollapsed{
		w2cSummary: lab.DenseRetriever(),
		w2cLeaves:  w2cFirstLeafByPath(lab),
	}
	bm25, err := lab.BM25("rust")
	if err != nil {
		return nil, nil, err
	}
	leafHybrid, err := knowledge.Hybrid(60, lab.DenseRetriever(), bm25)
	if err != nil {
		return nil, nil, err
	}
	final, err := knowledge.Hybrid(60, collapsed, leafHybrid)
	if err != nil {
		return nil, nil, err
	}
	return final, summaries, nil
}

func w2cGraphFromDocs(docs []Document) map[string][]string {
	graph := make(map[string][]string, len(docs))
	for _, doc := range docs {
		links := make([]string, len(doc.Links))
		copy(links, doc.Links)
		graph[doc.Path] = links
	}
	return graph
}

type w2cGraphExpander struct {
	w2cGraph    map[string][]string
	w2cLeaves   map[string]Chunk
	w2cCalls    int
	w2cQueries  []string
	w2cSeeds    [][]string
	w2cExpanded [][]string
}

func (g *w2cGraphExpander) Expand(_ context.Context, query string, seeds []knowledge.Hit) ([]knowledge.Hit, error) {
	g.w2cCalls++
	g.w2cQueries = append(g.w2cQueries, query)
	seedPaths := make([]string, 0, len(seeds))
	seedSet := make(map[string]bool, len(seeds))
	tenant := labTenant
	for _, seed := range seeds {
		if seed.TenantID != "" {
			tenant = seed.TenantID
		}
		path := w2cHitPath(seed)
		if seedSet[path] {
			continue
		}
		seedSet[path] = true
		seedPaths = append(seedPaths, path)
	}
	g.w2cSeeds = append(g.w2cSeeds, seedPaths)
	seenTarget := make(map[string]bool)
	expandedPaths := make([]string, 0)
	out := make([]knowledge.Hit, 0)
	for _, seedPath := range seedPaths {
		for _, target := range g.w2cGraph[seedPath] {
			if seedSet[target] || seenTarget[target] {
				continue
			}
			chunk, ok := g.w2cLeaves[target]
			if !ok {
				continue
			}
			seenTarget[target] = true
			expandedPaths = append(expandedPaths, target)
			out = append(out, w2cHitFromChunk(chunk, tenant, knowledge.Public))
		}
	}
	g.w2cExpanded = append(g.w2cExpanded, expandedPaths)
	return out, nil
}

type w2cRecordingRetriever struct {
	w2cInner   knowledge.Retriever
	w2cSecret  *knowledge.Hit
	w2cQueries []knowledge.Query
	w2cHits    [][]knowledge.Hit
}

func (r *w2cRecordingRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	r.w2cQueries = append(r.w2cQueries, q)
	hits, err := r.w2cInner.Retrieve(ctx, q)
	if err != nil {
		return nil, err
	}
	r.w2cHits = append(r.w2cHits, append([]knowledge.Hit(nil), hits...))
	if r.w2cSecret == nil {
		return hits, nil
	}
	out := make([]knowledge.Hit, 0, len(hits)+1)
	out = append(out, hits...)
	out = append(out, *r.w2cSecret)
	return out, nil
}

type w2cRecordingEmbedder struct {
	w2cInner  knowledge.VectorEmbedder
	w2cTexts  []string
	w2cCounts map[string]int
}

func (e *w2cRecordingEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if e.w2cCounts == nil {
		e.w2cCounts = make(map[string]int)
	}
	e.w2cTexts = append(e.w2cTexts, text)
	e.w2cCounts[text]++
	return e.w2cInner.Embed(ctx, text)
}

type w2cAnchorCall struct {
	w2cQuery    string
	w2cResidual []float32
}

type w2cAnchorQueryer struct {
	w2cEmbedder knowledge.VectorEmbedder
	w2cAnchors  []string
	w2cCache    map[string][]float32
	w2cUsed     map[string]bool
	w2cCalls    []w2cAnchorCall
}

func (q *w2cAnchorQueryer) QueryFromResidual(ctx context.Context, query string, residual []float32) (string, error) {
	q.w2cCalls = append(q.w2cCalls, w2cAnchorCall{
		w2cQuery:    query,
		w2cResidual: append([]float32(nil), residual...),
	})
	if q.w2cCache == nil {
		q.w2cCache = make(map[string][]float32)
	}
	if q.w2cUsed == nil {
		q.w2cUsed = make(map[string]bool)
	}
	if w2cVectorNorm(residual) == 0 {
		return "", fmt.Errorf("w2c anchor queryer: zero residual")
	}
	lowerQuery := strings.ToLower(query)
	best := ""
	bestScore := math.Inf(-1)
	for _, anchor := range q.w2cAnchors {
		lowerAnchor := strings.ToLower(anchor)
		if strings.Contains(lowerQuery, lowerAnchor) || q.w2cUsed[anchor] {
			continue
		}
		vec, ok := q.w2cCache[anchor]
		if !ok {
			v, err := q.w2cEmbedder.Embed(ctx, anchor)
			if err != nil {
				return "", err
			}
			q.w2cCache[anchor] = v
			vec = v
		}
		if len(vec) != len(residual) {
			return "", fmt.Errorf("w2c anchor queryer: anchor dimension %d, residual %d", len(vec), len(residual))
		}
		score := w2cVectorCosine(residual, vec)
		if score > bestScore {
			bestScore = score
			best = anchor
		}
	}
	if best == "" {
		return "", fmt.Errorf("w2c anchor queryer: no unused anchor for %q", query)
	}
	q.w2cUsed[best] = true
	return strings.TrimSpace(query + " " + best), nil
}

func w2cVectorNorm(v []float32) float64 {
	sum := 0.0
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func w2cVectorCosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return math.Inf(-1)
	}
	dot := 0.0
	na := 0.0
	nb := 0.0
	for i := range a {
		ai := float64(a[i])
		bi := float64(b[i])
		dot += ai * bi
		na += ai * ai
		nb += bi * bi
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}
