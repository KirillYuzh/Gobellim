package knowledge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type ctxTestCompressorFunc func(context.Context, string, []Hit) ([]Hit, error)

func (f ctxTestCompressorFunc) Compress(ctx context.Context, query string, hits []Hit) ([]Hit, error) {
	return f(ctx, query, hits)
}

func TestCompressRecipePreservesOriginalFieldsAndDropsSecret(t *testing.T) {
	source := gobellim.SourceRef{Kind: "doc", ID: "d-a"}
	original := []Hit{
		{
			ChunkID: "a", DocumentID: "d-a", Version: "v2", TenantID: "t1",
			Text: "original A", Source: source, Sensitivity: Internal,
			Score: 0.9, Metadata: map[string]string{"k": "v"}, ParentID: "p-a",
		},
		{
			ChunkID: "secret", DocumentID: "d-s", Version: "v1", TenantID: "t1",
			Text: "SECRET-TEXT", Sensitivity: Secret, Score: 1,
		},
		{
			ChunkID: "b", DocumentID: "d-b", Version: "v1", TenantID: "t1",
			Text: "original B", Sensitivity: Public, Score: 0.5,
		},
	}
	var calls int
	var gotQuery string
	var gotIDs []string
	compressor := ctxTestCompressorFunc(func(_ context.Context, query string, hits []Hit) ([]Hit, error) {
		calls++
		gotQuery = query
		gotIDs = hitIDs(hits)
		for i := range hits {
			if hits[i].Sensitivity == Secret {
				t.Fatalf("compressor received secret hit %+v", hits[i])
			}
			hits[i].Text = "mutated input"
			if hits[i].Metadata != nil {
				hits[i].Metadata["k"] = "mutated"
			}
		}
		hits[0].Text = "compressed A"
		hits[0].TenantID = "t-other"
		hits[0].Sensitivity = Public
		hits[0].Source = gobellim.SourceRef{}
		hits[0].Score = 99
		hits[0].Metadata = map[string]string{"evil": "yes"}
		return []Hit{hits[0]}, nil
	})
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		if !queriesEqual(q, recipeQuery()) {
			t.Fatalf("retriever query = %+v", q)
		}
		return original, nil
	})
	r, err := Compress(CompressConfig{Retriever: retriever, Compressor: compressor})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("compressor calls = %d, want 1", calls)
	}
	if gotQuery != recipeQuery().Text {
		t.Fatalf("compressor query = %q, want %q", gotQuery, recipeQuery().Text)
	}
	if !slices.Equal(gotIDs, []string{"a", "b"}) {
		t.Fatalf("compressor input ids = %v, want [a b]", gotIDs)
	}
	if len(got) != 1 || got[0].ChunkID != "a" {
		t.Fatalf("output = %+v, want single chunk a", got)
	}
	out := got[0]
	if out.Text != "compressed A" {
		t.Fatalf("output text = %q, want compressed A", out.Text)
	}
	if out.DocumentID != "d-a" || out.Version != "v2" || out.TenantID != "t1" ||
		out.Source != source || out.Sensitivity != Internal || out.Score != 0.9 ||
		out.ParentID != "p-a" {
		t.Fatalf("output fields = %+v, want original fields", out)
	}
	if len(out.Metadata) != 1 || out.Metadata["k"] != "v" {
		t.Fatalf("output metadata = %v, want original", out.Metadata)
	}
	if len(original[0].Metadata) != 1 || original[0].Metadata["k"] != "v" {
		t.Fatalf("retriever hit mutated: %v", original[0].Metadata)
	}
}

