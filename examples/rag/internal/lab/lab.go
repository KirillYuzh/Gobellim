package lab

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

// Lab is the local Rust Reference knowledge base: PostgreSQL/pgvector,
// e5 multilingual CGo embedder, lexical BM25 and the corpus metadata.
type Lab struct {
	store   *LabStore
	emb     *E5Embedder
	docs    []Document
	docByID map[string]Document
	chunks  []Chunk
	parents []ParentChunk

	mu    sync.Mutex
	index map[string]*BM25Index
}

func moduleRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "."
		}
		dir = parent
	}
}

func docsDir() string {
	if dir := os.Getenv("RAG_DOCS_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(moduleRoot(), "data", "rust-reference", "src")
}

func modelDir() string {
	if dir := os.Getenv("RAG_E5_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(moduleRoot(), "models", "e5")
}

// Exported aliases used by the recipes package.
const (
	Tenant      = labTenant
	PrincipalID = labPrincipalID
)

func DefaultPrincipal() gobellim.Principal { return labPrincipal() }

func BuildLab(ctx context.Context) (*Lab, error) {
	if ctx == nil {
		return nil, errors.New("rag: context is required")
	}
	store, err := OpenLabStore(ctx)
	if err != nil {
		return nil, err
	}
	emb, err := NewE5Embedder(modelDir())
	if err != nil {
		store.Close()
		return nil, err
	}
	docs, err := loadRustReference(docsDir())
	if err != nil {
		_ = emb.Close()
		store.Close()
		return nil, err
	}
	chunks, parents := buildBaseChunks(docs)
	lab := &Lab{
		store:   store,
		emb:     emb,
		docs:    docs,
		docByID: make(map[string]Document, len(docs)),
		chunks:  chunks,
		parents: parents,
		index:   make(map[string]*BM25Index),
	}
	for _, doc := range docs {
		lab.docByID[doc.Path] = doc
	}
	if err := store.EnsureCollection(ctx, "rust", chunks, parents, emb); err != nil {
		lab.Close()
		return nil, err
	}
	if err := store.EnsureCollection(ctx, "rust_context", contextualChunks(chunks), parents, emb); err != nil {
		lab.Close()
		return nil, err
	}
	return lab, nil
}

func TokenizeWords(text string) []string { return tokenizeWords(text) }

func SplitSentences(text string) []string { return splitSentences(text) }

func (l *Lab) Close() {
	if l == nil {
		return
	}
	if l.emb != nil {
		_ = l.emb.Close()
	}
	if l.store != nil {
		l.store.Close()
	}
}

func (l *Lab) Dense(collection string) knowledge.Retriever {
	return &collectionDense{lab: l, collection: collection}
}

type collectionDense struct {
	lab        *Lab
	collection string
}

func (d *collectionDense) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	if d.collection != "" {
		q.Collection = d.collection
	}
	ret, err := NewPGDenseRetriever(d.lab.store, d.lab.emb)
	if err != nil {
		return nil, err
	}
	return ret.Retrieve(ctx, q)
}

func (l *Lab) DenseRetriever() knowledge.Retriever {
	ret, _ := NewPGDenseRetriever(l.store, l.emb)
	return ret
}

func (l *Lab) ParentFetcher() knowledge.ParentFetcher {
	f, _ := NewPGParentFetcher(l.store)
	return f
}

func (l *Lab) Embedder() *E5Embedder { return l.emb }
func (l *Lab) Store() *LabStore      { return l.store }
func (l *Lab) Docs() []Document      { return l.docs }
func (l *Lab) Chunks() []Chunk       { return l.chunks }
func (l *Lab) Parents() []ParentChunk {
	return l.parents
}

func (l *Lab) Doc(path string) (Document, bool) {
	doc, ok := l.docByID[path]
	return doc, ok
}

// EnsureCollection indexes the collection once per unique fingerprint.
func (l *Lab) EnsureCollection(ctx context.Context, name string, chunks []Chunk, parents []ParentChunk) error {
	return l.store.EnsureCollection(ctx, name, chunks, parents, l.emb)
}

// BM25 returns a cached BM25 index over a stored collection.
func (l *Lab) BM25(collection string) (*BM25Index, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if idx, ok := l.index[collection]; ok {
		return idx, nil
	}
	ctx := context.Background()
	chunks, err := l.store.LoadCollectionChunks(ctx, labTenant, collection)
	if err != nil {
		return nil, err
	}
	idx := BuildBM25(labTenant, chunks)
	l.index[collection] = idx
	return idx, nil
}

func (l *Lab) query(text, collection string, topK int) knowledge.Query {
	if collection == "" {
		collection = "rust"
	}
	if topK <= 0 {
		topK = 5
	}
	return knowledge.Query{
		Text:       text,
		Collection: collection,
		TopK:       topK,
		Principal:  labPrincipal(),
	}
}

func hitPaths(hits []knowledge.Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		path := h.Metadata["path"]
		if path == "" {
			path = h.Source.ID
		}
		out = append(out, path)
	}
	return out
}

func hitsContainPath(hits []knowledge.Hit, path string) bool {
	for _, h := range hits {
		if h.Metadata["path"] == path || h.Source.ID == path || h.DocumentID == path {
			return true
		}
	}
	return false
}

func topPaths(hits []knowledge.Hit, n int) string {
	paths := hitPaths(hits)
	if n > 0 && len(paths) > n {
		paths = paths[:n]
	}
	return strings.Join(paths, ", ")
}
