package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type p5KRetriever func(context.Context, knowledge.Query) ([]knowledge.Hit, error)

func (f p5KRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	return f(ctx, q)
}

type p5KRewriter func(context.Context, string) (string, error)

func (f p5KRewriter) Rewrite(ctx context.Context, q string) (string, error) { return f(ctx, q) }

type p5KExpander func(context.Context, string) ([]string, error)

func (f p5KExpander) Expand(ctx context.Context, q string) ([]string, error) { return f(ctx, q) }

type p5KPlanner func(context.Context, string) (knowledge.QueryPlan, error)

func (f p5KPlanner) Plan(ctx context.Context, q string) (knowledge.QueryPlan, error) {
	return f(ctx, q)
}

type p5KRouter func(context.Context, string) (string, error)

func (f p5KRouter) Route(ctx context.Context, q string) (string, error) { return f(ctx, q) }

type p5KCompressor func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error)

func (f p5KCompressor) Compress(ctx context.Context, q string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	return f(ctx, q, hits)
}

type p5KFetcher func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error)

func (f p5KFetcher) FetchParents(ctx context.Context, q knowledge.Query, ids []string) ([]knowledge.Hit, error) {
	return f(ctx, q, ids)
}

type p5KFollowup func(context.Context, string, []knowledge.Hit) (string, bool, error)

func (f p5KFollowup) NextQuery(ctx context.Context, q string, hits []knowledge.Hit) (string, bool, error) {
	return f(ctx, q, hits)
}

type p5KGrader func(context.Context, string, []knowledge.Hit) ([]string, error)

func (f p5KGrader) Grade(ctx context.Context, q string, hits []knowledge.Hit) ([]string, error) {
	return f(ctx, q, hits)
}

type p5KGraphExpander func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error)

func (f p5KGraphExpander) Expand(ctx context.Context, q string, seeds []knowledge.Hit) ([]knowledge.Hit, error) {
	return f(ctx, q, seeds)
}

type p5KEmbedder func(context.Context, string) ([]float32, error)

func (f p5KEmbedder) Embed(ctx context.Context, text string) ([]float32, error) { return f(ctx, text) }

type p5KResidual func(context.Context, string, []float32) (string, error)

func (f p5KResidual) QueryFromResidual(ctx context.Context, q string, residual []float32) (string, error) {
	return f(ctx, q, residual)
}

type p5KReranker func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error)

func (f p5KReranker) Rerank(ctx context.Context, q string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
	return f(ctx, q, hits)
}

func p5KPrincipal() gobellim.Principal {
	return gobellim.Principal{UserID: "u1", Tenant: "t1", Roles: []string{"reader"}}
}

func p5KQuery(text string) knowledge.Query {
	return knowledge.Query{Text: text, Collection: "kb", TopK: 5, Principal: p5KPrincipal()}
}

func p5KHit(id string, sens knowledge.Sensitivity, text string) knowledge.Hit {
	return knowledge.Hit{
		ChunkID: id, DocumentID: "doc-" + id, Version: "v1",
		TenantID: "t1", Text: text, Sensitivity: sens,
	}
}

func p5KHitIDs(hits []knowledge.Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.ChunkID)
	}
	return out
}

func p5KFind(hits []knowledge.Hit, id string) (knowledge.Hit, bool) {
	for _, h := range hits {
		if h.ChunkID == id {
			return h, true
		}
	}
	return knowledge.Hit{}, false
}

func p5KAssertQuery(t *testing.T, got, want knowledge.Query, wantText string) {
	t.Helper()
	if got.Text != wantText || got.Collection != want.Collection || got.TopK != want.TopK ||
		got.Principal.UserID != want.Principal.UserID || got.Principal.Tenant != want.Principal.Tenant ||
		strings.Join(got.Principal.Roles, ",") != strings.Join(want.Principal.Roles, ",") ||
		!maps.Equal(got.Filter, want.Filter) {
		t.Fatalf("query = %+v filter=%v, want only Text=%q changed from %+v filter=%v",
			got, got.Filter, wantText, want, want.Filter)
	}
}

func p5KAssertNoText(t *testing.T, hits []knowledge.Hit, marker string) {
	t.Helper()
	for _, h := range hits {
		if strings.Contains(h.Text, marker) {
			t.Fatalf("hit %q leaked marker text as sensitivity %v: %+v", h.ChunkID, h.Sensitivity, h)
		}
	}
}

func p5KPipeline(t *testing.T, r knowledge.Retriever, opts ...knowledge.Option) (*knowledge.Pipeline, *testkit.Recorder) {
	t.Helper()
	rec := &testkit.Recorder{}
	p, err := knowledge.NewPipeline(r, rec, opts...)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	return p, rec
}

func p5KAssertAuditNoRaw(t *testing.T, rec *testkit.Recorder, raw ...string) {
	t.Helper()
	data, err := json.Marshal(rec.Events())
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, s := range raw {
		if s != "" && strings.Contains(text, s) {
			t.Fatalf("audit events contain raw text marker")
		}
	}
}

type p5KBuilder struct {
	name  string
	build func(knowledge.Retriever) (knowledge.Retriever, error)
}

func p5KStopFollowup() p5KFollowup {
	return func(context.Context, string, []knowledge.Hit) (string, bool, error) { return "", false, nil }
}

func p5KRecipeBuilders() []p5KBuilder {
	return []p5KBuilder{
		{"MultiQuery", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.MultiQuery(knowledge.MultiQueryConfig{
				Retriever: r,
				Expander: p5KExpander(func(context.Context, string) ([]string, error) {
					return []string{"alt"}, nil
				}),
			})
		}},
		{"SelfQuery", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.SelfQuery(knowledge.SelfQueryConfig{
				Retriever: r,
				Planner: p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
					return knowledge.QueryPlan{Text: "planned"}, nil
				}),
			})
		}},
		{"Route", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.Route(knowledge.RouteConfig{
				Routes: map[string]knowledge.Retriever{"r": r},
				Router: p5KRouter(func(context.Context, string) (string, error) { return "r", nil }),
			})
		}},
		{"Compress", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.Compress(knowledge.CompressConfig{
				Retriever: r,
				Compressor: p5KCompressor(func(_ context.Context, _ string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
					return hits, nil
				}),
			})
		}},
		{"AutoMerge", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.AutoMerge(knowledge.AutoMergeConfig{
				Retriever: r,
				Fetcher: p5KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
					return nil, errors.New("fetcher must not be called")
				}),
			})
		}},
		{"Iterative", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.Iterative(knowledge.IterativeConfig{Retriever: r, Planner: p5KStopFollowup()})
		}},
		{"Corrective", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.Corrective(knowledge.CorrectiveConfig{
				Retriever: r,
				Grader: p5KGrader(func(_ context.Context, _ string, hits []knowledge.Hit) ([]string, error) {
					return p5KHitIDs(hits), nil
				}),
				Rewriter: p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil }),
			})
		}},
		{"Graph", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.Graph(knowledge.GraphConfig{
				Retriever: r,
				Expander: p5KGraphExpander(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
					return nil, nil
				}),
			})
		}},
		{"Hopfield", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.Hopfield(knowledge.HopfieldConfig{
				Retriever: r,
				Embedder:  p5KEmbedder(func(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil }),
				ResidualQueryer: p5KResidual(func(context.Context, string, []float32) (string, error) {
					return "next", nil
				}),
			})
		}},
	}
}

func TestP5InvalidHitsFailClosedForEveryNewRecipe(t *testing.T) {
	badHits := []struct {
		name string
		hit  knowledge.Hit
		want error
	}{
		{"foreign tenant", knowledge.Hit{ChunkID: "c", TenantID: "t2", Sensitivity: knowledge.Public, Text: "x"}, knowledge.ErrTenantMismatch},
		{"empty tenant", knowledge.Hit{ChunkID: "c", TenantID: "", Sensitivity: knowledge.Public, Text: "x"}, knowledge.ErrTenantMismatch},
		{"unclassified", knowledge.Hit{ChunkID: "c", TenantID: "t1", Sensitivity: knowledge.Unclassified, Text: "x"}, knowledge.ErrUnclassified},
		{"invalid sensitivity 99", knowledge.Hit{ChunkID: "c", TenantID: "t1", Sensitivity: knowledge.Sensitivity(99), Text: "x"}, knowledge.ErrUnclassified},
		{"invalid sensitivity max", knowledge.Hit{ChunkID: "c", TenantID: "t1", Sensitivity: knowledge.Sensitivity(255), Text: "x"}, knowledge.ErrUnclassified},
		{"empty chunk id", knowledge.Hit{ChunkID: "", TenantID: "t1", Sensitivity: knowledge.Public, Text: "x"}, knowledge.ErrInvalidQuery},
		{"foreign secret tenant", knowledge.Hit{ChunkID: "c", TenantID: "t2", Sensitivity: knowledge.Secret, Text: "x"}, knowledge.ErrTenantMismatch},
	}
	for _, b := range p5KRecipeBuilders() {
		for _, tc := range badHits {
			t.Run(b.name+"/"+tc.name, func(t *testing.T) {
				r, err := b.build(p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
					return []knowledge.Hit{tc.hit}, nil
				}))
				if err != nil {
					t.Fatalf("build: %v", err)
				}
				_, err = r.Retrieve(context.Background(), p5KQuery("original"))
				if !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
	}
}

func TestP5NilContextFailsClosed(t *testing.T) {
	valid := func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
	}
	for _, b := range p5KRecipeBuilders() {
		t.Run(b.name, func(t *testing.T) {
			r, err := b.build(p5KRetriever(valid))
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			var nilCtx context.Context
			if _, err := r.Retrieve(nilCtx, p5KQuery("original")); !errors.Is(err, knowledge.ErrInvalidQuery) {
				t.Fatalf("err = %v, want ErrInvalidQuery", err)
			}
		})
	}
}