func TestCompressRecipeFiltersAndReorders(t *testing.T) {
	hits := []Hit{
		hit("a", Public, "A"),
		hit("b", Internal, "B"),
		hit("c", Patterns, "C"),
	}
	r, err := Compress(CompressConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return hits, nil }),
		Compressor: ctxTestCompressorFunc(func(_ context.Context, _ string, in []Hit) ([]Hit, error) {
			return []Hit{in[2], in[0]}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if gotIDs := hitIDs(got); !slices.Equal(gotIDs, []string{"c", "a"}) {
		t.Fatalf("output ids = %v, want [c a]", gotIDs)
	}
	if findHit(got, "c").Sensitivity != Patterns || findHit(got, "a").Sensitivity != Public {
		t.Fatalf("output sensitivities = %+v", got)
	}
}

func TestCompressRecipeNoVisibleHitsSkipsCompressor(t *testing.T) {
	calls := 0
	compressor := ctxTestCompressorFunc(func(context.Context, string, []Hit) ([]Hit, error) {
		calls++
		return nil, errors.New("must not be called")
	})
	for _, tc := range []struct {
		name string
		hits []Hit
	}{
		{name: "empty retriever result"},
		{name: "only secret hits", hits: []Hit{hit("s", Secret, "secret")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Compress(CompressConfig{
				Retriever:  retrieverFunc(func(context.Context, Query) ([]Hit, error) { return tc.hits, nil }),
				Compressor: compressor,
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.Retrieve(context.Background(), recipeQuery())
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || len(got) != 0 {
				t.Fatalf("output = %#v, want empty non-nil slice", got)
			}
			if calls != 0 {
				t.Fatalf("compressor calls = %d, want 0", calls)
			}
		})
	}
}

func TestCompressRecipeErrorsAndBudgets(t *testing.T) {
	base := []Hit{hit("a", Public, "A"), hit("b", Internal, "B")}
	for _, tc := range []struct {
		name       string
		hits       []Hit
		output     []Hit
		maxHits    int
		maxBytes   int
		wantErr    error
		wantNoCall bool
	}{
		{
			name:    "unknown chunk id",
			output:  []Hit{{ChunkID: "z", Text: "Z"}},
			wantErr: ErrInvalidQuery,
		},
		{
			name:    "duplicate chunk id",
			output:  []Hit{{ChunkID: "a", Text: "A"}, {ChunkID: "a", Text: "A2"}},
			wantErr: ErrInvalidQuery,
		},
		{
			name:    "empty text",
			output:  []Hit{{ChunkID: "a", Text: ""}},
			wantErr: ErrInvalidQuery,
		},
		{
			name:    "whitespace text",
			output:  []Hit{{ChunkID: "a", Text: "   "}},
			wantErr: ErrInvalidQuery,
		},
		{
			name:    "output exceeds max hits",
			hits:    []Hit{hit("a", Public, "A")},
			output:  []Hit{{ChunkID: "a", Text: "A"}, {ChunkID: "a", Text: "A"}},
			maxHits: 1,
			wantErr: ErrBudget,
		},
		{
			name:     "output exceeds max context bytes",
			output:   []Hit{{ChunkID: "a", Text: "123456"}, {ChunkID: "b", Text: "7"}},
			maxBytes: 5,
			wantErr:  ErrBudget,
		},
		{
			name:       "input exceeds max hits before compressor",
			hits:       []Hit{hit("a", Public, "A"), hit("b", Public, "B"), hit("c", Public, "C")},
			output:     []Hit{{ChunkID: "a", Text: "A"}},
			maxHits:    2,
			wantErr:    ErrBudget,
			wantNoCall: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := tc.hits
			if hits == nil {
				hits = base
			}
			calls := 0
			r, err := Compress(CompressConfig{
				Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return hits, nil }),
				Compressor: ctxTestCompressorFunc(func(context.Context, string, []Hit) ([]Hit, error) {
					calls++
					return tc.output, nil
				}),
				MaxHits:         tc.maxHits,
				MaxContextBytes: tc.maxBytes,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Retrieve(context.Background(), recipeQuery())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantNoCall && calls != 0 {
				t.Fatalf("compressor calls = %d, want 0", calls)
			}
			if !tc.wantNoCall && calls != 1 {
				t.Fatalf("compressor calls = %d, want 1", calls)
			}
		})
	}
}

func TestCompressRecipeConfigAndPortErrors(t *testing.T) {
	retriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{hit("a", Public, "A")}, nil
	})
	compressor := ctxTestCompressorFunc(func(_ context.Context, _ string, hits []Hit) ([]Hit, error) {
		return hits, nil
	})
	for _, tc := range []struct {
		name string
		cfg  CompressConfig
	}{
		{name: "nil retriever", cfg: CompressConfig{Compressor: compressor}},
		{name: "nil compressor", cfg: CompressConfig{Retriever: retriever}},
		{name: "negative max hits", cfg: CompressConfig{Retriever: retriever, Compressor: compressor, MaxHits: -1}},
		{name: "negative max bytes", cfg: CompressConfig{Retriever: retriever, Compressor: compressor, MaxContextBytes: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Compress(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}

	retrieverErr := errors.New("retriever failed")
	r, err := Compress(CompressConfig{
		Retriever:  retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, retrieverErr }),
		Compressor: compressor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, retrieverErr) {
		t.Fatalf("retriever err = %v, want wrapped", err)
	}

	compressorErr := errors.New("compressor failed")
	r, err = Compress(CompressConfig{
		Retriever: retriever,
		Compressor: ctxTestCompressorFunc(func(context.Context, string, []Hit) ([]Hit, error) {
			return nil, compressorErr
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, compressorErr) {
		t.Fatalf("compressor err = %v, want wrapped", err)
	}

	r, err = Compress(CompressConfig{Retriever: retriever, Compressor: compressor})
	if err != nil {
		t.Fatal(err)
	}
	var nilCtx context.Context
	if _, err := r.Retrieve(nilCtx, recipeQuery()); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("nil ctx err = %v, want ErrInvalidQuery", err)
	}

	badTenant := []Hit{{ChunkID: "a", TenantID: "t2", Text: "A", Sensitivity: Public}}
	calls := 0
	r, err = Compress(CompressConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return badTenant, nil }),
		Compressor: ctxTestCompressorFunc(func(context.Context, string, []Hit) ([]Hit, error) {
			calls++
			return nil, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("bad tenant err = %v, want ErrTenantMismatch", err)
	}
	if calls != 0 {
		t.Fatalf("compressor called for invalid hit: %d", calls)
	}
}

func TestCompressRecipeDefaults(t *testing.T) {
	fifty := make([]Hit, 50)
	for i := range fifty {
		fifty[i] = hit(string(rune('a'+i%26))+strings.Repeat("x", i/26), Public, "t")
	}
	compressor := ctxTestCompressorFunc(func(_ context.Context, _ string, hits []Hit) ([]Hit, error) {
		return hits, nil
	})
	r, err := Compress(CompressConfig{
		Retriever:  retrieverFunc(func(context.Context, Query) ([]Hit, error) { return fifty, nil }),
		Compressor: compressor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.Retrieve(context.Background(), recipeQuery()); err != nil || len(got) != 50 {
		t.Fatalf("default max hits: len = %d, err = %v", len(got), err)
	}

	fiftyOne := append(append([]Hit(nil), fifty...), hit("extra", Public, "t"))
	r, err = Compress(CompressConfig{
		Retriever:  retrieverFunc(func(context.Context, Query) ([]Hit, error) { return fiftyOne, nil }),
		Compressor: compressor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("51 hits err = %v, want ErrBudget", err)
	}

	big := []Hit{hit("a", Public, "A")}
	r, err = Compress(CompressConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return big, nil }),
		Compressor: ctxTestCompressorFunc(func(context.Context, string, []Hit) ([]Hit, error) {
			return []Hit{{ChunkID: "a", Text: strings.Repeat("x", defaultMaxContextBytes+1)}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("default context bytes err = %v, want ErrBudget", err)
	}
}

func TestAutoMergeRecipeThresholdAndOrder(t *testing.T) {
	children := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "child 1", Sensitivity: Public},
		{ChunkID: "c2", TenantID: "t1", Text: "child 2", Sensitivity: Internal},
		{ChunkID: "c3", ParentID: "p2", TenantID: "t1", Text: "child 3", Sensitivity: Public},
		{ChunkID: "c4", ParentID: "p1", TenantID: "t1", Text: "child 4", Sensitivity: Public},
		{ChunkID: "c5", ParentID: "p2", TenantID: "t1", Text: "child 5", Sensitivity: Public},
	}
	var fetchCalls int
	var gotIDs []string
	var gotQuery Query
	fetcher := fetcherFunc(func(_ context.Context, q Query, ids []string) ([]Hit, error) {
		fetchCalls++
		gotQuery = q
		gotIDs = slices.Clone(ids)
		return []Hit{
			{ChunkID: "p2", DocumentID: "d-p2", TenantID: "t1", Text: "parent 2", Sensitivity: Public},
			{ChunkID: "p1", DocumentID: "d-p1", TenantID: "t1", Text: "parent 1", Sensitivity: Public},
		}, nil
	})
	retriever := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		if !queriesEqual(q, recipeQuery()) {
			t.Fatalf("retriever query = %+v", q)
		}
		return children, nil
	})
	r, err := AutoMerge(AutoMergeConfig{Retriever: retriever, Fetcher: fetcher})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if fetchCalls != 1 {
		t.Fatalf("fetch calls = %d, want 1", fetchCalls)
	}
	if !slices.Equal(gotIDs, []string{"p1", "p2"}) {
		t.Fatalf("requested parent ids = %v, want [p1 p2]", gotIDs)
	}
	if !queriesEqual(gotQuery, recipeQuery()) {
		t.Fatalf("fetcher query = %+v, want %+v", gotQuery, recipeQuery())
	}
	wantIDs := []string{"p1", "c2", "p2"}
	if gotIDsOut := hitIDs(got); !slices.Equal(gotIDsOut, wantIDs) {
		t.Fatalf("output ids = %v, want %v", gotIDsOut, wantIDs)
	}
	if findHit(got, "p1").Text != "parent 1" || findHit(got, "p2").Text != "parent 2" {
		t.Fatalf("parent texts = %+v", got)
	}
	if findHit(got, "p1").DocumentID != "d-p1" || findHit(got, "p2").DocumentID != "d-p2" {
		t.Fatalf("parent fields = %+v", got)
	}
	if children[0].Text != "child 1" || children[0].ParentID != "p1" {
		t.Fatalf("input children mutated: %+v", children[0])
	}
}

func TestAutoMergeRecipeBelowThresholdPassesThroughWithoutFetch(t *testing.T) {
	hits := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "child 1", Sensitivity: Public},
		{ChunkID: "c2", TenantID: "t1", Text: "plain", Sensitivity: Internal},
		{ChunkID: "c3", ParentID: "p2", TenantID: "t1", Text: "child 3", Sensitivity: Public},
		{ChunkID: "c4", ParentID: "p1", TenantID: "t1", Text: "child 4", Sensitivity: Public},
	}
	fetchCalls := 0
	r, err := AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return hits, nil }),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			fetchCalls++
			return nil, errors.New("must not be called")
		}),
		MinChildren: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if fetchCalls != 0 {
		t.Fatalf("fetch calls = %d, want 0", fetchCalls)
	}
	if gotIDs := hitIDs(got); !slices.Equal(gotIDs, []string{"c1", "c2", "c3", "c4"}) {
		t.Fatalf("output ids = %v, want unchanged", gotIDs)
	}
	for i := range hits {
		if got[i].Text != hits[i].Text || got[i].Sensitivity != hits[i].Sensitivity || got[i].ParentID != hits[i].ParentID {
			t.Fatalf("output[%d] = %+v, want %+v", i, got[i], hits[i])
		}
	}
}

