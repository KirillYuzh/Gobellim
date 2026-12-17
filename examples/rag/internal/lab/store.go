package lab

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

const (
	labTenant      = "demo"
	labPrincipalID = "alice"
	labModelTag    = "multilingual-e5-small-onnx-384-v1"
)

func labPrincipal() gobellim.Principal {
	return gobellim.Principal{
		UserID: labPrincipalID,
		Tenant: labTenant,
		Roles:  []string{"reader"},
	}
}

// LabStore wraps the local PostgreSQL/pgvector database.
type LabStore struct {
	pool   *pgxpool.Pool
	dsn    string
	socket string
}

func defaultPgSocket() string {
	if s := os.Getenv("RAG_PG_SOCKET"); s != "" {
		return s
	}
	return filepath.Join(moduleRoot(), ".pgsock")
}

func OpenLabStore(ctx context.Context) (*LabStore, error) {
	if ctx == nil {
		return nil, errors.New("rag: context is required")
	}
	var cfg *pgxpool.Config
	var err error
	if dsn := os.Getenv("RAG_PG_DSN"); dsn != "" {
		cfg, err = pgxpool.ParseConfig(dsn)
		if err != nil {
			return nil, fmt.Errorf("rag: parse RAG_PG_DSN: %w", err)
		}
	} else {
		socket := defaultPgSocket()
		cfg, err = pgxpool.ParseConfig("")
		if err != nil {
			return nil, fmt.Errorf("rag: pgx config: %w", err)
		}
		cfg.ConnConfig.Host = socket
		cfg.ConnConfig.Port = 55432
		cfg.ConnConfig.User = "postgres"
		cfg.ConnConfig.Database = "postgres"
		cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("rag: connect postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("rag: ping postgres: %w", err)
	}
	store := &LabStore{pool: pool, dsn: cfg.ConnString(), socket: cfg.ConnConfig.Host}
	if err := store.ensureSchema(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return store, nil
}

func (s *LabStore) Close() { s.pool.Close() }

func (s *LabStore) ensureSchema(ctx context.Context) error {
	stmts := []string{
		`CREATE EXTENSION IF NOT EXISTS vector`,
		`CREATE TABLE IF NOT EXISTS rag_chunks (
			tenant_id text NOT NULL,
			collection text NOT NULL,
			chunk_id text NOT NULL,
			document_id text NOT NULL,
			version text NOT NULL,
			text text NOT NULL,
			source_kind text NOT NULL DEFAULT 'rust-reference',
			source_id text NOT NULL DEFAULT '',
			sensitivity text NOT NULL,
			embedding vector(384) NOT NULL,
			metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
			parent_id text NOT NULL DEFAULT '',
			PRIMARY KEY (tenant_id, collection, chunk_id)
		)`,
		`CREATE INDEX IF NOT EXISTS rag_chunks_collection_idx ON rag_chunks (tenant_id, collection)`,
		`CREATE INDEX IF NOT EXISTS rag_chunks_metadata_idx ON rag_chunks USING gin (metadata)`,
		`CREATE INDEX IF NOT EXISTS rag_chunks_embedding_idx ON rag_chunks USING hnsw (embedding vector_cosine_ops)`,
		`CREATE TABLE IF NOT EXISTS rag_parents (
			tenant_id text NOT NULL,
			collection text NOT NULL,
			parent_id text NOT NULL,
			document_id text NOT NULL,
			version text NOT NULL,
			text text NOT NULL,
			source_kind text NOT NULL DEFAULT 'rust-reference',
			source_id text NOT NULL DEFAULT '',
			sensitivity text NOT NULL,
			PRIMARY KEY (tenant_id, collection, parent_id)
		)`,
		`CREATE TABLE IF NOT EXISTS rag_index_state (
			collection text PRIMARY KEY,
			fingerprint text NOT NULL,
			chunk_count integer NOT NULL,
			parent_count integer NOT NULL,
			model text NOT NULL,
			updated_at timestamptz NOT NULL DEFAULT now()
		)`,
	}
	for _, stmt := range stmts {
		if _, err := s.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("rag: schema: %w", err)
		}
	}
	return nil
}

func collectionFingerprint(chunks []Chunk, parents []ParentChunk) string {
	h := sha256.New()
	for _, c := range chunks {
		fmt.Fprintf(h, "C|%s|%s|%s|%s|%s\n", c.ID, c.DocumentID, c.Text, c.ParentID, c.MetadataFingerprint())
	}
	for _, p := range parents {
		fmt.Fprintf(h, "P|%s|%s|%s|%s\n", p.ID, p.DocumentID, p.Section, p.Text)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (c Chunk) MetadataFingerprint() string {
	if len(c.Metadata) == 0 {
		return ""
	}
	keys := make([]string, 0, len(c.Metadata))
	for k := range c.Metadata {
		keys = append(keys, k)
	}
	// Deterministic order without importing sort twice in callers.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(c.Metadata[k])
		b.WriteByte(';')
	}
	return b.String()
}

// EnsureCollection indexes chunks if the stored fingerprint changed.
func (s *LabStore) EnsureCollection(ctx context.Context, collection string, chunks []Chunk, parents []ParentChunk, emb *E5Embedder) error {
	if ctx == nil {
		return errors.New("rag: context is required")
	}
	if collection == "" {
		return errors.New("rag: collection is required")
	}
	if emb == nil {
		return errors.New("rag: embedder is required")
	}
	fp := collectionFingerprint(chunks, parents)
	var gotFP, gotModel string
	var gotChunks, gotParents int
	err := s.pool.QueryRow(ctx, `SELECT fingerprint, chunk_count, parent_count, model FROM rag_index_state WHERE collection=$1`, collection).
		Scan(&gotFP, &gotChunks, &gotParents, &gotModel)
	if err == nil && gotFP == fp && gotModel == labModelTag && gotChunks == len(chunks) && gotParents == len(parents) {
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("rag: read index state: %w", err)
	}

	type embedded struct {
		chunk Chunk
		vec   []float32
	}
	prepared := make([]embedded, 0, len(chunks))
	texts := make([]string, 0, len(chunks))
	for _, c := range chunks {
		texts = append(texts, c.Text)
	}
	vecs, err := emb.EmbedPassageBatch(ctx, texts)
	if err != nil {
		return fmt.Errorf("rag: embed collection %s: %w", collection, err)
	}
	if len(vecs) != len(chunks) {
		return fmt.Errorf("rag: embed collection %s: got %d vectors, want %d", collection, len(vecs), len(chunks))
	}
	for i, c := range chunks {
		prepared = append(prepared, embedded{chunk: c, vec: vecs[i]})
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("rag: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM rag_chunks WHERE tenant_id=$1 AND collection=$2`, labTenant, collection); err != nil {
		return fmt.Errorf("rag: clear chunks: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM rag_parents WHERE tenant_id=$1 AND collection=$2`, labTenant, collection); err != nil {
		return fmt.Errorf("rag: clear parents: %w", err)
	}
	batch := &pgx.Batch{}
	const insertChunk = `INSERT INTO rag_chunks
		(tenant_id, collection, chunk_id, document_id, version, text, source_kind, source_id, sensitivity, embedding, metadata, parent_id)
		VALUES ($1,$2,$3,$4,$5,$6,'rust-reference',$7,'public',$8::vector,$9::jsonb,$10)`
	for _, item := range prepared {
		c := item.chunk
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
			return fmt.Errorf("rag: marshal metadata: %w", err)
		}
		sourceID := c.Path
		if sourceID == "" {
			sourceID = c.DocumentID
		}
		batch.Queue(insertChunk, labTenant, collection, c.ID, c.DocumentID, "rust-reference-v1", c.Text,
			sourceID, vectorLiteral(item.vec), string(rawMeta), c.ParentID)
	}
	const insertParent = `INSERT INTO rag_parents
		(tenant_id, collection, parent_id, document_id, version, text, source_kind, source_id, sensitivity)
		VALUES ($1,$2,$3,$4,'rust-reference-v1',$5,'rust-reference',$6,'public')`
	for _, p := range parents {
		sourceID := p.Path
		if sourceID == "" {
			sourceID = p.DocumentID
		}
		batch.Queue(insertParent, labTenant, collection, p.ID, p.DocumentID, p.Text, sourceID)
	}
	if batch.Len() > 0 {
		br := tx.SendBatch(ctx, batch)
		for i := 0; i < batch.Len(); i++ {
			if _, err := br.Exec(); err != nil {
				_ = br.Close()
				return fmt.Errorf("rag: insert batch: %w", err)
			}
		}
		if err := br.Close(); err != nil {
			return fmt.Errorf("rag: insert batch close: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO rag_index_state
		(collection, fingerprint, chunk_count, parent_count, model, updated_at)
		VALUES ($1,$2,$3,$4,$5,now())
		ON CONFLICT (collection) DO UPDATE SET
			fingerprint=EXCLUDED.fingerprint, chunk_count=EXCLUDED.chunk_count,
			parent_count=EXCLUDED.parent_count, model=EXCLUDED.model, updated_at=now()`,
		collection, fp, len(chunks), len(parents), labModelTag); err != nil {
		return fmt.Errorf("rag: update index state: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("rag: commit: %w", err)
	}
	return nil
}

func (s *LabStore) ChunkCount(ctx context.Context, collection string) (int, error) {
	if ctx == nil {
		return 0, errors.New("rag: context is required")
	}
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM rag_chunks WHERE collection=$1`, collection).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func vectorLiteral(vec []float32) string {
	parts := make([]string, len(vec))
	for i, v := range vec {
		parts[i] = strconv.FormatFloat(float64(v), 'g', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func sensitivityFromText(s string) (knowledge.Sensitivity, error) {
	switch s {
	case "public":
		return knowledge.Public, nil
	case "internal":
		return knowledge.Internal, nil
	case "patterns":
		return knowledge.Patterns, nil
	case "secret":
		return knowledge.Secret, nil
	default:
		return knowledge.Unclassified, fmt.Errorf("rag: unknown sensitivity %q", s)
	}
}

// PGDenseRetriever queries pgvector with the e5 query embedding.
type PGDenseRetriever struct {
	pool  *pgxpool.Pool
	embed *E5Embedder
}

func NewPGDenseRetriever(store *LabStore, embed *E5Embedder) (*PGDenseRetriever, error) {
	if store == nil || store.pool == nil {
		return nil, errors.New("rag: store is required")
	}
	if embed == nil {
		return nil, errors.New("rag: embedder is required")
	}
	return &PGDenseRetriever{pool: store.pool, embed: embed}, nil
}

func (r *PGDenseRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", knowledge.ErrInvalidQuery)
	}
	if strings.TrimSpace(q.Text) == "" {
		return nil, fmt.Errorf("%w: query text is required", knowledge.ErrInvalidQuery)
	}
	if q.Collection == "" {
		return nil, fmt.Errorf("%w: collection is required", knowledge.ErrInvalidQuery)
	}
	if q.Principal.Tenant == "" {
		return nil, fmt.Errorf("%w: tenant is required", knowledge.ErrInvalidQuery)
	}
	vec, err := r.embed.EmbedQuery(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("rag: embed query: %w", err)
	}
	limit := q.TopK
	if limit <= 0 {
		limit = 5
	}
	if limit > 100 {
		limit = 100
	}
	filterJSON := "{}"
	if len(q.Filter) > 0 {
		raw, err := json.Marshal(q.Filter)
		if err != nil {
			return nil, fmt.Errorf("rag: marshal filter: %w", err)
		}
		filterJSON = string(raw)
	}
	const query = `
SELECT chunk_id, document_id, version, tenant_id, text, source_kind, source_id, sensitivity,
       metadata, parent_id, 1 - (embedding <=> $3::vector) AS score
FROM rag_chunks
WHERE tenant_id = $1
  AND collection = $2
  AND ($4::jsonb = '{}'::jsonb OR metadata @> $4::jsonb)
ORDER BY embedding <=> $3::vector
LIMIT $5`
	rows, err := r.pool.Query(ctx, query, q.Principal.Tenant, q.Collection, vectorLiteral(vec), filterJSON, limit)
	if err != nil {
		return nil, fmt.Errorf("rag: dense query: %w", err)
	}
	defer rows.Close()
	hits := make([]knowledge.Hit, 0, limit)
	for rows.Next() {
		var (
			h                    knowledge.Hit
			sourceKind, sourceID string
			sens                 string
			metaRaw              []byte
			score                float64
		)
		if err := rows.Scan(&h.ChunkID, &h.DocumentID, &h.Version, &h.TenantID, &h.Text,
			&sourceKind, &sourceID, &sens, &metaRaw, &h.ParentID, &score); err != nil {
			return nil, fmt.Errorf("rag: dense scan: %w", err)
		}
		h.Sensitivity, err = sensitivityFromText(sens)
		if err != nil {
			return nil, err
		}
		if len(metaRaw) > 0 {
			if err := json.Unmarshal(metaRaw, &h.Metadata); err != nil {
				return nil, fmt.Errorf("rag: decode metadata: %w", err)
			}
		}
		h.Source = gobellim.SourceRef{Kind: sourceKind, ID: sourceID}
		h.Score = score
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rag: dense rows: %w", err)
	}
	return hits, nil
}

// PGParentFetcher fetches section/window parents from PostgreSQL.
type PGParentFetcher struct {
	pool *pgxpool.Pool
}

func NewPGParentFetcher(store *LabStore) (*PGParentFetcher, error) {
	if store == nil || store.pool == nil {
		return nil, errors.New("rag: store is required")
	}
	return &PGParentFetcher{pool: store.pool}, nil
}

func (f *PGParentFetcher) FetchParents(ctx context.Context, q knowledge.Query, parentIDs []string) ([]knowledge.Hit, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", knowledge.ErrInvalidQuery)
	}
	if q.Collection == "" {
		return nil, fmt.Errorf("%w: collection is required", knowledge.ErrInvalidQuery)
	}
	if len(parentIDs) == 0 {
		return nil, nil
	}
	const query = `
SELECT parent_id, document_id, version, tenant_id, text, source_kind, source_id, sensitivity
FROM rag_parents
WHERE tenant_id = $1 AND collection = $2 AND parent_id = ANY($3::text[])`
	rows, err := f.pool.Query(ctx, query, q.Principal.Tenant, q.Collection, parentIDs)
	if err != nil {
		return nil, fmt.Errorf("rag: parent query: %w", err)
	}
	defer rows.Close()
	out := make([]knowledge.Hit, 0, len(parentIDs))
	for rows.Next() {
		var (
			h                    knowledge.Hit
			sourceKind, sourceID string
			sens                 string
		)
		if err := rows.Scan(&h.ChunkID, &h.DocumentID, &h.Version, &h.TenantID, &h.Text,
			&sourceKind, &sourceID, &sens); err != nil {
			return nil, fmt.Errorf("rag: parent scan: %w", err)
		}
		h.Sensitivity, err = sensitivityFromText(sens)
		if err != nil {
			return nil, err
		}
		h.Source = gobellim.SourceRef{Kind: sourceKind, ID: sourceID}
		h.Metadata = map[string]string{"parent": "true"}
		if sourceID != "" {
			h.Metadata["path"] = sourceID
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rag: parent rows: %w", err)
	}
	return out, nil
}

// LoadCollectionChunks loads indexed chunks for in-memory retrievers such as BM25.
func (s *LabStore) LoadCollectionChunks(ctx context.Context, tenantID, collection string) ([]Chunk, error) {
	if ctx == nil {
		return nil, errors.New("rag: context is required")
	}
	const q = `SELECT chunk_id, document_id, text, metadata, parent_id, version, tenant_id, sensitivity
FROM rag_chunks WHERE tenant_id=$1 AND collection=$2 ORDER BY chunk_id`
	rows, err := s.pool.Query(ctx, q, tenantID, collection)
	if err != nil {
		return nil, fmt.Errorf("rag: load chunks: %w", err)
	}
	defer rows.Close()
	var out []Chunk
	for rows.Next() {
		var (
			c       Chunk
			metaRaw []byte
			version string
			tenant  string
			sens    string
		)
		if err := rows.Scan(&c.ID, &c.DocumentID, &c.Text, &metaRaw, &c.ParentID, &version, &tenant, &sens); err != nil {
			return nil, fmt.Errorf("rag: load chunk scan: %w", err)
		}
		c.Collection = collection
		c.Sensitivity, err = sensitivityFromText(sens)
		if err != nil {
			return nil, err
		}
		c.Metadata = map[string]string{}
		if len(metaRaw) > 0 {
			if err := json.Unmarshal(metaRaw, &c.Metadata); err != nil {
				return nil, fmt.Errorf("rag: load chunk metadata: %w", err)
			}
		}
		c.Path = c.Metadata["path"]
		c.Title = c.Metadata["title"]
		c.Section = c.Metadata["section"]
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rag: load chunk rows: %w", err)
	}
	return out, nil
}
