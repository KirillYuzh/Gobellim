package memory

import (
	"context"
	"errors"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type fakeStore struct {
	appended  []Record
	appendErr error
	loadScope Scope
	loadQuery LoadQuery
	loadCalls int
	records   []Record
	loadErr   error
}

func (f *fakeStore) Append(_ context.Context, rec Record) error {
	if f.appendErr != nil {
		return f.appendErr
	}
	f.appended = append(f.appended, rec)
	return nil
}

func (f *fakeStore) Load(_ context.Context, scope Scope, q LoadQuery) ([]Record, error) {
	f.loadCalls++
	f.loadScope = scope
	f.loadQuery = q
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	return f.records, nil
}

func (f *fakeStore) Delete(context.Context, Scope, []string) error { return nil }

type fakeSearcher struct {
	calls   int
	scope   Scope
	query   string
	topK    int
	records []Record
	err     error
}

func (f *fakeSearcher) Search(_ context.Context, scope Scope, query string, topK int) ([]Record, error) {
	f.calls++
	f.scope = scope
	f.query = query
	f.topK = topK
	if f.err != nil {
		return nil, f.err
	}
	return f.records, nil
}

func testScope() Scope {
	return Scope{
		TenantID:     "t1",
		PrincipalID:  "u1",
		ResourceType: "doc",
		ResourceID:   "d1",
		ThreadID:     "th1",
	}
}

func testRecord(id string, kind Kind, sens Sensitivity, text string) Record {
	return Record{
		ID:          id,
		Scope:       testScope(),
		Kind:        kind,
		Text:        text,
		Sensitivity: sens,
	}
}

func TestSaveValidatesRecordAndStore(t *testing.T) {
	if err := Save(context.Background(), nil, testRecord("m1", History, Public, "x")); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil store err = %v, want ErrInvalidConfig", err)
	}
	store := &fakeStore{}
	if err := Save(nilContext(), store, testRecord("m1", History, Public, "x")); err == nil {
		t.Fatal("nil context accepted")
	}
	if len(store.appended) != 0 {
		t.Fatalf("appended %d records, want 0", len(store.appended))
	}

	valid := testRecord("m1", History, Public, "x")
	if err := Save(context.Background(), store, valid); err != nil {
		t.Fatalf("Save valid: %v", err)
	}
	if len(store.appended) != 1 || store.appended[0].ID != "m1" {
		t.Fatalf("appended = %+v", store.appended)
	}

	whitespace := testRecord("m2", History, Internal, "   ")
	if err := Save(context.Background(), store, whitespace); err != nil {
		t.Fatalf("whitespace text rejected: %v", err)
	}

	bad := []struct {
		name string
		rec  Record
		want error
	}{
		{name: "empty id", rec: func() Record { r := testRecord("", History, Public, "x"); return r }(), want: ErrInvalidRecord},
		{name: "missing tenant", rec: func() Record {
			r := testRecord("m1", History, Public, "x")
			r.Scope.TenantID = ""
			return r
		}(), want: ErrInvalidScope},
		{name: "missing principal", rec: func() Record {
			r := testRecord("m1", History, Public, "x")
			r.Scope.PrincipalID = ""
			return r
		}(), want: ErrInvalidScope},
		{name: "zero kind", rec: func() Record { r := testRecord("m1", Unclassified, Public, "x"); return r }(), want: ErrInvalidRecord},
		{name: "invalid kind", rec: testRecord("m1", Kind(99), Public, "x"), want: ErrInvalidRecord},
		{name: "zero sensitivity", rec: testRecord("m1", History, Unclassified, "x"), want: ErrUnclassified},
		{name: "invalid sensitivity", rec: testRecord("m1", History, Sensitivity(99), "x"), want: ErrUnclassified},
		{name: "empty text", rec: testRecord("m1", History, Public, ""), want: ErrInvalidRecord},
	}
	before := len(store.appended)
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			err := Save(context.Background(), store, tc.rec)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	if len(store.appended) != before {
		t.Fatalf("invalid records were appended: %d -> %d", before, len(store.appended))
	}

	boom := errors.New("append down")
	store.appendErr = boom
	if err := Save(context.Background(), store, valid); !errors.Is(err, boom) {
		t.Fatalf("append error = %v, want %v", err, boom)
	}
}