func TestP5PortAndRetrieverErrorsWrapped(t *testing.T) {
	boom := errors.New("p5k port failure")
	ok := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
	})
	children := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{
			{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c1"},
			{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c2"},
		}, nil
	})
	cases := []struct {
		name    string
		wantErr string
		build   func() (knowledge.Retriever, error)
	}{
		{"MultiQuery expander", "knowledge: multi-query:", func() (knowledge.Retriever, error) {
			return knowledge.MultiQuery(knowledge.MultiQueryConfig{
				Retriever: ok,
				Expander: p5KExpander(func(context.Context, string) ([]string, error) {
					return nil, boom
				}),
			})
		}},
		{"SelfQuery planner", "knowledge: self-query:", func() (knowledge.Retriever, error) {
			return knowledge.SelfQuery(knowledge.SelfQueryConfig{
				Retriever: ok,
				Planner: p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
					return knowledge.QueryPlan{}, boom
				}),
			})
		}},
		{"Route router", "knowledge: route:", func() (knowledge.Retriever, error) {
			return knowledge.Route(knowledge.RouteConfig{
				Routes: map[string]knowledge.Retriever{"r": ok},
				Router: p5KRouter(func(context.Context, string) (string, error) { return "", boom }),
			})
		}},
		{"Compress compressor", "knowledge: compress:", func() (knowledge.Retriever, error) {
			return knowledge.Compress(knowledge.CompressConfig{
				Retriever: ok,
				Compressor: p5KCompressor(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
					return nil, boom
				}),
			})
		}},
		{"AutoMerge fetcher", "knowledge: auto-merge:", func() (knowledge.Retriever, error) {
			return knowledge.AutoMerge(knowledge.AutoMergeConfig{
				Retriever: children,
				Fetcher: p5KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
					return nil, boom
				}),
			})
		}},
		{"Iterative planner", "knowledge: iterative:", func() (knowledge.Retriever, error) {
			return knowledge.Iterative(knowledge.IterativeConfig{
				Retriever: ok,
				Planner: p5KFollowup(func(context.Context, string, []knowledge.Hit) (string, bool, error) {
					return "", false, boom
				}),
			})
		}},
		{"Corrective grader", "knowledge: corrective:", func() (knowledge.Retriever, error) {
			return knowledge.Corrective(knowledge.CorrectiveConfig{
				Retriever: ok,
				Grader: p5KGrader(func(context.Context, string, []knowledge.Hit) ([]string, error) {
					return nil, boom
				}),
				Rewriter: p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil }),
			})
		}},
		{"Corrective rewriter", "knowledge: corrective:", func() (knowledge.Retriever, error) {
			return knowledge.Corrective(knowledge.CorrectiveConfig{
				Retriever: ok,
				Grader: p5KGrader(func(context.Context, string, []knowledge.Hit) ([]string, error) {
					return nil, nil
				}),
				Rewriter: p5KRewriter(func(context.Context, string) (string, error) { return "", boom }),
			})
		}},
		{"Graph expander", "knowledge: graph:", func() (knowledge.Retriever, error) {
			return knowledge.Graph(knowledge.GraphConfig{
				Retriever: ok,
				Expander: p5KGraphExpander(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
					return nil, boom
				}),
			})
		}},
		{"Hopfield query embedder", "knowledge: hopfield:", func() (knowledge.Retriever, error) {
			return knowledge.Hopfield(knowledge.HopfieldConfig{
				Retriever:       ok,
				Embedder:        p5KEmbedder(func(context.Context, string) ([]float32, error) { return nil, boom }),
				ResidualQueryer: p5KResidual(func(context.Context, string, []float32) (string, error) { return "next", nil }),
			})
		}},
		{"Hopfield hit embedder", "knowledge: hopfield:", func() (knowledge.Retriever, error) {
			calls := 0
			return knowledge.Hopfield(knowledge.HopfieldConfig{
				Retriever: ok,
				Embedder: p5KEmbedder(func(context.Context, string) ([]float32, error) {
					calls++
					if calls == 1 {
						return []float32{1, 0}, nil
					}
					return nil, boom
				}),
				ResidualQueryer: p5KResidual(func(context.Context, string, []float32) (string, error) { return "next", nil }),
			})
		}},
		{"Hopfield residual queryer", "knowledge: hopfield:", func() (knowledge.Retriever, error) {
			return knowledge.Hopfield(knowledge.HopfieldConfig{
				Retriever: ok,
				Embedder: p5KEmbedder(func(_ context.Context, text string) ([]float32, error) {
					if text == "RAW-QUERY-MARKER" {
						return []float32{1, 0}, nil
					}
					return []float32{0, 1}, nil
				}),
				ResidualQueryer: p5KResidual(func(context.Context, string, []float32) (string, error) {
					return "", boom
				}),
			})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := tc.build()
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			_, err = r.Retrieve(context.Background(), p5KQuery("RAW-QUERY-MARKER"))
			if !errors.Is(err, boom) || err.Error() == boom.Error() {
				t.Fatalf("err = %v, want wrapped sentinel", err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want prefix %q", err.Error(), tc.wantErr)
			}
			if strings.Contains(err.Error(), "RAW-QUERY-MARKER") {
				t.Fatalf("error leaked raw query text: %v", err)
			}
		})
	}

	// Retriever errors are wrapped and never leak query text.
	for _, b := range p5KRecipeBuilders() {
		t.Run("retriever/"+b.name, func(t *testing.T) {
			r, err := b.build(p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return nil, boom
			}))
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			_, err = r.Retrieve(context.Background(), p5KQuery("RAW-QUERY-MARKER"))
			if !errors.Is(err, boom) || err.Error() == boom.Error() {
				t.Fatalf("err = %v, want wrapped sentinel", err)
			}
			if strings.Contains(err.Error(), "RAW-QUERY-MARKER") {
				t.Fatalf("retriever error leaked raw query text: %v", err)
			}
		})
	}
}

