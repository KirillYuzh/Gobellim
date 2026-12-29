// Package memory implements optional thread, working and semantic memory over
// gobellim.Context.
//
// It is an optional runtime package: it depends only on the standard library
// and the root gobellim package.
package memory

import (
	"context"
	"errors"
	"fmt"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

var (
	// ErrInvalidConfig signals an unusable configuration.
	ErrInvalidConfig = errors.New("memory: invalid configuration")
	// ErrInvalidQuery signals an invalid load or search request.
	ErrInvalidQuery = errors.New("memory: invalid query")
	// ErrInvalidScope signals a scope without a tenant or principal.
	ErrInvalidScope = errors.New("memory: invalid scope")
	// ErrInvalidRecord signals a malformed or mismatched stored record.
	ErrInvalidRecord = errors.New("memory: invalid record")
	// ErrTenantMismatch signals a record outside the caller's tenant or scope.
	ErrTenantMismatch = errors.New("memory: tenant mismatch")
	// ErrUnclassified signals a record without a valid sensitivity class.
	ErrUnclassified = errors.New("memory: unclassified sensitivity")
)

const (
	// Unclassified is the zero value of both Sensitivity and Kind. It is
	// rejected, never treated as Public or as a known kind.
	Unclassified = 0

	defaultLoadLimit    = 50
	maxLoadLimit        = 500
	defaultTopK         = 5
	maxTopK             = 50
	defaultMaxQueryByte = 2048
)

// Sensitivity is the disclosure class of a memory record. Zero is
// Unclassified and is rejected.
type Sensitivity uint8

const (
	// Public may be disclosed freely.
	Public Sensitivity = iota + 1
	// Internal is disclosed inside the tenant.
	Internal
	// Patterns masks the personal-data shapes the detector knows.
	Patterns
	// Secret must not reach the model in clear text.
	Secret
)

func (s Sensitivity) valid() bool { return s >= Public && s <= Secret }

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

// Kind is the lifetime of a memory record. Zero is Unclassified and is
// rejected.
type Kind uint8

const (
	// History is the append-only conversation history.
	History Kind = iota + 1
	// Working is scratch state for an active thread.
	Working
	// Semantic is longer-lived recalled knowledge.
	Semantic
)

func (k Kind) valid() bool { return k >= History && k <= Semantic }

// Scope isolates memory by tenant, principal and optional resource or thread.
type Scope struct {
	TenantID     string
	PrincipalID  string
	ResourceType string
	ResourceID   string
	ThreadID     string
}

// Validate requires a tenant and a principal.
func (s Scope) Validate() error {
	if s.TenantID == "" || s.PrincipalID == "" {
		return fmt.Errorf("%w: tenant and principal are required", ErrInvalidScope)
	}
	return nil
}

// Record is one stored memory item.
type Record struct {
	ID          string
	Scope       Scope
	Kind        Kind
	Text        string
	Sensitivity Sensitivity
	Source      gobellim.SourceRef
	CreatedAt   time.Time
	ExpiresAt   time.Time
	Metadata    map[string]string
}

// Validate rejects a record that cannot be stored safely.
func (r Record) Validate() error {
	if r.ID == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidRecord)
	}
	if err := r.Scope.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRecord, err)
	}
	if !r.Kind.valid() {
		return fmt.Errorf("%w: kind must be history, working or semantic", ErrInvalidRecord)
	}
	if !r.Sensitivity.valid() {
		return fmt.Errorf("%w: %w: sensitivity must be classified", ErrInvalidRecord, ErrUnclassified)
	}
	if r.Text == "" {
		return fmt.Errorf("%w: text is required", ErrInvalidRecord)
	}
	return nil
}

// LoadQuery selects records for one kind.
type LoadQuery struct {
	Kind  Kind
	Limit int
}

// Store persists memory records. Implementations must apply the scope filter
// and honor ctx.
type Store interface {
	Append(ctx context.Context, rec Record) error
	Load(ctx context.Context, scope Scope, q LoadQuery) ([]Record, error)
	Delete(ctx context.Context, scope Scope, ids []string) error
}

// Searcher recalls relevant records. Implementations must not cross the scope.
type Searcher interface {
	Search(ctx context.Context, scope Scope, query string, topK int) ([]Record, error)
}

// Save validates rec and appends it to store.
func Save(ctx context.Context, store Store, rec Record) error {
	if store == nil {
		return fmt.Errorf("%w: store is required", ErrInvalidConfig)
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidQuery)
	}
	if err := rec.Validate(); err != nil {
		return err
	}
	if err := store.Append(ctx, rec); err != nil {
		return fmt.Errorf("memory: append: %w", err)
	}
	return nil
}

