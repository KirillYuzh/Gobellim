package knowledge

import (
	"context"
	"fmt"
)

const (
	defaultMultiQueryMaxQueries         = 4
	maxRouteNameBytes                   = 128
	maxAllowedFilterNameBytes           = 64
	defaultSelfQueryMaxFilterEntries    = 8
	defaultSelfQueryMaxFilterValueBytes = 1024
	maxExpandedQueries                  = 1024
)

// QueryExpander expands one query into related queries. The application
// implements it, usually through a separate bounded Task.
type QueryExpander interface {
	Expand(ctx context.Context, query string) ([]string, error)
}

// MultiQueryConfig configures the multi-query retrieval recipe.
type MultiQueryConfig struct {
	Retriever     Retriever
	Expander      QueryExpander
	RRFK          int
	MaxQueries    int
	MaxQueryBytes int
	KeepOriginal  bool
}

// MultiQuery retrieves for every expanded query, optionally also for the
// original query, and fuses the ranked lists with RRF. MaxQueries counts the
// unique queries sent to Retriever, including the original when KeepOriginal
// is set.
func MultiQuery(cfg MultiQueryConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Expander == nil {
		return nil, fmt.Errorf("%w: expander is required", ErrInvalidConfig)
	}
	k, err := resolveRRFK(cfg.RRFK)
	if err != nil {
		return nil, err
	}
	maxQueries, err := resolveLimit("max queries", cfg.MaxQueries, defaultMultiQueryMaxQueries)
	if err != nil {
		return nil, err
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	return &multiQueryRetriever{
		cfg:           cfg,
		k:             k,
		maxQueries:    maxQueries,
		maxQueryBytes: maxQueryBytes,
	}, nil
}

type multiQueryRetriever struct {
	cfg           MultiQueryConfig
	k             int
	maxQueries    int
	maxQueryBytes int
}

func (m *multiQueryRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, m.maxQueryBytes); err != nil {
		return nil, err
	}
	expanded, err := m.cfg.Expander.Expand(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("knowledge: multi-query: %w", err)
	}
	if len(expanded) == 0 {
		return nil, fmt.Errorf("%w: multi-query: expander returned no queries", ErrInvalidQuery)
	}
	if len(expanded) > maxExpandedQueries {
		return nil, fmt.Errorf("%w: multi-query: %d expanded queries exceed cap %d", ErrBudget, len(expanded), maxExpandedQueries)
	}
	queries := make([]string, 0, len(expanded)+1)
	if m.cfg.KeepOriginal {
		queries = appendUniqueQueries(queries, q.Text)
	}
	for _, generated := range expanded {
		if err := validateGenerated("multi-query", "expanded query", generated, m.maxQueryBytes); err != nil {
			return nil, err
		}
		queries = appendUniqueQueries(queries, generated)
	}
	if len(queries) > m.maxQueries {
		return nil, fmt.Errorf("%w: multi-query: %d unique queries exceed limit %d", ErrBudget, len(queries), m.maxQueries)
	}
	return retrieveAndFuse(ctx, m.cfg.Retriever, q, queries, m.k, "multi-query")
}

// QueryPlan is the cleaned-up query and metadata filter produced by a
// QueryPlanner.
type QueryPlan struct {
	Text   string
	Filter map[string]string
}

// QueryPlanner turns a natural-language query into a retrieval query and an
// optional metadata filter. The application implements it through a separate
// bounded Task.
type QueryPlanner interface {
	Plan(ctx context.Context, query string) (QueryPlan, error)
}

// SelfQueryConfig configures the self-query retrieval recipe.
type SelfQueryConfig struct {
	Retriever           Retriever
	Planner             QueryPlanner
	AllowedFilters      []string
	MaxQueryBytes       int
	MaxFilterEntries    int
	MaxFilterValueBytes int
}