func TestAutoMergeRecipeMinChildrenOneAndMixedParents(t *testing.T) {
	hits := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "child 1", Sensitivity: Public},
		{ChunkID: "c2", ParentID: "p2", TenantID: "t1", Text: "child 2", Sensitivity: Public},
		{ChunkID: "c3", TenantID: "t1", Text: "plain", Sensitivity: Public},
	}
	var gotIDs []string
	r, err := AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return hits, nil }),
		Fetcher: fetcherFunc(func(_ context.Context, _ Query, ids []string) ([]Hit, error) {
			gotIDs = slices.Clone(ids)
			return []Hit{
				{ChunkID: "p1", TenantID: "t1", Text: "parent 1", Sensitivity: Public},
				{ChunkID: "p2", TenantID: "t1", Text: "parent 2", Sensitivity: Public},
			}, nil
		}),
		MinChildren: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotIDs, []string{"p1", "p2"}) {
		t.Fatalf("requested ids = %v, want [p1 p2]", gotIDs)
	}
	if gotIDsOut := hitIDs(got); !slices.Equal(gotIDsOut, []string{"p1", "p2", "c3"}) {
		t.Fatalf("output ids = %v, want [p1 p2 c3]", gotIDsOut)
	}

	// A parent below the threshold passes its children through while another
	// parent is merged.
	mixed := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "child 1", Sensitivity: Public},
		{ChunkID: "c2", ParentID: "p2", TenantID: "t1", Text: "child 2", Sensitivity: Public},
		{ChunkID: "c3", ParentID: "p1", TenantID: "t1", Text: "child 3", Sensitivity: Public},
	}
	gotIDs = nil
	r, err = AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return mixed, nil }),
		Fetcher: fetcherFunc(func(_ context.Context, _ Query, ids []string) ([]Hit, error) {
			gotIDs = slices.Clone(ids)
			return []Hit{{ChunkID: "p1", TenantID: "t1", Text: "parent 1", Sensitivity: Public}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err = r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotIDs, []string{"p1"}) {
		t.Fatalf("mixed requested ids = %v, want [p1]", gotIDs)
	}
	if gotIDsOut := hitIDs(got); !slices.Equal(gotIDsOut, []string{"p1", "c2"}) {
		t.Fatalf("mixed output ids = %v, want [p1 c2]", gotIDsOut)
	}
}

func TestAutoMergeRecipeNeverLowersSensitivity(t *testing.T) {
	hits := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "c1", Sensitivity: Internal},
		{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Text: "c2", Sensitivity: Public},
		{ChunkID: "c3", ParentID: "p2", TenantID: "t1", Text: "c3", Sensitivity: Secret},
		{ChunkID: "c4", ParentID: "p3", TenantID: "t1", Text: "c4", Sensitivity: Public},
	}
	r, err := AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return hits, nil }),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			return []Hit{
				{ChunkID: "p1", TenantID: "t1", Text: "p1", Sensitivity: Public},
				{ChunkID: "p2", TenantID: "t1", Text: "p2", Sensitivity: Public},
				{ChunkID: "p3", TenantID: "t1", Text: "p3", Sensitivity: Secret},
			}, nil
		}),
		MinChildren: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Sensitivity{"p1": Internal, "p2": Secret, "p3": Secret}
	for id, sens := range want {
		if gotSens := findHit(got, id).Sensitivity; gotSens != sens {
			t.Fatalf("%s sensitivity = %v, want %v", id, gotSens, sens)
		}
	}
}