func TestP5SecretsNeverReachPortsOrLeak(t *testing.T) {
	const secretText = "P5K-TOP-SECRET-TEXT"
	const queryText = "P5K-RAW-QUERY-TEXT"
	secretHit := func(id string) knowledge.Hit {
		return p5KHit(id, knowledge.Secret, secretText)
	}
	publicHit := func(id string) knowledge.Hit {
		return p5KHit(id, knowledge.Public, "public-"+id)
	}
	q := p5KQuery(queryText)

	t.Run("MultiQuery", func(t *testing.T) {
		var seen string
		r, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return []knowledge.Hit{publicHit("a"), secretHit("sec")}, nil
			}),
			Expander: p5KExpander(func(_ context.Context, text string) ([]string, error) {
				seen = text
				return []string{"alt"}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(seen, secretText) {
			t.Fatalf("expander received secret text")
		}
		p, rec := p5KPipeline(t, r)
		res, err := p.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range res.Context.Blocks {
			if strings.Contains(block.Text, secretText) {
				t.Fatalf("secret text reached model context: %+v", block)
			}
		}
		for _, c := range res.Citations {
			if c.ChunkID == "sec" {
				t.Fatalf("secret citation leaked: %+v", c)
			}
		}
		p5KAssertAuditNoRaw(t, rec, secretText, queryText)
	})

	t.Run("SelfQuery", func(t *testing.T) {
		var seen string
		r, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return []knowledge.Hit{publicHit("a"), secretHit("sec")}, nil
			}),
			Planner: p5KPlanner(func(_ context.Context, text string) (knowledge.QueryPlan, error) {
				seen = text
				return knowledge.QueryPlan{Text: "planned"}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(seen, secretText) {
			t.Fatalf("planner received secret text")
		}
		p, rec := p5KPipeline(t, r)
		res, err := p.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range res.Context.Blocks {
			if strings.Contains(block.Text, secretText) {
				t.Fatalf("secret text reached model context: %+v", block)
			}
		}
		p5KAssertAuditNoRaw(t, rec, secretText, queryText)
	})

	t.Run("Route", func(t *testing.T) {
		var seen string
		route := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			return []knowledge.Hit{publicHit("a"), secretHit("sec")}, nil
		})
		r, err := knowledge.Route(knowledge.RouteConfig{
			Routes: map[string]knowledge.Retriever{"r": route},
			Router: p5KRouter(func(_ context.Context, text string) (string, error) {
				seen = text
				return "r", nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(seen, secretText) {
			t.Fatalf("router received secret text")
		}
		p, rec := p5KPipeline(t, r)
		res, err := p.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range res.Context.Blocks {
			if strings.Contains(block.Text, secretText) {
				t.Fatalf("secret text reached model context: %+v", block)
			}
		}
		p5KAssertAuditNoRaw(t, rec, secretText, queryText)
	})

	t.Run("Compress", func(t *testing.T) {
		var got []knowledge.Hit
		r, err := knowledge.Compress(knowledge.CompressConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return []knowledge.Hit{publicHit("a"), secretHit("sec")}, nil
			}),
			Compressor: p5KCompressor(func(_ context.Context, _ string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
				got = append([]knowledge.Hit(nil), hits...)
				return hits, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if ids := p5KHitIDs(got); len(ids) != 1 || ids[0] != "a" {
			t.Fatalf("compressor input = %v, want [a]", ids)
		}
		p5KAssertNoText(t, got, secretText)
		p5KAssertNoText(t, out, secretText)
		if _, ok := p5KFind(out, "sec"); ok {
			t.Fatalf("secret hit returned by Compress")
		}
	})

	t.Run("AutoMerge", func(t *testing.T) {
		var gotIDs []string
		var gotQ knowledge.Query
		children := []knowledge.Hit{
			{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c1"},
			{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Secret, Text: secretText},
		}
		r, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return children, nil
			}),
			Fetcher: p5KFetcher(func(_ context.Context, q knowledge.Query, ids []string) ([]knowledge.Hit, error) {
				gotQ = q
				gotIDs = append([]string(nil), ids...)
				return []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "parent"}}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(gotIDs) != 1 || gotIDs[0] != "p1" {
			t.Fatalf("fetcher ids = %v, want [p1]", gotIDs)
		}
		if strings.Contains(gotQ.Text, secretText) {
			t.Fatalf("fetcher query leaked secret text")
		}
		parent, ok := p5KFind(out, "p1")
		if !ok || parent.Sensitivity != knowledge.Secret {
			t.Fatalf("parent = %+v ok=%v, want Secret (worst child)", parent, ok)
		}
		p, rec := p5KPipeline(t, p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			return out, nil
		}))
		res, err := p.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range res.Context.Blocks {
			if strings.Contains(block.Text, secretText) {
				t.Fatalf("secret parent text reached context: %+v", block)
			}
		}
		p5KAssertAuditNoRaw(t, rec, secretText, queryText)
	})

	t.Run("Iterative", func(t *testing.T) {
		var seenIDs []string
		r, err := knowledge.Iterative(knowledge.IterativeConfig{
			Retriever: p5KRetriever(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
				if q.Text == queryText {
					return []knowledge.Hit{publicHit("a"), secretHit("sec")}, nil
				}
				return []knowledge.Hit{publicHit("b"), secretHit("sec2")}, nil
			}),
			Planner: p5KFollowup(func(_ context.Context, _ string, hits []knowledge.Hit) (string, bool, error) {
				seenIDs = append(seenIDs, p5KHitIDs(hits)...)
				p5KAssertNoText(t, hits, secretText)
				if len(seenIDs) == 1 {
					return "followup", true, nil
				}
				return "", false, nil
			}),
			MaxHops: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range seenIDs {
			if id == "sec" || id == "sec2" {
				t.Fatalf("planner saw secret hit id %q", id)
			}
		}
		p5KAssertNoText(t, out, secretText)
		if _, ok := p5KFind(out, "sec"); ok {
			t.Fatalf("secret hit returned by Iterative")
		}
	})

	t.Run("Corrective", func(t *testing.T) {
		var graderIDs []string
		r, err := knowledge.Corrective(knowledge.CorrectiveConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return []knowledge.Hit{publicHit("a"), secretHit("sec")}, nil
			}),
			Grader: p5KGrader(func(_ context.Context, _ string, hits []knowledge.Hit) ([]string, error) {
				graderIDs = p5KHitIDs(hits)
				p5KAssertNoText(t, hits, secretText)
				return []string{"a"}, nil
			}),
			Rewriter: p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range graderIDs {
			if id == "sec" {
				t.Fatalf("grader saw secret hit id")
			}
		}
		p5KAssertNoText(t, out, secretText)
		if _, ok := p5KFind(out, "sec"); ok {
			t.Fatalf("secret hit returned by Corrective")
		}
	})

	t.Run("Graph", func(t *testing.T) {
		var seedIDs []string
		r, err := knowledge.Graph(knowledge.GraphConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return []knowledge.Hit{publicHit("a"), secretHit("sec")}, nil
			}),
			Expander: p5KGraphExpander(func(_ context.Context, _ string, seeds []knowledge.Hit) ([]knowledge.Hit, error) {
				seedIDs = p5KHitIDs(seeds)
				p5KAssertNoText(t, seeds, secretText)
				return []knowledge.Hit{publicHit("c"), secretHit("sec2")}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(seedIDs) != 1 || seedIDs[0] != "a" {
			t.Fatalf("expander seeds = %v, want [a]", seedIDs)
		}
		p5KAssertNoText(t, out, secretText)
		for _, id := range []string{"sec", "sec2"} {
			if _, ok := p5KFind(out, id); ok {
				t.Fatalf("secret hit %s returned by Graph", id)
			}
		}
	})

	t.Run("Hopfield", func(t *testing.T) {
		var embedded []string
		var residualSeen []float32
		vecs := map[string][]float32{
			queryText:   {1, 0},
			"public-a":  {0, 1},
			"public-b":  {0, 1},
			secretText:  {0, 1},
			"unused":    {0, 1},
			"unused-v2": {0, 1},
		}
		r, err := knowledge.Hopfield(knowledge.HopfieldConfig{
			Retriever: p5KRetriever(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
				if q.Text == queryText {
					return []knowledge.Hit{publicHit("a"), secretHit("sec")}, nil
				}
				return []knowledge.Hit{publicHit("b"), secretHit("sec2")}, nil
			}),
			Embedder: p5KEmbedder(func(_ context.Context, text string) ([]float32, error) {
				embedded = append(embedded, text)
				return vecs[text], nil
			}),
			ResidualQueryer: p5KResidual(func(_ context.Context, text string, residual []float32) (string, error) {
				if strings.Contains(text, secretText) {
					t.Fatalf("residual queryer received secret query text")
				}
				residualSeen = append([]float32(nil), residual...)
				return "followup", nil
			}),
			MaxHops: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range embedded {
			if strings.Contains(text, secretText) {
				t.Fatalf("embedder received secret text")
			}
		}
		for _, f := range residualSeen {
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				t.Fatalf("residual queryer received non-finite value %v", f)
			}
		}
		p5KAssertNoText(t, out, secretText)
		for _, id := range []string{"sec", "sec2"} {
			if _, ok := p5KFind(out, id); ok {
				t.Fatalf("secret hit %s returned by Hopfield", id)
			}
		}
	})
}

func TestP5PortTamperingIsRejectedOrIgnored(t *testing.T) {
	q := p5KQuery("original")

	t.Run("Compress keeps original fields and metadata", func(t *testing.T) {
		source := gobellim.SourceRef{Kind: "doc", ID: "d-a"}
		hits := []knowledge.Hit{{
			ChunkID: "a", DocumentID: "d-a", Version: "v2", TenantID: "t1",
			Text: "original A", Source: source, Sensitivity: knowledge.Internal,
			Score: 0.9, Metadata: map[string]string{"k": "v"}, ParentID: "p-a",
		}}
		r, err := knowledge.Compress(knowledge.CompressConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return hits, nil }),
			Compressor: p5KCompressor(func(_ context.Context, _ string, in []knowledge.Hit) ([]knowledge.Hit, error) {
				in[0].Text = "compressed A"
				in[0].TenantID = "t2"
				in[0].Sensitivity = knowledge.Public
				in[0].Source = gobellim.SourceRef{Kind: "evil"}
				in[0].Score = 99
				in[0].Metadata = map[string]string{"evil": "yes"}
				return []knowledge.Hit{in[0]}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 1 {
			t.Fatalf("len(out) = %d", len(out))
		}
		got := out[0]
		if got.Text != "compressed A" || got.TenantID != "t1" || got.Sensitivity != knowledge.Internal ||
			got.Source != source || got.Score != 0.9 || got.Metadata["k"] != "v" || len(got.Metadata) != 1 {
			t.Fatalf("output fields = %+v, want original fields except Text", got)
		}
		if hits[0].Metadata["k"] != "v" || len(hits[0].Metadata) != 1 {
			t.Fatalf("compressor mutated retriever metadata: %v", hits[0].Metadata)
		}
	})

	t.Run("Compress rejects malformed output", func(t *testing.T) {
		base := []knowledge.Hit{p5KHit("a", knowledge.Public, "A"), p5KHit("b", knowledge.Internal, "B")}
		cases := []struct {
			name   string
			output []knowledge.Hit
			want   error
		}{
			{"unknown", []knowledge.Hit{{ChunkID: "z", Text: "Z"}}, knowledge.ErrInvalidQuery},
			{"duplicate", []knowledge.Hit{{ChunkID: "a", Text: "A"}, {ChunkID: "a", Text: "A2"}}, knowledge.ErrInvalidQuery},
			{"empty text", []knowledge.Hit{{ChunkID: "a", Text: ""}}, knowledge.ErrInvalidQuery},
			{"whitespace text", []knowledge.Hit{{ChunkID: "a", Text: " \t\n"}}, knowledge.ErrInvalidQuery},
			{"unicode whitespace", []knowledge.Hit{{ChunkID: "a", Text: "\u00a0\u2003"}}, knowledge.ErrInvalidQuery},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r, err := knowledge.Compress(knowledge.CompressConfig{
					Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return base, nil }),
					Compressor: p5KCompressor(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
						return tc.output, nil
					}),
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
	})

	t.Run("Pipeline reranker keeps original fields", func(t *testing.T) {
		hits := []knowledge.Hit{
			{ChunkID: "c1", TenantID: "t1", Sensitivity: knowledge.Internal, Text: "first", Source: gobellim.SourceRef{Kind: "doc", ID: "1"}, Score: 0.5},
			{ChunkID: "c2", TenantID: "t1", Sensitivity: knowledge.Public, Text: "second", Source: gobellim.SourceRef{Kind: "doc", ID: "2"}, Score: 0.4},
		}
		reranker := p5KReranker(func(_ context.Context, _ string, in []knowledge.Hit) ([]knowledge.Hit, error) {
			out := make([]knowledge.Hit, 0, len(in))
			for i := len(in) - 1; i >= 0; i-- {
				tampered := in[i]
				tampered.Text = "TAMPERED"
				tampered.TenantID = "t2"
				tampered.Sensitivity = knowledge.Public
				tampered.Source = gobellim.SourceRef{Kind: "evil"}
				tampered.Score = -1
				out = append(out, tampered)
			}
			return out, nil
		})
		p, _ := p5KPipeline(t, p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			return hits, nil
		}), knowledge.WithReranker(reranker))
		res, err := p.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Context.Blocks) != 2 {
			t.Fatalf("blocks = %d", len(res.Context.Blocks))
		}
		if res.Context.Blocks[0].Text != "second" || res.Context.Blocks[0].Sensitivity != gobellim.Public ||
			res.Context.Blocks[1].Text != "first" || res.Context.Blocks[1].Sensitivity != gobellim.Internal {
			t.Fatalf("blocks = %+v, want reordered originals", res.Context.Blocks)
		}
		if res.Context.Blocks[0].Source.ID != "2" || res.Context.Blocks[1].Source.ID != "1" {
			t.Fatalf("sources = %+v, want original", res.Context.Blocks)
		}
	})

	t.Run("Pipeline reranker unknown and duplicate ids fail", func(t *testing.T) {
		hits := []knowledge.Hit{p5KHit("c1", knowledge.Public, "first"), p5KHit("c2", knowledge.Public, "second")}
		outs := []struct {
			name string
			out  func([]knowledge.Hit) []knowledge.Hit
		}{
			{"unknown", func(in []knowledge.Hit) []knowledge.Hit {
				return append(in, p5KHit("nope", knowledge.Public, "x"))
			}},
			{"duplicate", func(in []knowledge.Hit) []knowledge.Hit { return []knowledge.Hit{in[0], in[0]} }},
		}
		for _, tc := range outs {
			t.Run(tc.name, func(t *testing.T) {
				p, _ := p5KPipeline(t, p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
					return hits, nil
				}), knowledge.WithReranker(p5KReranker(func(_ context.Context, _ string, in []knowledge.Hit) ([]knowledge.Hit, error) {
					return tc.out(in), nil
				})))
				if _, err := p.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrRerank) {
					t.Fatalf("err = %v, want ErrRerank", err)
				}
			})
		}
	})

	t.Run("ParentChild fetcher cannot inject or downgrade", func(t *testing.T) {
		children := []knowledge.Hit{
			{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Internal, Text: "c1"},
			{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Secret, Text: "c2"},
		}
		var gotIDs []string
		r, err := knowledge.ParentChild(knowledge.ParentChildConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return children, nil }),
			Fetcher: p5KFetcher(func(_ context.Context, _ knowledge.Query, ids []string) ([]knowledge.Hit, error) {
				gotIDs = append([]string(nil), ids...)
				return []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "parent"}}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(gotIDs) != 1 || gotIDs[0] != "p1" {
			t.Fatalf("fetcher ids = %v", gotIDs)
		}
		if len(out) != 1 || out[0].Sensitivity != knowledge.Secret {
			t.Fatalf("out = %+v, want Secret parent (never downgraded)", out)
		}
	})

	t.Run("AutoMerge fetcher unknown duplicate foreign unclassified", func(t *testing.T) {
		children := []knowledge.Hit{
			{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c1"},
			{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c2"},
		}
		cases := []struct {
			name    string
			parents []knowledge.Hit
			want    error
		}{
			{"missing", nil, knowledge.ErrInvalidQuery},
			{"unknown", []knowledge.Hit{{ChunkID: "p9", TenantID: "t1", Sensitivity: knowledge.Public, Text: "x"}}, knowledge.ErrInvalidQuery},
			{"duplicate", []knowledge.Hit{
				{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "a"},
				{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "b"},
			}, knowledge.ErrInvalidQuery},
			{"foreign tenant", []knowledge.Hit{{ChunkID: "p1", TenantID: "t2", Sensitivity: knowledge.Public, Text: "x"}}, knowledge.ErrTenantMismatch},
			{"unclassified", []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Unclassified, Text: "x"}}, knowledge.ErrUnclassified},
			{"empty parent id", []knowledge.Hit{{ChunkID: "", TenantID: "t1", Sensitivity: knowledge.Public, Text: "x"}}, knowledge.ErrInvalidQuery},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{
					Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return children, nil }),
					Fetcher: p5KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
						return tc.parents, nil
					}),
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
	})
}

