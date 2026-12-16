package memory

import (
	"context"
	"fmt"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// SearchArgs is the model-facing memory recall schema.
type SearchArgs struct {
	Query string `gobellim:"required"`
}

// SearchConfig configures the memory recall tool.
type SearchConfig struct {
	Name          string
	Description   string
	Permission    string
	Searcher      Searcher
	ThreadID      string
	ResourceType  string
	ResourceID    string
	TopK          int
	MaxQueryBytes int
}

// NewSearchTool builds a Read tool bound to one memory scope and the calling
// principal's tenant.
func NewSearchTool(cfg SearchConfig) (gobellim.Tool[SearchArgs, gobellim.Context], error) {
	var zero gobellim.Tool[SearchArgs, gobellim.Context]
	if cfg.Searcher == nil {
		return zero, fmt.Errorf("%w: searcher is required", ErrInvalidConfig)
	}
	if cfg.ResourceID != "" && cfg.ResourceType == "" {
		return zero, fmt.Errorf("%w: resource type is required with resource id", ErrInvalidConfig)
	}
	if cfg.TopK < 0 || cfg.TopK > maxTopK {
		return zero, fmt.Errorf("%w: top k must be between 1 and %d", ErrInvalidConfig, maxTopK)
	}
	if cfg.MaxQueryBytes < 0 {
		return zero, fmt.Errorf("%w: max query bytes must not be negative", ErrInvalidConfig)
	}
	name := cfg.Name
	if name == "" {
		name = "memory.recall"
	}
	permission := cfg.Permission
	if permission == "" {
		permission = "memory:recall"
	}
	maxQueryBytes := cfg.MaxQueryBytes
	if maxQueryBytes == 0 {
		maxQueryBytes = defaultMaxQueryByte
	}
	return gobellim.Tool[SearchArgs, gobellim.Context]{
		Name:        name,
		Description: cfg.Description,
		Operation:   gobellim.OperationRead,
		Permission:  permission,
		Target: func(p gobellim.Principal, _ SearchArgs) gobellim.Resource {
			id := "principal:" + p.UserID
			switch {
			case cfg.ThreadID != "":
				id = "thread:" + cfg.ThreadID
			case cfg.ResourceID != "":
				id = "resource:" + cfg.ResourceType + ":" + cfg.ResourceID
			}
			return gobellim.Resource{
				Type:     "memory_scope",
				ID:       id,
				TenantID: p.Tenant,
			}
		},
		Validate: func(_ context.Context, _ gobellim.Principal, a SearchArgs) error {
			if a.Query == "" {
				return fmt.Errorf("%w: query is required", ErrInvalidQuery)
			}
			if len(a.Query) > maxQueryBytes {
				return fmt.Errorf("%w: query exceeds %d bytes", ErrInvalidQuery, maxQueryBytes)
			}
			return nil
		},
		Run: func(ctx context.Context, p gobellim.Principal, a SearchArgs) (gobellim.Context, error) {
			return SearchContext(ctx, cfg.Searcher, Scope{
				TenantID:     p.Tenant,
				PrincipalID:  p.UserID,
				ResourceType: cfg.ResourceType,
				ResourceID:   cfg.ResourceID,
				ThreadID:     cfg.ThreadID,
			}, a.Query, cfg.TopK)
		},
	}, nil
}
