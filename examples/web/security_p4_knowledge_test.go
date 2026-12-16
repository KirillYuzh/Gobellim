package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type p4KRetriever func(context.Context, knowledge.Query) ([]knowledge.Hit, error)

func (f p4KRetriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	return f(ctx, q)
}

type p4KRewriter func(context.Context, string) (string, error)

func (f p4KRewriter) Rewrite(ctx context.Context, q string) (string, error) { return f(ctx, q) }

type p4KGenerator func(context.Context, string) (string, error)

func (f p4KGenerator) Hypothesize(ctx context.Context, q string) (string, error) { return f(ctx, q) }

type p4KDecomposer func(context.Context, string) ([]string, error)

func (f p4KDecomposer) Decompose(ctx context.Context, q string) ([]string, error) { return f(ctx, q) }

type p4KFetcher func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error)

func (f p4KFetcher) FetchParents(ctx context.Context, q knowledge.Query, ids []string) ([]knowledge.Hit, error) {
	return f(ctx, q, ids)
}

func p4KPrincipal() gobellim.Principal {
	return gobellim.Principal{UserID: "u1", Tenant: "t1", Roles: []string{"reader"}}
}

func p4KQuery() knowledge.Query {
	return knowledge.Query{Text: "original", Collection: "kb", TopK: 5, Principal: p4KPrincipal()}
}

func p4KHit(id string, sens knowledge.Sensitivity, text string) knowledge.Hit {
	return knowledge.Hit{
		ChunkID: id, DocumentID: "doc-" + id, Version: "v1",
		TenantID: "t1", Text: text, Sensitivity: sens,
	}
}

func p4KRewriterOK() p4KRewriter {
	return func(context.Context, string) (string, error) { return "rewritten", nil }
}

func p4KGeneratorOK() p4KGenerator {
	return func(context.Context, string) (string, error) { return "hypothetical document", nil }
}

func p4KDecomposerOK() p4KDecomposer {
	return func(context.Context, string) ([]string, error) { return []string{"sub1", "sub2"}, nil }
}

