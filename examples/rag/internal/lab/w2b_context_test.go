package lab

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

func w2bVectorNorm(v []float32) float64 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func w2bContainsID(hits []knowledge.Hit, id string) bool {
	for _, h := range hits {
		if h.ChunkID == id {
			return true
		}
	}
	return false
}

// #1 Contextual Retrieval: compare the plain rust collection with rust_context,
// whose chunks are prefixed with document/path/section context. The query asks
// about the "Logical or" truth table; the plain chunk body is only a markdown
// table of true/false values, while the contextual chunk carries "Boolean
// type", "types/boolean.md" and "Operations on boolean values > Logical or".
func TestW2BContextualRetrieval(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	expected, ok := w2bFindChunk(lab.Chunks(), "types/boolean.md", "> Logical or")
	if !ok {
		t.Fatal("expected Logical or chunk not found")
	}
	query := "what is the logical or truth table for boolean values?"
	ret, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}

	retrieve := func(coll string, topK int) []knowledge.Hit {
		t.Helper()
		hits, err := ret.Retrieve(ctx, lab.query(query, coll, topK))
		if err != nil {
			t.Fatalf("retrieve %s: %v", coll, err)
		}
		return hits
	}
	plainDense := retrieve("rust", 20)
	ctxDense := retrieve("rust_context", 20)
	plainRank, plainScore, plainHit, plainFound := w2bHitRankByID(plainDense, expected.ID)
	ctxRank, ctxScore, ctxHit, ctxFound := w2bHitRankByID(ctxDense, expected.ID)
	if !plainFound || !ctxFound {
		t.Fatalf("expected chunk missing: plain=%v context=%v", plainFound, ctxFound)
	}
	if !strings.Contains(ctxHit.Text, "Document: Boolean type") || !strings.Contains(ctxHit.Text, "Path: types/boolean.md") ||
		!strings.Contains(ctxHit.Text, "Section: "+expected.Section) {
		t.Fatalf("contextual hit missing prefix context: %q", ctxHit.Text[:min(len(ctxHit.Text), 160)])
	}
	if strings.Contains(plainHit.Text, "Document: Boolean type") {
		t.Fatalf("plain hit unexpectedly has contextual prefix: %q", plainHit.Text[:min(len(plainHit.Text), 160)])
	}
	if ctxRank >= plainRank {
		t.Fatalf("dense rank: rust_context=%d, rust=%d, want contextual better", ctxRank, plainRank)
	}
	if ctxScore <= plainScore {
		t.Fatalf("dense score: rust_context=%.5f, rust=%.5f, want contextual higher", ctxScore, plainScore)
	}
	t.Logf("dense #1: rust rank=%d score=%.5f; rust_context rank=%d score=%.5f delta=+%.5f",
		plainRank, plainScore, ctxRank, ctxScore, ctxScore-plainScore)

	hybridFor := func(coll string) knowledge.Retriever {
		t.Helper()
		idx, err := lab.BM25(coll)
		if err != nil {
			t.Fatalf("bm25 %s: %v", coll, err)
		}
		h, err := knowledge.Hybrid(60, idx, ret)
		if err != nil {
			t.Fatalf("hybrid %s: %v", coll, err)
		}
		return h
	}
	plainHybridHits, err := hybridFor("rust").Retrieve(ctx, lab.query(query, "rust", 10))
	if err != nil {
		t.Fatal(err)
	}
	ctxHybridHits, err := hybridFor("rust_context").Retrieve(ctx, lab.query(query, "rust_context", 10))
	if err != nil {
		t.Fatal(err)
	}
	plainHRank, plainHScore, _, plainHFound := w2bHitRankByID(plainHybridHits, expected.ID)
	ctxHRank, ctxHScore, _, ctxHFound := w2bHitRankByID(ctxHybridHits, expected.ID)
	if !ctxHFound {
		t.Fatalf("hybrid rust_context did not return expected chunk; top=%s", topPaths(ctxHybridHits, 3))
	}
	if !plainHFound {
		plainHRank = len(plainHybridHits) + 1
	}
	if ctxHRank >= plainHRank {
		t.Fatalf("hybrid rank: rust_context=%d, rust=%d, want contextual better", ctxHRank, plainHRank)
	}
	if ctxHScore <= plainHScore {
		t.Fatalf("hybrid score: rust_context=%.5f, rust=%.5f, want contextual higher", ctxHScore, plainHScore)
	}
	t.Logf("hybrid #1: rust rank=%d score=%.5f; rust_context rank=%d score=%.5f delta=+%.5f",
		plainHRank, plainHScore, ctxHRank, ctxHScore, ctxHScore-plainHScore)
}