func nilContext() context.Context { return nil }

func TestLoadContextHappyPathFiltersSecretAndAppliesFallback(t *testing.T) {
	scope := testScope()
	store := &fakeStore{records: []Record{
		{
			ID: "m1", Scope: scope, Kind: History, Text: "public text",
			Sensitivity: Public, Source: gobellim.SourceRef{Kind: "doc", ID: "d1"},
		},
		testRecord("m2", History, Internal, "internal text"),
		testRecord("m3", History, Patterns, "mail alice@example.com"),
		testRecord("m4", History, Secret, "SECRET-TEXT"),
		testRecord("m5", History, Public, ""),
	}}
	ctx, err := LoadContext(context.Background(), store, scope, LoadQuery{Kind: History})
	if err != nil {
		t.Fatal(err)
	}
	if store.loadCalls != 1 || store.loadScope != scope {
		t.Fatalf("store load = calls %d scope %+v", store.loadCalls, store.loadScope)
	}
	if store.loadQuery != (LoadQuery{Kind: History, Limit: defaultLoadLimit}) {
		t.Fatalf("store query = %+v", store.loadQuery)
	}
	if len(ctx.Blocks) != 3 {
		t.Fatalf("blocks = %d, want 3: %+v", len(ctx.Blocks), ctx)
	}
	if ctx.Blocks[0].Text != "public text" || ctx.Blocks[0].Sensitivity != gobellim.Public {
		t.Fatalf("block 0 = %+v", ctx.Blocks[0])
	}
	if ctx.Blocks[0].Source != (gobellim.SourceRef{Kind: "doc", ID: "d1"}) {
		t.Fatalf("block 0 source = %+v", ctx.Blocks[0].Source)
	}
	if ctx.Blocks[1].Sensitivity != gobellim.Internal {
		t.Fatalf("block 1 sensitivity = %v, want internal", ctx.Blocks[1].Sensitivity)
	}
	if ctx.Blocks[1].Source != (gobellim.SourceRef{Kind: "memory", ID: "m2"}) {
		t.Fatalf("block 1 fallback source = %+v", ctx.Blocks[1].Source)
	}
	if ctx.Blocks[2].Sensitivity != gobellim.Patterns {
		t.Fatalf("block 2 sensitivity = %v, want patterns", ctx.Blocks[2].Sensitivity)
	}
	if ctx.Blocks[2].Source != (gobellim.SourceRef{Kind: "memory", ID: "m3"}) {
		t.Fatalf("block 2 fallback source = %+v", ctx.Blocks[2].Source)
	}
	for _, b := range ctx.Blocks {
		if strings.Contains(b.Text, "SECRET-TEXT") {
			t.Fatalf("secret text reached context: %+v", b)
		}
	}

	store.records = []Record{testRecord("m6", History, Public, "kept")}
	store.loadQuery = LoadQuery{}
	if _, err := LoadContext(context.Background(), store, scope, LoadQuery{Kind: History, Limit: 7}); err != nil {
		t.Fatal(err)
	}
	if store.loadQuery.Limit != 7 {
		t.Fatalf("explicit limit = %d, want 7", store.loadQuery.Limit)
	}

	store.records = []Record{{
		ID: "m7", Scope: Scope{TenantID: "t1", PrincipalID: "u1", ThreadID: "other", ResourceID: "other"},
		Kind: History, Text: "optional filter text", Sensitivity: Public,
	}}
	if _, err := LoadContext(context.Background(), store, Scope{TenantID: "t1", PrincipalID: "u1"}, LoadQuery{Kind: History}); err != nil {
		t.Fatalf("optional thread/resource filter rejected matching tenant/principal: %v", err)
	}
}