func TestP4KnowledgeRecipesAdversarialHitsAndPorts(t *testing.T) {
	builders := []struct {
		name  string
		build func(knowledge.Retriever) (knowledge.Retriever, error)
	}{
		{"Rewrite", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.Rewrite(knowledge.RewriteConfig{Retriever: r, Rewriter: p4KRewriterOK(), KeepOriginal: true})
		}},
		{"HyDE", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.HyDE(knowledge.HyDEConfig{Retriever: r, Generator: p4KGeneratorOK(), KeepOriginal: true})
		}},
		{"Decompose", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.Decompose(knowledge.DecomposeConfig{Retriever: r, Decomposer: p4KDecomposerOK(), KeepOriginal: true})
		}},
		{"ParentChild", func(r knowledge.Retriever) (knowledge.Retriever, error) {
			return knowledge.ParentChild(knowledge.ParentChildConfig{
				Retriever: r,
				Fetcher: p4KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
					return nil, errors.New("fetcher must not be called")
				}),
			})
		}},
	}
	badHits := []struct {
		name string
		hits []knowledge.Hit
		want error
	}{
		{"foreign tenant", []knowledge.Hit{{ChunkID: "c1", TenantID: "other", Sensitivity: knowledge.Public, Text: "x"}}, knowledge.ErrTenantMismatch},
		{"empty tenant", []knowledge.Hit{{ChunkID: "c1", TenantID: "", Sensitivity: knowledge.Public, Text: "x"}}, knowledge.ErrTenantMismatch},
		{"unclassified", []knowledge.Hit{{ChunkID: "c1", TenantID: "t1", Text: "x"}}, knowledge.ErrUnclassified},
		{"invalid sensitivity", []knowledge.Hit{{ChunkID: "c1", TenantID: "t1", Sensitivity: knowledge.Secret + 1, Text: "x"}}, knowledge.ErrUnclassified},
		{"empty chunk id", []knowledge.Hit{{TenantID: "t1", Sensitivity: knowledge.Public, Text: "x"}}, knowledge.ErrInvalidQuery},
	}
	for _, b := range builders {
		for _, tc := range badHits {
			t.Run(b.name+"/"+tc.name, func(t *testing.T) {
				r, err := b.build(p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
					return tc.hits, nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), p4KQuery()); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
	}

	portErr := errors.New("port failed")
	okRetriever := p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{p4KHit("c1", knowledge.Public, "x")}, nil
	})
	portCases := []struct {
		name  string
		build func() (knowledge.Retriever, error)
		want  error
	}{
		{"rewrite port error", func() (knowledge.Retriever, error) {
			return knowledge.Rewrite(knowledge.RewriteConfig{Retriever: okRetriever, Rewriter: p4KRewriter(func(context.Context, string) (string, error) { return "", portErr })})
		}, portErr},
		{"hyde port error", func() (knowledge.Retriever, error) {
			return knowledge.HyDE(knowledge.HyDEConfig{Retriever: okRetriever, Generator: p4KGenerator(func(context.Context, string) (string, error) { return "", portErr })})
		}, portErr},
		{"decompose port error", func() (knowledge.Retriever, error) {
			return knowledge.Decompose(knowledge.DecomposeConfig{Retriever: okRetriever, Decomposer: p4KDecomposer(func(context.Context, string) ([]string, error) { return nil, portErr })})
		}, portErr},
		{"parent fetcher error", func() (knowledge.Retriever, error) {
			return knowledge.ParentChild(knowledge.ParentChildConfig{
				Retriever: p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
					return []knowledge.Hit{{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "x"}}, nil
				}),
				Fetcher: p4KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) { return nil, portErr }),
			})
		}, portErr},
		{"retriever error", func() (knowledge.Retriever, error) {
			return knowledge.Hybrid(60, p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return nil, portErr }))
		}, portErr},
	}
	for _, tc := range portCases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := tc.build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), p4KQuery()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestP4KnowledgeRecipeBudgets(t *testing.T) {
	q := p4KQuery()
	noRetrieverCalls := func(t *testing.T, counter *atomic.Int32) {
		t.Helper()
		if n := counter.Load(); n != 0 {
			t.Fatalf("retriever called %d times after failed budget check", n)
		}
	}

	t.Run("rewrite max queries", func(t *testing.T) {
		var calls atomic.Int32
		r, err := knowledge.Rewrite(knowledge.RewriteConfig{
			Retriever: p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
				calls.Add(1)
				return nil, nil
			}),
			Rewriter: p4KRewriterOK(), KeepOriginal: true, MaxQueries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrBudget) {
			t.Fatalf("err = %v, want ErrBudget", err)
		}
		noRetrieverCalls(t, &calls)
	})

	t.Run("rewrite input and output bytes", func(t *testing.T) {
		var retrCalls, rwCalls atomic.Int32
		retr := p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			retrCalls.Add(1)
			return []knowledge.Hit{p4KHit("c1", knowledge.Public, "x")}, nil
		})
		rw := p4KRewriter(func(context.Context, string) (string, error) {
			rwCalls.Add(1)
			return "12345", nil
		})
		r, err := knowledge.Rewrite(knowledge.RewriteConfig{Retriever: retr, Rewriter: rw, MaxQueryBytes: 4})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrBudget) {
			t.Fatalf("input bytes err = %v, want ErrBudget", err)
		}
		if rwCalls.Load() != 0 {
			t.Fatalf("rewriter called %d times for over-budget input", rwCalls.Load())
		}
		r, err = knowledge.Rewrite(knowledge.RewriteConfig{Retriever: retr, Rewriter: rw, MaxQueryBytes: 4})
		if err != nil {
			t.Fatal(err)
		}
		qShort := q
		qShort.Text = "orig"
		if _, err := r.Retrieve(context.Background(), qShort); !errors.Is(err, knowledge.ErrBudget) {
			t.Fatalf("output bytes err = %v, want ErrBudget", err)
		}
		noRetrieverCalls(t, &retrCalls)
	})

	t.Run("hyde empty and oversized document", func(t *testing.T) {
		var calls atomic.Int32
		retr := p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			calls.Add(1)
			return nil, nil
		})
		r, err := knowledge.HyDE(knowledge.HyDEConfig{
			Retriever: retr, MaxDocumentBytes: 10,
			Generator: p4KGenerator(func(context.Context, string) (string, error) { return "   ", nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrInvalidQuery) {
			t.Fatalf("empty doc err = %v, want ErrInvalidQuery", err)
		}
		r, err = knowledge.HyDE(knowledge.HyDEConfig{
			Retriever: retr, MaxDocumentBytes: 10,
			Generator: p4KGenerator(func(context.Context, string) (string, error) { return strings.Repeat("x", 11), nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrBudget) {
			t.Fatalf("large doc err = %v, want ErrBudget", err)
		}
		noRetrieverCalls(t, &calls)
	})

	t.Run("decompose budgets and empty list", func(t *testing.T) {
		var calls atomic.Int32
		retr := p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			calls.Add(1)
			return nil, nil
		})
		for _, tc := range []struct {
			name   string
			subs   []string
			maxSub int
			maxQ   int
			want   error
		}{
			{"no subqueries", nil, 0, 0, knowledge.ErrInvalidQuery},
			{"too many", []string{"a", "b"}, 1, 0, knowledge.ErrBudget},
			{"empty subquery", []string{"a", " "}, 0, 0, knowledge.ErrInvalidQuery},
			{"oversized subquery", []string{"12345"}, 0, 4, knowledge.ErrBudget},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, err := knowledge.Decompose(knowledge.DecomposeConfig{
					Retriever: retr, MaxSubqueries: tc.maxSub, MaxQueryBytes: tc.maxQ,
					Decomposer: p4KDecomposer(func(context.Context, string) ([]string, error) { return tc.subs, nil }),
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
		noRetrieverCalls(t, &calls)
	})

	t.Run("parent child budgets and malformed parents", func(t *testing.T) {
		child := []knowledge.Hit{{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "child"}}
		retr := p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return child, nil })
		for _, tc := range []struct {
			name      string
			parents   []knowledge.Hit
			maxParent int
			maxBytes  int
			want      error
		}{
			{"missing parent", nil, 0, 0, knowledge.ErrInvalidQuery},
			{"unknown parent", []knowledge.Hit{{ChunkID: "p9", TenantID: "t1", Sensitivity: knowledge.Public, Text: "x"}}, 0, 0, knowledge.ErrInvalidQuery},
			{"duplicate parent", []knowledge.Hit{
				{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "a"},
				{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "b"},
			}, 0, 0, knowledge.ErrInvalidQuery},
			{"foreign parent", []knowledge.Hit{{ChunkID: "p1", TenantID: "other", Sensitivity: knowledge.Public, Text: "x"}}, 0, 0, knowledge.ErrTenantMismatch},
			{"unclassified parent", []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Text: "x"}}, 0, 0, knowledge.ErrUnclassified},
			{"invalid parent sensitivity", []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Secret + 1, Text: "x"}}, 0, 0, knowledge.ErrUnclassified},
			{"parent bytes budget", []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "toolong"}}, 0, 3, knowledge.ErrBudget},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, err := knowledge.ParentChild(knowledge.ParentChildConfig{
					Retriever: retr, MaxParentBytes: tc.maxBytes,
					Fetcher: p4KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) { return tc.parents, nil }),
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}

		var fetchCalls atomic.Int32
		twoChildren := []knowledge.Hit{
			{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c1"},
			{ChunkID: "c2", ParentID: "p2", TenantID: "t1", Sensitivity: knowledge.Public, Text: "c2"},
		}
		r, err := knowledge.ParentChild(knowledge.ParentChildConfig{
			Retriever: p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return twoChildren, nil }),
			Fetcher: p4KFetcher(func(context.Context, knowledge.Query, []string) ([]knowledge.Hit, error) {
				fetchCalls.Add(1)
				return nil, nil
			}),
			MaxParents: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); !errors.Is(err, knowledge.ErrBudget) {
			t.Fatalf("max parents err = %v, want ErrBudget", err)
		}
		if fetchCalls.Load() != 0 {
			t.Fatal("fetcher called after max parents exceeded")
		}
	})
}