// #17 Parent Document Retriever: real dense retrieval over rust returns several
// child chunks of the same section parent; ParentChild replaces them with the
// fetched section parent, deduplicating children by parent. It also checks
// tenant/sensitivity preservation and missing/unknown parent errors.
func TestW2BParentDocumentRetriever(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	ret, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	q := lab.query("lifetime elision in functions", "rust", 20)
	raw, err := ret.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	parentCounts := make(map[string]int)
	var parentOrder []string
	for _, h := range raw {
		if h.ParentID == "" {
			t.Fatalf("raw hit %s has no ParentID", h.ChunkID)
		}
		if parentCounts[h.ParentID] == 0 {
			parentOrder = append(parentOrder, h.ParentID)
		}
		parentCounts[h.ParentID]++
	}
	if len(parentOrder) >= len(raw) {
		t.Fatalf("expected multiple children sharing a parent: raw=%d distinct parents=%d", len(raw), len(parentOrder))
	}
	dupParent := ""
	var dupChild knowledge.Hit
	for _, h := range raw {
		if parentCounts[h.ParentID] > 1 {
			dupParent = h.ParentID
			dupChild = h
			break
		}
	}
	if dupParent == "" {
		t.Fatal("no duplicate parent in raw dense results")
	}

	pc, err := knowledge.ParentChild(knowledge.ParentChildConfig{
		Retriever:      ret,
		Fetcher:        lab.ParentFetcher(),
		MaxParents:     32,
		MaxParentBytes: 256 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := pc.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(parentOrder) {
		t.Fatalf("parent-child hits = %d, want %d distinct parents (raw children=%d)", len(got), len(parentOrder), len(raw))
	}
	if len(got) >= len(raw) {
		t.Fatalf("expected deduplication: got=%d raw=%d", len(got), len(raw))
	}
	seen := make(map[string]bool)
	var dupParentHit knowledge.Hit
	foundDupParent := false
	for _, h := range got {
		if !strings.HasPrefix(h.ChunkID, "p-") {
			t.Fatalf("parent hit id %q does not start with p-", h.ChunkID)
		}
		if seen[h.ChunkID] {
			t.Fatalf("duplicate parent hit %s", h.ChunkID)
		}
		seen[h.ChunkID] = true
		if h.TenantID != labTenant {
			t.Fatalf("parent tenant = %q, want %q", h.TenantID, labTenant)
		}
		if h.Sensitivity != knowledge.Public {
			t.Fatalf("parent sensitivity = %v, want Public", h.Sensitivity)
		}
		if h.ChunkID == dupParent {
			dupParentHit = h
			foundDupParent = true
		}
	}
	if !foundDupParent {
		t.Fatalf("duplicate parent %s missing from results", dupParent)
	}
	if !strings.Contains(dupParentHit.Text, dupChild.Text) {
		t.Fatalf("parent text does not contain child chunk text (parent=%d child=%d)", len(dupParentHit.Text), len(dupChild.Text))
	}
	if len(dupParentHit.Text) <= len(dupChild.Text) {
		t.Fatalf("parent text len=%d not longer than child len=%d", len(dupParentHit.Text), len(dupChild.Text))
	}
	if dupParentHit.DocumentID != dupChild.DocumentID || dupParentHit.Source.ID != dupChild.Metadata["path"] {
		t.Fatalf("parent provenance mismatch: parent doc=%q source=%q child doc=%q path=%q",
			dupParentHit.DocumentID, dupParentHit.Source.ID, dupChild.DocumentID, dupChild.Metadata["path"])
	}
	if dupParentHit.Metadata["parent"] != "true" {
		t.Fatalf("parent metadata = %v, want parent=true", dupParentHit.Metadata)
	}
	t.Logf("parent-child #17: raw children=%d distinct parents=%d output=%d dupParent=%s parentLen=%d childLen=%d",
		len(raw), len(parentOrder), len(got), dupParent, len(dupParentHit.Text), len(dupChild.Text))

	// A parent never becomes less sensitive than the children it replaces.
	sensRet := &w2bSensitivityRetriever{inner: ret, floor: knowledge.Patterns}
	pcSens, err := knowledge.ParentChild(knowledge.ParentChildConfig{
		Retriever: sensRet, Fetcher: lab.ParentFetcher(), MaxParents: 32, MaxParentBytes: 256 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	gotSens, err := pcSens.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotSens) == 0 {
		t.Fatal("no sensitive parent hits")
	}
	for _, h := range gotSens {
		if h.Sensitivity != knowledge.Patterns {
			t.Fatalf("parent sensitivity = %v, want worst child sensitivity Patterns", h.Sensitivity)
		}
		if h.TenantID != labTenant {
			t.Fatalf("parent tenant changed: %q", h.TenantID)
		}
	}

	t.Run("missing and unknown parents", func(t *testing.T) {
		child := knowledge.Hit{
			ChunkID: "w2b-child", DocumentID: "d.md", Version: "v1", TenantID: labTenant,
			Text: "child", Sensitivity: knowledge.Public, ParentID: "p-missing",
			Source: gobellim.SourceRef{Kind: "rust-reference", ID: "d.md"},
		}
		childRet := w2bRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			return []knowledge.Hit{child}, nil
		})
		missing, err := knowledge.ParentChild(knowledge.ParentChildConfig{
			Retriever: childRet,
			Fetcher:   w2bFetcherFunc(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) { return nil, nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := missing.Retrieve(ctx, lab.query("child", "rust", 5)); !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("missing parent error = %v, want ErrInvalidQuery", err)
		}
		unknown, err := knowledge.ParentChild(knowledge.ParentChildConfig{
			Retriever: childRet,
			Fetcher: w2bFetcherFunc(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
				return []knowledge.Hit{{
					ChunkID: "p-unknown", DocumentID: "d.md", Version: "v1", TenantID: labTenant,
					Text: "unknown parent", Sensitivity: knowledge.Public,
				}}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := unknown.Retrieve(ctx, lab.query("child", "rust", 5)); !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("unknown parent error = %v, want ErrInvalidQuery", err)
		}
	})
}

// #18 Sentence-window Retrieval: a small collection of sentence children whose
// ParentID points to a three-sentence window parent stored in rag_parents.
func TestW2BSentenceWindowRetrieval(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	docs := []string{"lifetime-elision.md", "types/boolean.md", "types/pointer.md", "types/str.md"}
	chunks, parents, err := w2bBuildSentenceWindowCollection(lab, docs, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) == 0 || len(chunks) > 150 {
		t.Fatalf("sentence-window chunks = %d, want 1..150", len(chunks))
	}
	if len(parents) != len(chunks) {
		t.Fatalf("sentence-window parents = %d, want %d", len(parents), len(chunks))
	}
	parentByID := make(map[string]ParentChunk, len(parents))
	for _, p := range parents {
		if !strings.HasPrefix(p.ID, "p-") {
			t.Fatalf("window parent id %q must start with p-", p.ID)
		}
		if p.Text == "" || p.DocumentID == "" {
			t.Fatalf("incomplete window parent: %+v", p)
		}
		parentByID[p.ID] = p
	}
	chunkIDs := make(map[string]bool, len(chunks))
	for _, c := range chunks {
		if chunkIDs[c.ID] {
			t.Fatalf("duplicate sentence chunk id %s", c.ID)
		}
		chunkIDs[c.ID] = true
		if _, ok := parentByID[c.ParentID]; !ok {
			t.Fatalf("sentence chunk %s references missing parent %s", c.ID, c.ParentID)
		}
		if c.Text == "" {
			t.Fatalf("sentence chunk %s has empty text", c.ID)
		}
	}
	if err := lab.EnsureCollection(ctx, "w2b_sentence", chunks, parents); err != nil {
		t.Fatal(err)
	}

	var target Chunk
	var targetParent ParentChunk
	for _, c := range chunks {
		if c.Path != "lifetime-elision.md" ||
			!strings.HasSuffix(c.Section, "Lifetime elision in functions") ||
			!strings.Contains(c.Text, "It is an error to elide lifetime parameters") {
			continue
		}
		p := parentByID[c.ParentID]
		if len(splitSentences(p.Text)) == 3 && strings.Contains(p.Text, c.Text) {
			target = c
			targetParent = p
			break
		}
	}
	if target.ID == "" || targetParent.ID == "" {
		t.Fatal("no middle sentence with a 3-sentence window found in lifetime-elision.md")
	}
	sentences := splitSentences(targetParent.Text)
	if len(sentences) < 3 {
		t.Fatalf("window sentences = %d, want 3", len(sentences))
	}
	first, last := sentences[0], sentences[len(sentences)-1]
	if first == target.Text || last == target.Text {
		t.Fatalf("target sentence is not surrounded by window neighbors: %v", sentences)
	}

	ret, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	query := "It is an error to elide lifetime parameters that cannot be inferred"
	q := lab.query(query, "w2b_sentence", 5)
	raw, err := ret.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	childRank, childScore, _, childFound := w2bHitRankByID(raw, target.ID)
	if !childFound {
		t.Fatalf("target sentence child %s not found in dense results; top=%s", target.ID, topPaths(raw, 3))
	}
	pc, err := knowledge.ParentChild(knowledge.ParentChildConfig{
		Retriever: ret, Fetcher: lab.ParentFetcher(), MaxParents: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := pc.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	var windowHit knowledge.Hit
	foundWindow := false
	for _, h := range got {
		if h.ChunkID == targetParent.ID {
			windowHit = h
			foundWindow = true
			break
		}
	}
	if !foundWindow {
		t.Fatalf("window parent %s not returned; got=%v", targetParent.ID, w2bHitIDs(got))
	}
	if windowHit.Text != targetParent.Text {
		t.Fatalf("window text mismatch:\n got=%q\nwant=%q", windowHit.Text, targetParent.Text)
	}
	if len(splitSentences(windowHit.Text)) != 3 {
		t.Fatalf("window returned %d sentences, want 3: %q", len(splitSentences(windowHit.Text)), windowHit.Text)
	}
	if !strings.Contains(windowHit.Text, target.Text) {
		t.Fatal("window does not contain the target sentence")
	}
	for _, s := range []string{first, last} {
		if !strings.Contains(windowHit.Text, s) {
			t.Fatalf("window missing surrounding sentence %q", s)
		}
	}
	if windowHit.DocumentID != target.Path || windowHit.Source.ID != target.Path {
		t.Fatalf("window provenance: doc=%q source=%q want %q", windowHit.DocumentID, windowHit.Source.ID, target.Path)
	}
	if windowHit.TenantID != labTenant || windowHit.Sensitivity != knowledge.Public {
		t.Fatalf("window tenant/sensitivity = %q/%v, want %s/Public", windowHit.TenantID, windowHit.Sensitivity, labTenant)
	}
	if windowHit.Metadata["parent"] != "true" {
		t.Fatalf("window metadata = %v, want parent=true", windowHit.Metadata)
	}
	t.Logf("sentence-window #18: chunks=%d parents=%d childRank=%d childScore=%.4f windowLen=%d childLen=%d sentences=%d",
		len(chunks), len(parents), childRank, childScore, len(windowHit.Text), len(target.Text), len(sentences))
}

// #19 Auto-merging Retrieval: children sharing a ParentID merge into the parent
// once their count reaches MinChildren; below threshold they pass through, worst
// child sensitivity is preserved, and parent/text budgets are enforced.
func TestW2BAutoMergingRetrieval(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	loaded, err := lab.Store().LoadCollectionChunks(ctx, labTenant, "rust")
	if err != nil {
		t.Fatal(err)
	}
	groups := make(map[string][]Chunk)
	var groupOrder []string
	for _, c := range loaded {
		if c.ParentID == "" {
			continue
		}
		if len(groups[c.ParentID]) == 0 {
			groupOrder = append(groupOrder, c.ParentID)
		}
		groups[c.ParentID] = append(groups[c.ParentID], c)
	}
	var groupA, groupC string
	for _, pid := range groupOrder {
		if len(groups[pid]) >= 2 {
			if groupA == "" {
				groupA = pid
				continue
			}
			if groupC == "" {
				groupC = pid
				break
			}
		}
	}
	if groupA == "" {
		t.Fatal("no parent with at least two chunks in rust")
	}
	var groupB string
	for _, pid := range groupOrder {
		if pid != groupA && len(groups[pid]) >= 1 {
			groupB = pid
			break
		}
	}
	if groupB == "" {
		t.Fatal("no second parent group found")
	}
	a1, a2 := groups[groupA][0], groups[groupA][1]
	b1 := groups[groupB][0]
	hits := []knowledge.Hit{
		w2bChunkHit(a1, labTenant, knowledge.Public, 0.9),
		w2bChunkHit(b1, labTenant, knowledge.Public, 0.8),
		w2bChunkHit(a2, labTenant, knowledge.Patterns, 0.7),
	}
	baseRet := w2bRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		out := make([]knowledge.Hit, len(hits))
		copy(out, hits)
		return out, nil
	})
	q := lab.query("auto merge parent section", "rust", 10)
	am, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{
		Retriever: baseRet, Fetcher: lab.ParentFetcher(),
		MinChildren: 2, MaxParents: 8, MaxParentBytes: 32 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := am.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("auto-merge hits = %d, want 2 (merged parent + singleton child): %v", len(got), w2bHitIDs(got))
	}
	if got[0].ChunkID != groupA {
		t.Fatalf("first hit = %s, want merged parent %s", got[0].ChunkID, groupA)
	}
	if !strings.HasPrefix(got[0].ChunkID, "p-") {
		t.Fatalf("merged parent id %q must start with p-", got[0].ChunkID)
	}
	if !strings.Contains(got[0].Text, a1.Text) || !strings.Contains(got[0].Text, a2.Text) {
		t.Fatalf("merged parent text does not contain both children (len=%d)", len(got[0].Text))
	}
	if got[0].TenantID != labTenant {
		t.Fatalf("merged parent tenant = %q, want %q", got[0].TenantID, labTenant)
	}
	if got[0].Sensitivity != knowledge.Patterns {
		t.Fatalf("merged parent sensitivity = %v, want worst child Patterns", got[0].Sensitivity)
	}
	if got[0].DocumentID != a1.DocumentID {
		t.Fatalf("merged parent doc = %q, want %q", got[0].DocumentID, a1.DocumentID)
	}
	if got[1].ChunkID != b1.ID || got[1].Text != b1.Text || got[1].Sensitivity != knowledge.Public {
		t.Fatalf("singleton child changed: %+v", got[1])
	}
	expectedParents, err := lab.ParentFetcher().FetchParents(ctx, q, []string{groupA})
	if err != nil {
		t.Fatal(err)
	}
	if len(expectedParents) != 1 || expectedParents[0].Text != got[0].Text {
		t.Fatalf("merged parent text does not match fetched parent")
	}
	t.Logf("auto-merge #19: hits=%d -> output=%d, merged %s (len=%d, sens=%v), kept child %s",
		len(hits), len(got), groupA, len(got[0].Text), got[0].Sensitivity, b1.ID)

	// Below threshold: MinChildren=3 leaves all hits untouched and never calls
	// the fetcher.
	cf := &w2bCountingFetcher{inner: lab.ParentFetcher()}
	am3, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{
		Retriever: baseRet, Fetcher: cf, MinChildren: 3, MaxParents: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	below, err := am3.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(below) != 3 {
		t.Fatalf("below-threshold hits = %d, want 3", len(below))
	}
	for i, wantID := range []string{a1.ID, b1.ID, a2.ID} {
		if below[i].ChunkID != wantID {
			t.Fatalf("below-threshold hit %d = %s, want %s", i, below[i].ChunkID, wantID)
		}
	}
	if below[2].Sensitivity != knowledge.Patterns || below[0].Sensitivity != knowledge.Public {
		t.Fatalf("below-threshold sensitivities changed: %+v", below)
	}
	if cf.calls != 0 {
		t.Fatalf("fetcher calls = %d, want 0 below threshold", cf.calls)
	}

	// Budget: two parents selected at once exceed MaxParents.
	if groupC != "" {
		c1, c2 := groups[groupC][0], groups[groupC][1]
		budgetHits := []knowledge.Hit{
			w2bChunkHit(a1, labTenant, knowledge.Public, 0.9),
			w2bChunkHit(c1, labTenant, knowledge.Public, 0.8),
			w2bChunkHit(a2, labTenant, knowledge.Public, 0.7),
			w2bChunkHit(c2, labTenant, knowledge.Public, 0.6),
		}
		budgetRet := w2bRetrieverFunc(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			return budgetHits, nil
		})
		amBudget, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{
			Retriever: budgetRet, Fetcher: lab.ParentFetcher(), MinChildren: 2, MaxParents: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := amBudget.Retrieve(ctx, q); !errors.Is(err, knowledge.ErrBudget) {
			t.Fatalf("max parents error = %v, want ErrBudget", err)
		}
	}
	amBytes, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{
		Retriever: baseRet, Fetcher: lab.ParentFetcher(), MinChildren: 2, MaxParentBytes: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := amBytes.Retrieve(ctx, q); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("max parent bytes error = %v, want ErrBudget", err)
	}
}

// #20 Late Chunking: token-level pooling over a context window. A tiny
// collection of the 11 types/boolean.md chunks gets late-chunked embeddings in
// PostgreSQL collection w2b_late, and is compared with plain passage vectors.
func TestW2BLateChunking(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	var chunks []Chunk
	for _, c := range lab.Chunks() {
		if c.Path == "types/boolean.md" {
			chunks = append(chunks, c)
		}
	}
	if len(chunks) == 0 || len(chunks) > 30 {
		t.Fatalf("late-chunking chunks = %d, want 1..30", len(chunks))
	}
	expected, ok := w2bFindChunk(chunks, "types/boolean.md", "> Logical or")
	if !ok {
		t.Fatal("expected Logical or chunk not found for late chunking")
	}
	vecs, err := w2bLateChunkVectors(ctx, lab.Embedder(), chunks)
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != len(chunks) {
		t.Fatalf("late vectors = %d, want %d", len(vecs), len(chunks))
	}
	var targetVec []float32
	for i, v := range vecs {
		if len(v) != e5Dimensions {
			t.Fatalf("chunk %s vector dim = %d, want %d", chunks[i].ID, len(v), e5Dimensions)
		}
		norm := w2bVectorNorm(v)
		if math.Abs(norm-1) > 1e-4 {
			t.Fatalf("chunk %s late vector norm = %v, want 1", chunks[i].ID, norm)
		}
		for _, x := range v {
			if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
				t.Fatalf("chunk %s late vector has non-finite value", chunks[i].ID)
			}
		}
		if chunks[i].ID == expected.ID {
			targetVec = v
		}
	}
	if targetVec == nil {
		t.Fatal("expected late vector missing")
	}
	if err := w2bReplaceCollection(ctx, lab.Store(), "w2b_late", chunks, vecs); err != nil {
		t.Fatal(err)
	}
	n, err := lab.Store().ChunkCount(ctx, "w2b_late")
	if err != nil {
		t.Fatal(err)
	}
	if n != len(chunks) {
		t.Fatalf("w2b_late chunk count = %d, want %d", n, len(chunks))
	}

	query := "what is the logical or truth table for boolean values?"
	ret, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	lateHits, err := ret.Retrieve(ctx, lab.query(query, "w2b_late", len(chunks)))
	if err != nil {
		t.Fatal(err)
	}
	lateRank, lateScore, _, lateFound := w2bHitRankByID(lateHits, expected.ID)
	if !lateFound {
		t.Fatalf("expected chunk %s missing from w2b_late results", expected.ID)
	}

	texts := make([]string, len(chunks))
	targetIdx := -1
	for i, c := range chunks {
		texts[i] = c.Text
		if c.ID == expected.ID {
			targetIdx = i
		}
	}
	plainVecs, err := lab.Embedder().EmbedPassageBatch(ctx, texts)
	if err != nil {
		t.Fatal(err)
	}
	qVec, err := lab.Embedder().EmbedQuery(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	plainScore := dot(qVec, plainVecs[targetIdx])
	plainRank := 1
	for i := range chunks {
		if i != targetIdx && dot(qVec, plainVecs[i]) > plainScore {
			plainRank++
		}
	}
	if lateScore <= plainScore {
		t.Fatalf("late score %.5f <= plain score %.5f for %s", lateScore, plainScore, expected.ID)
	}
	if lateRank >= plainRank {
		t.Fatalf("late rank %d not better than plain rank %d", lateRank, plainRank)
	}
	same := true
	for d := range targetVec {
		if targetVec[d] != plainVecs[targetIdx][d] {
			same = false
			break
		}
	}
	if same {
		t.Fatal("late-chunked vector identical to plain passage vector")
	}
	t.Logf("late chunking #20: chunks=%d dim=%d lateRank=%d lateScore=%.5f plainRank=%d plainScore=%.5f delta=+%.5f",
		len(chunks), e5Dimensions, lateRank, lateScore, plainRank, plainScore, lateScore-plainScore)
}

// #22 Recursive Retrieval: bounded coarse-to-fine retrieval. Depth 0 picks
// document candidates, depth 1 drills into the best section of each document by
// metadata path, depth 2 drills into chunks of that section by path+section.
func TestW2BRecursiveRetrieval(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	base, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := w2bNewRecursiveRetriever(base, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	q := lab.query("lifetime elision in functions", "rust", 5)
	hits, err := rec.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || len(hits) > 5 {
		t.Fatalf("recursive hits = %d, want 1..5", len(hits))
	}
	stats := rec.Stats()
	if stats.Depth != 2 || stats.Depth > 2 {
		t.Fatalf("recursion depth = %d, want 2 and bounded by maxDepth=2", stats.Depth)
	}
	if stats.Queries != 3 {
		t.Fatalf("recursive queries = %d, want 3 (root + depth1 + depth2)", stats.Queries)
	}
	if len(stats.RootDocs) != 1 || stats.RootDocs[0] != "lifetime-elision.md" {
		t.Fatalf("root docs = %v, want [lifetime-elision.md]", stats.RootDocs)
	}
	if len(stats.Sections) != 1 || !strings.HasSuffix(stats.Sections[0], "Lifetime elision in functions") {
		t.Fatalf("drilled sections = %v, want Lifetime elision in functions", stats.Sections)
	}
	for _, h := range hits {
		if h.DocumentID != "lifetime-elision.md" || h.Metadata["path"] != "lifetime-elision.md" {
			t.Fatalf("unrelated document hit %s path=%q doc=%q", h.ChunkID, h.Metadata["path"], h.DocumentID)
		}
		if h.Metadata["section"] != stats.Sections[0] {
			t.Fatalf("hit %s section=%q, want %q", h.ChunkID, h.Metadata["section"], stats.Sections[0])
		}
		if h.TenantID != labTenant {
			t.Fatalf("hit %s tenant=%q, want %q", h.ChunkID, h.TenantID, labTenant)
		}
	}
	t.Logf("recursive #22: depth=%d queries=%d rootDocs=%v sections=%v hits=%d",
		stats.Depth, stats.Queries, stats.RootDocs, stats.Sections, len(hits))

	rec1, err := w2bNewRecursiveRetriever(base, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	hits1, err := rec1.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	stats1 := rec1.Stats()
	if stats1.Depth != 1 || stats1.Queries != 2 {
		t.Fatalf("maxDepth=1 stats = depth %d queries %d, want 1/2", stats1.Depth, stats1.Queries)
	}
	if len(hits1) == 0 {
		t.Fatal("maxDepth=1 returned no hits")
	}
	for _, h := range hits1 {
		if h.DocumentID != "lifetime-elision.md" {
			t.Fatalf("maxDepth=1 unrelated doc %q", h.DocumentID)
		}
	}

	for name, tc := range map[string]struct {
		retriever knowledge.Retriever
		depth     int
		branch    int
	}{
		"nil retriever": {nil, 2, 1},
		"zero depth":    {base, 0, 1},
		"zero branch":   {base, 2, 0},
	} {
		if _, err := w2bNewRecursiveRetriever(tc.retriever, tc.depth, tc.branch); !errors.Is(err, knowledge.ErrInvalidConfig) {
			t.Fatalf("%s config error = %v, want ErrInvalidConfig", name, err)
		}
	}

	foreign := q
	foreign.Principal = gobellim.Principal{UserID: "mallory", Tenant: "other"}
	foreignHits, err := rec.Retrieve(ctx, foreign)
	if err != nil {
		t.Fatalf("foreign tenant retrieve error: %v", err)
	}
	if len(foreignHits) != 0 {
		t.Fatalf("foreign tenant leaked %d hits", len(foreignHits))
	}
}

// #29 Contextual Compression + Filter (also covers #2 Context Compression via
// the same knowledge.Compress recipe): the Compressor selects only sentences
// containing query terms, drops hits with no matching sentence, and secret
// hits are removed before the Compressor ever sees them.
func TestW2BContextCompressionAndFilter(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	ret, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	q := lab.query("lifetime elision", "rust", 10)
	realHits, err := ret.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(realHits) < 3 {
		t.Fatalf("real hits = %d, want >= 3", len(realHits))
	}
	irrelevantChunk, ok := w2bFindChunk(lab.Chunks(), "types/boolean.md", "> Logical or")
	if !ok {
		t.Fatal("irrelevant corpus chunk not found")
	}
	irrelevant := w2bChunkHit(irrelevantChunk, labTenant, knowledge.Public, 0.01)
	secret := knowledge.Hit{
		ChunkID: "w2b-secret-hit", DocumentID: "secret.md", Version: "v1", TenantID: labTenant,
		Text:        "SECRET lifetime elision token must never reach the compressor",
		Source:      gobellim.SourceRef{Kind: "secret", ID: "secret.md"},
		Sensitivity: knowledge.Secret, Score: 0.99,
		Metadata: map[string]string{"path": "secret.md"}, ParentID: "p-secret",
	}
	underlying := &w2bAppendRetriever{inner: ret, extra: []knowledge.Hit{irrelevant, secret}}
	var calls int
	var received []knowledge.Hit
	compressor := w2bCompressorFunc(func(c context.Context, query string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
		calls++
		received = append([]knowledge.Hit(nil), hits...)
		for _, h := range hits {
			if h.ChunkID == secret.ChunkID || h.Sensitivity == knowledge.Secret {
				t.Fatalf("secret hit reached compressor: %+v", h)
			}
		}
		return w2bCompressRelevantSentences(c, query, hits)
	})
	comp, err := knowledge.Compress(knowledge.CompressConfig{
		Retriever: underlying, Compressor: compressor, MaxHits: 50, MaxContextBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := comp.Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("compressor calls = %d, want 1", calls)
	}
	if len(received) != len(realHits)+1 {
		t.Fatalf("compressor received %d hits, want %d (real+irrelevant, secret dropped)", len(received), len(realHits)+1)
	}
	origByID := make(map[string]knowledge.Hit, len(received))
	var inputBytes int
	for _, h := range received {
		if h.ChunkID == secret.ChunkID || h.Sensitivity == knowledge.Secret {
			t.Fatalf("secret hit in compressor input: %s", h.ChunkID)
		}
		origByID[h.ChunkID] = h
		inputBytes += len(h.Text)
	}
	if _, ok := origByID[irrelevant.ChunkID]; !ok {
		t.Fatal("irrelevant corpus hit missing from compressor input")
	}

	var outputBytes, keptOriginalBytes int
	var shortened int
	for _, h := range got {
		if h.ChunkID == secret.ChunkID {
			t.Fatal("secret hit leaked into compressed result")
		}
		if h.ChunkID == irrelevant.ChunkID {
			t.Fatal("irrelevant hit was not filtered out")
		}
		orig, ok := origByID[h.ChunkID]
		if !ok {
			t.Fatalf("compressor returned unknown hit %s", h.ChunkID)
		}
		if !w2bHitsEqualFieldsExceptText(h, orig) {
			t.Fatalf("original fields changed for %s:\n got=%+v\nwant fields of %+v", h.ChunkID, h, orig)
		}
		if len(h.Text) > len(orig.Text) {
			t.Fatalf("hit %s text grew: %d -> %d", h.ChunkID, len(orig.Text), len(h.Text))
		}
		if len(h.Text) < len(orig.Text) {
			shortened++
		}
		outputBytes += len(h.Text)
		keptOriginalBytes += len(orig.Text)
	}
	if len(got) >= len(received) {
		t.Fatalf("filtering did not remove hits: visible=%d output=%d", len(received), len(got))
	}
	if outputBytes >= inputBytes {
		t.Fatalf("compression did not reduce total bytes: input=%d output=%d", inputBytes, outputBytes)
	}
	if outputBytes >= keptOriginalBytes {
		t.Fatalf("compression did not reduce kept-hit bytes: keptOriginal=%d output=%d", keptOriginalBytes, outputBytes)
	}
	if shortened == 0 {
		t.Fatal("no hit was shortened by sentence compression")
	}

	// #2 Context Compression: byte and sentence reduction numbers.
	t.Run("context_compression_2", func(t *testing.T) {
		t.Logf("context compression #2: input=%d bytes over %d visible hits -> output=%d bytes over %d hits (%.1f%% reduction), shortened hits=%d",
			inputBytes, len(received), outputBytes, len(got), 100*(1-float64(outputBytes)/float64(inputBytes)), shortened)
		if outputBytes >= inputBytes {
			t.Fatalf("compressed bytes %d >= input %d", outputBytes, inputBytes)
		}
	})
	// #29 Contextual Compression + Filter: hit removal numbers including the
	// secret pre-filter and the compressor's omission of the irrelevant hit.
	t.Run("contextual_compression_filter_29", func(t *testing.T) {
		t.Logf("contextual filter #29: raw hits=%d (real=%d + irrelevant=1 + secret=1) -> visible to compressor=%d -> output=%d; secret dropped pre-compressor, irrelevant omitted by compressor",
			len(realHits)+2, len(realHits), len(received), len(got))
		if len(got) >= len(received) {
			t.Fatalf("filtered output %d >= input %d", len(got), len(received))
		}
		if w2bContainsID(got, secret.ChunkID) || w2bContainsID(got, irrelevant.ChunkID) {
			t.Fatalf("secret or irrelevant hit present in output: %v", w2bHitIDs(got))
		}
		if w2bContainsID(received, secret.ChunkID) {
			t.Fatal("secret hit reached compressor input")
		}
		for _, orig := range realHits {
			if orig.Sensitivity == knowledge.Unclassified || orig.Sensitivity > knowledge.Secret {
				t.Fatalf("unexpected sensitivity %v on %s", orig.Sensitivity, orig.ChunkID)
			}
		}
	})

	// Budgets: visible hits > MaxHits is rejected before compression.
	amHits, err := knowledge.Compress(knowledge.CompressConfig{
		Retriever: underlying, Compressor: compressor, MaxHits: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := amHits.Retrieve(ctx, q); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("max hits error = %v, want ErrBudget", err)
	}
	amBytes, err := knowledge.Compress(knowledge.CompressConfig{
		Retriever: underlying, Compressor: compressor, MaxContextBytes: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := amBytes.Retrieve(ctx, q); !errors.Is(err, knowledge.ErrBudget) {
		t.Fatalf("max context bytes error = %v, want ErrBudget", err)
	}
}