func TestP5ConfigValidationAndZeroDefaults(t *testing.T) {
	okR := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil })
	okE := p5KExpander(func(context.Context, string) ([]string, error) { return []string{"alt"}, nil })
	okP := p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
		return knowledge.QueryPlan{Text: "planned"}, nil
	})
	okRouter := p5KRouter(func(context.Context, string) (string, error) { return "r", nil })
	okC := p5KCompressor(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) { return nil, nil })
	okF := p5KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) { return nil, nil })
	okFollow := p5KStopFollowup()
	okG := p5KGrader(func(context.Context, string, []knowledge.Hit) ([]string, error) { return nil, nil })
	okRW := p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil })
	okGE := p5KGraphExpander(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) { return nil, nil })
	okEmb := p5KEmbedder(func(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil })
	okRes := p5KResidual(func(context.Context, string, []float32) (string, error) { return "next", nil })
	oneRoute := map[string]knowledge.Retriever{"r": okR}

	cases := []struct {
		name  string
		build func() error
	}{
		{"MultiQuery nil retriever", func() error { _, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{Expander: okE}); return err }},
		{"MultiQuery nil expander", func() error { _, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{Retriever: okR}); return err }},
		{"MultiQuery negative rrf", func() error {
			_, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{Retriever: okR, Expander: okE, RRFK: -1})
			return err
		}},
		{"MultiQuery negative max queries", func() error {
			_, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{Retriever: okR, Expander: okE, MaxQueries: -1})
			return err
		}},
		{"MultiQuery negative query bytes", func() error {
			_, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{Retriever: okR, Expander: okE, MaxQueryBytes: -1})
			return err
		}},
		{"SelfQuery nil retriever", func() error { _, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{Planner: okP}); return err }},
		{"SelfQuery nil planner", func() error { _, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{Retriever: okR}); return err }},
		{"SelfQuery empty allowed filter", func() error {
			_, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{Retriever: okR, Planner: okP, AllowedFilters: []string{""}})
			return err
		}},
		{"SelfQuery duplicate allowed", func() error {
			_, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{Retriever: okR, Planner: okP, AllowedFilters: []string{"a", "a"}})
			return err
		}},
		{"SelfQuery long allowed", func() error {
			_, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{Retriever: okR, Planner: okP, AllowedFilters: []string{strings.Repeat("a", 65)}})
			return err
		}},
		{"SelfQuery negative query bytes", func() error {
			_, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{Retriever: okR, Planner: okP, MaxQueryBytes: -1})
			return err
		}},
		{"SelfQuery negative filter entries", func() error {
			_, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{Retriever: okR, Planner: okP, MaxFilterEntries: -1})
			return err
		}},
		{"SelfQuery negative filter value bytes", func() error {
			_, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{Retriever: okR, Planner: okP, MaxFilterValueBytes: -1})
			return err
		}},
		{"Route nil router", func() error { _, err := knowledge.Route(knowledge.RouteConfig{Routes: oneRoute}); return err }},
		{"Route no routes", func() error { _, err := knowledge.Route(knowledge.RouteConfig{Router: okRouter}); return err }},
		{"Route nil retriever", func() error {
			_, err := knowledge.Route(knowledge.RouteConfig{Routes: map[string]knowledge.Retriever{"r": nil}, Router: okRouter})
			return err
		}},
		{"Route empty name", func() error {
			_, err := knowledge.Route(knowledge.RouteConfig{Routes: map[string]knowledge.Retriever{"": okR}, Router: okRouter})
			return err
		}},
		{"Route long name", func() error {
			_, err := knowledge.Route(knowledge.RouteConfig{Routes: map[string]knowledge.Retriever{strings.Repeat("r", 129): okR}, Router: okRouter})
			return err
		}},
		{"Route missing default", func() error {
			_, err := knowledge.Route(knowledge.RouteConfig{Routes: oneRoute, Router: okRouter, Default: "missing"})
			return err
		}},
		{"Route negative query bytes", func() error {
			_, err := knowledge.Route(knowledge.RouteConfig{Routes: oneRoute, Router: okRouter, MaxQueryBytes: -1})
			return err
		}},
		{"Compress nil retriever", func() error { _, err := knowledge.Compress(knowledge.CompressConfig{Compressor: okC}); return err }},
		{"Compress nil compressor", func() error { _, err := knowledge.Compress(knowledge.CompressConfig{Retriever: okR}); return err }},
		{"Compress negative max hits", func() error {
			_, err := knowledge.Compress(knowledge.CompressConfig{Retriever: okR, Compressor: okC, MaxHits: -1})
			return err
		}},
		{"Compress negative max bytes", func() error {
			_, err := knowledge.Compress(knowledge.CompressConfig{Retriever: okR, Compressor: okC, MaxContextBytes: -1})
			return err
		}},
		{"AutoMerge nil retriever", func() error { _, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{Fetcher: okF}); return err }},
		{"AutoMerge nil fetcher", func() error { _, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{Retriever: okR}); return err }},
		{"AutoMerge negative min children", func() error {
			_, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{Retriever: okR, Fetcher: okF, MinChildren: -1})
			return err
		}},
		{"AutoMerge negative max parents", func() error {
			_, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{Retriever: okR, Fetcher: okF, MaxParents: -1})
			return err
		}},
		{"AutoMerge negative max parent bytes", func() error {
			_, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{Retriever: okR, Fetcher: okF, MaxParentBytes: -1})
			return err
		}},
		{"Iterative nil retriever", func() error { _, err := knowledge.Iterative(knowledge.IterativeConfig{Planner: okFollow}); return err }},
		{"Iterative nil planner", func() error { _, err := knowledge.Iterative(knowledge.IterativeConfig{Retriever: okR}); return err }},
		{"Iterative negative hops", func() error {
			_, err := knowledge.Iterative(knowledge.IterativeConfig{Retriever: okR, Planner: okFollow, MaxHops: -1})
			return err
		}},
		{"Iterative negative rrf", func() error {
			_, err := knowledge.Iterative(knowledge.IterativeConfig{Retriever: okR, Planner: okFollow, RRFK: -1})
			return err
		}},
		{"Iterative negative query bytes", func() error {
			_, err := knowledge.Iterative(knowledge.IterativeConfig{Retriever: okR, Planner: okFollow, MaxQueryBytes: -1})
			return err
		}},
		{"Corrective nil retriever", func() error {
			_, err := knowledge.Corrective(knowledge.CorrectiveConfig{Grader: okG, Rewriter: okRW})
			return err
		}},
		{"Corrective nil grader", func() error {
			_, err := knowledge.Corrective(knowledge.CorrectiveConfig{Retriever: okR, Rewriter: okRW})
			return err
		}},
		{"Corrective nil rewriter", func() error {
			_, err := knowledge.Corrective(knowledge.CorrectiveConfig{Retriever: okR, Grader: okG})
			return err
		}},
		{"Corrective negative min relevant", func() error {
			_, err := knowledge.Corrective(knowledge.CorrectiveConfig{Retriever: okR, Grader: okG, Rewriter: okRW, MinRelevant: -1})
			return err
		}},
		{"Corrective negative retries", func() error {
			_, err := knowledge.Corrective(knowledge.CorrectiveConfig{Retriever: okR, Grader: okG, Rewriter: okRW, MaxRetries: -1})
			return err
		}},
		{"Corrective negative query bytes", func() error {
			_, err := knowledge.Corrective(knowledge.CorrectiveConfig{Retriever: okR, Grader: okG, Rewriter: okRW, MaxQueryBytes: -1})
			return err
		}},
		{"Graph nil retriever", func() error { _, err := knowledge.Graph(knowledge.GraphConfig{Expander: okGE}); return err }},
		{"Graph nil expander", func() error { _, err := knowledge.Graph(knowledge.GraphConfig{Retriever: okR}); return err }},
		{"Graph negative rrf", func() error {
			_, err := knowledge.Graph(knowledge.GraphConfig{Retriever: okR, Expander: okGE, RRFK: -1})
			return err
		}},
		{"Graph negative max expanded", func() error {
			_, err := knowledge.Graph(knowledge.GraphConfig{Retriever: okR, Expander: okGE, MaxExpanded: -1})
			return err
		}},
		{"Hopfield nil retriever", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Embedder: okEmb, ResidualQueryer: okRes})
			return err
		}},
		{"Hopfield nil embedder", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, ResidualQueryer: okRes})
			return err
		}},
		{"Hopfield nil queryer", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb})
			return err
		}},
		{"Hopfield negative hops", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, MaxHops: -1})
			return err
		}},
		{"Hopfield negative rrf", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, RRFK: -1})
			return err
		}},
		{"Hopfield negative query bytes", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, MaxQueryBytes: -1})
			return err
		}},
		{"Hopfield negative threshold", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, ResidualThreshold: -0.1})
			return err
		}},
		{"Hopfield NaN threshold", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, ResidualThreshold: math.NaN()})
			return err
		}},
		{"Hopfield Inf threshold", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, ResidualThreshold: math.Inf(1)})
			return err
		}},
		{"Hopfield negative beta", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, Beta: -0.1})
			return err
		}},
		{"Hopfield NaN beta", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, Beta: math.NaN()})
			return err
		}},
		{"Hopfield Inf beta", func() error {
			_, err := knowledge.Hopfield(knowledge.HopfieldConfig{Retriever: okR, Embedder: okEmb, ResidualQueryer: okRes, Beta: math.Inf(-1)})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.build(); !errors.Is(err, knowledge.ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}

	t.Run("Pipeline config", func(t *testing.T) {
		ok := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil })
		for _, tc := range []struct {
			name string
			opts []knowledge.Option
		}{
			{"nil retriever", nil},
			{"nil option", []knowledge.Option{nil}},
			{"nil reranker", []knowledge.Option{knowledge.WithReranker(nil)}},
			{"negative topk", []knowledge.Option{knowledge.WithTopK(-1)}},
			{"large topk", []knowledge.Option{knowledge.WithTopK(51)}},
			{"zero context bytes", []knowledge.Option{knowledge.WithMaxContextBytes(0)}},
			{"negative context bytes", []knowledge.Option{knowledge.WithMaxContextBytes(-1)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var err error
				if tc.name == "nil retriever" {
					_, err = knowledge.NewPipeline(nil, testkit.DiscardAudit())
				} else {
					_, err = knowledge.NewPipeline(ok, testkit.DiscardAudit(), tc.opts...)
				}
				if !errors.Is(err, knowledge.ErrInvalidConfig) {
					t.Fatalf("err = %v, want ErrInvalidConfig", err)
				}
			})
		}
		if _, err := knowledge.NewPipeline(ok, nil); !errors.Is(err, knowledge.ErrInvalidConfig) {
			t.Fatalf("nil sink err = %v, want ErrInvalidConfig", err)
		}
	})
}