func TestLoadContextErrors(t *testing.T) {
	scope := testScope()
	validStore := &fakeStore{}
	validQuery := LoadQuery{Kind: History}
	if _, err := LoadContext(context.Background(), nil, scope, validQuery); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil store err = %v, want ErrInvalidConfig", err)
	}
	if _, err := LoadContext(nilContext(), validStore, scope, validQuery); err == nil {
		t.Fatal("nil context accepted")
	}
	if _, err := LoadContext(context.Background(), validStore, Scope{TenantID: "t1"}, validQuery); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("invalid scope err = %v, want ErrInvalidScope", err)
	}
	if _, err := LoadContext(context.Background(), validStore, scope, LoadQuery{}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("invalid kind err = %v, want ErrInvalidQuery", err)
	}
	if _, err := LoadContext(context.Background(), validStore, scope, LoadQuery{Kind: History, Limit: -1}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("negative limit err = %v, want ErrInvalidQuery", err)
	}
	if _, err := LoadContext(context.Background(), validStore, scope, LoadQuery{Kind: History, Limit: maxLoadLimit + 1}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("large limit err = %v, want ErrInvalidQuery", err)
	}
	boom := errors.New("load down")
	validStore.loadErr = boom
	if _, err := LoadContext(context.Background(), validStore, scope, validQuery); !errors.Is(err, boom) {
		t.Fatalf("load error = %v, want %v", err, boom)
	}

	bad := []struct {
		name string
		rec  Record
		want error
	}{
		{name: "wrong tenant", rec: func() Record {
			r := testRecord("m1", History, Public, "RAW-TEXT")
			r.Scope.TenantID = "t2"
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong principal", rec: func() Record {
			r := testRecord("m1", History, Public, "RAW-TEXT")
			r.Scope.PrincipalID = "u2"
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong thread", rec: func() Record {
			r := testRecord("m1", History, Public, "RAW-TEXT")
			r.Scope.ThreadID = "th2"
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong resource type", rec: func() Record {
			r := testRecord("m1", History, Public, "RAW-TEXT")
			r.Scope.ResourceType = "invoice"
			return r
		}(), want: ErrTenantMismatch},
		{name: "missing resource type", rec: func() Record {
			r := testRecord("m1", History, Public, "RAW-TEXT")
			r.Scope.ResourceType = ""
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong resource", rec: func() Record {
			r := testRecord("m1", History, Public, "RAW-TEXT")
			r.Scope.ResourceID = "d2"
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong kind", rec: testRecord("m1", Working, Public, "RAW-TEXT"), want: ErrInvalidRecord},
		{name: "invalid kind", rec: testRecord("m1", Kind(99), Public, "RAW-TEXT"), want: ErrInvalidRecord},
		{name: "unclassified sensitivity", rec: testRecord("m1", History, Unclassified, "RAW-TEXT"), want: ErrUnclassified},
		{name: "invalid sensitivity", rec: testRecord("m1", History, Sensitivity(99), "RAW-TEXT"), want: ErrUnclassified},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{records: []Record{tc.rec}}
			ctx, err := LoadContext(context.Background(), store, scope, LoadQuery{Kind: History})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(ctx.Blocks) != 0 {
				t.Fatalf("invalid record produced blocks: %+v", ctx)
			}
			if strings.Contains(err.Error(), "RAW-TEXT") {
				t.Fatalf("error leaks record text: %v", err)
			}
		})
	}
}

