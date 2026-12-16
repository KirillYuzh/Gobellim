package knowledge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type retrieverFunc func(context.Context, Query) ([]Hit, error)

func (f retrieverFunc) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	return f(ctx, q)
}

type rerankerFunc func(context.Context, string, []Hit) ([]Hit, error)

func (f rerankerFunc) Rerank(ctx context.Context, query string, hits []Hit) ([]Hit, error) {
	return f(ctx, query, hits)
}

func testPrincipal() gobellim.Principal {
	return gobellim.Principal{UserID: "u1", Tenant: "t1"}
}

func hit(id string, sens Sensitivity, text string) Hit {
	return Hit{
		ChunkID:     id,
		DocumentID:  "doc-" + id,
		Version:     "v1",
		TenantID:    "t1",
		Text:        text,
		Sensitivity: sens,
	}
}

func TestPipelineHappyPathFiltersSecretAndAuditsWithoutText(t *testing.T) {
	query := "find the policy"
	hits := []Hit{
		{
			ChunkID: "c1", DocumentID: "d1", Version: "v1", TenantID: "t1",
			Text: "public text", Source: gobellim.SourceRef{Kind: "doc", ID: "d1"},
			Sensitivity: Public,
		},
		hit("c2", Internal, "internal text"),
		hit("c3", Patterns, "patterns text"),
		hit("c4", Secret, "SECRET-TEXT"),
	}
	var gotQuery Query
	r := retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
		gotQuery = q
		return hits, nil
	})
	sink := &testkit.Recorder{}
	p, err := NewPipeline(r, sink)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Retrieve(context.Background(), Query{
		Text: query, Collection: "kb", Principal: testPrincipal(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotQuery.TopK != 5 {
		t.Fatalf("retriever TopK = %d, want default 5", gotQuery.TopK)
	}
	if len(res.Context.Blocks) != 3 {
		t.Fatalf("blocks = %d, want 3", len(res.Context.Blocks))
	}
	if res.Context.Blocks[0].Text != "public text" || res.Context.Blocks[0].Sensitivity != gobellim.Public {
		t.Fatalf("block 0 = %+v", res.Context.Blocks[0])
	}
	if res.Context.Blocks[0].Source != (gobellim.SourceRef{Kind: "doc", ID: "d1"}) {
		t.Fatalf("block 0 source = %+v", res.Context.Blocks[0].Source)
	}
	if res.Context.Blocks[1].Sensitivity != gobellim.Internal {
		t.Fatalf("block 1 sensitivity = %v, want internal", res.Context.Blocks[1].Sensitivity)
	}
	if res.Context.Blocks[1].Source != (gobellim.SourceRef{Kind: "knowledge", ID: "c2"}) {
		t.Fatalf("block 1 fallback source = %+v", res.Context.Blocks[1].Source)
	}
	if res.Context.Blocks[2].Sensitivity != gobellim.Patterns {
		t.Fatalf("block 2 sensitivity = %v, want patterns", res.Context.Blocks[2].Sensitivity)
	}
	for _, b := range res.Context.Blocks {
		if strings.Contains(b.Text, "SECRET-TEXT") {
			t.Fatalf("secret text reached context: %+v", b)
		}
	}
	if len(res.Citations) != 3 {
		t.Fatalf("citations = %d, want 3", len(res.Citations))
	}
	for i, want := range []string{"c1", "c2", "c3"} {
		if res.Citations[i].ChunkID != want {
			t.Fatalf("citation %d = %q, want %q", i, res.Citations[i].ChunkID, want)
		}
	}
	if res.Citations[1].Source != (gobellim.SourceRef{Kind: "knowledge", ID: "c2"}) {
		t.Fatalf("citation 1 fallback source = %+v", res.Citations[1].Source)
	}

	events := sink.Events()
	if len(events) != 1 {
		t.Fatalf("audit events = %d, want 1", len(events))
	}
	e := events[0]
	if e.Kind != gobellim.EventKind("knowledge.retrieved") {
		t.Fatalf("kind = %q", e.Kind)
	}
	if e.Tool != "knowledge.retrieve" || e.Tenant != "t1" || e.PrincipalID != "u1" || e.Collection != "kb" {
		t.Fatalf("audit identity = %+v", e)
	}
	if e.Hits != 3 || e.Integrity != gobellim.Untrusted || e.Sensitivity != gobellim.Patterns {
		t.Fatalf("audit summary = hits=%d integrity=%v sensitivity=%v", e.Hits, e.Integrity, e.Sensitivity)
	}
	if e.Error != "" {
		t.Fatalf("audit error = %q, want empty", e.Error)
	}
	sum := sha256.Sum256([]byte(query))
	if e.ArgsDigest != hex.EncodeToString(sum[:]) {
		t.Fatalf("args digest = %q, want sha256 hex", e.ArgsDigest)
	}
	assertNoRawText(t, events, query, "public text", "internal text", "patterns text", "SECRET-TEXT")
}

func assertNoRawText(t *testing.T, events []gobellim.Event, raw ...string) {
	t.Helper()
	data, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, s := range raw {
		if strings.Contains(text, s) {
			t.Fatalf("audit events contain raw text %q: %s", s, text)
		}
	}
}

func TestPipelineErrors(t *testing.T) {
	boom := errors.New("backend down")
	tests := []struct {
		name string
		hits []Hit
		rerr error
		opts []Option
		want error
	}{
		{name: "tenant mismatch", hits: []Hit{{ChunkID: "c1", TenantID: "t2", Sensitivity: Public, Text: "x"}}, want: ErrTenantMismatch},
		{name: "empty tenant", hits: []Hit{{ChunkID: "c1", TenantID: "", Sensitivity: Public, Text: "x"}}, want: ErrTenantMismatch},
		{name: "unclassified", hits: []Hit{{ChunkID: "c1", TenantID: "t1", Sensitivity: Unclassified, Text: "x"}}, want: ErrUnclassified},
		{name: "invalid sensitivity", hits: []Hit{{ChunkID: "c1", TenantID: "t1", Sensitivity: Sensitivity(99), Text: "x"}}, want: ErrUnclassified},
		{name: "empty chunk id", hits: []Hit{{ChunkID: "", TenantID: "t1", Sensitivity: Public, Text: "x"}}, want: ErrInvalidQuery},
		{name: "retriever error", rerr: boom, want: boom},
		{name: "context budget", hits: []Hit{{ChunkID: "c1", TenantID: "t1", Sensitivity: Public, Text: "0123456789"}}, opts: []Option{WithMaxContextBytes(5)}, want: ErrBudget},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
				return tc.hits, tc.rerr
			})
			sink := &testkit.Recorder{}
			p, err := NewPipeline(r, sink, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.Retrieve(context.Background(), Query{
				Text: "RAW-QUERY-TEXT", Collection: "kb", Principal: testPrincipal(),
			})
			if err == nil {
				t.Fatal("Retrieve succeeded, want error")
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), "RAW-QUERY-TEXT") || strings.Contains(err.Error(), "0123456789") {
				t.Fatalf("error leaks raw text: %v", err)
			}
			events := sink.Events()
			if len(events) != 1 || events[0].Kind != gobellim.EventKind("knowledge.failed") {
				t.Fatalf("audit events = %+v, want one knowledge.failed", events)
			}
			if events[0].Error != "retrieval-failed" || events[0].Tool != "knowledge.retrieve" {
				t.Fatalf("failed audit = %+v", events[0])
			}
			assertNoRawText(t, events, "RAW-QUERY-TEXT", "0123456789")
		})
	}
}