func TestP5StrictGeneratedBudgets(t *testing.T) {
	q := p5KQuery("original")
	okR := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
	})

	t.Run("MultiQuery defaults and bounds", func(t *testing.T) {
		var calls int
		retr := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			calls++
			return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
		})
		for _, tc := range []struct {
			name      string
			expanded  []string
			maxQ      int
			maxBytes  int
			want      error
			wantCalls int
		}{
			{"default four", []string{"q1", "q2", "q3", "q4"}, 0, 0, nil, 4},
			{"five exceeds default", []string{"q1", "q2", "q3", "q4", "q5"}, 0, 0, knowledge.ErrBudget, 0},
			{"empty", []string{""}, 0, 0, knowledge.ErrInvalidQuery, 0},
			{"whitespace", []string{" \t\n"}, 0, 0, knowledge.ErrInvalidQuery, 0},
			{"unicode whitespace", []string{"\u00a0\u2003"}, 0, 0, knowledge.ErrInvalidQuery, 0},
			{"oversized", []string{strings.Repeat("x", 2049)}, 0, 0, knowledge.ErrBudget, 0},
			{"exact max bytes", []string{strings.Repeat("x", 2048)}, 0, 0, nil, 1},
			{"exact max queries", []string{"q1", "q2"}, 2, 0, nil, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls = 0
				r, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
					Retriever: retr,
					Expander: p5KExpander(func(context.Context, string) ([]string, error) {
						return tc.expanded, nil
					}),
					MaxQueries:    tc.maxQ,
					MaxQueryBytes: tc.maxBytes,
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = r.Retrieve(context.Background(), q)
				if tc.want == nil && err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
				if calls != tc.wantCalls {
					t.Fatalf("retriever calls = %d, want %d", calls, tc.wantCalls)
				}
			})
		}
	})

	t.Run("SelfQuery defaults and bounds", func(t *testing.T) {
		var got knowledge.Query
		retr := p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
			got = rq
			return nil, nil
		})
		plan := func(text string, filter map[string]string) (knowledge.Retriever, error) {
			return knowledge.SelfQuery(knowledge.SelfQueryConfig{
				Retriever: retr,
				Planner: p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
					return knowledge.QueryPlan{Text: text, Filter: filter}, nil
				}),
				AllowedFilters: []string{"k", "lang", "year", "tenant_id"},
			})
		}
		for _, tc := range []struct {
			name   string
			text   string
			filter map[string]string
			want   error
		}{
			{"blank planned query", "   ", nil, knowledge.ErrInvalidQuery},
			{"unicode whitespace planned query", "\u00a0", nil, knowledge.ErrInvalidQuery},
			{"oversized planned query", strings.Repeat("x", 2049), nil, knowledge.ErrBudget},
			{"exact planned query", strings.Repeat("x", 2048), nil, nil},
			{"value empty", "planned", map[string]string{"k": ""}, knowledge.ErrInvalidQuery},
			{"value exact", "planned", map[string]string{"k": strings.Repeat("v", 1024)}, nil},
			{"value oversized", "planned", map[string]string{"k": strings.Repeat("v", 1025)}, knowledge.ErrBudget},
			{"disallowed filter", "planned", map[string]string{"other": "v"}, knowledge.ErrInvalidQuery},
			{"eight filters default", "planned", map[string]string{"k": "1", "lang": "2", "year": "3", "tenant_id": "4"}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, err := plan(tc.text, tc.filter)
				if err != nil {
					t.Fatal(err)
				}
				_, err = r.Retrieve(context.Background(), q)
				if tc.want == nil && err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
		entries9 := map[string]string{}
		for i := 0; i < 9; i++ {
			entries9["k"+string(rune('a'+i))] = "v"
		}
		allowed := make([]string, 0, 9)
		for k := range entries9 {
			allowed = append(allowed, k)
		}
		r, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
			Retriever:      retr,
			AllowedFilters: allowed,
			Planner: p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
				return knowledge.QueryPlan{Text: "planned", Filter: entries9}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrBudget) {
			t.Fatalf("nine filters err = %v, want ErrBudget", err)
		}

		// Collision with an application-owned filter is rejected.
		for _, value := range []string{"same", "different"} {
			r, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
				Retriever:      retr,
				AllowedFilters: []string{"k"},
				Planner: p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
					return knowledge.QueryPlan{Text: "planned", Filter: map[string]string{"k": value}}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			withFilter := q
			withFilter.Filter = map[string]string{"k": "same"}
			if _, err := r.Retrieve(context.Background(), withFilter); !errors.Is(err, knowledge.ErrInvalidQuery) {
				t.Fatalf("collision value %q err = %v, want ErrInvalidQuery", value, err)
			}
		}
		_ = got
	})

	t.Run("Route bounds and fail-closed", func(t *testing.T) {
		rCalled := 0
		route := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			rCalled++
			return nil, nil
		})
		for _, tc := range []struct {
			name    string
			route   string
			def     string
			want    error
			wantRun int
		}{
			{"empty", "", "", knowledge.ErrInvalidQuery, 0},
			{"whitespace", "   ", "", knowledge.ErrInvalidQuery, 0},
			{"long", strings.Repeat("r", 129), "", knowledge.ErrInvalidQuery, 0},
			{"unknown no default", "missing", "", knowledge.ErrInvalidQuery, 0},
			{"unknown with default", "missing", "r", nil, 1},
			{"sql-like unknown no default", "r'; DROP TABLE x; --", "", knowledge.ErrInvalidQuery, 0},
			{"sql-like unknown default", "../../etc/passwd", "r", nil, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rCalled = 0
				cfg := knowledge.RouteConfig{
					Routes:  map[string]knowledge.Retriever{"r": route},
					Router:  p5KRouter(func(context.Context, string) (string, error) { return tc.route, nil }),
					Default: tc.def,
				}
				r, err := knowledge.Route(cfg)
				if err != nil {
					t.Fatal(err)
				}
				_, err = r.Retrieve(context.Background(), q)
				if tc.want == nil && err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
				if rCalled != tc.wantRun {
					t.Fatalf("route retriever calls = %d, want %d", rCalled, tc.wantRun)
				}
			})
		}
	})

	t.Run("Compress output budgets", func(t *testing.T) {
		base := []knowledge.Hit{p5KHit("a", knowledge.Public, "AAAA"), p5KHit("b", knowledge.Public, "BBBB")}
		for _, tc := range []struct {
			name     string
			out      []knowledge.Hit
			maxHits  int
			maxBytes int
			want     error
		}{
			{"max hits exceeded", []knowledge.Hit{{ChunkID: "a", Text: "A"}, {ChunkID: "b", Text: "B"}}, 1, 0, knowledge.ErrBudget},
			{"bytes exceeded", []knowledge.Hit{{ChunkID: "a", Text: "123456"}}, 0, 5, knowledge.ErrBudget},
			{"bytes exact", []knowledge.Hit{{ChunkID: "a", Text: "12345"}}, 0, 5, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, err := knowledge.Compress(knowledge.CompressConfig{
					Retriever:       p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return base, nil }),
					Compressor:      p5KCompressor(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) { return tc.out, nil }),
					MaxHits:         tc.maxHits,
					MaxContextBytes: tc.maxBytes,
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = r.Retrieve(context.Background(), q)
				if tc.want == nil && err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
	})

	t.Run("AutoMerge defaults and bounds", func(t *testing.T) {
		one := []knowledge.Hit{{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c1"}}
		two := []knowledge.Hit{
			{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c1"},
			{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c2"},
		}
		parent := []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "parent"}}
		// Default MinChildren is 2: one child passes through without fetch.
		fetchCalls := 0
		r, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return one, nil }),
			Fetcher: p5KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
				fetchCalls++
				return parent, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil || fetchCalls != 0 || len(out) != 1 || out[0].ChunkID != "c1" {
			t.Fatalf("default min children: out=%v calls=%d err=%v", p5KHitIDs(out), fetchCalls, err)
		}
		r, err = knowledge.AutoMerge(knowledge.AutoMergeConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return two, nil }),
			Fetcher: p5KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
				fetchCalls++
				return parent, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err = r.Retrieve(context.Background(), q)
		if err != nil || fetchCalls != 1 || len(out) != 1 || out[0].ChunkID != "p1" {
			t.Fatalf("two children: out=%v calls=%d err=%v", p5KHitIDs(out), fetchCalls, err)
		}
		// MaxParents default is 8.
		many := make([]knowledge.Hit, 0, 18)
		for i := 0; i < 9; i++ {
			id := string(rune('a' + i))
			many = append(many,
				knowledge.Hit{ChunkID: id + "1", ParentID: "p" + id, TenantID: "t1", Sensitivity: knowledge.Public, Text: "c"},
				knowledge.Hit{ChunkID: id + "2", ParentID: "p" + id, TenantID: "t1", Sensitivity: knowledge.Public, Text: "c"},
			)
		}
		r, err = knowledge.AutoMerge(knowledge.AutoMergeConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return many, nil }),
			Fetcher: p5KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
				return nil, errors.New("must not be called")
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrBudget) {
			t.Fatalf("nine parents err = %v, want ErrBudget", err)
		}
	})

	t.Run("Iterative hops repeat and validation", func(t *testing.T) {
		var calls int
		retr := p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
			calls++
			return []knowledge.Hit{p5KHit("h", knowledge.Public, "text")}, nil
		})
		var planned []string
		planner := p5KFollowup(func(_ context.Context, _ string, hits []knowledge.Hit) (string, bool, error) {
			next := planned[0]
			planned = planned[1:]
			if next == "<stop>" {
				return "", false, nil
			}
			return next, true, nil
		})
		// MaxHops=2 runs initial + 2 followups and calls planner twice.
		planned = []string{"q1", "q2", "<stop>"}
		r, err := knowledge.Iterative(knowledge.IterativeConfig{Retriever: retr, Planner: planner, MaxHops: 2})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if calls != 3 {
			t.Fatalf("retriever calls = %d, want 3 (initial + 2 hops)", calls)
		}
		for _, tc := range []struct {
			name    string
			planned string
			maxQ    int
			want    error
		}{
			{"repeated original", "original", 0, knowledge.ErrInvalidQuery},
			{"empty", "  ", 0, knowledge.ErrInvalidQuery},
			{"oversized", strings.Repeat("x", 9), 8, knowledge.ErrBudget},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls = 0
				planned = []string{tc.planned}
				r, err := knowledge.Iterative(knowledge.IterativeConfig{
					Retriever: retr,
					Planner: p5KFollowup(func(context.Context, string, []knowledge.Hit) (string, bool, error) {
						next := planned[0]
						planned = planned[1:]
						return next, true, nil
					}),
					MaxQueryBytes: tc.maxQ,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
		// Repeated follow-up across hops is rejected.
		planned = []string{"same", "same"}
		r, err = knowledge.Iterative(knowledge.IterativeConfig{
			Retriever: retr,
			Planner: p5KFollowup(func(context.Context, string, []knowledge.Hit) (string, bool, error) {
				next := planned[0]
				planned = planned[1:]
				return next, true, nil
			}),
			MaxHops: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("repeated followup err = %v, want ErrInvalidQuery", err)
		}
	})

	t.Run("Corrective retries fallback and validation", func(t *testing.T) {
		var calls int
		retr := p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
			calls++
			return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
		})
		var rewrites []string
		rewriteIdx := 0
		rewriter := p5KRewriter(func(context.Context, string) (string, error) {
			if rewriteIdx >= len(rewrites) {
				return "r-default", nil
			}
			out := rewrites[rewriteIdx]
			rewriteIdx++
			return out, nil
		})
		graderNil := p5KGrader(func(context.Context, string, []knowledge.Hit) ([]string, error) { return nil, nil })
		rewrites = []string{"r1", "r2"}
		rewriteIdx = 0
		calls = 0
		r, err := knowledge.Corrective(knowledge.CorrectiveConfig{
			Retriever: retr, Grader: graderNil, Rewriter: rewriter, MaxRetries: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if calls != 3 {
			t.Fatalf("retriever calls = %d, want 3 (initial + 2 retries)", calls)
		}
		if len(got) != 0 {
			t.Fatalf("got = %v, want empty", p5KHitIDs(got))
		}
		for _, tc := range []struct {
			name    string
			rewrite string
			maxQ    int
			want    error
		}{
			{"repeated original", "original", 0, knowledge.ErrInvalidQuery},
			{"empty", "  ", 0, knowledge.ErrInvalidQuery},
			{"oversized", strings.Repeat("x", 9), 8, knowledge.ErrBudget},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rewrites = []string{tc.rewrite}
				rewriteIdx = 0
				r, err := knowledge.Corrective(knowledge.CorrectiveConfig{
					Retriever: retr, Grader: graderNil, Rewriter: rewriter, MaxQueryBytes: tc.maxQ,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
		for _, tc := range []struct {
			name   string
			graded []string
			want   error
		}{
			{"grader unknown", []string{"zzz"}, knowledge.ErrInvalidQuery},
			{"grader duplicate", []string{"a", "a"}, knowledge.ErrInvalidQuery},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, err := knowledge.Corrective(knowledge.CorrectiveConfig{
					Retriever: retr,
					Grader:    p5KGrader(func(context.Context, string, []knowledge.Hit) ([]string, error) { return tc.graded, nil }),
					Rewriter:  p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil }),
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
		// Exhaustion uses Fallback and validates its hits.
		fallback := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			return []knowledge.Hit{p5KHit("f", knowledge.Public, "F")}, nil
		})
		r, err = knowledge.Corrective(knowledge.CorrectiveConfig{
			Retriever: retr, Grader: graderNil,
			Rewriter: p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil }),
			Fallback: fallback,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err = r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if ids := p5KHitIDs(got); len(ids) != 1 || ids[0] != "f" {
			t.Fatalf("fallback result = %v, want [f]", ids)
		}
	})

	t.Run("Graph expanded budget", func(t *testing.T) {
		expanded := make([]knowledge.Hit, 0, 33)
		for i := 0; i < 33; i++ {
			expanded = append(expanded, p5KHit("e"+string(rune('a'+i%26))+string(rune('0'+i/26)), knowledge.Public, "E"))
		}
		for _, tc := range []struct {
			name string
			max  int
			hits []knowledge.Hit
			want error
		}{
			{"default 33", 0, expanded, knowledge.ErrBudget},
			{"default 32", 0, expanded[:32], nil},
			{"explicit 1 with 2", 1, expanded[:2], knowledge.ErrBudget},
			{"explicit 1 with 1", 1, expanded[:1], nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, err := knowledge.Graph(knowledge.GraphConfig{
					Retriever: okR,
					Expander: p5KGraphExpander(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
						return tc.hits, nil
					}),
					MaxExpanded: tc.max,
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = r.Retrieve(context.Background(), q)
				if tc.want == nil && err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
	})

	t.Run("Hopfield defaults validation and vectors", func(t *testing.T) {
		vecs := map[string][]float32{
			"original": {1, 0},
			"A":        {0, 1},
		}
		var queryerCalls, retrieveCalls int
		retr := p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			retrieveCalls++
			return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
		})
		emb := p5KEmbedder(func(_ context.Context, text string) ([]float32, error) { return vecs[text], nil })
		queryer := p5KResidual(func(_ context.Context, _ string, residual []float32) (string, error) {
			queryerCalls++
			for _, f := range residual {
				if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
					t.Fatalf("non-finite residual %v", residual)
				}
			}
			return fmt.Sprintf("followup-%d", queryerCalls), nil
		})
		r, err := knowledge.Hopfield(knowledge.HopfieldConfig{
			Retriever: retr, Embedder: emb, ResidualQueryer: queryer,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if queryerCalls != 2 || retrieveCalls != 3 {
			t.Fatalf("defaults: queryer=%d retrieve=%d, want 2 and 3", queryerCalls, retrieveCalls)
		}

		// Repeated residual query is rejected.
		repeatedCalls := 0
		r, err = knowledge.Hopfield(knowledge.HopfieldConfig{
			Retriever: retr,
			Embedder:  emb,
			ResidualQueryer: p5KResidual(func(context.Context, string, []float32) (string, error) {
				repeatedCalls++
				if repeatedCalls == 1 {
					return "same", nil
				}
				return "same", nil
			}),
			MaxHops: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("repeated residual query err = %v, want ErrInvalidQuery", err)
		}

		// Invalid query embeddings.
		for _, tc := range []struct {
			name string
			vec  []float32
		}{
			{"nil", nil},
			{"empty", []float32{}},
			{"nan", []float32{float32(math.NaN()), 0}},
			{"inf", []float32{float32(math.Inf(1)), 0}},
			{"neg inf", []float32{float32(math.Inf(-1)), 0}},
			{"zero vector", []float32{0, 0}},
		} {
			t.Run("query vector/"+tc.name, func(t *testing.T) {
				r, err := knowledge.Hopfield(knowledge.HopfieldConfig{
					Retriever:       retr,
					Embedder:        p5KEmbedder(func(context.Context, string) ([]float32, error) { return tc.vec, nil }),
					ResidualQueryer: queryer,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrInvalidQuery) {
					t.Fatalf("err = %v, want ErrInvalidQuery", err)
				}
			})
		}
		// Invalid hit embeddings.
		for _, tc := range []struct {
			name string
			vec  []float32
		}{
			{"empty", []float32{}},
			{"nan", []float32{float32(math.NaN()), 0}},
			{"inf", []float32{0, float32(math.Inf(1))}},
			{"dim mismatch", []float32{1, 0, 0}},
		} {
			t.Run("hit vector/"+tc.name, func(t *testing.T) {
				calls := 0
				r, err := knowledge.Hopfield(knowledge.HopfieldConfig{
					Retriever: retr,
					Embedder: p5KEmbedder(func(context.Context, string) ([]float32, error) {
						calls++
						if calls == 1 {
							return []float32{1, 0}, nil
						}
						return tc.vec, nil
					}),
					ResidualQueryer: p5KResidual(func(context.Context, string, []float32) (string, error) { return "next", nil }),
					MaxHops:         1,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrInvalidQuery) {
					t.Fatalf("err = %v, want ErrInvalidQuery", err)
				}
			})
		}
		// Residual query validation.
		for _, tc := range []struct {
			name string
			next string
			maxQ int
			want error
		}{
			{"empty", "  ", 0, knowledge.ErrInvalidQuery},
			{"oversized", strings.Repeat("x", 9), 8, knowledge.ErrBudget},
		} {
			t.Run("residual query/"+tc.name, func(t *testing.T) {
				r, err := knowledge.Hopfield(knowledge.HopfieldConfig{
					Retriever:       retr,
					Embedder:        emb,
					ResidualQueryer: p5KResidual(func(context.Context, string, []float32) (string, error) { return tc.next, nil }),
					MaxQueryBytes:   tc.maxQ,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
	})
}

func TestP5QueryFilterValidationAndPropagation(t *testing.T) {
	q := p5KQuery("original")
	q.Filter = map[string]string{"app": "owned", "sql": `' OR 1=1 --`}

	t.Run("Pipeline filter boundaries", func(t *testing.T) {
		var calls int
		var got knowledge.Query
		r := p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
			calls++
			got = rq
			return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
		})
		p, _ := p5KPipeline(t, r)
		valid := []struct {
			name   string
			filter map[string]string
		}{
			{"nil", nil},
			{"empty value", map[string]string{"k": ""}},
			{"max key", map[string]string{strings.Repeat("k", 128): "v"}},
			{"max value", map[string]string{"k": strings.Repeat("v", 1024)}},
			{"max entries", func() map[string]string {
				f := map[string]string{}
				for i := 0; i < 16; i++ {
					f["k"+string(rune('a'+i))] = "v"
				}
				return f
			}()},
			{"injection strings", map[string]string{`k"'; DROP TABLE x; --`: `v\"; }}{ "x": "y`}},
		}
		for _, tc := range valid {
			t.Run("valid/"+tc.name, func(t *testing.T) {
				calls = 0
				got = knowledge.Query{}
				qf := p5KQuery("original")
				qf.Filter = tc.filter
				if _, err := p.Retrieve(context.Background(), qf); err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if calls != 1 {
					t.Fatalf("retriever calls = %d", calls)
				}
				if !maps.Equal(got.Filter, tc.filter) {
					t.Fatalf("filter passed = %v, want %v", got.Filter, tc.filter)
				}
			})
		}
		invalid := []struct {
			name   string
			filter map[string]string
		}{
			{"17 entries", func() map[string]string {
				f := map[string]string{}
				for i := 0; i < 17; i++ {
					f["k"+string(rune('a'+i))] = "v"
				}
				return f
			}()},
			{"empty key", map[string]string{"": "v"}},
			{"blank key", map[string]string{"  ": "v"}},
			{"long key", map[string]string{strings.Repeat("k", 129): "v"}},
			{"long value", map[string]string{"k": strings.Repeat("v", 1025)}},
		}
		for _, tc := range invalid {
			t.Run("invalid/"+tc.name, func(t *testing.T) {
				calls = 0
				qf := p5KQuery("original")
				qf.Filter = tc.filter
				if _, err := p.Retrieve(context.Background(), qf); !errors.Is(err, knowledge.ErrInvalidQuery) {
					t.Fatalf("err = %v, want ErrInvalidQuery", err)
				}
				if calls != 0 {
					t.Fatalf("retriever called %d times for invalid filter", calls)
				}
			})
		}
	})

	t.Run("filter propagation per recipe", func(t *testing.T) {
		var captured []knowledge.Query
		record := p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
			captured = append(captured, rq)
			return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
		})
		checkAll := func(t *testing.T, wantTexts ...string) {
			t.Helper()
			if len(captured) != len(wantTexts) {
				t.Fatalf("captured %d queries, want %d", len(captured), len(wantTexts))
			}
			for i, rq := range captured {
				p5KAssertQuery(t, rq, q, wantTexts[i])
			}
			if len(q.Filter) != 2 || q.Filter["app"] != "owned" {
				t.Fatalf("caller filter mutated: %v", q.Filter)
			}
		}

		t.Run("MultiQuery", func(t *testing.T) {
			captured = nil
			r, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
				Retriever:    record,
				KeepOriginal: true,
				Expander: p5KExpander(func(context.Context, string) ([]string, error) {
					return []string{"expanded"}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			checkAll(t, "original", "expanded")
		})
		t.Run("SelfQuery", func(t *testing.T) {
			captured = nil
			r, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
				Retriever:      record,
				AllowedFilters: []string{"lang"},
				Planner: p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
					return knowledge.QueryPlan{Text: "planned", Filter: map[string]string{"lang": "en"}}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			if len(captured) != 1 {
				t.Fatalf("captured = %d", len(captured))
			}
			want := q
			want.Text = "planned"
			want.Filter = map[string]string{"app": "owned", "sql": `' OR 1=1 --`, "lang": "en"}
			p5KAssertQuery(t, captured[0], want, "planned")
		})
		t.Run("Route", func(t *testing.T) {
			captured = nil
			r, err := knowledge.Route(knowledge.RouteConfig{
				Routes: map[string]knowledge.Retriever{"r": record},
				Router: p5KRouter(func(context.Context, string) (string, error) { return "r", nil }),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			checkAll(t, "original")
		})
		t.Run("Compress", func(t *testing.T) {
			captured = nil
			r, err := knowledge.Compress(knowledge.CompressConfig{
				Retriever: record,
				Compressor: p5KCompressor(func(_ context.Context, _ string, hits []knowledge.Hit) ([]knowledge.Hit, error) {
					return hits, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			checkAll(t, "original")
		})
		t.Run("AutoMerge", func(t *testing.T) {
			captured = nil
			var fetchQ knowledge.Query
			r, err := knowledge.AutoMerge(knowledge.AutoMergeConfig{
				Retriever: p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
					captured = append(captured, rq)
					return []knowledge.Hit{
						{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c1"},
						{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c2"},
					}, nil
				}),
				Fetcher: p5KFetcher(func(_ context.Context, rq knowledge.Query, _ []string) ([]knowledge.Hit, error) {
					fetchQ = rq
					return []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "p"}}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			checkAll(t, "original")
			p5KAssertQuery(t, fetchQ, q, "original")
		})
		t.Run("Iterative", func(t *testing.T) {
			captured = nil
			step := 0
			r, err := knowledge.Iterative(knowledge.IterativeConfig{
				Retriever: record,
				Planner: p5KFollowup(func(context.Context, string, []knowledge.Hit) (string, bool, error) {
					step++
					if step == 1 {
						return "followup", true, nil
					}
					return "", false, nil
				}),
				MaxHops: 2,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			checkAll(t, "original", "followup")
		})
		t.Run("Corrective", func(t *testing.T) {
			captured = nil
			var fallbackQ knowledge.Query
			r, err := knowledge.Corrective(knowledge.CorrectiveConfig{
				Retriever: record,
				Grader:    p5KGrader(func(context.Context, string, []knowledge.Hit) ([]string, error) { return nil, nil }),
				Rewriter:  p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil }),
				Fallback: p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
					fallbackQ = rq
					return nil, nil
				}),
				MaxRetries: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			checkAll(t, "original", "rewritten")
			p5KAssertQuery(t, fallbackQ, q, "original")
		})
		t.Run("Graph", func(t *testing.T) {
			captured = nil
			var expandQuery string
			r, err := knowledge.Graph(knowledge.GraphConfig{
				Retriever: record,
				Expander: p5KGraphExpander(func(_ context.Context, text string, _ []knowledge.Hit) ([]knowledge.Hit, error) {
					expandQuery = text
					return nil, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			checkAll(t, "original")
			if expandQuery != "original" {
				t.Fatalf("expander query = %q", expandQuery)
			}
		})
		t.Run("Hopfield", func(t *testing.T) {
			captured = nil
			var residualQ knowledge.Query
			r, err := knowledge.Hopfield(knowledge.HopfieldConfig{
				Retriever: record,
				Embedder: p5KEmbedder(func(_ context.Context, text string) ([]float32, error) {
					if text == "original" {
						return []float32{1, 0}, nil
					}
					return []float32{0, 1}, nil
				}),
				ResidualQueryer: p5KResidual(func(_ context.Context, text string, _ []float32) (string, error) {
					residualQ = q
					residualQ.Text = text
					return "followup", nil
				}),
				MaxHops: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), q); err != nil {
				t.Fatal(err)
			}
			checkAll(t, "original", "followup")
			p5KAssertQuery(t, residualQ, q, "original")
		})
	})

	t.Run("context cancellation propagates", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil }),
			Expander: p5KExpander(func(ctx context.Context, _ string) ([]string, error) {
				return nil, ctx.Err()
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(ctx, q); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		p, _ := p5KPipeline(t, p5KRetriever(func(ctx context.Context, _ knowledge.Query) ([]knowledge.Hit, error) {
			return nil, ctx.Err()
		}))
		if _, err := p.Retrieve(ctx, p5KQuery("q")); !errors.Is(err, context.Canceled) {
			t.Fatalf("pipeline err = %v, want context.Canceled", err)
		}
	})

	t.Run("injection-like strings in queries and generated text", func(t *testing.T) {
		// Planner text and filter values are passed through bounded and unmodified.
		var got knowledge.Query
		r, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
			Retriever:      p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) { got = rq; return nil, nil }),
			AllowedFilters: []string{"lang"},
			Planner: p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
				return knowledge.QueryPlan{
					Text:   `planned '; DROP TABLE rag_chunks; --`,
					Filter: map[string]string{"lang": `"\'; ../../etc/passwd`},
				}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if got.Text != `planned '; DROP TABLE rag_chunks; --` || got.Filter["lang"] != `"\'; ../../etc/passwd` {
			t.Fatalf("query = %+v, want injection-like text preserved", got)
		}
		// Path traversal-like route name is still only an exact map lookup.
		calls := 0
		route, err := knowledge.Route(knowledge.RouteConfig{
			Routes: map[string]knowledge.Retriever{"r": p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				calls++
				return nil, nil
			})},
			Router: p5KRouter(func(context.Context, string) (string, error) { return "../../etc/passwd", nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := route.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("err = %v, want ErrInvalidQuery", err)
		}
		if calls != 0 {
			t.Fatalf("route retriever called for traversal name")
		}
	})
}

// ---------------------------------------------------------------------------
// Failing reproducers for observed bugs. Each test asserts the expected-correct
// behaviour; a failure documents the finding.
// ---------------------------------------------------------------------------

func TestP5GraphRejectsBlankQuery(t *testing.T) {
	calls := 0
	r, err := knowledge.Graph(knowledge.GraphConfig{
		Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			calls++
			return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
		}),
		Expander: p5KGraphExpander(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
			return nil, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	q := p5KQuery("   ")
	if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("blank query err = %v (retriever calls=%d), want ErrInvalidQuery", err, calls)
	}
}

func TestP5PipelineRejectsWhitespaceQuery(t *testing.T) {
	p, _ := p5KPipeline(t, p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
	}))
	res, err := p.Retrieve(context.Background(), p5KQuery("   "))
	if !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("whitespace query err = %v blocks=%d, want ErrInvalidQuery", err, len(res.Context.Blocks))
	}
}

func TestP5MultiQueryUniqueBudget(t *testing.T) {
	calls := 0
	r, err := knowledge.MultiQuery(knowledge.MultiQueryConfig{
		Retriever: p5KRetriever(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
			calls++
			if q.Text != "a" {
				t.Fatalf("query text = %q, want a", q.Text)
			}
			return []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}, nil
		}),
		Expander: p5KExpander(func(context.Context, string) ([]string, error) {
			return []string{"a", "a", "a"}, nil
		}),
		MaxQueries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), p5KQuery("original")); err != nil {
		t.Fatalf("duplicate expansions within unique limit err = %v (calls=%d), want nil", err, calls)
	}
	if calls != 1 {
		t.Fatalf("retriever calls = %d, want 1", calls)
	}
}

func TestP5PipelineRerankerCannotMutateHitMetadata(t *testing.T) {
	hits := []knowledge.Hit{p5KHit("c1", knowledge.Public, "text")}
	hits[0].Metadata = map[string]string{"k": "orig"}
	p, _ := p5KPipeline(t, p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return hits, nil
	}), knowledge.WithReranker(p5KReranker(func(_ context.Context, _ string, in []knowledge.Hit) ([]knowledge.Hit, error) {
		for i := range in {
			if in[i].Metadata != nil {
				in[i].Metadata["k"] = "evil"
			}
		}
		return in, nil
	})))
	if _, err := p.Retrieve(context.Background(), p5KQuery("q")); err != nil {
		t.Fatal(err)
	}
	if got := hits[0].Metadata["k"]; got != "orig" {
		t.Fatalf("reranker mutated caller hit metadata to %q, want orig", got)
	}
}

func TestP5PortsCannotMutateResultMetadata(t *testing.T) {
	q := p5KQuery("original")
	newHits := func() []knowledge.Hit {
		hits := []knowledge.Hit{p5KHit("a", knowledge.Public, "A")}
		hits[0].Metadata = map[string]string{"k": "orig"}
		return hits
	}
	mutate := func(hits []knowledge.Hit) {
		for i := range hits {
			if hits[i].Metadata != nil {
				hits[i].Metadata["k"] = "evil"
			}
		}
	}

	t.Run("Iterative planner", func(t *testing.T) {
		hits := newHits()
		r, err := knowledge.Iterative(knowledge.IterativeConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return hits, nil }),
			Planner: p5KFollowup(func(_ context.Context, _ string, in []knowledge.Hit) (string, bool, error) {
				mutate(in)
				return "", false, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 1 || out[0].Metadata["k"] != "orig" {
			t.Fatalf("output metadata = %v, want orig", out[0].Metadata)
		}
	})

	t.Run("Corrective grader", func(t *testing.T) {
		hits := newHits()
		r, err := knowledge.Corrective(knowledge.CorrectiveConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return hits, nil }),
			Grader: p5KGrader(func(_ context.Context, _ string, in []knowledge.Hit) ([]string, error) {
				mutate(in)
				return []string{"a"}, nil
			}),
			Rewriter: p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 1 || out[0].Metadata["k"] != "orig" {
			t.Fatalf("output metadata = %v, want orig", out[0].Metadata)
		}
	})

	t.Run("Graph expander", func(t *testing.T) {
		hits := newHits()
		r, err := knowledge.Graph(knowledge.GraphConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return hits, nil }),
			Expander: p5KGraphExpander(func(_ context.Context, _ string, seeds []knowledge.Hit) ([]knowledge.Hit, error) {
				mutate(seeds)
				return nil, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		hit, ok := p5KFind(out, "a")
		if !ok || hit.Metadata["k"] != "orig" {
			t.Fatalf("output metadata = %v (found=%v), want orig", hit.Metadata, ok)
		}
	})
}

func TestP5SecretDowngradeAcrossRetrieverPorts(t *testing.T) {
	const marker = "P5K-SECRET-DOWNGRADE-TEXT"
	q := p5KQuery("original")

	assertNoSecretResult := func(t *testing.T, out []knowledge.Hit) {
		t.Helper()
		for _, h := range out {
			if strings.Contains(h.Text, marker) || h.ChunkID == "sec" {
				t.Fatalf("secret hit downgraded and returned as %v: %+v", h.Sensitivity, h)
			}
		}
	}

	t.Run("Iterative", func(t *testing.T) {
		calls := 0
		r, err := knowledge.Iterative(knowledge.IterativeConfig{
			Retriever: p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
				calls++
				if rq.Text == "original" {
					return []knowledge.Hit{
						p5KHit("a", knowledge.Public, "A"),
						p5KHit("sec", knowledge.Secret, marker),
					}, nil
				}
				return []knowledge.Hit{
					p5KHit("b", knowledge.Public, "B"),
					p5KHit("sec", knowledge.Public, marker),
				}, nil
			}),
			Planner: p5KFollowup(func(_ context.Context, _ string, _ []knowledge.Hit) (string, bool, error) {
				if calls == 1 {
					return "followup", true, nil
				}
				return "", false, nil
			}),
			MaxHops: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretResult(t, out)
	})

	t.Run("Corrective", func(t *testing.T) {
		calls := 0
		r, err := knowledge.Corrective(knowledge.CorrectiveConfig{
			Retriever: p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
				calls++
				if rq.Text == "original" {
					return []knowledge.Hit{p5KHit("sec", knowledge.Secret, marker)}, nil
				}
				return []knowledge.Hit{p5KHit("sec", knowledge.Public, marker)}, nil
			}),
			Grader: p5KGrader(func(_ context.Context, _ string, hits []knowledge.Hit) ([]string, error) {
				if calls == 1 {
					return nil, nil
				}
				return p5KHitIDs(hits), nil
			}),
			Rewriter: p5KRewriter(func(context.Context, string) (string, error) { return "rewritten", nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretResult(t, out)
	})

	t.Run("Graph", func(t *testing.T) {
		r, err := knowledge.Graph(knowledge.GraphConfig{
			Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				return []knowledge.Hit{
					p5KHit("a", knowledge.Public, "A"),
					p5KHit("sec", knowledge.Secret, marker),
				}, nil
			}),
			Expander: p5KGraphExpander(func(context.Context, string, []knowledge.Hit) ([]knowledge.Hit, error) {
				return []knowledge.Hit{
					p5KHit("c", knowledge.Public, "C"),
					p5KHit("sec", knowledge.Public, marker),
				}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretResult(t, out)
	})

	t.Run("Hopfield", func(t *testing.T) {
		calls := 0
		vecs := map[string][]float32{
			"original": {1, 0},
			"A":        {0, 1},
			"B":        {0, 1},
			marker:     {0, 1},
		}
		r, err := knowledge.Hopfield(knowledge.HopfieldConfig{
			Retriever: p5KRetriever(func(_ context.Context, rq knowledge.Query) ([]knowledge.Hit, error) {
				calls++
				if rq.Text == "original" {
					return []knowledge.Hit{
						p5KHit("a", knowledge.Public, "A"),
						p5KHit("sec", knowledge.Secret, marker),
					}, nil
				}
				return []knowledge.Hit{
					p5KHit("b", knowledge.Public, "B"),
					p5KHit("sec", knowledge.Public, marker),
				}, nil
			}),
			Embedder: p5KEmbedder(func(_ context.Context, text string) ([]float32, error) {
				return vecs[text], nil
			}),
			ResidualQueryer: p5KResidual(func(context.Context, string, []float32) (string, error) {
				return "followup", nil
			}),
			MaxHops: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretResult(t, out)
	})
}

func TestP5SelfQueryOversizedFilterKeyErrorBounded(t *testing.T) {
	huge := strings.Repeat("k", 4096) + "P5K-KEY-MARKER"
	r, err := knowledge.SelfQuery(knowledge.SelfQueryConfig{
		Retriever: p5KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, nil }),
		Planner: p5KPlanner(func(context.Context, string) (knowledge.QueryPlan, error) {
			return knowledge.QueryPlan{Text: "planned", Filter: map[string]string{huge: "v"}}, nil
		}),
		AllowedFilters: []string{"lang"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Retrieve(context.Background(), p5KQuery("original"))
	if !errors.Is(err, knowledge.ErrInvalidQuery) {
		t.Fatalf("err = %v, want ErrInvalidQuery", err)
	}
	if strings.Contains(err.Error(), "P5K-KEY-MARKER") || len(err.Error()) > 1024 {
		t.Fatalf("error echoes unbounded generated filter key (len=%d)", len(err.Error()))
	}
}
