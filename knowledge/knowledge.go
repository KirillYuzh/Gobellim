// Package knowledge implements optional RAG retrieval over gobellim.Context.
//
// It is an optional runtime package: it depends only on the standard library
// and the root gobellim package.
package knowledge

import (
	"context"
	"errors"
	"fmt"

	gobellim "github.com/KirillYuzh/Gobellim"
)

var (
	// ErrInvalidConfig signals an unusable configuration.
	ErrInvalidConfig = errors.New("knowledge: invalid configuration")
	// ErrInvalidQuery signals an invalid query or malformed retrieval result.
	ErrInvalidQuery = errors.New("knowledge: invalid query")
	// ErrTenantMismatch signals a hit outside the caller's tenant.
	ErrTenantMismatch = errors.New("knowledge: tenant mismatch")
	// ErrUnclassified signals a hit without a valid sensitivity class.
	ErrUnclassified = errors.New("knowledge: unclassified sensitivity")
	// ErrRerank signals a reranker failure or an invalid rerank result.
	ErrRerank = errors.New("knowledge: rerank failed")
	// ErrBudget signals an exceeded context or query budget.
	ErrBudget = errors.New("knowledge: budget exceeded")
)

// Sensitivity is the disclosure class of a retrieved hit. Its zero value is
// Unclassified and is rejected, never treated as Public.
type Sensitivity uint8

const (
	Unclassified Sensitivity = iota
	Public
	Internal
	Patterns
	Secret
)

func (s Sensitivity) core() gobellim.Sensitivity {
	switch s {
	case Public:
		return gobellim.Public
	case Internal:
		return gobellim.Internal
	case Patterns:
		return gobellim.Patterns
	case Secret:
		return gobellim.Secret
	default:
		return gobellim.Secret
	}
}

// Query is one retrieval request. Collection and Principal come from the
// application, never from model arguments.
type Query struct {
	Text       string
	Collection string
	TopK       int
	Principal  gobellim.Principal
	// Filter is an application-owned exact-match metadata filter. Recipes
	// preserve it across internal queries; tenant isolation still comes from
	// Principal.
	Filter map[string]string
}

// Hit is one retrieved chunk.
type Hit struct {
	ChunkID     string
	DocumentID  string
	Version     string
	TenantID    string
	Text        string
	Source      gobellim.SourceRef
	Sensitivity Sensitivity
	Score       float64
	Metadata    map[string]string
	// ParentID optionally names a parent chunk. Recipes leave a hit without
	// it untouched; ParentChild replaces a child with its fetched parent.
	ParentID string
}

// Retriever returns candidate hits for a query.
type Retriever interface {
	Retrieve(ctx context.Context, q Query) ([]Hit, error)
}

// Reranker reorders hits for a query. Only the order and the chunk IDs are
// used; the pipeline keeps the original hits.
type Reranker interface {
	Rerank(ctx context.Context, query string, hits []Hit) ([]Hit, error)
}

// Citation identifies one included hit.
type Citation struct {
	ChunkID    string
	DocumentID string
	Version    string
	Source     gobellim.SourceRef
}

// Result is the model-visible context and the citations for the included hits.
type Result struct {
	Context   gobellim.Context
	Citations []Citation
}

func validateHit(h Hit, p gobellim.Principal) error {
	if h.ChunkID == "" {
		return fmt.Errorf("%w: hit chunk id is required", ErrInvalidQuery)
	}
	if h.TenantID == "" || h.TenantID != p.Tenant {
		return fmt.Errorf("%w: hit tenant does not match principal", ErrTenantMismatch)
	}
	if h.Sensitivity == Unclassified {
		return fmt.Errorf("%w: hit sensitivity must be classified", ErrUnclassified)
	}
	if h.Sensitivity > Secret {
		return fmt.Errorf("%w: hit sensitivity is invalid", ErrUnclassified)
	}
	return nil
}
