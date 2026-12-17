package lab

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
	"github.com/KirillYuzh/Gobellim/testkit"
)

func w2eClean(t *testing.T, lab *Lab, collections ...string) {
	t.Helper()
	ctx := context.Background()
	for _, col := range collections {
		if _, err := lab.Store().pool.Exec(ctx, `DELETE FROM rag_chunks WHERE collection=$1`, col); err != nil {
			t.Fatalf("clean chunks %s: %v", col, err)
		}
		if _, err := lab.Store().pool.Exec(ctx, `DELETE FROM rag_parents WHERE collection=$1`, col); err != nil {
			t.Fatalf("clean parents %s: %v", col, err)
		}
		if _, err := lab.Store().pool.Exec(ctx, `DELETE FROM rag_index_state WHERE collection=$1`, col); err != nil {
			t.Fatalf("clean index state %s: %v", col, err)
		}
	}
}

func w2eVector(dim int) []float32 {
	vec := make([]float32, dim)
	if dim > 0 {
		vec[dim-1] = 1
	}
	return vec
}

func w2eInsertChunk(t *testing.T, lab *Lab, collection, tenant, chunkID, docID, text, sensitivity, parentID string, meta map[string]string, vec []float32) {
	t.Helper()
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if vec == nil {
		vec = w2eVector(e5Dimensions)
	}
	const q = `INSERT INTO rag_chunks
		(tenant_id, collection, chunk_id, document_id, version, text, source_kind, source_id, sensitivity, embedding, metadata, parent_id)
		VALUES ($1,$2,$3,$4,'w2e-v1',$5,'w2e',$6,$7,$8::vector,$9::jsonb,$10)`
	if _, err := lab.Store().pool.Exec(context.Background(), q,
		tenant, collection, chunkID, docID, text, docID, sensitivity, vectorLiteral(vec), string(rawMeta), parentID); err != nil {
		t.Fatalf("insert chunk %s: %v", chunkID, err)
	}
}

func w2eInsertParent(t *testing.T, lab *Lab, collection, tenant, parentID, docID, text, sensitivity string) {
	t.Helper()
	const q = `INSERT INTO rag_parents
		(tenant_id, collection, parent_id, document_id, version, text, source_kind, source_id, sensitivity)
		VALUES ($1,$2,$3,$4,'w2e-v1',$5,'w2e',$6,$7)`
	if _, err := lab.Store().pool.Exec(context.Background(), q,
		tenant, collection, parentID, docID, text, docID, sensitivity); err != nil {
		t.Fatalf("insert parent %s: %v", parentID, err)
	}
}

func w2eQueryVector(t *testing.T, lab *Lab, text string) []float32 {
	t.Helper()
	vec, err := lab.Embedder().EmbedQuery(context.Background(), text)
	if err != nil {
		t.Fatalf("embed query: %v", err)
	}
	if len(vec) != e5Dimensions {
		t.Fatalf("query vector dim = %d, want %d", len(vec), e5Dimensions)
	}
	return vec
}

func w2eForeignPrincipal(tenant string) gobellim.Principal {
	return gobellim.Principal{UserID: "mallory", Tenant: tenant, Roles: []string{"reader"}}
}

func w2eNoText(t *testing.T, hits []knowledge.Hit, marker string) {
	t.Helper()
	for _, h := range hits {
		if strings.Contains(h.Text, marker) {
			t.Fatalf("hit %q leaked marker text: %+v", h.ChunkID, h)
		}
	}
}