func TestSearchContextValidationAndFiltering(t *testing.T) {
	scope := testScope()
	if _, err := SearchContext(context.Background(), nil, scope, "q", 0); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil searcher err = %v, want ErrInvalidConfig", err)
	}
	searcher := &fakeSearcher{}
	if _, err := SearchContext(nilContext(), searcher, scope, "q", 0); err == nil {
		t.Fatal("nil context accepted")
	}
	if _, err := SearchContext(context.Background(), searcher, Scope{TenantID: "t1"}, "q", 0); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("invalid scope err = %v, want ErrInvalidScope", err)
	}
	if _, err := SearchContext(context.Background(), searcher, scope, "", 0); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("empty query err = %v, want ErrInvalidQuery", err)
	}
	if _, err := SearchContext(context.Background(), searcher, scope, "q", -1); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("negative top k err = %v, want ErrInvalidQuery", err)
	}
	if _, err := SearchContext(context.Background(), searcher, scope, "q", maxTopK+1); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("large top k err = %v, want ErrInvalidQuery", err)
	}
	if searcher.calls != 0 {
		t.Fatalf("searcher called %d times on validation error", searcher.calls)
	}

	searcher.records = []Record{
		{
			ID: "m1", Scope: scope, Kind: Semantic, Text: "public hit",
			Sensitivity: Public, Source: gobellim.SourceRef{Kind: "doc", ID: "d1"},
		},
		testRecord("m2", Semantic, Patterns, "phone +7 999 123-45-67"),
		testRecord("m3", Semantic, Internal, "internal hit"),
		testRecord("m4", Semantic, Secret, "SECRET-HIT"),
		testRecord("m5", Semantic, Public, ""),
	}
	ctx, err := SearchContext(context.Background(), searcher, scope, "find policy", 0)
	if err != nil {
		t.Fatal(err)
	}
	if searcher.calls != 1 || searcher.scope != scope || searcher.query != "find policy" || searcher.topK != defaultTopK {
		t.Fatalf("search call = calls %d scope %+v query %q topK %d", searcher.calls, searcher.scope, searcher.query, searcher.topK)
	}
	if len(ctx.Blocks) != 3 {
		t.Fatalf("blocks = %d, want 3: %+v", len(ctx.Blocks), ctx)
	}
	if ctx.Blocks[0].Text != "public hit" || ctx.Blocks[0].Source != (gobellim.SourceRef{Kind: "doc", ID: "d1"}) {
		t.Fatalf("block 0 = %+v", ctx.Blocks[0])
	}
	if ctx.Blocks[1].Sensitivity != gobellim.Patterns || ctx.Blocks[1].Source != (gobellim.SourceRef{Kind: "memory", ID: "m2"}) {
		t.Fatalf("block 1 = %+v", ctx.Blocks[1])
	}
	if ctx.Blocks[2].Sensitivity != gobellim.Internal {
		t.Fatalf("block 2 = %+v", ctx.Blocks[2])
	}
	for _, b := range ctx.Blocks {
		if strings.Contains(b.Text, "SECRET-HIT") {
			t.Fatalf("secret text reached context: %+v", b)
		}
	}

	if _, err := SearchContext(context.Background(), searcher, scope, "q", 3); err != nil {
		t.Fatal(err)
	}
	if searcher.topK != 3 {
		t.Fatalf("explicit top k = %d, want 3", searcher.topK)
	}

	const rawQuery = "RAW-QUERY-TEXT"
	secretText := "RAW-TEXT"
	bad := []struct {
		name string
		rec  Record
		want error
	}{
		{name: "wrong tenant", rec: func() Record {
			r := testRecord("m1", Semantic, Public, secretText)
			r.Scope.TenantID = "t2"
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong principal", rec: func() Record {
			r := testRecord("m1", Semantic, Public, secretText)
			r.Scope.PrincipalID = "u2"
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong thread", rec: func() Record {
			r := testRecord("m1", Semantic, Public, secretText)
			r.Scope.ThreadID = "th2"
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong resource type", rec: func() Record {
			r := testRecord("m1", Semantic, Public, secretText)
			r.Scope.ResourceType = "invoice"
			return r
		}(), want: ErrTenantMismatch},
		{name: "missing resource type", rec: func() Record {
			r := testRecord("m1", Semantic, Public, secretText)
			r.Scope.ResourceType = ""
			return r
		}(), want: ErrTenantMismatch},
		{name: "wrong resource", rec: func() Record {
			r := testRecord("m1", Semantic, Public, secretText)
			r.Scope.ResourceID = "d2"
			return r
		}(), want: ErrTenantMismatch},
		{name: "invalid kind", rec: testRecord("m1", Unclassified, Public, secretText), want: ErrInvalidRecord},
		{name: "zero sensitivity", rec: testRecord("m1", Semantic, Unclassified, secretText), want: ErrUnclassified},
		{name: "invalid sensitivity", rec: testRecord("m1", Semantic, Sensitivity(99), secretText), want: ErrUnclassified},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			s := &fakeSearcher{records: []Record{tc.rec}}
			ctx, err := SearchContext(context.Background(), s, scope, rawQuery, 0)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(ctx.Blocks) != 0 {
				t.Fatalf("invalid record produced blocks: %+v", ctx)
			}
			if strings.Contains(err.Error(), rawQuery) || strings.Contains(err.Error(), secretText) {
				t.Fatalf("error leaks raw text: %v", err)
			}
		})
	}

	boom := errors.New("backend down")
	s := &fakeSearcher{err: boom}
	if _, err := SearchContext(context.Background(), s, scope, rawQuery, 0); !errors.Is(err, boom) {
		t.Fatalf("search error = %v, want %v", err, boom)
	} else if strings.Contains(err.Error(), rawQuery) {
		t.Fatalf("error leaks raw query: %v", err)
	}
}