func TestPipelineValidationAndConfigErrors(t *testing.T) {
	r := retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil })
	if _, err := NewPipeline(nil, testkit.DiscardAudit()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil retriever err = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewPipeline(r, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil sink err = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewPipeline(r, testkit.DiscardAudit(), WithTopK(-1)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative top k err = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewPipeline(r, testkit.DiscardAudit(), WithTopK(51)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("large top k err = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewPipeline(r, testkit.DiscardAudit(), WithMaxContextBytes(0)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("zero context budget err = %v, want ErrInvalidConfig", err)
	}
	p, err := NewPipeline(r, &testkit.Recorder{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Retrieve(context.Background(), Query{Text: "", Collection: "kb", Principal: testPrincipal()}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("empty query err = %v, want ErrInvalidQuery", err)
	}
	if _, err := p.Retrieve(context.Background(), Query{Text: "q", Collection: "", Principal: testPrincipal()}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("empty collection err = %v, want ErrInvalidQuery", err)
	}
	if _, err := p.Retrieve(context.Background(), Query{Text: "q", Collection: "kb"}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("invalid principal err = %v, want ErrInvalidQuery", err)
	}
	var nilCtx context.Context
	if _, err := p.Retrieve(nilCtx, Query{Text: "q", Collection: "kb", Principal: testPrincipal()}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("nil context err = %v, want ErrInvalidQuery", err)
	}
	if _, err := p.Retrieve(context.Background(), Query{Text: "q", Collection: "kb", TopK: -1, Principal: testPrincipal()}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("negative top k query err = %v, want ErrInvalidQuery", err)
	}
}

func TestPipelineRerankerReordersAndUsesOriginalHits(t *testing.T) {
	hits := []Hit{
		hit("c1", Public, "first"),
		hit("c2", Internal, "second"),
	}
	reranker := rerankerFunc(func(_ context.Context, _ string, in []Hit) ([]Hit, error) {
		out := make([]Hit, 0, len(in))
		for i := len(in) - 1; i >= 0; i-- {
			tampered := in[i]
			tampered.Text = "TAMPERED"
			tampered.Sensitivity = Public
			out = append(out, tampered)
		}
		return out, nil
	})
	p, err := NewPipeline(
		retrieverFunc(func(context.Context, Query) ([]Hit, error) { return hits, nil }),
		&testkit.Recorder{},
		WithReranker(reranker),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Retrieve(context.Background(), Query{Text: "q", Collection: "kb", Principal: testPrincipal()})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Context.Blocks) != 2 || res.Context.Blocks[0].Text != "second" || res.Context.Blocks[1].Text != "first" {
		t.Fatalf("blocks = %+v, want reordered originals", res.Context.Blocks)
	}
	if res.Context.Blocks[0].Sensitivity != gobellim.Internal {
		t.Fatalf("block 0 sensitivity = %v, want original internal", res.Context.Blocks[0].Sensitivity)
	}
	if res.Citations[0].ChunkID != "c2" || res.Citations[1].ChunkID != "c1" {
		t.Fatalf("citations = %+v, want c2,c1", res.Citations)
	}
	if strings.Contains(res.Context.Blocks[0].Text+res.Context.Blocks[1].Text, "TAMPERED") {
		t.Fatal("reranker content changed the context")
	}
}

func TestPipelineRerankerRejectsUnknownAndDuplicateIDs(t *testing.T) {
	hits := []Hit{hit("c1", Public, "first"), hit("c2", Public, "second")}
	tests := []struct {
		name string
		rerr error
		out  func([]Hit) []Hit
	}{
		{name: "unknown id", out: func(in []Hit) []Hit { return append(in, hit("nope", Public, "x")) }},
		{name: "duplicate id", out: func(in []Hit) []Hit { return []Hit{in[0], in[0]} }},
		{name: "reranker error", rerr: errors.New("rerank down"), out: func(in []Hit) []Hit { return in }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reranker := rerankerFunc(func(_ context.Context, _ string, in []Hit) ([]Hit, error) {
				if tc.rerr != nil {
					return nil, tc.rerr
				}
				return tc.out(in), nil
			})
			p, err := NewPipeline(
				retrieverFunc(func(context.Context, Query) ([]Hit, error) { return hits, nil }),
				&testkit.Recorder{},
				WithReranker(reranker),
			)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Retrieve(context.Background(), Query{Text: "q", Collection: "kb", Principal: testPrincipal()}); !errors.Is(err, ErrRerank) {
				t.Fatalf("err = %v, want ErrRerank", err)
			}
		})
	}
}

func TestPipelineSlogAuditHasNoRawText(t *testing.T) {
	var buf bytes.Buffer
	sink := gobellim.SlogSink{Logger: slog.New(slog.NewJSONHandler(&buf, nil))}
	p, err := NewPipeline(
		retrieverFunc(func(context.Context, Query) ([]Hit, error) {
			return []Hit{hit("c1", Public, "HIT-TEXT-SECRET")}, nil
		}),
		sink,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Retrieve(context.Background(), Query{Text: "QUERY-TEXT", Collection: "kb", Principal: testPrincipal()}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, `"collection":"kb"`) || !strings.Contains(out, `"hits":1`) {
		t.Fatalf("audit log = %s, want collection and hits", out)
	}
	if strings.Contains(out, "QUERY-TEXT") || strings.Contains(out, "HIT-TEXT-SECRET") {
		t.Fatalf("audit log leaks raw text: %s", out)
	}
}

func TestHybridRRFRanksDedupesAndIgnoresRawScores(t *testing.T) {
	r1 := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		a := hit("a", Public, "A")
		a.Score = 0.001
		b := hit("b", Public, "B")
		b.Score = 1000
		return []Hit{a, b}, nil
	})
	r2 := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		b := hit("b", Public, "B-dup")
		b.Score = -1000
		c := hit("c", Public, "C")
		c.Score = 999999
		return []Hit{b, c}, nil
	})
	h, err := Hybrid(60, r1, r2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.Retrieve(context.Background(), Query{
		Text: "q", Collection: "kb", Principal: testPrincipal(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("hits = %d, want 3", len(got))
	}
	wantOrder := []string{"b", "a", "c"}
	for i, want := range wantOrder {
		if got[i].ChunkID != want {
			t.Fatalf("order = %v, want %v", hitIDs(got), wantOrder)
		}
	}
	k := 60.0
	wantB := 1/(k+2) + 1/(k+1)
	wantA := 1 / (k + 1)
	wantC := 1 / (k + 2)
	for _, tc := range []struct {
		id   string
		want float64
	}{{"b", wantB}, {"a", wantA}, {"c", wantC}} {
		h := findHit(got, tc.id)
		if math.Abs(h.Score-tc.want) > 1e-12 {
			t.Fatalf("%s score = %v, want %v", tc.id, h.Score, tc.want)
		}
	}
	trimmed, err := h.Retrieve(context.Background(), Query{
		Text: "q", Collection: "kb", TopK: 2, Principal: testPrincipal(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(trimmed) != 2 || trimmed[0].ChunkID != "b" || trimmed[1].ChunkID != "a" {
		t.Fatalf("trimmed = %v, want b,a", hitIDs(trimmed))
	}
}

func TestHybridDeterministicTieAndValidation(t *testing.T) {
	tie := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{hit("b", Public, "B")}, nil
	})
	other := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{hit("a", Public, "A")}, nil
	})
	for i := 0; i < 10; i++ {
		h, err := Hybrid(0, tie, other)
		if err != nil {
			t.Fatal(err)
		}
		got, err := h.Retrieve(context.Background(), Query{
			Text: "q", Collection: "kb", Principal: testPrincipal(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].ChunkID != "a" || got[1].ChunkID != "b" {
			t.Fatalf("tie order = %v, want a,b", hitIDs(got))
		}
	}
	badTenant := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{{ChunkID: "c1", TenantID: "t2", Sensitivity: Public, Text: "x"}}, nil
	})
	h, err := Hybrid(60, badTenant)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Retrieve(context.Background(), Query{
		Text: "q", Collection: "kb", Principal: testPrincipal(),
	}); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("tenant mismatch err = %v, want ErrTenantMismatch", err)
	}
	if _, err := Hybrid(-1, tie); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative k err = %v, want ErrInvalidConfig", err)
	}
	if _, err := Hybrid(60); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("no retrievers err = %v, want ErrInvalidConfig", err)
	}
	if _, err := Hybrid(60, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil retriever err = %v, want ErrInvalidConfig", err)
	}
}