func TestAutoMergeRecipeErrorsAndBudgets(t *testing.T) {
	children := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "c1", Sensitivity: Public},
		{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Text: "c2", Sensitivity: Public},
		{ChunkID: "c3", ParentID: "p2", TenantID: "t1", Text: "c3", Sensitivity: Public},
		{ChunkID: "c4", ParentID: "p2", TenantID: "t1", Text: "c4", Sensitivity: Public},
	}
	baseRetriever := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return children, nil })
	baseFetcher := fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
		return []Hit{
			{ChunkID: "p1", TenantID: "t1", Text: "parent 1", Sensitivity: Public},
			{ChunkID: "p2", TenantID: "t1", Text: "parent 2", Sensitivity: Public},
		}, nil
	})

	if _, err := AutoMerge(AutoMergeConfig{Fetcher: baseFetcher}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil retriever err = %v", err)
	}
	if _, err := AutoMerge(AutoMergeConfig{Retriever: baseRetriever}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil fetcher err = %v", err)
	}
	for _, cfg := range []AutoMergeConfig{
		{Retriever: baseRetriever, Fetcher: baseFetcher, MinChildren: -1},
		{Retriever: baseRetriever, Fetcher: baseFetcher, MaxParents: -1},
		{Retriever: baseRetriever, Fetcher: baseFetcher, MaxParentBytes: -1},
	} {
		if _, err := AutoMerge(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("negative limit err = %v", err)
		}
	}

	retrieverErr := errors.New("retriever failed")
	r, err := AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, retrieverErr }),
		Fetcher:   baseFetcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, retrieverErr) {
		t.Fatalf("retriever err = %v, want wrapped", err)
	}

	fetcherErr := errors.New("fetcher failed")
	r, err = AutoMerge(AutoMergeConfig{
		Retriever: baseRetriever,
		Fetcher:   fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) { return nil, fetcherErr }),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, fetcherErr) {
		t.Fatalf("fetcher err = %v, want wrapped", err)
	}

	r, err = AutoMerge(AutoMergeConfig{Retriever: baseRetriever, Fetcher: baseFetcher})
	if err != nil {
		t.Fatal(err)
	}
	var nilCtx context.Context
	if _, err := r.Retrieve(nilCtx, recipeQuery()); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("nil ctx err = %v, want ErrInvalidQuery", err)
	}

	// Too many selected parents fails before the fetcher is called.
	fetchCalls := 0
	r, err = AutoMerge(AutoMergeConfig{
		Retriever: baseRetriever,
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			fetchCalls++
			return baseFetcher(context.Background(), Query{}, nil)
		}),
		MaxParents: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("max parents err = %v, want ErrBudget", err)
	}
	if fetchCalls != 0 {
		t.Fatalf("fetcher calls = %d, want 0", fetchCalls)
	}

	// Parent byte budget counts all returned parents.
	for _, tc := range []struct {
		name    string
		parents []Hit
		maxByte int
	}{
		{
			name:    "single parent exceeds",
			parents: []Hit{{ChunkID: "p1", TenantID: "t1", Text: "parent 1", Sensitivity: Public}},
			maxByte: 7,
		},
		{
			name: "accumulated parents exceed",
			parents: []Hit{
				{ChunkID: "p1", TenantID: "t1", Text: "123456", Sensitivity: Public},
				{ChunkID: "p2", TenantID: "t1", Text: "123456", Sensitivity: Public},
			},
			maxByte: 10,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) { return tc.parents, nil })
			r, err := AutoMerge(AutoMergeConfig{Retriever: baseRetriever, Fetcher: base, MaxParentBytes: tc.maxByte})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
				t.Fatalf("parent bytes err = %v, want ErrBudget", err)
			}
		})
	}

	badChild := []Hit{{ChunkID: "c1", ParentID: "p1", TenantID: "t2", Text: "c1", Sensitivity: Public}}
	fetchCalls = 0
	r, err = AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return badChild, nil }),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			fetchCalls++
			return nil, nil
		}),
		MinChildren: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("child tenant err = %v, want ErrTenantMismatch", err)
	}
	if fetchCalls != 0 {
		t.Fatalf("fetcher called for invalid child: %d", fetchCalls)
	}

	for _, tc := range []struct {
		name   string
		parent []Hit
		want   error
	}{
		{name: "missing parent", parent: nil, want: ErrInvalidQuery},
		{name: "unknown parent", parent: []Hit{{ChunkID: "p9", TenantID: "t1", Text: "p9", Sensitivity: Public}}, want: ErrInvalidQuery},
		{name: "duplicate parent", parent: []Hit{
			{ChunkID: "p1", TenantID: "t1", Text: "p1", Sensitivity: Public},
			{ChunkID: "p1", TenantID: "t1", Text: "p1 again", Sensitivity: Public},
		}, want: ErrInvalidQuery},
		{name: "foreign parent", parent: []Hit{{ChunkID: "p1", TenantID: "t2", Text: "p1", Sensitivity: Public}}, want: ErrTenantMismatch},
		{name: "unclassified parent", parent: []Hit{{ChunkID: "p1", TenantID: "t1", Text: "p1"}}, want: ErrUnclassified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			single := []Hit{
				{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "c1", Sensitivity: Public},
				{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Text: "c2", Sensitivity: Public},
			}
			r, err := AutoMerge(AutoMergeConfig{
				Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return single, nil }),
				Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
					return tc.parent, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestAutoMergeRecipeDefaultsAndZeroConfig(t *testing.T) {
	// Zero MinChildren defaults to 2: two children merge, one does not.
	two := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "c1", Sensitivity: Public},
		{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Text: "c2", Sensitivity: Public},
	}
	r, err := AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return two, nil }),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			return []Hit{{ChunkID: "p1", TenantID: "t1", Text: "parent 1", Sensitivity: Public}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Retrieve(context.Background(), recipeQuery())
	if err != nil {
		t.Fatal(err)
	}
	if ids := hitIDs(got); !slices.Equal(ids, []string{"p1"}) {
		t.Fatalf("default min children output = %v, want [p1]", ids)
	}

	// Zero MaxParents defaults to 8.
	var many []Hit
	for i := 0; i < 9; i++ {
		id := string(rune('a' + i))
		many = append(many,
			Hit{ChunkID: id + "1", ParentID: "p" + id, TenantID: "t1", Text: "c", Sensitivity: Public},
			Hit{ChunkID: id + "2", ParentID: "p" + id, TenantID: "t1", Text: "c", Sensitivity: Public},
		)
	}
	r, err = AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return many, nil }),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			return nil, errors.New("must not be called")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("9 parents err = %v, want ErrBudget", err)
	}

	// Zero MaxParentBytes defaults to 32 KiB.
	big := []Hit{
		{ChunkID: "c1", ParentID: "p1", TenantID: "t1", Text: "c1", Sensitivity: Public},
		{ChunkID: "c2", ParentID: "p1", TenantID: "t1", Text: "c2", Sensitivity: Public},
	}
	r, err = AutoMerge(AutoMergeConfig{
		Retriever: retrieverFunc(func(context.Context, Query) ([]Hit, error) { return big, nil }),
		Fetcher: fetcherFunc(func(context.Context, Query, []string) ([]Hit, error) {
			return []Hit{{
				ChunkID: "p1", TenantID: "t1",
				Text: strings.Repeat("x", defaultMaxParentBytes+1), Sensitivity: Public,
			}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retrieve(context.Background(), recipeQuery()); !errors.Is(err, ErrBudget) {
		t.Fatalf("default parent bytes err = %v, want ErrBudget", err)
	}
}