func TestSearchToolConfigTargetValidateAndRun(t *testing.T) {
	searcher := &fakeSearcher{}
	bad := []SearchConfig{
		{},
		{ResourceID: "d1", Searcher: searcher},
		{Searcher: searcher, TopK: -1},
		{Searcher: searcher, TopK: maxTopK + 1},
		{Searcher: searcher, MaxQueryBytes: -1},
	}
	for i, cfg := range bad {
		if _, err := NewSearchTool(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("case %d err = %v, want ErrInvalidConfig", i, err)
		}
	}

	tool, err := NewSearchTool(SearchConfig{Searcher: searcher})
	if err != nil {
		t.Fatal(err)
	}
	if tool.Name != "memory.recall" || tool.Permission != "memory:recall" || tool.Operation != gobellim.OperationRead {
		t.Fatalf("defaults = name %q permission %q operation %v", tool.Name, tool.Permission, tool.Operation)
	}
	p := gobellim.Principal{UserID: "u1", Tenant: "t1"}
	target := tool.Target(p, SearchArgs{Query: "q"})
	if target != (gobellim.Resource{Type: "memory_scope", ID: "principal:u1", TenantID: "t1"}) {
		t.Fatalf("default target = %+v", target)
	}
	if err := tool.Validate(context.Background(), p, SearchArgs{Query: ""}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("empty query err = %v, want ErrInvalidQuery", err)
	}
	if err := tool.Validate(context.Background(), p, SearchArgs{Query: strings.Repeat("x", 2048)}); err != nil {
		t.Fatalf("2048-byte query rejected: %v", err)
	}
	if err := tool.Validate(context.Background(), p, SearchArgs{Query: strings.Repeat("x", 2049)}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("2049-byte query err = %v, want ErrInvalidQuery", err)
	}

	threadTool, err := NewSearchTool(SearchConfig{
		Name: "custom.recall", Description: "recall", Permission: "memory:read",
		Searcher: searcher, ThreadID: "th9", ResourceType: "doc", ResourceID: "d1",
		MaxQueryBytes: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if threadTool.Name != "custom.recall" || threadTool.Description != "recall" || threadTool.Permission != "memory:read" {
		t.Fatalf("metadata = name %q description %q permission %q", threadTool.Name, threadTool.Description, threadTool.Permission)
	}
	target = threadTool.Target(p, SearchArgs{})
	if target != (gobellim.Resource{Type: "memory_scope", ID: "thread:th9", TenantID: "t1"}) {
		t.Fatalf("thread target = %+v", target)
	}
	if err := threadTool.Validate(context.Background(), p, SearchArgs{Query: "12345"}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("long query err = %v, want ErrInvalidQuery", err)
	}
	if err := threadTool.Validate(context.Background(), p, SearchArgs{Query: "1234"}); err != nil {
		t.Fatalf("valid query rejected: %v", err)
	}

	resourceTool, err := NewSearchTool(SearchConfig{
		Searcher: searcher, ResourceType: "doc", ResourceID: "d1",
	})
	if err != nil {
		t.Fatal(err)
	}
	target = resourceTool.Target(p, SearchArgs{})
	if target != (gobellim.Resource{Type: "memory_scope", ID: "resource:doc:d1", TenantID: "t1"}) {
		t.Fatalf("resource target = %+v", target)
	}

	searcher.records = []Record{
		{
			ID: "m1",
			Scope: Scope{
				TenantID: "t1", PrincipalID: "u1", ThreadID: "th9",
				ResourceType: "doc", ResourceID: "d1",
			},
			Kind: Semantic, Text: "recalled", Sensitivity: Public,
		},
	}
	ctx, err := threadTool.Run(context.Background(), p, SearchArgs{Query: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if searcher.scope != (Scope{
		TenantID: "t1", PrincipalID: "u1", ThreadID: "th9",
		ResourceType: "doc", ResourceID: "d1",
	}) {
		t.Fatalf("run scope = %+v", searcher.scope)
	}
	if searcher.query != "hello" {
		t.Fatalf("run query = %q", searcher.query)
	}
	if len(ctx.Blocks) != 1 || ctx.Blocks[0].Text != "recalled" {
		t.Fatalf("run context = %+v", ctx)
	}

	p2 := gobellim.Principal{UserID: "u2", Tenant: "t2"}
	searcher.records = []Record{{
		ID: "m2",
		Scope: Scope{
			TenantID: "t2", PrincipalID: "u2", ThreadID: "th9",
			ResourceType: "doc", ResourceID: "d1",
		},
		Kind: Semantic, Text: "other", Sensitivity: Public,
	}}
	ctx, err = threadTool.Run(context.Background(), p2, SearchArgs{Query: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if searcher.scope.TenantID != "t2" || searcher.scope.PrincipalID != "u2" {
		t.Fatalf("run used wrong principal: %+v", searcher.scope)
	}
	if len(ctx.Blocks) != 1 || ctx.Blocks[0].Text != "other" {
		t.Fatalf("second run context = %+v", ctx)
	}
}

func TestScopeIsolation(t *testing.T) {
	scope := Scope{TenantID: "t1", PrincipalID: "u1"}
	other := Scope{TenantID: "t2", PrincipalID: "u2"}
	if err := scope.Validate(); err != nil {
		t.Fatalf("valid scope rejected: %v", err)
	}
	if err := other.Validate(); err != nil {
		t.Fatalf("valid other scope rejected: %v", err)
	}

	rec := Record{
		ID: "m1", Scope: other, Kind: History, Text: "other tenant",
		Sensitivity: Public,
	}
	store := &fakeStore{records: []Record{rec}}
	if _, err := LoadContext(context.Background(), store, scope, LoadQuery{Kind: History}); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("load mixed tenant err = %v, want ErrTenantMismatch", err)
	}
	rec.Scope.TenantID = "t1"
	rec.Scope.PrincipalID = "u1"
	rec.Scope.ThreadID = "th1"
	store.records = []Record{rec}
	if _, err := LoadContext(context.Background(), store, Scope{TenantID: "t1", PrincipalID: "u1", ThreadID: "th2"}, LoadQuery{Kind: History}); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("load mixed thread err = %v, want ErrTenantMismatch", err)
	}

	searcher := &fakeSearcher{records: []Record{{
		ID: "m2", Scope: other, Kind: Semantic, Text: "other tenant",
		Sensitivity: Public,
	}}}
	if _, err := SearchContext(context.Background(), searcher, scope, "q", 0); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("search mixed tenant err = %v, want ErrTenantMismatch", err)
	}

	badRecord := Record{
		ID: "m3", Scope: Scope{TenantID: "t1"},
		Kind: History, Text: "x", Sensitivity: Public,
	}
	if err := badRecord.Validate(); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("record scope err = %v, want ErrInvalidScope", err)
	}
	if err := Save(context.Background(), &fakeStore{}, badRecord); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("save bad scope err = %v, want ErrInvalidScope", err)
	}
}
