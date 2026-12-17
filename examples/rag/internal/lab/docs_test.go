package lab

import (
	"context"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

func TestRustReferenceChunker(t *testing.T) {
	docs, err := loadRustReference(docsDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) < 100 {
		t.Fatalf("docs = %d, want >= 100", len(docs))
	}
	chunks, parents := buildBaseChunks(docs)
	if len(chunks) < 100 {
		t.Fatalf("chunks = %d, want >= 100", len(chunks))
	}
	parentIDs := make(map[string]bool, len(parents))
	for _, p := range parents {
		parentIDs[p.ID] = true
	}
	ids := make(map[string]bool, len(chunks))
	metadataFilterHits := 0
	for _, c := range chunks {
		if c.ID == "" || c.Text == "" || c.DocumentID == "" || c.ParentID == "" {
			t.Fatalf("incomplete chunk: %+v", c)
		}
		if ids[c.ID] {
			t.Fatalf("duplicate chunk id %s", c.ID)
		}
		ids[c.ID] = true
		if !parentIDs[c.ParentID] {
			t.Fatalf("chunk %s references missing parent %s", c.ID, c.ParentID)
		}
		if len(c.Text) > 2400 {
			t.Fatalf("chunk %s is too large: %d", c.ID, len(c.Text))
		}
		if c.Metadata["path"] == c.Path {
			metadataFilterHits++
		}
	}
	if metadataFilterHits != len(chunks) {
		t.Fatalf("metadata path mismatches: %d/%d", metadataFilterHits, len(chunks))
	}
	t.Logf("docs=%d chunks=%d parents=%d", len(docs), len(chunks), len(parents))
}

func TestBM25OnCorpus(t *testing.T) {
	docs, err := loadRustReference(docsDir())
	if err != nil {
		t.Fatal(err)
	}
	chunks, _ := buildBaseChunks(docs)
	idx := BuildBM25(labTenant, chunks)
	if idx.vocabSize() < 1000 {
		t.Fatalf("vocab = %d, want >= 1000 (%s)", idx.vocabSize(), idx.summary())
	}
	hits, err := idx.Retrieve(context.Background(), labQuery("lifetime elision", "rust", 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("no hits")
	}
	if !hitsContainPath(hits, "lifetime-elision.md") && !hitsContainPath(hits, "lifetimes.md") {
		t.Fatalf("unexpected top paths: %s", topPaths(hits, 5))
	}
	foreign := labQuery("lifetime elision", "rust", 5)
	foreign.Principal = gobellim.Principal{UserID: "mallory", Tenant: "other"}
	if _, err := idx.Retrieve(context.Background(), foreign); err == nil {
		t.Fatal("expected tenant mismatch error")
	}
}

func labQuery(text, collection string, topK int) knowledge.Query {
	return knowledge.Query{
		Text:       text,
		Collection: collection,
		TopK:       topK,
		Principal:  labPrincipal(),
	}
}