func TestP4KnowledgeRecipesPreserveQueryAndSensitivity(t *testing.T) {
	q := p4KQuery()
	checkQuery := func(t *testing.T, got knowledge.Query, wantText string) {
		t.Helper()
		if got.Text != wantText || got.Collection != q.Collection || got.TopK != q.TopK ||
			got.Principal.UserID != q.Principal.UserID || got.Principal.Tenant != q.Principal.Tenant ||
			strings.Join(got.Principal.Roles, ",") != strings.Join(q.Principal.Roles, ",") {
			t.Fatalf("query = %+v, want only Text=%q changed", got, wantText)
		}
	}

	t.Run("rewrite", func(t *testing.T) {
		var got []knowledge.Query
		r, err := knowledge.Rewrite(knowledge.RewriteConfig{
			Retriever: p4KRetriever(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
				got = append(got, q)
				return []knowledge.Hit{p4KHit("c1", knowledge.Public, "x")}, nil
			}),
			Rewriter: p4KRewriterOK(), KeepOriginal: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("calls = %d", len(got))
		}
		checkQuery(t, got[0], "original")
		checkQuery(t, got[1], "rewritten")
	})

	t.Run("hyde", func(t *testing.T) {
		var got knowledge.Query
		r, err := knowledge.HyDE(knowledge.HyDEConfig{
			Retriever: p4KRetriever(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
				got = q
				return []knowledge.Hit{p4KHit("c1", knowledge.Public, "x")}, nil
			}),
			Generator: p4KGeneratorOK(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		checkQuery(t, got, "hypothetical document")
	})

	t.Run("decompose", func(t *testing.T) {
		var got []knowledge.Query
		r, err := knowledge.Decompose(knowledge.DecomposeConfig{
			Retriever: p4KRetriever(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
				got = append(got, q)
				return []knowledge.Hit{p4KHit("c1", knowledge.Public, "x")}, nil
			}),
			Decomposer: p4KDecomposerOK(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("calls = %d", len(got))
		}
		checkQuery(t, got[0], "sub1")
		checkQuery(t, got[1], "sub2")
	})

	t.Run("parent child fetcher and sensitivity", func(t *testing.T) {
		var gotQuery knowledge.Query
		children := []knowledge.Hit{
			{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Internal, Text: "c1"},
			{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Sensitivity: knowledge.Secret, Text: "c2"},
			{ChunkID: "c3", TenantID: "t1", Sensitivity: knowledge.Public, Text: "plain"},
		}
		r, err := knowledge.ParentChild(knowledge.ParentChildConfig{
			Retriever: p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) { return children, nil }),
			Fetcher: p4KFetcher(func(_ context.Context, q knowledge.Query, ids []string) ([]knowledge.Hit, error) {
				gotQuery = q
				if len(ids) != 1 || ids[0] != "p1" {
					t.Fatalf("parent ids = %v", ids)
				}
				return []knowledge.Hit{{ChunkID: "p1", TenantID: "t1", Sensitivity: knowledge.Public, Text: "parent"}}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Retrieve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		checkQuery(t, gotQuery, q.Text)
		if len(got) != 2 || got[0].ChunkID != "p1" || got[0].Sensitivity != knowledge.Secret || got[1].ChunkID != "c3" {
			t.Fatalf("hits = %+v", got)
		}
	})
}

func TestP4KnowledgeDuplicateGeneratedQueriesDedup(t *testing.T) {
	q := p4KQuery()
	countRetriever := func(t *testing.T, wantText string) (p4KRetriever, *atomic.Int32) {
		t.Helper()
		var calls atomic.Int32
		return func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
			calls.Add(1)
			if q.Text != wantText {
				t.Errorf("query text = %q, want %q", q.Text, wantText)
			}
			return []knowledge.Hit{p4KHit("c1", knowledge.Public, "x")}, nil
		}, &calls
	}

	t.Run("decompose duplicate subqueries", func(t *testing.T) {
		retr, calls := countRetriever(t, "same")
		r, err := knowledge.Decompose(knowledge.DecomposeConfig{
			Retriever:  retr,
			Decomposer: p4KDecomposer(func(context.Context, string) ([]string, error) { return []string{"same", "same", "same"}, nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 1 {
			t.Fatalf("retriever calls = %d, want 1", calls.Load())
		}
	})

	t.Run("decompose original and subquery duplicate", func(t *testing.T) {
		var calls atomic.Int32
		var mu sync.Mutex
		seen := map[string]int{}
		r, err := knowledge.Decompose(knowledge.DecomposeConfig{
			Retriever: p4KRetriever(func(_ context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
				calls.Add(1)
				mu.Lock()
				seen[q.Text]++
				mu.Unlock()
				return []knowledge.Hit{p4KHit("c1", knowledge.Public, "x")}, nil
			}),
			KeepOriginal: true,
			Decomposer:   p4KDecomposer(func(context.Context, string) ([]string, error) { return []string{"original", "other"}, nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 2 || seen["original"] != 1 || seen["other"] != 1 {
			t.Fatalf("retriever calls = %d seen = %v, want original and other once", calls.Load(), seen)
		}
	})

	t.Run("rewrite returns identical query", func(t *testing.T) {
		retr, calls := countRetriever(t, "original")
		r, err := knowledge.Rewrite(knowledge.RewriteConfig{
			Retriever:    retr,
			KeepOriginal: true,
			Rewriter: p4KRewriter(func(context.Context, string) (string, error) {
				return "original", nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 1 {
			t.Fatalf("retriever calls = %d, want 1", calls.Load())
		}
	})

	t.Run("hyde identical hypothetical document", func(t *testing.T) {
		retr, calls := countRetriever(t, "original")
		r, err := knowledge.HyDE(knowledge.HyDEConfig{
			Retriever:    retr,
			KeepOriginal: true,
			Generator: p4KGenerator(func(context.Context, string) (string, error) {
				return "original", nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Retrieve(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 1 {
			t.Fatalf("retriever calls = %d, want 1", calls.Load())
		}
	})
}

func TestP4KnowledgeRRFWithinListDuplicateSensitivity(t *testing.T) {
	q := knowledge.Query{Text: "q", Collection: "kb", TopK: 5, Principal: p4KPrincipal()}
	for _, order := range []string{"public-first", "secret-first"} {
		public := p4KHit("dup", knowledge.Public, "public text")
		secret := p4KHit("dup", knowledge.Secret, "secret text")
		hits := []knowledge.Hit{public, secret}
		if order == "secret-first" {
			hits = []knowledge.Hit{secret, public}
		}
		retr := p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			return hits, nil
		})
		t.Run(order+"/hybrid", func(t *testing.T) {
			h, err := knowledge.Hybrid(60, retr)
			if err != nil {
				t.Fatal(err)
			}
			got, err := h.Retrieve(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Sensitivity != knowledge.Secret {
				t.Fatalf("hits = %+v, want one Secret hit", got)
			}
		})
		t.Run(order+"/rewrite", func(t *testing.T) {
			r, err := knowledge.Rewrite(knowledge.RewriteConfig{Retriever: retr, Rewriter: p4KRewriterOK()})
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.Retrieve(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Sensitivity != knowledge.Secret {
				t.Fatalf("hits = %+v, want one Secret hit", got)
			}
		})
		t.Run(order+"/pipeline filters secret", func(t *testing.T) {
			h, err := knowledge.Hybrid(60, retr)
			if err != nil {
				t.Fatal(err)
			}
			pipe, err := knowledge.NewPipeline(h, &testkit.Recorder{})
			if err != nil {
				t.Fatal(err)
			}
			res, err := pipe.Retrieve(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Context.Blocks) != 0 || len(res.Citations) != 0 {
				t.Fatalf("secret duplicate reached context: %+v", res)
			}
		})
	}
}

func TestP4KnowledgePipelineUntrustedAndAuditClean(t *testing.T) {
	rawQuery := "RAW-QUERY-SECRET-123"
	rawHit := "RAW-HIT-TEXT-456"
	var logs bytes.Buffer
	rec := &testkit.Recorder{}
	sink := p4KMultiSink{rec, gobellim.SlogSink{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}}
	pipe, err := knowledge.NewPipeline(p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
		return []knowledge.Hit{p4KHit("c1", knowledge.Patterns, rawHit)}, nil
	}), sink)
	if err != nil {
		t.Fatal(err)
	}
	res, err := pipe.Retrieve(context.Background(), knowledge.Query{
		Text: rawQuery, Collection: "kb", Principal: p4KPrincipal(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Context.Blocks) != 1 || res.Context.Blocks[0].Sensitivity != gobellim.Patterns {
		t.Fatalf("blocks = %+v", res.Context.Blocks)
	}
	events := rec.Events()
	if len(events) != 1 || events[0].Kind != gobellim.EventKind("knowledge.retrieved") ||
		events[0].Integrity != gobellim.Untrusted || events[0].Sensitivity != gobellim.Patterns || events[0].Hits != 1 {
		t.Fatalf("audit = %+v", events)
	}
	p4KCheckAuditClean(t, events, rawQuery, rawHit)
	if strings.Contains(logs.String(), rawQuery) || strings.Contains(logs.String(), rawHit) {
		t.Fatalf("slog audit leaked raw text: %s", logs.String())
	}

	type p4KnowInput struct {
		Context gobellim.Context
	}
	type p4KnowOutput struct {
		Reply string `json:"reply" gobellim:"required"`
	}
	engine, err := gobellim.New(
		gobellim.WithModel(testkit.NewFakeModel(testkit.Reply(`{"reply":"ok"}`))),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[p4KnowInput, p4KnowOutput](engine, gobellim.TaskConfig{
		Name: "p4.knowledge.context", Instruction: "answer",
	})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := task.Run(context.Background(), p4KPrincipal(), p4KnowInput{Context: res.Context})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Status != gobellim.TaskCompleted || tr.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("status=%v label=%+v, want Untrusted", tr.Status, tr.Label)
	}
}

func TestP4KnowledgeSearchToolGoesThroughGate(t *testing.T) {
	type p4SearchOut struct {
		Reply string `json:"reply" gobellim:"required"`
	}
	newTask := func(t *testing.T, allow *atomic.Bool, calls *atomic.Int32, gotPerm *atomic.Value, gotRes *atomic.Value) *gobellim.Task[struct{}, p4SearchOut] {
		t.Helper()
		pipe, err := knowledge.NewPipeline(p4KRetriever(func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			calls.Add(1)
			return []knowledge.Hit{p4KHit("c1", knowledge.Public, "hit text")}, nil
		}), &testkit.Recorder{})
		if err != nil {
			t.Fatal(err)
		}
		tool, err := knowledge.NewSearchTool(knowledge.SearchConfig{
			Collection: "kb", Pipeline: pipe,
		})
		if err != nil {
			t.Fatal(err)
		}
		authz := gobellim.AuthorizerFunc(func(_ context.Context, _ gobellim.Principal, perm string, res gobellim.Resource) (bool, error) {
			gotPerm.Store(perm)
			gotRes.Store(res)
			return allow.Load(), nil
		})
		model := testkit.NewFakeModel(
			testkit.Call("knowledge.search", map[string]string{"Query": "find"}),
			testkit.Reply(`{"reply":"done"}`),
		)
		engine, err := gobellim.New(
			gobellim.WithModel(model),
			gobellim.WithAuthorizer(authz),
			gobellim.WithAudit(testkit.DiscardAudit()),
		)
		if err != nil {
			t.Fatal(err)
		}
		task, err := gobellim.NewTask[struct{}, p4SearchOut](engine, gobellim.TaskConfig{
			Name: "p4.search", Instruction: "search", Tools: []gobellim.ToolDef{tool},
		})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}

	allow := &atomic.Bool{}
	var calls atomic.Int32
	var gotPerm, gotRes atomic.Value
	task := newTask(t, allow, &calls, &gotPerm, &gotRes)
	res, err := task.Run(context.Background(), gobellim.Principal{UserID: "u1", Tenant: "acme"}, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Denied != 1 || calls.Load() != 0 {
		t.Fatalf("denied=%d calls=%d, want deny without handler", res.Denied, calls.Load())
	}
	if gotPerm.Load() != "knowledge:search" {
		t.Fatalf("permission = %v", gotPerm.Load())
	}
	if resv, ok := gotRes.Load().(gobellim.Resource); !ok || resv.Type != "knowledge_collection" || resv.ID != "kb" || resv.TenantID != "acme" {
		t.Fatalf("resource = %#v", gotRes.Load())
	}

	allow.Store(true)
	var calls2 atomic.Int32
	var perm2, res2 atomic.Value
	task2 := newTask(t, allow, &calls2, &perm2, &res2)
	result, err := task2.Run(context.Background(), gobellim.Principal{UserID: "u1", Tenant: "acme"}, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != gobellim.TaskCompleted || result.Denied != 0 || calls2.Load() != 1 {
		t.Fatalf("status=%v denied=%d calls=%d", result.Status, result.Denied, calls2.Load())
	}
}

func TestP4KnowledgeLargeListsConcurrent(t *testing.T) {
	mk := func(offset int) p4KRetriever {
		return func(context.Context, knowledge.Query) ([]knowledge.Hit, error) {
			out := make([]knowledge.Hit, 0, 300)
			for i := 0; i < 300; i++ {
				id := fmt.Sprintf("c%04d", (i+offset)%400)
				out = append(out, p4KHit(id, knowledge.Public, "text"))
			}
			return out, nil
		}
	}
	h, err := knowledge.Hybrid(60, mk(0), mk(17))
	if err != nil {
		t.Fatal(err)
	}
	q := knowledge.Query{Text: "q", Collection: "kb", TopK: 10, Principal: p4KPrincipal()}
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := h.Retrieve(context.Background(), q)
			if err != nil {
				errs <- err
				return
			}
			if len(got) != 10 {
				errs <- fmt.Errorf("hits = %d, want 10", len(got))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

type p4KMultiSink []gobellim.Sink

func (m p4KMultiSink) Emit(ctx context.Context, e gobellim.Event) {
	for _, s := range m {
		s.Emit(ctx, e)
	}
}

func p4KCheckAuditClean(t *testing.T, v any, forbidden ...string) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal audit: %v", err)
	}
	text := string(data)
	for _, s := range forbidden {
		if strings.Contains(text, s) {
			t.Fatalf("audit leaked %q: %s", s, text)
		}
	}
}