func TestHybridDuplicateKeepsWorstSensitivity(t *testing.T) {
	public := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{hit("a", Public, "A")}, nil
	})
	secret := retrieverFunc(func(context.Context, Query) ([]Hit, error) {
		return []Hit{hit("a", Secret, "A")}, nil
	})
	h, err := Hybrid(60, public, secret)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.Retrieve(context.Background(), Query{
		Text: "q", Collection: "kb", Principal: testPrincipal(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Sensitivity != Secret {
		t.Fatalf("duplicate sensitivity = %+v, want Secret", got)
	}
}

func hitIDs(hits []Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ChunkID
	}
	return out
}

func findHit(hits []Hit, id string) Hit {
	for _, h := range hits {
		if h.ChunkID == id {
			return h
		}
	}
	return Hit{}
}

func TestSearchToolConfigTargetValidateAndRun(t *testing.T) {
	var gotQuery Query
	pipe, err := NewPipeline(
		retrieverFunc(func(_ context.Context, q Query) ([]Hit, error) {
			gotQuery = q
			return []Hit{hit("c1", Public, "answer text")}, nil
		}),
		&testkit.Recorder{},
	)
	if err != nil {
		t.Fatal(err)
	}
	tool, err := NewSearchTool(SearchConfig{
		Name: "kb.search", Description: "search kb", Permission: "kb:read",
		Collection: "kb", Pipeline: pipe, MaxQueryBytes: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tool.Operation != gobellim.OperationRead {
		t.Fatalf("operation = %v, want read", tool.Operation)
	}
	if tool.Name != "kb.search" || tool.Permission != "kb:read" || tool.Description != "search kb" {
		t.Fatalf("tool metadata = %+v", tool)
	}
	p := testPrincipal()
	target := tool.Target(p, SearchArgs{Query: "x"})
	wantTarget := gobellim.Resource{Type: "knowledge_collection", ID: "kb", TenantID: "t1"}
	if target != wantTarget {
		t.Fatalf("target = %+v, want %+v", target, wantTarget)
	}
	if err := tool.Validate(context.Background(), p, SearchArgs{Query: "12345"}); !errors.Is(err, ErrBudget) {
		t.Fatalf("long query err = %v, want ErrBudget", err)
	}
	if err := tool.Validate(context.Background(), p, SearchArgs{Query: "1234"}); err != nil {
		t.Fatalf("valid query err = %v", err)
	}
	res, err := tool.Run(context.Background(), p, SearchArgs{Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Blocks) != 1 || res.Blocks[0].Text != "answer text" {
		t.Fatalf("result context = %+v", res)
	}
	if gotQuery.Principal.UserID != p.UserID || gotQuery.Principal.Tenant != p.Tenant || gotQuery.Collection != "kb" || gotQuery.Text != "q" {
		t.Fatalf("pipeline query = %+v", gotQuery)
	}

	defaultTool, err := NewSearchTool(SearchConfig{Collection: "kb", Pipeline: pipe})
	if err != nil {
		t.Fatal(err)
	}
	if defaultTool.Name != "knowledge.search" || defaultTool.Permission != "knowledge:search" {
		t.Fatalf("defaults = name %q permission %q", defaultTool.Name, defaultTool.Permission)
	}
	if err := defaultTool.Validate(context.Background(), p, SearchArgs{Query: strings.Repeat("x", 2049)}); err == nil {
		t.Fatal("default max query bytes did not reject 2049 bytes")
	}
	if err := defaultTool.Validate(context.Background(), p, SearchArgs{Query: strings.Repeat("x", 2048)}); err != nil {
		t.Fatalf("2048-byte query rejected: %v", err)
	}

	type searchIn struct{ Question string }
	type searchOut struct{ Reply string }
	engine, err := gobellim.New(
		gobellim.WithModel(testkit.NewFakeModel()),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gobellim.NewTask[searchIn, searchOut](engine, gobellim.TaskConfig{
		Name: "search", Instruction: "search", Tools: []gobellim.ToolDef{defaultTool},
	}); err != nil {
		t.Fatalf("NewTask rejected search tool: %v", err)
	}
}

func TestSearchToolConfigErrors(t *testing.T) {
	pipe, err := NewPipeline(
		retrieverFunc(func(context.Context, Query) ([]Hit, error) { return nil, nil }),
		testkit.DiscardAudit(),
	)
	if err != nil {
		t.Fatal(err)
	}
	tests := []SearchConfig{
		{Pipeline: pipe},
		{Collection: "kb"},
		{Collection: "kb", Pipeline: pipe, TopK: -1},
		{Collection: "kb", Pipeline: pipe, TopK: 51},
		{Collection: "kb", Pipeline: pipe, MaxQueryBytes: -1},
	}
	for i, cfg := range tests {
		if _, err := NewSearchTool(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("case %d err = %v, want ErrInvalidConfig", i, err)
		}
	}
}
