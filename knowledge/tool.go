package knowledge

import (
	"context"
	"fmt"

	gobellim "github.com/KirillYuzh/Gobellim"
)

const defaultMaxQueryBytes = 2048

// SearchArgs is the model-facing tool schema.
type SearchArgs struct {
	Query string `gobellim:"required"`
}

// SearchConfig configures the knowledge search tool.
type SearchConfig struct {
	Name          string
	Description   string
	Permission    string
	Collection    string
	Pipeline      *Pipeline
	TopK          int
	MaxQueryBytes int
}

// NewSearchTool builds a Read tool bound to one collection and the calling
// principal's tenant.
func NewSearchTool(cfg SearchConfig) (gobellim.Tool[SearchArgs, gobellim.Context], error) {
	if cfg.Collection == "" {
		return gobellim.Tool[SearchArgs, gobellim.Context]{}, fmt.Errorf("%w: collection is required", ErrInvalidConfig)
	}
	if cfg.Pipeline == nil {
		return gobellim.Tool[SearchArgs, gobellim.Context]{}, fmt.Errorf("%w: pipeline is required", ErrInvalidConfig)
	}
	if cfg.TopK < 0 || cfg.TopK > maxTopK {
		return gobellim.Tool[SearchArgs, gobellim.Context]{}, fmt.Errorf("%w: top k must be between 1 and %d", ErrInvalidConfig, maxTopK)
	}
	if cfg.MaxQueryBytes < 0 {
		return gobellim.Tool[SearchArgs, gobellim.Context]{}, fmt.Errorf("%w: max query bytes must not be negative", ErrInvalidConfig)
	}
	name := cfg.Name
	if name == "" {
		name = "knowledge.search"
	}
	permission := cfg.Permission
	if permission == "" {
		permission = "knowledge:search"
	}
	maxQueryBytes := cfg.MaxQueryBytes
	if maxQueryBytes == 0 {
		maxQueryBytes = defaultMaxQueryBytes
	}
	return gobellim.Tool[SearchArgs, gobellim.Context]{
		Name:        name,
		Description: cfg.Description,
		Operation:   gobellim.OperationRead,
		Permission:  permission,
		Target: func(p gobellim.Principal, _ SearchArgs) gobellim.Resource {
			return gobellim.Resource{
				Type:     "knowledge_collection",
				ID:       cfg.Collection,
				TenantID: p.Tenant,
			}
		},
		Validate: func(_ context.Context, _ gobellim.Principal, a SearchArgs) error {
			if a.Query == "" {
				return fmt.Errorf("%w: query is required", ErrInvalidQuery)
			}
			if len(a.Query) > maxQueryBytes {
				return fmt.Errorf("%w: query exceeds %d bytes", ErrBudget, maxQueryBytes)
			}
			return nil
		},
		Run: func(ctx context.Context, p gobellim.Principal, a SearchArgs) (gobellim.Context, error) {
			res, err := cfg.Pipeline.Retrieve(ctx, Query{
				Text:       a.Query,
				Collection: cfg.Collection,
				TopK:       cfg.TopK,
				Principal:  p,
			})
			if err != nil {
				return gobellim.Context{}, err
			}
			return res.Context, nil
		},
	}, nil
}