// SelfQuery lets Planner rewrite the query text and add metadata filters. The
// planner may only use filters listed in AllowedFilters and may never change
// or remove a filter owned by the application.
func SelfQuery(cfg SelfQueryConfig) (Retriever, error) {
	if cfg.Retriever == nil {
		return nil, fmt.Errorf("%w: retriever is required", ErrInvalidConfig)
	}
	if cfg.Planner == nil {
		return nil, fmt.Errorf("%w: planner is required", ErrInvalidConfig)
	}
	allowed := make(map[string]struct{}, len(cfg.AllowedFilters))
	for _, name := range cfg.AllowedFilters {
		if name == "" {
			return nil, fmt.Errorf("%w: allowed filter name is required", ErrInvalidConfig)
		}
		if len(name) > maxAllowedFilterNameBytes {
			return nil, fmt.Errorf("%w: allowed filter name exceeds %d bytes", ErrInvalidConfig, maxAllowedFilterNameBytes)
		}
		if _, dup := allowed[name]; dup {
			return nil, fmt.Errorf("%w: duplicate allowed filter %q", ErrInvalidConfig, name)
		}
		allowed[name] = struct{}{}
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	maxFilterEntries, err := resolveLimit("max filter entries", cfg.MaxFilterEntries, defaultSelfQueryMaxFilterEntries)
	if err != nil {
		return nil, err
	}
	maxFilterValueBytes, err := resolveLimit("max filter value bytes", cfg.MaxFilterValueBytes, defaultSelfQueryMaxFilterValueBytes)
	if err != nil {
		return nil, err
	}
	return &selfQueryRetriever{
		cfg:                 cfg,
		allowedFilters:      allowed,
		maxQueryBytes:       maxQueryBytes,
		maxFilterEntries:    maxFilterEntries,
		maxFilterValueBytes: maxFilterValueBytes,
	}, nil
}

type selfQueryRetriever struct {
	cfg                 SelfQueryConfig
	allowedFilters      map[string]struct{}
	maxQueryBytes       int
	maxFilterEntries    int
	maxFilterValueBytes int
}

func (s *selfQueryRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, s.maxQueryBytes); err != nil {
		return nil, err
	}
	plan, err := s.cfg.Planner.Plan(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("knowledge: self-query: %w", err)
	}
	if err := validateGenerated("self-query", "planned query", plan.Text, s.maxQueryBytes); err != nil {
		return nil, err
	}
	merged, err := mergeSelfQueryFilter(q.Filter, plan.Filter, s.allowedFilters, s.maxFilterEntries, s.maxFilterValueBytes)
	if err != nil {
		return nil, err
	}
	rq := q
	rq.Text = plan.Text
	rq.Filter = merged
	hits, err := s.cfg.Retriever.Retrieve(ctx, rq)
	if err != nil {
		return nil, fmt.Errorf("knowledge: self-query: %w", err)
	}
	for _, h := range hits {
		if err := validateHit(h, q.Principal); err != nil {
			return nil, err
		}
	}
	return hits, nil
}

func mergeSelfQueryFilter(existing, planned map[string]string, allowed map[string]struct{}, maxEntries, maxValueBytes int) (map[string]string, error) {
	if len(existing)+len(planned) > maxEntries {
		return nil, fmt.Errorf("%w: self-query produced %d filter entries in total, limit %d", ErrBudget, len(existing)+len(planned), maxEntries)
	}
	merged := make(map[string]string, len(existing)+len(planned))
	for key, value := range existing {
		merged[key] = value
	}
	for key, value := range planned {
		if key == "" {
			return nil, fmt.Errorf("%w: self-query: planner filter key is required", ErrInvalidQuery)
		}
		if len(key) > maxAllowedFilterNameBytes {
			return nil, fmt.Errorf("%w: self-query: planner filter key exceeds %d bytes", ErrInvalidQuery, maxAllowedFilterNameBytes)
		}
		if _, ok := allowed[key]; !ok {
			return nil, fmt.Errorf("%w: self-query: planner filter %q is not allowed", ErrInvalidQuery, key)
		}
		if _, exists := existing[key]; exists {
			return nil, fmt.Errorf("%w: self-query: planner filter %q collides with an application filter", ErrInvalidQuery, key)
		}
		if value == "" {
			return nil, fmt.Errorf("%w: self-query: planner filter %q value is required", ErrInvalidQuery, key)
		}
		if len(value) > maxValueBytes {
			return nil, fmt.Errorf("%w: self-query: planner filter %q value exceeds %d bytes", ErrBudget, key, maxValueBytes)
		}
		merged[key] = value
	}
	return merged, nil
}