// LoadContext loads records for scope and kind and turns the non-secret ones
// into untrusted model context.
func LoadContext(ctx context.Context, store Store, scope Scope, q LoadQuery) (gobellim.Context, error) {
	if store == nil {
		return gobellim.Context{}, fmt.Errorf("%w: store is required", ErrInvalidConfig)
	}
	if ctx == nil {
		return gobellim.Context{}, fmt.Errorf("%w: context is required", ErrInvalidQuery)
	}
	if err := scope.Validate(); err != nil {
		return gobellim.Context{}, err
	}
	if !q.Kind.valid() {
		return gobellim.Context{}, fmt.Errorf("%w: kind must be history, working or semantic", ErrInvalidQuery)
	}
	if q.Limit < 0 || q.Limit > maxLoadLimit {
		return gobellim.Context{}, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidQuery, maxLoadLimit)
	}
	if q.Limit == 0 {
		q.Limit = defaultLoadLimit
	}
	records, err := store.Load(ctx, scope, q)
	if err != nil {
		return gobellim.Context{}, fmt.Errorf("memory: load: %w", err)
	}
	for _, rec := range records {
		if err := validateStored(rec, scope, q.Kind, true); err != nil {
			return gobellim.Context{}, err
		}
	}
	return buildContext(records), nil
}

// SearchContext recalls records for query and turns the non-secret ones into
// untrusted model context.
func SearchContext(ctx context.Context, searcher Searcher, scope Scope, query string, topK int) (gobellim.Context, error) {
	if searcher == nil {
		return gobellim.Context{}, fmt.Errorf("%w: searcher is required", ErrInvalidConfig)
	}
	if ctx == nil {
		return gobellim.Context{}, fmt.Errorf("%w: context is required", ErrInvalidQuery)
	}
	if err := scope.Validate(); err != nil {
		return gobellim.Context{}, err
	}
	if query == "" {
		return gobellim.Context{}, fmt.Errorf("%w: query is required", ErrInvalidQuery)
	}
	if topK < 0 || topK > maxTopK {
		return gobellim.Context{}, fmt.Errorf("%w: top k must be between 1 and %d", ErrInvalidQuery, maxTopK)
	}
	if topK == 0 {
		topK = defaultTopK
	}
	records, err := searcher.Search(ctx, scope, query, topK)
	if err != nil {
		return gobellim.Context{}, fmt.Errorf("memory: search: %w", err)
	}
	for _, rec := range records {
		if err := validateStored(rec, scope, 0, false); err != nil {
			return gobellim.Context{}, err
		}
	}
	return buildContext(records), nil
}

func validateStored(rec Record, scope Scope, kind Kind, requireKind bool) error {
	if rec.Scope.TenantID != scope.TenantID || rec.Scope.PrincipalID != scope.PrincipalID {
		return fmt.Errorf("%w: %w: record tenant or principal does not match scope", ErrInvalidRecord, ErrTenantMismatch)
	}
	if scope.ThreadID != "" && rec.Scope.ThreadID != scope.ThreadID {
		return fmt.Errorf("%w: %w: record thread does not match scope", ErrInvalidRecord, ErrTenantMismatch)
	}
	if scope.ResourceType != "" && rec.Scope.ResourceType != scope.ResourceType {
		return fmt.Errorf("%w: %w: record resource type does not match scope", ErrInvalidRecord, ErrTenantMismatch)
	}
	if scope.ResourceID != "" && rec.Scope.ResourceID != scope.ResourceID {
		return fmt.Errorf("%w: %w: record resource does not match scope", ErrInvalidRecord, ErrTenantMismatch)
	}
	if !rec.Kind.valid() {
		return fmt.Errorf("%w: record kind must be history, working or semantic", ErrInvalidRecord)
	}
	if requireKind && rec.Kind != kind {
		return fmt.Errorf("%w: record kind does not match query kind", ErrInvalidRecord)
	}
	if !rec.Sensitivity.valid() {
		return fmt.Errorf("%w: %w: record sensitivity must be classified", ErrInvalidRecord, ErrUnclassified)
	}
	return nil
}

func buildContext(records []Record) gobellim.Context {
	blocks := make([]gobellim.ContextBlock, 0, len(records))
	for _, rec := range records {
		if rec.Sensitivity == Secret || rec.Text == "" {
			continue
		}
		source := rec.Source
		if source == (gobellim.SourceRef{}) {
			source = gobellim.SourceRef{Kind: "memory", ID: rec.ID}
		}
		blocks = append(blocks, gobellim.ContextBlock{
			Text:        rec.Text,
			Source:      source,
			Sensitivity: rec.Sensitivity.core(),
		})
	}
	return gobellim.Context{Blocks: blocks}
}