func TestW2ETenantIsolationLabRetrievers(t *testing.T) {
	lab := mustLab(t)
	const col = "w2e_sec"
	w2eClean(t, lab, col)
	t.Cleanup(func() { w2eClean(t, lab, col) })

	vec := w2eQueryVector(t, lab, "lifetime elision")
	w2eInsertChunk(t, lab, col, labTenant, "w2e-demo-1", "demo.md",
		"lifetime elision demo public text", "public", "",
		map[string]string{"path": "demo.md", "tag": "a"}, vec)
	w2eInsertChunk(t, lab, col, "other-tenant", "w2e-other-1", "other.md",
		"FOREIGN OTHER TENANT TEXT lifetime elision", "public", "",
		map[string]string{"path": "other.md", "tag": "a"}, vec)
	w2eInsertChunk(t, lab, col, "", "w2e-empty-1", "empty.md",
		"EMPTY TENANT TEXT lifetime elision", "public", "",
		map[string]string{"path": "empty.md", "tag": "a"}, vec)
	w2eInsertParent(t, lab, col, labTenant, "w2e-p-demo", "demo.md", "demo parent lifetime", "public")
	w2eInsertParent(t, lab, col, "other-tenant", "w2e-p-other", "other.md", "FOREIGN PARENT TEXT lifetime", "public")

	dense, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	denseQ := func(tenant string) knowledge.Query {
		return knowledge.Query{
			Text: "lifetime elision", Collection: col, TopK: 10,
			Principal: gobellim.Principal{UserID: "alice", Tenant: tenant, Roles: []string{"reader"}},
		}
	}

	demoHits, err := dense.Retrieve(context.Background(), denseQ(labTenant))
	if err != nil {
		t.Fatalf("dense demo: %v", err)
	}
	if len(demoHits) != 1 || demoHits[0].ChunkID != "w2e-demo-1" {
		t.Fatalf("dense demo hits = %v", demoHits)
	}
	w2eNoText(t, demoHits, "FOREIGN OTHER TENANT")
	w2eNoText(t, demoHits, "EMPTY TENANT")

	intruderHits, err := dense.Retrieve(context.Background(), denseQ("intruder"))
	if err != nil {
		t.Fatalf("dense intruder: %v", err)
	}
	if len(intruderHits) != 0 {
		t.Fatalf("dense intruder hits = %d, want 0", len(intruderHits))
	}

	otherHits, err := dense.Retrieve(context.Background(), denseQ("other-tenant"))
	if err != nil {
		t.Fatalf("dense other: %v", err)
	}
	if len(otherHits) != 1 || otherHits[0].ChunkID != "w2e-other-1" {
		t.Fatalf("dense other-tenant hits = %v", otherHits)
	}
	w2eNoText(t, otherHits, "demo public")

	// Metadata filter cannot escape tenant.
	filtered := denseQ(labTenant)
	filtered.Filter = map[string]string{"tag": "a"}
	hits, err := dense.Retrieve(context.Background(), filtered)
	if err != nil {
		t.Fatalf("dense filtered: %v", err)
	}
	if len(hits) != 1 || hits[0].ChunkID != "w2e-demo-1" {
		t.Fatalf("dense filtered hits = %v", hits)
	}
	filtered.Filter = map[string]string{"path": "other.md"}
	hits, err = dense.Retrieve(context.Background(), filtered)
	if err != nil {
		t.Fatalf("dense foreign filter: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("dense foreign filter leaked %d hits", len(hits))
	}
	filtered.Filter = map[string]string{`path'; DROP TABLE rag_chunks; --`: "x"}
	hits, err = dense.Retrieve(context.Background(), filtered)
	if err != nil {
		t.Fatalf("dense injection filter: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("dense injection filter returned %d hits", len(hits))
	}
	if n, err := lab.Store().ChunkCount(context.Background(), col); err != nil || n != 3 {
		t.Fatalf("ChunkCount after injection filter = %d, err=%v, want 3 (table intact)", n, err)
	}

	// BM25 index is tenant-scoped and rejects foreign principals.
	idx, err := lab.BM25(col)
	if err != nil {
		t.Fatalf("BM25: %v", err)
	}
	bmHits, err := idx.Retrieve(context.Background(), denseQ(labTenant))
	if err != nil {
		t.Fatalf("BM25 demo: %v", err)
	}
	if len(bmHits) != 1 || bmHits[0].ChunkID != "w2e-demo-1" {
		t.Fatalf("BM25 demo hits = %v", bmHits)
	}
	w2eNoText(t, bmHits, "FOREIGN OTHER TENANT")
	for _, tenant := range []string{"intruder", "other-tenant"} {
		if _, err := idx.Retrieve(context.Background(), denseQ(tenant)); !errors.Is(err, knowledge.ErrTenantMismatch) {
			t.Fatalf("BM25 tenant %q err = %v, want ErrTenantMismatch", tenant, err)
		}
	}
	bmFiltered := denseQ(labTenant)
	bmFiltered.Filter = map[string]string{"path": "other.md"}
	if bmHits, err := idx.Retrieve(context.Background(), bmFiltered); err != nil || len(bmHits) != 0 {
		t.Fatalf("BM25 foreign metadata filter hits=%v err=%v", bmHits, err)
	}

	// Parent fetcher cannot cross tenant or collection.
	fetcher, err := NewPGParentFetcher(lab.Store())
	if err != nil {
		t.Fatal(err)
	}
	fq := denseQ(labTenant)
	parents, err := fetcher.FetchParents(context.Background(), fq, []string{"w2e-p-demo", "w2e-p-other"})
	if err != nil {
		t.Fatalf("parent fetch: %v", err)
	}
	if len(parents) != 1 || parents[0].ChunkID != "w2e-p-demo" {
		t.Fatalf("parent fetch hits = %v", parents)
	}
	w2eNoText(t, parents, "FOREIGN PARENT")
	if hits, err := fetcher.FetchParents(context.Background(), fq, []string{"w2e-p-other"}); err != nil || len(hits) != 0 {
		t.Fatalf("foreign parent fetch hits=%v err=%v", hits, err)
	}
	foreignQ := denseQ("other-tenant")
	if hits, err := fetcher.FetchParents(context.Background(), foreignQ, []string{"w2e-p-demo"}); err != nil || len(hits) != 0 {
		t.Fatalf("foreign tenant parent fetch hits=%v err=%v", hits, err)
	}
	rustParentID := ""
	if ps := lab.Parents(); len(ps) > 0 {
		rustParentID = ps[0].ID
	}
	if rustParentID != "" {
		if hits, err := fetcher.FetchParents(context.Background(), fq, []string{rustParentID}); err != nil || len(hits) != 0 {
			t.Fatalf("cross-collection parent fetch hits=%v err=%v", hits, err)
		}
	}

	// LoadCollectionChunks is tenant scoped.
	demoChunks, err := lab.Store().LoadCollectionChunks(context.Background(), labTenant, col)
	if err != nil {
		t.Fatalf("load demo chunks: %v", err)
	}
	if len(demoChunks) != 1 || demoChunks[0].ID != "w2e-demo-1" {
		t.Fatalf("load demo chunks = %v", demoChunks)
	}
	otherChunks, err := lab.Store().LoadCollectionChunks(context.Background(), "other-tenant", col)
	if err != nil {
		t.Fatalf("load other chunks: %v", err)
	}
	if len(otherChunks) != 1 || otherChunks[0].ID != "w2e-other-1" {
		t.Fatalf("load other chunks = %v", otherChunks)
	}
}

func TestW2EMetadataFilterParameterizedAndWeirdValues(t *testing.T) {
	lab := mustLab(t)
	const col = "w2e_sec"
	w2eClean(t, lab, col)
	t.Cleanup(func() { w2eClean(t, lab, col) })

	vec := w2eQueryVector(t, lab, "lifetime elision")
	weird := `quote'backslash\ "brace"},{"x":"y"`
	w2eInsertChunk(t, lab, col, labTenant, "w2e-meta-1", "alpha.md",
		"lifetime elision metadata alpha", "public", "",
		map[string]string{"path": "alpha.md", "weird": weird}, vec)
	w2eInsertChunk(t, lab, col, labTenant, "w2e-meta-2", "beta.md",
		"lifetime elision metadata beta", "public", "",
		map[string]string{"path": "beta.md", "unicode": "日本語🔐"}, vec)

	dense, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	base := knowledge.Query{
		Text: "lifetime elision", Collection: col, TopK: 10,
		Principal: labPrincipal(),
	}
	queryFilter := func(filter map[string]string) ([]knowledge.Hit, error) {
		q := base
		q.Filter = filter
		return dense.Retrieve(context.Background(), q)
	}

	if hits, err := queryFilter(map[string]string{"path": "alpha.md"}); err != nil || len(hits) != 1 || hits[0].ChunkID != "w2e-meta-1" {
		t.Fatalf("path filter hits=%v err=%v", hits, err)
	}
	if hits, err := queryFilter(map[string]string{"weird": weird}); err != nil || len(hits) != 1 || hits[0].ChunkID != "w2e-meta-1" {
		t.Fatalf("weird value filter hits=%v err=%v", hits, err)
	}
	if hits, err := queryFilter(map[string]string{"unicode": "日本語🔐"}); err != nil || len(hits) != 1 || hits[0].ChunkID != "w2e-meta-2" {
		t.Fatalf("unicode filter hits=%v err=%v", hits, err)
	}
	// SQL-injection-like keys and values are parameterized and match nothing.
	for _, filter := range []map[string]string{
		{`x"'; DROP TABLE rag_chunks; --`: "y"},
		{"path": `"' OR '1'='1`},
		{"path": `alpha.md'; DROP TABLE rag_chunks; --`},
		{"path": `alpha.md\`},
	} {
		hits, err := queryFilter(filter)
		if err != nil {
			t.Fatalf("injection filter %v err = %v", filter, err)
		}
		if len(hits) != 0 {
			t.Fatalf("injection filter %v returned %d hits", filter, len(hits))
		}
	}
	// A long value is parameterized and matches nothing without breaking the query.
	longVal := strings.Repeat("a", 100000)
	if hits, err := queryFilter(map[string]string{"path": longVal}); err != nil || len(hits) != 0 {
		t.Fatalf("long filter hits=%d err=%v", len(hits), err)
	}
	// NUL in a JSON string is invalid for jsonb; it must fail closed or match
	// nothing, never return rows or panic.
	if hits, err := queryFilter(map[string]string{"path": "alpha\x00.md"}); err == nil && len(hits) != 0 {
		t.Fatalf("NUL filter returned %d hits without error", len(hits))
	}
	// SQL-injection-like collection and query text stay parameterized.
	inj := base
	inj.Collection = col + "'; DROP TABLE rag_chunks; --"
	if hits, err := dense.Retrieve(context.Background(), inj); err != nil || len(hits) != 0 {
		t.Fatalf("injection collection hits=%d err=%v", len(hits), err)
	}
	inj = base
	inj.Text = "lifetime elision'; DROP TABLE rag_chunks; --"
	if _, err := dense.Retrieve(context.Background(), inj); err != nil {
		t.Fatalf("injection query text err = %v", err)
	}
	if n, err := lab.Store().ChunkCount(context.Background(), col); err != nil || n != 2 {
		t.Fatalf("ChunkCount after injection = %d err=%v, want 2 (table intact)", n, err)
	}
}

func TestW2ESecretPipelineFiltersContextAndAuditClean(t *testing.T) {
	lab := mustLab(t)
	const col = "w2e_sec_secret"
	const secretText = "W2E-TOP-SECRET-TOKEN"
	const queryText = "lifetime elision"
	w2eClean(t, lab, col)
	t.Cleanup(func() { w2eClean(t, lab, col) })

	vec := w2eQueryVector(t, lab, queryText)
	w2eInsertChunk(t, lab, col, labTenant, "w2e-pub", "pub.md",
		"public lifetime elision text", "public", "",
		map[string]string{"path": "pub.md"}, vec)
	w2eInsertChunk(t, lab, col, labTenant, "w2e-secret", "secret.md",
		secretText+" lifetime elision", "secret", "",
		map[string]string{"path": "secret.md"}, vec)

	dense, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	q := knowledge.Query{Text: queryText, Collection: col, TopK: 10, Principal: labPrincipal()}
	hits, err := dense.Retrieve(context.Background(), q)
	if err != nil {
		t.Fatalf("dense retrieve: %v", err)
	}
	foundSecret := false
	for _, h := range hits {
		if h.ChunkID == "w2e-secret" {
			foundSecret = true
			if h.Sensitivity != knowledge.Secret {
				t.Fatalf("dense secret row sensitivity = %v, want Secret", h.Sensitivity)
			}
		}
	}
	if !foundSecret {
		t.Fatalf("test setup did not retrieve secret row")
	}

	rec := &testkit.Recorder{}
	p, err := knowledge.NewPipeline(dense, rec)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Retrieve(context.Background(), q)
	if err != nil {
		t.Fatalf("pipeline retrieve: %v", err)
	}
	if len(res.Context.Blocks) != 1 || res.Context.Blocks[0].Text != "public lifetime elision text" {
		t.Fatalf("context blocks = %+v, want only public", res.Context.Blocks)
	}
	for _, block := range res.Context.Blocks {
		if strings.Contains(block.Text, secretText) {
			t.Fatalf("secret text reached model context: %+v", block)
		}
	}
	for _, c := range res.Citations {
		if c.ChunkID == "w2e-secret" {
			t.Fatalf("secret citation leaked: %+v", c)
		}
	}
	events := rec.Events()
	if len(events) != 1 || events[0].Kind != gobellim.EventKind("knowledge.retrieved") {
		t.Fatalf("audit events = %+v, want one knowledge.retrieved", events)
	}
	data, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), secretText) || strings.Contains(string(data), queryText) {
		t.Fatalf("audit event leaked raw retrieval text")
	}

	// Unknown sensitivity is a configuration/read error, never a Public fallback.
	const badCol = "w2e_sec_bad"
	w2eClean(t, lab, badCol)
	t.Cleanup(func() { w2eClean(t, lab, badCol) })
	w2eInsertChunk(t, lab, badCol, labTenant, "w2e-bad", "bad.md",
		"W2E-UNKNOWN-SENSITIVITY-TEXT", "bogus", "",
		map[string]string{"path": "bad.md"}, vec)
	badQ := q
	badQ.Collection = badCol
	if _, err := dense.Retrieve(context.Background(), badQ); err == nil {
		t.Fatalf("unknown sensitivity row was accepted silently")
	} else if strings.Contains(err.Error(), "W2E-UNKNOWN-SENSITIVITY-TEXT") {
		t.Fatalf("sensitivity error leaked row text: %v", err)
	}
}

// TestW2EBM25SecretRowFilteredByPipeline is an expected-correct reproducer:
// BM25 must not turn a Secret row into Public (LoadCollectionChunks drops the
// sensitivity column and BuildBM25 hardcodes Public).
func TestW2EBM25SecretRowFilteredByPipeline(t *testing.T) {
	lab := mustLab(t)
	const col = "w2e_sec_bm25"
	const secretText = "W2E-TOP-SECRET-TOKEN"
	const queryText = "lifetime elision"
	w2eClean(t, lab, col)
	t.Cleanup(func() { w2eClean(t, lab, col) })

	vec := w2eQueryVector(t, lab, queryText)
	w2eInsertChunk(t, lab, col, labTenant, "w2e-bm25-public", "pub.md",
		"public lifetime elision text", "public", "",
		map[string]string{"path": "pub.md"}, vec)
	w2eInsertChunk(t, lab, col, labTenant, "w2e-bm25-secret", "secret.md",
		secretText+" lifetime elision", "secret", "",
		map[string]string{"path": "secret.md"}, vec)

	idx, err := lab.BM25(col)
	if err != nil {
		t.Fatalf("BM25: %v", err)
	}
	rec := &testkit.Recorder{}
	p, err := knowledge.NewPipeline(idx, rec)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Retrieve(context.Background(), knowledge.Query{
		Text: queryText, Collection: col, TopK: 10, Principal: labPrincipal(),
	})
	if err != nil {
		t.Fatalf("pipeline retrieve: %v", err)
	}
	for _, block := range res.Context.Blocks {
		if strings.Contains(block.Text, secretText) {
			t.Fatalf("BM25 secret row reached model context with sensitivity %v: %+v", block.Sensitivity, block)
		}
	}
	for _, c := range res.Citations {
		if c.ChunkID == "w2e-bm25-secret" {
			t.Fatalf("BM25 secret citation leaked: %+v", c)
		}
	}
}

func TestW2EBM25RobustnessAndTenantBinding(t *testing.T) {
	lab := mustLab(t)
	ctx := context.Background()
	chunks := lab.Chunks()
	idx := BuildBM25(labTenant, chunks)
	if len(chunks) == 0 {
		t.Fatal("lab corpus has no chunks")
	}
	q := knowledge.Query{
		Text: "lifetime elision", Collection: "rust", TopK: 5, Principal: labPrincipal(),
	}
	if _, err := idx.Retrieve(nil, q); !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("nil ctx err = %v, want ErrInvalidQuery", err)
	}
	foreign := q
	foreign.Principal = w2eForeignPrincipal("other")
	if _, err := idx.Retrieve(ctx, foreign); !errors.Is(err, knowledge.ErrTenantMismatch) {
		t.Fatalf("foreign tenant err = %v, want ErrTenantMismatch", err)
	}
	emptyTenant := q
	emptyTenant.Principal = w2eForeignPrincipal("")
	if _, err := idx.Retrieve(ctx, emptyTenant); !errors.Is(err, knowledge.ErrTenantMismatch) {
		t.Fatalf("empty tenant err = %v, want ErrTenantMismatch", err)
	}
	// Huge query, long filter, and unicode do not panic.
	huge := q
	huge.Text = strings.Repeat("lifetime ", 5000)
	if _, err := idx.Retrieve(ctx, huge); err != nil {
		t.Fatalf("huge query err = %v", err)
	}
	longFilter := q
	longFilter.Filter = map[string]string{"path": strings.Repeat("x", 100000)}
	if hits, err := idx.Retrieve(ctx, longFilter); err != nil || len(hits) != 0 {
		t.Fatalf("long filter hits=%d err=%v, want 0", len(hits), err)
	}
	unicode := q
	unicode.Text = "日本語 🔐 lifetime"
	if _, err := idx.Retrieve(ctx, unicode); err != nil {
		t.Fatalf("unicode query err = %v", err)
	}
	// Filter values are exact-match only.
	subset := BuildBM25(labTenant, []Chunk{{
		ID: "c1", DocumentID: "d1", Text: "alpha beta gamma",
		Sensitivity: knowledge.Public,
		Metadata:    map[string]string{"path": "x.md", "tag": "a"},
	}})
	fq := knowledge.Query{Text: "alpha", Collection: "rust", TopK: 5, Principal: labPrincipal()}
	fq.Filter = map[string]string{"path": "x.md"}
	if hits, err := subset.Retrieve(ctx, fq); err != nil || len(hits) != 1 {
		t.Fatalf("subset match hits=%v err=%v", hits, err)
	}
	fq.Filter = map[string]string{"path": "x.md", "tag": "b"}
	if hits, err := subset.Retrieve(ctx, fq); err != nil || len(hits) != 0 {
		t.Fatalf("subset mismatch hits=%v err=%v, want 0", hits, err)
	}
	emptyIdx := BuildBM25(labTenant, nil)
	if hits, err := emptyIdx.Retrieve(ctx, knowledge.Query{Text: "alpha", Collection: "empty", TopK: 5, Principal: labPrincipal()}); err != nil || len(hits) != 0 {
		t.Fatalf("empty index hits=%v err=%v", hits, err)
	}
}

func TestW2EParentFetcherErrorsAndCrossCollection(t *testing.T) {
	lab := mustLab(t)
	const col = "w2e_sec_parent"
	w2eClean(t, lab, col)
	t.Cleanup(func() { w2eClean(t, lab, col) })

	w2eInsertParent(t, lab, col, labTenant, "w2e-p-demo", "demo.md", "demo parent text", "public")
	w2eInsertParent(t, lab, col, "other-tenant", "w2e-p-other", "other.md", "FOREIGN PARENT TEXT", "public")
	w2eInsertParent(t, lab, col, labTenant, "w2e-p-bad", "bad.md", "W2E-BOGUS-PARENT-TEXT", "bogus")

	fetcher, err := NewPGParentFetcher(lab.Store())
	if err != nil {
		t.Fatal(err)
	}
	base := knowledge.Query{Text: "q", Collection: col, TopK: 5, Principal: labPrincipal()}
	if _, err := fetcher.FetchParents(nil, base, []string{"w2e-p-demo"}); !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("nil ctx err = %v, want ErrInvalidQuery", err)
	}
	emptyCol := base
	emptyCol.Collection = ""
	if _, err := fetcher.FetchParents(context.Background(), emptyCol, []string{"w2e-p-demo"}); !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("empty collection err = %v, want ErrInvalidQuery", err)
	}
	if hits, err := fetcher.FetchParents(context.Background(), base, nil); err != nil || len(hits) != 0 {
		t.Fatalf("empty ids hits=%v err=%v", hits, err)
	}
	if hits, err := fetcher.FetchParents(context.Background(), base, []string{"w2e-p-other"}); err != nil || len(hits) != 0 {
		t.Fatalf("foreign parent returned hits=%v err=%v", hits, err)
	}
	if _, err := fetcher.FetchParents(context.Background(), base, []string{"w2e-p-bad"}); err == nil {
		t.Fatalf("invalid sensitivity parent accepted")
	} else if strings.Contains(err.Error(), "W2E-BOGUS-PARENT-TEXT") {
		t.Fatalf("parent fetch error leaked text: %v", err)
	}
	hits, err := fetcher.FetchParents(context.Background(), base, []string{"w2e-p-demo"})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != "w2e-p-demo" {
		t.Fatalf("demo parent hits=%v err=%v", hits, err)
	}
	if hits[0].Sensitivity != knowledge.Public || hits[0].Metadata["parent"] != "true" {
		t.Fatalf("demo parent fields = %+v", hits[0])
	}
	if ps := lab.Parents(); len(ps) > 0 {
		if hits, err := fetcher.FetchParents(context.Background(), base, []string{ps[0].ID}); err != nil || len(hits) != 0 {
			t.Fatalf("cross-collection parent returned hits=%v err=%v", hits, err)
		}
	}
	inj := base
	inj.Collection = col + "'; DROP TABLE rag_parents; --"
	if hits, err := fetcher.FetchParents(context.Background(), inj, []string{"w2e-p-demo"}); err != nil || len(hits) != 0 {
		t.Fatalf("injection collection hits=%v err=%v", hits, err)
	}
	var n int
	if err := lab.Store().pool.QueryRow(context.Background(), `SELECT count(*) FROM rag_parents WHERE collection=$1`, col).Scan(&n); err != nil || n != 3 {
		t.Fatalf("rag_parents count = %d err=%v, want 3 (table intact)", n, err)
	}
}

// TestW2EEnsureCollectionPreservesForeignTenant is an expected-correct
// reproducer: EnsureCollection deletes rag_chunks/rag_parents by collection
// only and keys rag_index_state by collection, so it wipes another tenant's
// rows in the same collection.
func TestW2EEnsureCollectionPreservesForeignTenant(t *testing.T) {
	lab := mustLab(t)
	const col = "w2e_sec_scope"
	w2eClean(t, lab, col)
	t.Cleanup(func() { w2eClean(t, lab, col) })

	w2eInsertChunk(t, lab, col, "other-tenant", "w2e-foreign", "foreign.md",
		"FOREIGN-RETAIN-TEXT", "public", "",
		map[string]string{"path": "foreign.md"}, w2eVector(e5Dimensions))
	w2eInsertParent(t, lab, col, "other-tenant", "w2e-foreign-parent", "foreign.md", "FOREIGN-RETAIN-PARENT", "public")

	if err := lab.Store().EnsureCollection(context.Background(), col, nil, nil, lab.Embedder()); err != nil {
		t.Fatalf("EnsureCollection: %v", err)
	}
	var chunks, parents int
	if err := lab.Store().pool.QueryRow(context.Background(),
		`SELECT count(*) FROM rag_chunks WHERE collection=$1 AND tenant_id=$2`, col, "other-tenant").Scan(&chunks); err != nil {
		t.Fatal(err)
	}
	if err := lab.Store().pool.QueryRow(context.Background(),
		`SELECT count(*) FROM rag_parents WHERE collection=$1 AND tenant_id=$2`, col, "other-tenant").Scan(&parents); err != nil {
		t.Fatal(err)
	}
	if chunks != 1 || parents != 1 {
		t.Fatalf("EnsureCollection deleted foreign tenant rows: chunks=%d parents=%d, want 1 and 1", chunks, parents)
	}
}

func TestW2ELoadExamplesEnvDoesNotLeakValue(t *testing.T) {
	oldCwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	t.Cleanup(func() { _ = os.Chdir(oldCwd) })

	const key = "W2E_ENV_PROBE_KEY"
	const secret = "W2E-DO-NOT-LEAK-TOKEN"
	if old, ok := os.LookupEnv(key); ok {
		t.Cleanup(func() { _ = os.Setenv(key, old) })
	} else {
		t.Cleanup(func() { _ = os.Unsetenv(key) })
	}
	_ = os.Unsetenv(key)
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	if err := loadExamplesEnv(); err != nil {
		t.Fatalf("missing .env should not error")
	}
	if err := os.WriteFile(filepath.Join(tmp, ".env"), []byte(key+"="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadExamplesEnv(); err != nil {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("loadExamplesEnv error leaked secret value")
		}
		t.Fatalf("loadExamplesEnv failed")
	}
	if got := os.Getenv(key); got != secret {
		t.Fatalf("env var not loaded (len=%d)", len(got))
	}
	// Existing environment wins and is never overwritten.
	if err := os.Setenv(key, "existing"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, ".env"), []byte(key+"=overwrite\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadExamplesEnv(); err != nil {
		t.Fatalf("loadExamplesEnv override: %v", err)
	}
	if got := os.Getenv(key); got != "existing" {
		t.Fatalf("loadExamplesEnv overwrote existing env var")
	}
	// Invalid env key error must not include the value.
	_ = os.Unsetenv(key)
	badKey := "W2E_BAD\x00KEY"
	if err := os.WriteFile(filepath.Join(tmp, ".env"), []byte(badKey+"="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadExamplesEnv(); err != nil && strings.Contains(err.Error(), secret) {
		t.Fatalf("loadExamplesEnv error leaked secret value")
	}
}

func TestW2ENilContextAndConfigErrors(t *testing.T) {
	if _, err := OpenLabStore(nil); err == nil {
		t.Fatalf("OpenLabStore(nil) succeeded")
	}
	if _, err := NewPGDenseRetriever(nil, nil); err == nil {
		t.Fatalf("NewPGDenseRetriever(nil,nil) succeeded")
	}
	if _, err := NewPGParentFetcher(nil); err == nil {
		t.Fatalf("NewPGParentFetcher(nil) succeeded")
	}
	lab := mustLab(t)
	dense, err := NewPGDenseRetriever(lab.Store(), lab.Embedder())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dense.Retrieve(nil, knowledge.Query{Text: "q", Collection: "rust", Principal: labPrincipal()}); !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("dense nil ctx err = %v, want ErrInvalidQuery", err)
	}
	if _, err := dense.Retrieve(context.Background(), knowledge.Query{Text: "q", Collection: "rust", Principal: gobellim.Principal{UserID: "u"}}); !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("dense empty tenant err = %v, want ErrInvalidQuery", err)
	}
	if err := lab.Store().EnsureCollection(nil, "w2e_nil", nil, nil, lab.Embedder()); err == nil {
		t.Fatalf("EnsureCollection(nil ctx) succeeded")
	}
	if err := lab.Store().EnsureCollection(context.Background(), "", nil, nil, lab.Embedder()); err == nil {
		t.Fatalf("EnsureCollection(empty collection) succeeded")
	}
	if err := lab.Store().EnsureCollection(context.Background(), "w2e_nil", nil, nil, nil); err == nil {
		t.Fatalf("EnsureCollection(nil embedder) succeeded")
	}
}