// QueryRouter selects a route name for a query. The application implements it
// through a separate bounded Task or deterministic policy.
type QueryRouter interface {
	Route(ctx context.Context, query string) (string, error)
}

// RouteConfig configures the query-routing recipe.
type RouteConfig struct {
	Routes        map[string]Retriever
	Router        QueryRouter
	Default       string
	MaxQueryBytes int
}

// Route sends the query to the retriever selected by Router, falling back to
// Default when the returned route is unknown. Without Default an unknown route
// is rejected.
func Route(cfg RouteConfig) (Retriever, error) {
	if cfg.Router == nil {
		return nil, fmt.Errorf("%w: router is required", ErrInvalidConfig)
	}
	if len(cfg.Routes) == 0 {
		return nil, fmt.Errorf("%w: at least one route is required", ErrInvalidConfig)
	}
	maxQueryBytes, err := resolveLimit("max query bytes", cfg.MaxQueryBytes, defaultMaxQueryBytes)
	if err != nil {
		return nil, err
	}
	routes := make(map[string]Retriever, len(cfg.Routes))
	for name, r := range cfg.Routes {
		if name == "" {
			return nil, fmt.Errorf("%w: route name is required", ErrInvalidConfig)
		}
		if len(name) > maxRouteNameBytes {
			return nil, fmt.Errorf("%w: route name exceeds %d bytes", ErrInvalidConfig, maxRouteNameBytes)
		}
		if r == nil {
			return nil, fmt.Errorf("%w: route %q retriever is required", ErrInvalidConfig, name)
		}
		routes[name] = r
	}
	if cfg.Default != "" {
		if _, ok := routes[cfg.Default]; !ok {
			return nil, fmt.Errorf("%w: default route %q is not configured", ErrInvalidConfig, cfg.Default)
		}
	}
	return &routeRetriever{
		router:        cfg.Router,
		routes:        routes,
		defaultRoute:  cfg.Default,
		maxQueryBytes: maxQueryBytes,
	}, nil
}

type routeRetriever struct {
	router        QueryRouter
	routes        map[string]Retriever
	defaultRoute  string
	maxQueryBytes int
}

func (r *routeRetriever) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	if err := validateRecipeQuery(ctx, q.Text, r.maxQueryBytes); err != nil {
		return nil, err
	}
	name, err := r.router.Route(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("knowledge: route: %w", err)
	}
	if name == "" {
		return nil, fmt.Errorf("%w: route: router returned an empty route", ErrInvalidQuery)
	}
	if len(name) > maxRouteNameBytes {
		return nil, fmt.Errorf("%w: route: route name exceeds %d bytes", ErrInvalidQuery, maxRouteNameBytes)
	}
	chosen, ok := r.routes[name]
	if !ok {
		if r.defaultRoute == "" {
			return nil, fmt.Errorf("%w: route: unknown route %q", ErrInvalidQuery, name)
		}
		chosen = r.routes[r.defaultRoute]
	}
	hits, err := chosen.Retrieve(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("knowledge: route: %w", err)
	}
	for _, h := range hits {
		if err := validateHit(h, q.Principal); err != nil {
			return nil, err
		}
	}
	return hits, nil
}
