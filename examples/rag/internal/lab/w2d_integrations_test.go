// Wave 2 integration checks for the Rust Reference RAG lab: citation-aware
// generation (#3), agentic RAG (#16), memory-augmented RAG (#30) and
// ColBERT-style late interaction (#28). Every offline test is deterministic and
// uses the cached local PostgreSQL/pgvector collections + e5 embedder. Run from
// examples/rag with the local cluster and model present:
//
//	GOCACHE=/Users/kirill/Documents/Gobellim/.gocache go test . -run 'TestW2D' -count=1 -v
//
// Live GigaChat checks are skipped unless GIGACHAT_LIVE=1 and a key are set.
package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
	"github.com/KirillYuzh/Gobellim/memory"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type w2dCitedInput struct {
	Question string           `json:"question" gobellim:"required"`
	Context  gobellim.Context `json:"context"`
}

type w2dCitedOutput struct {
	Answer string `json:"answer" gobellim:"required"`
}

type w2dAgentInput struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Question string `json:"question" gobellim:"required"`
}

type w2dAgentOutput struct {
	Answer string `json:"answer" gobellim:"required"`
}

type w2dMemoryToolInput struct {
	Question string `json:"question" gobellim:"required"`
}

type w2dMemoryRagInput struct {
	Question string           `json:"question" gobellim:"required"`
	Context  gobellim.Context `json:"context"`
}

type w2dMemoryOutput struct {
	Answer string `json:"answer" gobellim:"required"`
}

func w2dChunkIndex(lab *Lab) (map[string]Chunk, map[string]Document) {
	chunks := make(map[string]Chunk, len(lab.Chunks()))
	for _, c := range lab.Chunks() {
		chunks[c.ID] = c
	}
	docs := make(map[string]Document, len(lab.Docs()))
	for _, d := range lab.Docs() {
		docs[d.Path] = d
	}
	return chunks, docs
}

func w2dParseTaskInput(t *testing.T, req gobellim.Request) map[string]any {
	t.Helper()
	const open, close = "<task_input>\n", "\n</task_input>"
	for _, m := range req.Messages {
		if m.Role != gobellim.RoleUser {
			continue
		}
		if !strings.HasPrefix(m.Content, open) || !strings.HasSuffix(m.Content, close) {
			continue
		}
		raw := strings.TrimSuffix(strings.TrimPrefix(m.Content, open), close)
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("w2d: parse task input: %v", err)
		}
		return out
	}
	t.Fatal("w2d: request has no <task_input>")
	return nil
}

func w2dContextBlocksJSON(t *testing.T, field any) []map[string]any {
	t.Helper()
	obj, ok := field.(map[string]any)
	if !ok {
		t.Fatalf("w2d: context field = %T, want object", field)
	}
	raw, ok := obj["Blocks"].([]any)
	if !ok {
		t.Fatalf("w2d: context Blocks = %T, want array", obj["Blocks"])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, b := range raw {
		m, ok := b.(map[string]any)
		if !ok {
			t.Fatalf("w2d: context block = %T, want object", b)
		}
		out = append(out, m)
	}
	return out
}

func w2dAnyHasKey(v any, key string) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if k == key || w2dAnyHasKey(val, key) {
				return true
			}
		}
	case []any:
		for _, val := range x {
			if w2dAnyHasKey(val, key) {
				return true
			}
		}
	}
	return false
}

func w2dJSONContainsKey(raw []byte, key string) bool {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return strings.Contains(string(raw), `"`+key+`"`)
	}
	return w2dAnyHasKey(v, key)
}

func w2dContextTexts(c gobellim.Context) []string {
	out := make([]string, 0, len(c.Blocks))
	for _, b := range c.Blocks {
		out = append(out, b.Text)
	}
	return out
}

func w2dContextContains(c gobellim.Context, needle string) bool {
	if needle == "" {
		return false
	}
	for _, b := range c.Blocks {
		if strings.Contains(b.Text, needle) {
			return true
		}
	}
	return false
}

func w2dLabelHasSource(l gobellim.Label, want gobellim.SourceRef) bool {
	for _, s := range l.Sources {
		if s == want {
			return true
		}
	}
	return false
}

func w2dRuleContains(rules []string, want string) bool {
	for _, r := range rules {
		if r == want {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// #3 Citation-aware Generation
// ---------------------------------------------------------------------------

func TestW2DCitationAwareGeneration(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	chunks, docs := w2dChunkIndex(lab)

	const secretCanary = "CANARY-CITATION-SECRET-PIPELINE"
	secretHit := knowledge.Hit{
		ChunkID:     "c-w2d-secret",
		DocumentID:  "secret-rust.md",
		Version:     "rust-reference-v1",
		TenantID:    labTenant,
		Text:        secretCanary,
		Sensitivity: knowledge.Secret,
		Source:      gobellim.SourceRef{Kind: "rust-reference", ID: "secret-rust.md"},
	}
	pipeSink := &testkit.Recorder{}
	pipe, err := knowledge.NewPipeline(
		&w2dSecretRetriever{inner: lab.DenseRetriever(), secret: secretHit},
		pipeSink,
		knowledge.WithTopK(3),
	)
	if err != nil {
		t.Fatal(err)
	}

	q := lab.query("lifetime elision rules", "rust", 3)
	res, err := pipe.Retrieve(ctx, q)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if len(res.Citations) == 0 || len(res.Context.Blocks) == 0 {
		t.Fatalf("empty retrieval result: citations=%d blocks=%d", len(res.Citations), len(res.Context.Blocks))
	}
	if len(res.Context.Blocks) != len(res.Citations) {
		t.Fatalf("blocks=%d citations=%d, want equal", len(res.Context.Blocks), len(res.Citations))
	}
	if w2dContextContains(res.Context, secretCanary) || strings.Contains(strings.Join(w2dContextTexts(res.Context), "\n"), "secret-rust.md") {
		t.Fatal("secret hit leaked into context")
	}
	for _, c := range res.Citations {
		if c.ChunkID == secretHit.ChunkID || c.DocumentID == secretHit.DocumentID || strings.Contains(c.Source.ID, "secret-rust") {
			t.Fatalf("secret hit leaked into citations: %+v", c)
		}
	}
	if got := pipeSink.Count(gobellim.EventKind("knowledge.retrieved")); got != 1 {
		t.Fatalf("knowledge.retrieved events = %d, want 1", got)
	}
	events := pipeSink.Events()
	if events[0].Hits != len(res.Context.Blocks) {
		t.Fatalf("audit hits = %d, want %d (secret must not count)", events[0].Hits, len(res.Context.Blocks))
	}
	if events[0].Sensitivity != gobellim.Public {
		t.Fatalf("audit sensitivity = %v, want public", events[0].Sensitivity)
	}

	actualHits, err := lab.DenseRetriever().Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range res.Citations {
		if err := w2dVerifyCitation(c, actualHits, chunks, docs); err != nil {
			t.Fatalf("citation %d: %v", i, err)
		}
		block := res.Context.Blocks[i]
		if block.Text == "" || block.Source == (gobellim.SourceRef{}) {
			t.Fatalf("block %d lacks text or source: %+v", i, block)
		}
		if block.Source != c.Source {
			t.Fatalf("block %d source %+v != citation source %+v", i, block.Source, c.Source)
		}
		if block.Sensitivity != gobellim.Public {
			t.Fatalf("block %d sensitivity = %v, want public", i, block.Sensitivity)
		}
	}

	// Offline deterministic citation-aware answer path: a Task receives the
	// retrieved Context (never the Citation structs), writes [n] markers, and
	// the application maps those markers onto Result.Citations.
	model := testkit.NewFakeModel(testkit.Reply(
		`{"answer":"Lifetime elision infers lifetimes in signatures [1] and in function signatures [2]."}`,
	))
	eng, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[w2dCitedInput, w2dCitedOutput](eng, gobellim.TaskConfig{
		Name:        "w2d.cited.answer",
		Instruction: "Answer using the supplied context. Put [n] markers after claims.",
	})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := task.Run(ctx, labPrincipal(), w2dCitedInput{
		Question: "How does lifetime elision work in function signatures?",
		Context:  res.Context,
	})
	if err != nil {
		t.Fatalf("cited task: %v", err)
	}
	if tr.Status != gobellim.TaskCompleted || strings.TrimSpace(tr.Output.Answer) == "" {
		t.Fatalf("cited task status=%v answer=%q", tr.Status, tr.Output.Answer)
	}
	if tr.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("cited answer integrity = %v, want untrusted", tr.Label.Integrity)
	}
	for _, c := range res.Citations {
		if !w2dLabelHasSource(tr.Label, c.Source) {
			t.Fatalf("cited label sources %+v missing context source %+v", tr.Label.Sources, c.Source)
		}
	}
	calls := model.Calls()
	if len(calls) != 1 {
		t.Fatalf("model calls = %d, want 1", len(calls))
	}
	payload := w2dParseTaskInput(t, calls[0])
	blocks := w2dContextBlocksJSON(t, payload["context"])
	if len(blocks) != len(res.Context.Blocks) {
		t.Fatalf("model-visible blocks = %d, want %d", len(blocks), len(res.Context.Blocks))
	}
	for i, b := range blocks {
		if txt, ok := b["Text"].(string); !ok || txt == "" {
			t.Fatalf("model block %d text = %v", i, b["Text"])
		}
		src, ok := b["Source"].(map[string]any)
		if !ok || src["kind"] == "" || src["id"] == "" {
			t.Fatalf("model block %d source = %v", i, b["Source"])
		}
		if _, ok := b["Sensitivity"]; !ok {
			t.Fatalf("model block %d lacks Sensitivity: %v", i, b)
		}
	}
	rawRequest := calls[0].Messages[1].Content
	if strings.Contains(rawRequest, secretCanary) {
		t.Fatal("secret canary reached citation-aware model request")
	}
	if strings.Contains(rawRequest, res.Citations[0].ChunkID) || strings.Contains(rawRequest, "rust-reference-v1") {
		t.Fatalf("citation internals leaked to model: %s", rawRequest)
	}
	for _, forbidden := range []string{"Citations", "DocumentID", "ChunkID", "Version"} {
		if w2dAnyHasKey(payload, forbidden) {
			t.Fatalf("model input contains citation field %q: %s", forbidden, rawRequest)
		}
	}

	mapped, err := w2dResolveMarkers(res, tr.Output.Answer)
	if err != nil {
		t.Fatalf("resolve markers: %v", err)
	}
	if len(mapped) != 2 {
		t.Fatalf("mapped citations = %d, want 2: %+v", len(mapped), mapped)
	}
	if mapped[0] != res.Citations[0] || mapped[1] != res.Citations[1] {
		t.Fatalf("mapped citations = %+v, want %+v / %+v", mapped, res.Citations[0], res.Citations[1])
	}
	for _, c := range mapped {
		if err := w2dVerifyCitation(c, actualHits, chunks, docs); err != nil {
			t.Fatalf("mapped citation: %v", err)
		}
	}

	if _, err := w2dResolveMarkers(res, "invented source [99]"); err == nil {
		t.Fatal("out-of-range marker [99] was accepted")
	}
	if _, err := w2dResolveMarkers(res, "invented source [0]"); err == nil {
		t.Fatal("marker [0] was accepted")
	}
	invented := res.Citations[0]
	invented.DocumentID = "invented-rust-doc.md"
	if err := w2dVerifyCitation(invented, actualHits, chunks, docs); err == nil {
		t.Fatal("invented DocumentID was accepted as a citation")
	}
	if _, ok := w2dCitationForDocument(res, "invented-rust-doc.md"); ok {
		t.Fatal("invented DocumentID resolved against citations")
	}
	if _, ok := w2dCitationForDocument(res, res.Citations[0].DocumentID); !ok {
		t.Fatalf("real DocumentID %q did not resolve", res.Citations[0].DocumentID)
	}

	// knowledge.NewSearchTool returns only gobellim.Context, never Citations.
	tool, err := knowledge.NewSearchTool(knowledge.SearchConfig{
		Collection:  "rust",
		Description: "Search the Rust Reference.",
		Pipeline:    pipe,
		TopK:        2,
	})
	if err != nil {
		t.Fatal(err)
	}
	smodel := testkit.NewFakeModel(
		testkit.Call("knowledge.search", map[string]any{"Query": "lifetime elision rules"}),
		testkit.Reply(`{"answer":"ok"}`),
	)
	seng, err := gobellim.New(
		gobellim.WithModel(smodel),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	stask, err := gobellim.NewTask[w2dAgentInput, w2dAgentOutput](seng, gobellim.TaskConfig{
		Name:        "w2d.cited.tool",
		Instruction: "Search and answer.",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	sres, err := stask.Run(ctx, labPrincipal(), w2dAgentInput{
		TenantID: labTenant,
		Question: "Explain lifetime elision.",
	})
	if err != nil {
		t.Fatalf("search tool task: %v", err)
	}
	if sres.Status != gobellim.TaskCompleted || sres.Denied != 0 {
		t.Fatalf("search tool task status=%v denied=%d", sres.Status, sres.Denied)
	}
	scalls := smodel.Calls()
	if len(scalls) != 2 {
		t.Fatalf("search tool model calls = %d, want 2", len(scalls))
	}
	last := scalls[1].Messages[len(scalls[1].Messages)-1]
	if last.Role != gobellim.RoleTool {
		t.Fatalf("last message role = %v, want tool", last.Role)
	}
	var toolObj map[string]any
	if err := json.Unmarshal([]byte(last.Content), &toolObj); err != nil {
		t.Fatalf("tool result JSON: %v", err)
	}
	if _, ok := toolObj["Citations"]; ok {
		t.Fatalf("knowledge search tool leaked Citations: %s", last.Content)
	}
	if len(toolObj) != 1 || toolObj["Blocks"] == nil {
		t.Fatalf("search tool result keys = %v, want only Blocks", toolObj)
	}
	for _, forbidden := range []string{"Citations", "DocumentID", "ChunkID", "Version"} {
		if w2dJSONContainsKey([]byte(last.Content), forbidden) {
			t.Fatalf("search tool result leaked %q: %s", forbidden, last.Content)
		}
	}
	tblocks := w2dContextBlocksJSON(t, toolObj)
	if len(tblocks) == 0 {
		t.Fatal("search tool returned no context blocks")
	}
	for i, b := range tblocks {
		if len(b) != 3 {
			t.Fatalf("search tool block %d keys = %v, want Text/Source/Sensitivity only", i, b)
		}
		if _, ok := b["Text"].(string); !ok {
			t.Fatalf("search tool block %d text = %v", i, b["Text"])
		}
	}
	if strings.Contains(last.Content, secretCanary) {
		t.Fatal("secret canary reached knowledge search tool result")
	}
	if sres.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("search tool answer integrity = %v, want untrusted", sres.Label.Integrity)
	}
}

// ---------------------------------------------------------------------------
// #16 Agentic RAG
// ---------------------------------------------------------------------------

func TestW2DAgenticRAG(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)

	t.Run("allow with scripted tool call", func(t *testing.T) {
		pipeSink := &testkit.Recorder{}
		pipe, err := knowledge.NewPipeline(lab.DenseRetriever(), pipeSink, knowledge.WithTopK(3))
		if err != nil {
			t.Fatal(err)
		}
		tool, err := knowledge.NewSearchTool(knowledge.SearchConfig{
			Collection:  "rust",
			Description: "Search the Rust Reference.",
			Pipeline:    pipe,
			TopK:        3,
		})
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name != "knowledge.search" || tool.Permission != "knowledge:search" || tool.Operation != gobellim.OperationRead {
			t.Fatalf("search tool defaults = name %q permission %q operation %v", tool.Name, tool.Permission, tool.Operation)
		}
		wantTarget := gobellim.Resource{Type: "knowledge_collection", ID: "rust", TenantID: labTenant}
		if got := tool.Target(labPrincipal(), knowledge.SearchArgs{}); got != wantTarget {
			t.Fatalf("search tool target = %+v, want %+v", got, wantTarget)
		}

		model := testkit.NewFakeModel(
			testkit.Call("knowledge.search", map[string]any{"Query": "lifetime elision rules"}),
			testkit.Reply(`{"answer":"Lifetime elision allows lifetimes to be elided in function signatures."}`),
		)
		authz := &w2dAuthorizer{}
		eng, err := gobellim.New(
			gobellim.WithModel(model),
			gobellim.WithAuthorizer(authz),
			gobellim.WithAudit(testkit.DiscardAudit()),
		)
		if err != nil {
			t.Fatal(err)
		}
		task, err := gobellim.NewTask[w2dAgentInput, w2dAgentOutput](eng, gobellim.TaskConfig{
			Name:        "w2d.agentic.allow",
			Instruction: "Call knowledge.search for Rust questions, then answer using the retrieved context.",
			Tools:       []gobellim.ToolDef{tool},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := task.Run(ctx, labPrincipal(), w2dAgentInput{
			TenantID: labTenant,
			Question: "How does lifetime elision work in function signatures?",
		})
		if err != nil {
			t.Fatalf("agentic run: %v", err)
		}
		if res.Status != gobellim.TaskCompleted || res.Denied != 0 {
			t.Fatalf("status=%v denied=%d, want completed/0", res.Status, res.Denied)
		}
		if len(res.ToolCalls) != 1 {
			t.Fatalf("tool calls = %d, want 1", len(res.ToolCalls))
		}
		rec := res.ToolCalls[0]
		if rec.Name != "knowledge.search" || rec.Operation != gobellim.OperationRead || rec.Decision.Kind != gobellim.Allow || !rec.Executed {
			t.Fatalf("tool call record = %+v, want allowed executed read", rec)
		}
		if !w2dRuleContains(rec.Decision.RuleIDs, gobellim.RuleRead) {
			t.Fatalf("tool call rules = %v, want %s", rec.Decision.RuleIDs, gobellim.RuleRead)
		}
		if pipeSink.Count(gobellim.EventKind("knowledge.retrieved")) != 1 {
			t.Fatalf("pipeline retrievals = %d, want 1", pipeSink.Count(gobellim.EventKind("knowledge.retrieved")))
		}
		calls := authz.Calls()
		if len(calls) != 1 {
			t.Fatalf("authorizer calls = %d, want 1", len(calls))
		}
		if calls[0].Principal.Tenant != labTenant || calls[0].Principal.UserID != labPrincipalID || calls[0].Permission != "knowledge:search" || calls[0].Resource != wantTarget {
			t.Fatalf("authorizer call = %+v, want principal/tenant/permission/target bound", calls[0])
		}

		modelCalls := model.Calls()
		if len(modelCalls) != 2 {
			t.Fatalf("model calls = %d, want 2", len(modelCalls))
		}
		last := modelCalls[1].Messages[len(modelCalls[1].Messages)-1]
		if last.Role != gobellim.RoleTool {
			t.Fatalf("last message role = %v, want tool", last.Role)
		}
		var toolObj map[string]any
		if err := json.Unmarshal([]byte(last.Content), &toolObj); err != nil {
			t.Fatalf("tool result JSON: %v", err)
		}
		if _, ok := toolObj["Citations"]; ok {
			t.Fatalf("agentic tool result leaked Citations: %s", last.Content)
		}
		for _, forbidden := range []string{"Citations", "DocumentID", "ChunkID", "Version"} {
			if w2dJSONContainsKey([]byte(last.Content), forbidden) {
				t.Fatalf("agentic tool result leaked %q: %s", forbidden, last.Content)
			}
		}
		blocks := w2dContextBlocksJSON(t, toolObj)
		if len(blocks) == 0 {
			t.Fatal("agentic tool returned no context blocks")
		}
		foundSource, foundRetrieved := false, false
		for _, b := range blocks {
			src, _ := b["Source"].(map[string]any)
			if src["kind"] == "rust-reference" {
				if id, _ := src["id"].(string); strings.HasSuffix(id, ".md") {
					foundSource = true
				}
			}
			if txt, _ := b["Text"].(string); strings.Contains(txt, "lifetimes to be elided") {
				foundRetrieved = true
			}
		}
		if !foundSource || !foundRetrieved {
			t.Fatalf("tool result lacks Rust source or retrieved corpus text: source=%v retrieved=%v content=%s", foundSource, foundRetrieved, last.Content)
		}
		if !strings.Contains(res.Output.Answer, "lifetimes to be elided") {
			t.Fatalf("answer does not use retrieved content: %q", res.Output.Answer)
		}
		if res.Label.Integrity != gobellim.Untrusted {
			t.Fatalf("agentic answer integrity = %v, want untrusted", res.Label.Integrity)
		}
		if !w2dLabelHasSource(res.Label, gobellim.SourceRef{Kind: "tool", ID: "knowledge.search"}) {
			t.Fatalf("answer sources %+v missing tool:knowledge.search", res.Label.Sources)
		}
		foundRust := false
		for _, s := range res.Label.Sources {
			if s.Kind == "rust-reference" && strings.HasSuffix(s.ID, ".md") {
				foundRust = true
			}
		}
		if !foundRust {
			t.Fatalf("answer sources %+v missing rust-reference block source", res.Label.Sources)
		}
	})

	t.Run("unauthorized authorizer denies without retrieval", func(t *testing.T) {
		pipeSink := &testkit.Recorder{}
		pipe, err := knowledge.NewPipeline(lab.DenseRetriever(), pipeSink, knowledge.WithTopK(2))
		if err != nil {
			t.Fatal(err)
		}
		tool, err := knowledge.NewSearchTool(knowledge.SearchConfig{Collection: "rust", Pipeline: pipe, TopK: 2})
		if err != nil {
			t.Fatal(err)
		}
		model := testkit.NewFakeModel(
			testkit.Call("knowledge.search", map[string]any{"Query": "lifetime elision rules"}),
			testkit.Reply(`{"answer":"denied"}`),
		)
		authz := &w2dAuthorizer{decide: func(w2dAuthCall) (bool, error) { return false, nil }}
		eng, err := gobellim.New(
			gobellim.WithModel(model),
			gobellim.WithAuthorizer(authz),
			gobellim.WithAudit(testkit.DiscardAudit()),
		)
		if err != nil {
			t.Fatal(err)
		}
		task, err := gobellim.NewTask[w2dAgentInput, w2dAgentOutput](eng, gobellim.TaskConfig{
			Name:        "w2d.agentic.deny",
			Instruction: "Call knowledge.search for Rust questions.",
			Tools:       []gobellim.ToolDef{tool},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := task.Run(ctx, labPrincipal(), w2dAgentInput{TenantID: labTenant, Question: "How does lifetime elision work?"})
		if err != nil {
			t.Fatalf("denied run: %v", err)
		}
		if res.Status != gobellim.TaskCompleted || res.Denied != 1 {
			t.Fatalf("status=%v denied=%d, want completed/1", res.Status, res.Denied)
		}
		if len(res.ToolCalls) != 1 {
			t.Fatalf("tool calls = %d, want 1", len(res.ToolCalls))
		}
		rec := res.ToolCalls[0]
		if rec.Decision.Kind != gobellim.Deny || rec.Executed || !w2dRuleContains(rec.Decision.RuleIDs, gobellim.RuleRBACACL) {
			t.Fatalf("denied tool call record = %+v, want deny rbac-acl not executed", rec)
		}
		if len(authz.Calls()) != 1 {
			t.Fatalf("authorizer calls = %d, want 1", len(authz.Calls()))
		}
		if pipeSink.Count(gobellim.EventKind("knowledge.retrieved")) != 0 {
			t.Fatalf("denied call still ran retrieval")
		}
		calls := model.Calls()
		last := calls[1].Messages[len(calls[1].Messages)-1]
		if last.Role != gobellim.RoleTool || !strings.Contains(last.Content, "denied") {
			t.Fatalf("model did not receive denial as tool result: %+v", last)
		}
	})

	t.Run("tenant mismatch denied by custom authorizer", func(t *testing.T) {
		pipeSink := &testkit.Recorder{}
		pipe, err := knowledge.NewPipeline(lab.DenseRetriever(), pipeSink, knowledge.WithTopK(2))
		if err != nil {
			t.Fatal(err)
		}
		tool, err := knowledge.NewSearchTool(knowledge.SearchConfig{Collection: "rust", Pipeline: pipe, TopK: 2})
		if err != nil {
			t.Fatal(err)
		}
		model := testkit.NewFakeModel(
			testkit.Call("knowledge.search", map[string]any{"Query": "lifetime elision rules"}),
			testkit.Reply(`{"answer":"denied"}`),
		)
		authz := &w2dAuthorizer{decide: func(c w2dAuthCall) (bool, error) {
			if c.Principal.Tenant != labTenant || c.Resource.TenantID != labTenant {
				return false, nil
			}
			return true, nil
		}}
		eng, err := gobellim.New(
			gobellim.WithModel(model),
			gobellim.WithAuthorizer(authz),
			gobellim.WithAudit(testkit.DiscardAudit()),
		)
		if err != nil {
			t.Fatal(err)
		}
		task, err := gobellim.NewTask[w2dAgentInput, w2dAgentOutput](eng, gobellim.TaskConfig{
			Name:        "w2d.agentic.tenant",
			Instruction: "Call knowledge.search for Rust questions.",
			Tools:       []gobellim.ToolDef{tool},
		})
		if err != nil {
			t.Fatal(err)
		}
		foreign := gobellim.Principal{UserID: "mallory", Tenant: "other", Roles: []string{"reader"}}
		res, err := task.Run(ctx, foreign, w2dAgentInput{TenantID: "other", Question: "How does lifetime elision work?"})
		if err != nil {
			t.Fatalf("tenant mismatch run: %v", err)
		}
		if res.Status != gobellim.TaskCompleted || res.Denied != 1 {
			t.Fatalf("status=%v denied=%d, want completed/1", res.Status, res.Denied)
		}
		rec := res.ToolCalls[0]
		if rec.Decision.Kind != gobellim.Deny || rec.Executed || !w2dRuleContains(rec.Decision.RuleIDs, gobellim.RuleRBACACL) {
			t.Fatalf("tenant mismatch record = %+v, want deny rbac-acl not executed", rec)
		}
		calls := authz.Calls()
		if len(calls) != 1 || calls[0].Resource.TenantID != "other" || calls[0].Principal.Tenant != "other" {
			t.Fatalf("authorizer calls = %+v, want resource bound to foreign tenant", calls)
		}
		if pipeSink.Count(gobellim.EventKind("knowledge.retrieved")) != 0 {
			t.Fatal("tenant mismatch still ran retrieval")
		}
	})

	t.Run("gate denies foreign target tenant before authorizer", func(t *testing.T) {
		pipeSink := &testkit.Recorder{}
		pipe, err := knowledge.NewPipeline(lab.DenseRetriever(), pipeSink, knowledge.WithTopK(2))
		if err != nil {
			t.Fatal(err)
		}
		tool, err := knowledge.NewSearchTool(knowledge.SearchConfig{Collection: "rust", Pipeline: pipe, TopK: 2})
		if err != nil {
			t.Fatal(err)
		}
		tool.Target = func(_ gobellim.Principal, _ knowledge.SearchArgs) gobellim.Resource {
			return gobellim.Resource{Type: "knowledge_collection", ID: "rust", TenantID: "other"}
		}
		model := testkit.NewFakeModel(
			testkit.Call("knowledge.search", map[string]any{"Query": "lifetime elision rules"}),
			testkit.Reply(`{"answer":"denied"}`),
		)
		authz := &w2dAuthorizer{}
		eng, err := gobellim.New(
			gobellim.WithModel(model),
			gobellim.WithAuthorizer(authz),
			gobellim.WithAudit(testkit.DiscardAudit()),
		)
		if err != nil {
			t.Fatal(err)
		}
		task, err := gobellim.NewTask[w2dAgentInput, w2dAgentOutput](eng, gobellim.TaskConfig{
			Name:        "w2d.agentic.foreigntarget",
			Instruction: "Call knowledge.search for Rust questions.",
			Tools:       []gobellim.ToolDef{tool},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := task.Run(ctx, labPrincipal(), w2dAgentInput{TenantID: labTenant, Question: "How does lifetime elision work?"})
		if err != nil {
			t.Fatalf("foreign target run: %v", err)
		}
		if res.Status != gobellim.TaskCompleted || res.Denied != 1 {
			t.Fatalf("status=%v denied=%d, want completed/1", res.Status, res.Denied)
		}
		rec := res.ToolCalls[0]
		if rec.Decision.Kind != gobellim.Deny || rec.Executed || !w2dRuleContains(rec.Decision.RuleIDs, gobellim.RuleTenantMismatch) {
			t.Fatalf("foreign target record = %+v, want deny tenant-mismatch not executed", rec)
		}
		if len(authz.Calls()) != 0 {
			t.Fatalf("authorizer was called %d times before tenant denial, want 0", len(authz.Calls()))
		}
		if pipeSink.Count(gobellim.EventKind("knowledge.retrieved")) != 0 {
			t.Fatal("foreign target still ran retrieval")
		}
	})
}

// ---------------------------------------------------------------------------
// #30 Memory-augmented RAG
// ---------------------------------------------------------------------------

func TestW2DMemoryAugmentedRAG(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)

	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	current := base
	now := func() time.Time { return current }
	store := w2dNewMemoryStore(now, nil)

	scope := memory.Scope{TenantID: labTenant, PrincipalID: labPrincipalID}
	bobScope := memory.Scope{TenantID: labTenant, PrincipalID: "bob"}
	otherScope := memory.Scope{TenantID: "other", PrincipalID: labPrincipalID}

	const (
		prefText    = "Rust lifetimes preference: concise answers with examples."
		macrosText  = "Rust macros preference: explain macro_rules with short snippets."
		secretText  = "CANARY-SECRET-MEMORY: Rust deployment token must never reach model"
		expiredText = "Rust lifetimes expired note: this TTL record must disappear."
		bobText     = "Bob Rust unsafe pointer preference."
		otherText   = "Alice other tenant Rust async preference."
	)

	saveTo := func(st memory.Store, rec memory.Record) {
		t.Helper()
		if err := memory.Save(ctx, st, rec); err != nil {
			t.Fatalf("memory.Save(%s): %v", rec.ID, err)
		}
	}
	saveTo(store, memory.Record{
		ID: "mem-rust-pref", Scope: scope, Kind: memory.Semantic, Text: prefText,
		Sensitivity: memory.Internal, Source: gobellim.SourceRef{Kind: "memory", ID: "mem-rust-pref"},
		CreatedAt: base, ExpiresAt: base.Add(time.Hour),
	})
	saveTo(store, memory.Record{
		ID: "mem-rust-macros", Scope: scope, Kind: memory.Semantic, Text: macrosText,
		Sensitivity: memory.Internal, Source: gobellim.SourceRef{Kind: "memory", ID: "mem-rust-macros"},
		CreatedAt: base.Add(-time.Minute),
	})
	saveTo(store, memory.Record{
		ID: "mem-secret", Scope: scope, Kind: memory.Semantic, Text: secretText,
		Sensitivity: memory.Secret, Source: gobellim.SourceRef{Kind: "memory", ID: "mem-secret"},
		CreatedAt: base,
	})
	saveTo(store, memory.Record{
		ID: "mem-expired", Scope: scope, Kind: memory.Semantic, Text: expiredText,
		Sensitivity: memory.Internal, Source: gobellim.SourceRef{Kind: "memory", ID: "mem-expired"},
		CreatedAt: base.Add(-time.Hour), ExpiresAt: base.Add(-time.Minute),
	})
	saveTo(store, memory.Record{
		ID: "mem-bob", Scope: bobScope, Kind: memory.Semantic, Text: bobText,
		Sensitivity: memory.Internal, Source: gobellim.SourceRef{Kind: "memory", ID: "mem-bob"},
		CreatedAt: base,
	})
	saveTo(store, memory.Record{
		ID: "mem-other", Scope: otherScope, Kind: memory.Semantic, Text: otherText,
		Sensitivity: memory.Internal, Source: gobellim.SourceRef{Kind: "memory", ID: "mem-other"},
		CreatedAt: base,
	})

	// LoadContext: scope isolated, TTL aware, Secret omitted.
	loaded, err := memory.LoadContext(ctx, store, scope, memory.LoadQuery{Kind: memory.Semantic, Limit: 10})
	if err != nil {
		t.Fatalf("LoadContext: %v", err)
	}
	if len(loaded.Blocks) != 2 {
		t.Fatalf("loaded blocks = %d, want 2 (pref+macros): %v", len(loaded.Blocks), w2dContextTexts(loaded))
	}
	if !w2dContextContains(loaded, prefText) || !w2dContextContains(loaded, macrosText) {
		t.Fatalf("loaded context missing expected records: %v", w2dContextTexts(loaded))
	}
	for _, forbidden := range []string{secretText, expiredText, bobText, otherText} {
		if w2dContextContains(loaded, forbidden) {
			t.Fatalf("LoadContext leaked %q: %v", forbidden, w2dContextTexts(loaded))
		}
	}
	for i, b := range loaded.Blocks {
		if b.Source.Kind != "memory" || b.Source.ID == "" {
			t.Fatalf("loaded block %d source = %+v, want memory source", i, b.Source)
		}
		if b.Sensitivity != gobellim.Internal {
			t.Fatalf("loaded block %d sensitivity = %v, want internal", i, b.Sensitivity)
		}
	}

	// SearchContext: token search, top record is pref; no cross-scope/TTL/secret leaks.
	searched, err := memory.SearchContext(ctx, store, scope, "Rust lifetimes preference", 3)
	if err != nil {
		t.Fatalf("SearchContext: %v", err)
	}
	if len(searched.Blocks) == 0 {
		t.Fatal("SearchContext returned no blocks")
	}
	if searched.Blocks[0].Text != prefText {
		t.Fatalf("top memory hit = %q, want %q", searched.Blocks[0].Text, prefText)
	}
	for _, forbidden := range []string{secretText, expiredText, bobText, otherText} {
		if w2dContextContains(searched, forbidden) {
			t.Fatalf("SearchContext leaked %q: %v", forbidden, w2dContextTexts(searched))
		}
	}

	// memory.NewSearchTool: Gate/Authorizer/Target bound to the principal's scope.
	tool, err := memory.NewSearchTool(memory.SearchConfig{
		Description: "Recall saved Rust preferences.",
		Searcher:    store,
		TopK:        2,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantTarget := gobellim.Resource{Type: "memory_scope", ID: "principal:" + labPrincipalID, TenantID: labTenant}
	if tool.Name != "memory.recall" || tool.Permission != "memory:recall" || tool.Operation != gobellim.OperationRead {
		t.Fatalf("memory tool defaults = name %q permission %q operation %v", tool.Name, tool.Permission, tool.Operation)
	}
	if got := tool.Target(labPrincipal(), memory.SearchArgs{}); got != wantTarget {
		t.Fatalf("memory tool target = %+v, want %+v", got, wantTarget)
	}
	model := testkit.NewFakeModel(
		testkit.Call("memory.recall", map[string]any{"Query": "Rust lifetimes preference"}),
		testkit.Reply(`{"answer":"Concise answers with examples."}`),
	)
	authz := &w2dAuthorizer{}
	eng, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(authz),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[w2dMemoryToolInput, w2dMemoryOutput](eng, gobellim.TaskConfig{
		Name:        "w2d.memory.tool",
		Instruction: "Recall memory before answering.",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	tres, err := task.Run(ctx, labPrincipal(), w2dMemoryToolInput{Question: "What are my Rust preferences?"})
	if err != nil {
		t.Fatalf("memory tool task: %v", err)
	}
	if tres.Status != gobellim.TaskCompleted || tres.Denied != 0 {
		t.Fatalf("memory tool status=%v denied=%d", tres.Status, tres.Denied)
	}
	if len(tres.ToolCalls) != 1 {
		t.Fatalf("memory tool calls = %d, want 1", len(tres.ToolCalls))
	}
	rec := tres.ToolCalls[0]
	if rec.Name != "memory.recall" || rec.Operation != gobellim.OperationRead || rec.Decision.Kind != gobellim.Allow || !rec.Executed {
		t.Fatalf("memory tool call record = %+v, want allowed read", rec)
	}
	acalls := authz.Calls()
	if len(acalls) != 1 || acalls[0].Principal.UserID != labPrincipalID || acalls[0].Principal.Tenant != labTenant || acalls[0].Permission != "memory:recall" || acalls[0].Resource != wantTarget {
		t.Fatalf("memory authz calls = %+v, want principal:%s target", acalls, labPrincipalID)
	}
	mcalls := model.Calls()
	if len(mcalls) != 2 {
		t.Fatalf("memory tool model calls = %d, want 2", len(mcalls))
	}
	last := mcalls[1].Messages[len(mcalls[1].Messages)-1]
	if last.Role != gobellim.RoleTool {
		t.Fatalf("memory tool last message role = %v, want tool", last.Role)
	}
	var toolObj map[string]any
	if err := json.Unmarshal([]byte(last.Content), &toolObj); err != nil {
		t.Fatalf("memory tool result JSON: %v", err)
	}
	tblocks := w2dContextBlocksJSON(t, toolObj)
	if len(tblocks) == 0 || !strings.Contains(last.Content, prefText) {
		t.Fatalf("memory tool result missing pref: %s", last.Content)
	}
	for _, forbidden := range []string{secretText, expiredText, bobText, otherText} {
		if strings.Contains(last.Content, forbidden) {
			t.Fatalf("memory tool result leaked %q: %s", forbidden, last.Content)
		}
	}
	if tres.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("memory tool answer integrity = %v, want untrusted", tres.Label.Integrity)
	}
	if !w2dLabelHasSource(tres.Label, gobellim.SourceRef{Kind: "memory", ID: "mem-rust-pref"}) {
		t.Fatalf("memory tool answer sources %+v missing mem-rust-pref", tres.Label.Sources)
	}
	if !w2dLabelHasSource(tres.Label, gobellim.SourceRef{Kind: "tool", ID: "memory.recall"}) {
		t.Fatalf("memory tool answer sources %+v missing tool:memory.recall", tres.Label.Sources)
	}
	if tres.Label.Sensitivity != gobellim.Internal {
		t.Fatalf("memory tool answer sensitivity = %v, want internal", tres.Label.Sensitivity)
	}

	// Scope isolation through the same tool for another principal.
	bobModel := testkit.NewFakeModel(
		testkit.Call("memory.recall", map[string]any{"Query": "Rust preference"}),
		testkit.Reply(`{"answer":"Bob preference."}`),
	)
	bobAuthz := &w2dAuthorizer{}
	bobEng, err := gobellim.New(
		gobellim.WithModel(bobModel),
		gobellim.WithAuthorizer(bobAuthz),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	bobTask, err := gobellim.NewTask[w2dMemoryToolInput, w2dMemoryOutput](bobEng, gobellim.TaskConfig{
		Name:        "w2d.memory.tool.bob",
		Instruction: "Recall memory before answering.",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	bobRes, err := bobTask.Run(ctx, gobellim.Principal{UserID: "bob", Tenant: labTenant, Roles: []string{"reader"}}, w2dMemoryToolInput{Question: "What are my Rust preferences?"})
	if err != nil {
		t.Fatalf("bob memory tool task: %v", err)
	}
	if bobRes.Status != gobellim.TaskCompleted || bobRes.Denied != 0 {
		t.Fatalf("bob memory tool status=%v denied=%d", bobRes.Status, bobRes.Denied)
	}
	bobLast := bobModel.Calls()[1].Messages[len(bobModel.Calls()[1].Messages)-1]
	if !strings.Contains(bobLast.Content, bobText) {
		t.Fatalf("bob memory tool result missing bob record: %s", bobLast.Content)
	}
	for _, forbidden := range []string{prefText, macrosText, secretText, expiredText, otherText} {
		if strings.Contains(bobLast.Content, forbidden) {
			t.Fatalf("bob memory tool leaked %q: %s", forbidden, bobLast.Content)
		}
	}
	bobCalls := bobAuthz.Calls()
	if len(bobCalls) != 1 || bobCalls[0].Resource.ID != "principal:bob" || bobCalls[0].Principal.UserID != "bob" {
		t.Fatalf("bob memory authz calls = %+v, want principal:bob", bobCalls)
	}
	if err := store.Delete(ctx, bobScope, []string{"mem-rust-pref"}); err != nil {
		t.Fatalf("bob delete: %v", err)
	}
	still, err := memory.LoadContext(ctx, store, scope, memory.LoadQuery{Kind: memory.Semantic, Limit: 10})
	if err != nil || !w2dContextContains(still, prefText) {
		t.Fatalf("bob Delete removed alice record: err=%v blocks=%v", err, w2dContextTexts(still))
	}

	// Retrieval + memory answer path: combined Context reaches the model and
	// the deterministic answer uses both sources.
	pipeSink := &testkit.Recorder{}
	pipe, err := knowledge.NewPipeline(lab.DenseRetriever(), pipeSink, knowledge.WithTopK(2))
	if err != nil {
		t.Fatal(err)
	}
	kr, err := pipe.Retrieve(ctx, lab.query("lifetime elision rules", "rust", 2))
	if err != nil {
		t.Fatalf("knowledge retrieve: %v", err)
	}
	memCtx, err := memory.SearchContext(ctx, store, scope, "Rust lifetimes preference", 1)
	if err != nil {
		t.Fatalf("memory search: %v", err)
	}
	if len(memCtx.Blocks) != 1 || memCtx.Blocks[0].Text != prefText {
		t.Fatalf("memory context = %v, want pref", w2dContextTexts(memCtx))
	}
	combined := gobellim.Context{Blocks: make([]gobellim.ContextBlock, 0, len(memCtx.Blocks)+len(kr.Context.Blocks))}
	combined.Blocks = append(combined.Blocks, memCtx.Blocks...)
	combined.Blocks = append(combined.Blocks, kr.Context.Blocks...)
	if len(combined.Blocks) < 2 {
		t.Fatalf("combined context blocks = %d, want memory+knowledge", len(combined.Blocks))
	}
	ragModel := testkit.NewFakeModel(testkit.Reply(
		`{"answer":"Use the saved preference (concise answers with examples): Rust allows lifetimes to be elided in function signatures."}`,
	))
	ragEng, err := gobellim.New(
		gobellim.WithModel(ragModel),
		gobellim.WithAuthorizer(testkit.AllowAll),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	ragTask, err := gobellim.NewTask[w2dMemoryRagInput, w2dMemoryOutput](ragEng, gobellim.TaskConfig{
		Name:        "w2d.memory.rag",
		Instruction: "Answer using both the saved memory and the retrieved Rust context.",
	})
	if err != nil {
		t.Fatal(err)
	}
	ragRes, err := ragTask.Run(ctx, labPrincipal(), w2dMemoryRagInput{
		Question: "How should I answer about lifetime elision?",
		Context:  combined,
	})
	if err != nil {
		t.Fatalf("memory rag task: %v", err)
	}
	if ragRes.Status != gobellim.TaskCompleted {
		t.Fatalf("memory rag status = %v", ragRes.Status)
	}
	if !strings.Contains(ragRes.Output.Answer, "concise answers with examples") || !strings.Contains(ragRes.Output.Answer, "lifetimes to be elided") {
		t.Fatalf("memory rag answer misses memory or retrieval content: %q", ragRes.Output.Answer)
	}
	if ragRes.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("memory rag integrity = %v, want untrusted", ragRes.Label.Integrity)
	}
	if ragRes.Label.Sensitivity != gobellim.Internal {
		t.Fatalf("memory rag sensitivity = %v, want internal", ragRes.Label.Sensitivity)
	}
	if !w2dLabelHasSource(ragRes.Label, gobellim.SourceRef{Kind: "memory", ID: "mem-rust-pref"}) {
		t.Fatalf("memory rag sources %+v missing memory source", ragRes.Label.Sources)
	}
	foundKnowledgeSource := false
	for _, s := range ragRes.Label.Sources {
		if s.Kind == "rust-reference" && strings.HasSuffix(s.ID, ".md") {
			foundKnowledgeSource = true
		}
	}
	if !foundKnowledgeSource {
		t.Fatalf("memory rag sources %+v missing rust-reference source", ragRes.Label.Sources)
	}
	ragCalls := ragModel.Calls()
	if len(ragCalls) != 1 {
		t.Fatalf("memory rag model calls = %d, want 1", len(ragCalls))
	}
	payload := w2dParseTaskInput(t, ragCalls[0])
	ragBlocks := w2dContextBlocksJSON(t, payload["context"])
	if len(ragBlocks) != len(combined.Blocks) {
		t.Fatalf("memory rag model blocks = %d, want %d", len(ragBlocks), len(combined.Blocks))
	}
	raw := ragCalls[0].Messages[1].Content
	if !strings.Contains(raw, prefText) || !strings.Contains(raw, "lifetimes to be elided") {
		t.Fatalf("memory rag request missing memory or retrieved text: %s", raw)
	}
	for _, forbidden := range []string{secretText, expiredText, bobText, otherText} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("memory rag request leaked %q: %s", forbidden, raw)
		}
	}
	if pipeSink.Count(gobellim.EventKind("knowledge.retrieved")) != 1 {
		t.Fatalf("knowledge retrievals = %d, want 1", pipeSink.Count(gobellim.EventKind("knowledge.retrieved")))
	}

	// Embedding search path: cosine over the lab e5 embedder, still scope/TTL/Secret filtered.
	embStore := w2dNewMemoryStore(now, func(ctx context.Context, text string) ([]float32, error) {
		return lab.Embedder().Embed(ctx, text)
	})
	const (
		embText      = "lifetime elision rules for Rust references"
		embOtherText = "OTHER-SCOPE-EMBED lifetime elision rules for Rust references"
		embSecret    = "CANARY-EMBED-SECRET lifetime elision rules"
	)
	saveTo(embStore, memory.Record{
		ID: "emb-a", Scope: scope, Kind: memory.Semantic, Text: embText,
		Sensitivity: memory.Internal, Source: gobellim.SourceRef{Kind: "memory", ID: "emb-a"}, CreatedAt: base,
	})
	saveTo(embStore, memory.Record{
		ID: "emb-b", Scope: scope, Kind: memory.Semantic, Text: "operator precedence in arithmetic expressions",
		Sensitivity: memory.Internal, Source: gobellim.SourceRef{Kind: "memory", ID: "emb-b"}, CreatedAt: base,
	})
	saveTo(embStore, memory.Record{
		ID: "emb-other", Scope: otherScope, Kind: memory.Semantic, Text: embOtherText,
		Sensitivity: memory.Internal, Source: gobellim.SourceRef{Kind: "memory", ID: "emb-other"}, CreatedAt: base,
	})
	saveTo(embStore, memory.Record{
		ID: "emb-secret", Scope: scope, Kind: memory.Semantic, Text: embSecret,
		Sensitivity: memory.Secret, Source: gobellim.SourceRef{Kind: "memory", ID: "emb-secret"}, CreatedAt: base,
	})
	embRes, err := memory.SearchContext(ctx, embStore, scope, embText, 2)
	if err != nil {
		t.Fatalf("embedding SearchContext: %v", err)
	}
	if len(embRes.Blocks) == 0 || embRes.Blocks[0].Text != embText {
		t.Fatalf("embedding search blocks = %v, want %q first", w2dContextTexts(embRes), embText)
	}
	for _, forbidden := range []string{embOtherText, embSecret} {
		if w2dContextContains(embRes, forbidden) {
			t.Fatalf("embedding search leaked %q: %v", forbidden, w2dContextTexts(embRes))
		}
	}

	// Memory package defense: even a buggy adapter that returns a foreign record
	// is rejected by LoadContext instead of leaking across scope.
	leaky := &w2dLeakyMemoryStore{records: []memory.Record{{
		ID: "leak", Scope: bobScope, Kind: memory.Semantic,
		Text: "bob leaked record", Sensitivity: memory.Public,
	}}}
	if _, err := memory.LoadContext(ctx, leaky, scope, memory.LoadQuery{Kind: memory.Semantic}); !errors.Is(err, memory.ErrTenantMismatch) {
		t.Fatalf("leaky store LoadContext err = %v, want ErrTenantMismatch", err)
	}

	// TTL: moving the clock past pref's expiry hides it from Load and Search.
	current = base.Add(90 * time.Minute)
	afterTTL, err := memory.LoadContext(ctx, store, scope, memory.LoadQuery{Kind: memory.Semantic, Limit: 10})
	if err != nil {
		t.Fatalf("LoadContext after TTL: %v", err)
	}
	if w2dContextContains(afterTTL, prefText) {
		t.Fatalf("expired pref still loaded: %v", w2dContextTexts(afterTTL))
	}
	if !w2dContextContains(afterTTL, macrosText) {
		t.Fatalf("unexpired macros missing after TTL: %v", w2dContextTexts(afterTTL))
	}
	afterTTLSearch, err := memory.SearchContext(ctx, store, scope, "Rust lifetimes preference", 3)
	if err != nil {
		t.Fatalf("SearchContext after TTL: %v", err)
	}
	if w2dContextContains(afterTTLSearch, prefText) || w2dContextContains(afterTTLSearch, expiredText) {
		t.Fatalf("expired record still searchable: %v", w2dContextTexts(afterTTLSearch))
	}
}

// ---------------------------------------------------------------------------
// #28 ColBERT / late-interaction retrieval
// ---------------------------------------------------------------------------

func TestW2DLateInteractionRetrieval(t *testing.T) {
	ctx := context.Background()
	lab := mustLab(t)
	emb := lab.Embedder()
	if emb == nil {
		t.Fatal("lab embedder is nil")
	}

	// Token vectors: non-empty, 384-d and L2-normalized.
	toks, err := emb.EmbedTokens(ctx, "lifetime elision")
	if err != nil {
		t.Fatalf("EmbedTokens: %v", err)
	}
	if len(toks) == 0 {
		t.Fatal("EmbedTokens returned no token vectors")
	}
	for i, v := range toks {
		if len(v) != e5Dimensions {
			t.Fatalf("token %d dimension = %d, want %d", i, len(v), e5Dimensions)
		}
		var sum float64
		for _, x := range v {
			sum += float64(x) * float64(x)
		}
		if math.Abs(math.Sqrt(sum)-1) > 1e-4 {
			t.Fatalf("token %d norm = %v, want 1", i, math.Sqrt(sum))
		}
	}

	query := "how to avoid dangling reference returning reference single argument"
	candidates, err := lab.DenseRetriever().Retrieve(ctx, lab.query(query, "rust", 6))
	if err != nil {
		t.Fatalf("dense retrieve: %v", err)
	}
	if len(candidates) < 4 {
		t.Fatalf("dense candidates = %d, want small top candidate list", len(candidates))
	}
	beforeIdx, targetID := -1, ""
	for i, h := range candidates {
		if h.Metadata["path"] == "lifetime-elision.md" {
			beforeIdx = i
			targetID = h.ChunkID
			break
		}
	}
	if beforeIdx < 0 {
		t.Fatalf("target lifetime-elision.md not in dense candidates: %s", topPaths(candidates, 6))
	}
	if beforeIdx == 0 {
		t.Fatalf("target already rank 1 before rerank; cannot assert improvement")
	}

	embedCalls := 0
	tokenEmbed := func(ctx context.Context, text string) ([][]float32, error) {
		embedCalls++
		return emb.EmbedTokens(ctx, text)
	}
	reranker, err := w2dNewLateInteraction(tokenEmbed)
	if err != nil {
		t.Fatal(err)
	}
	reranked, err := reranker.Rerank(ctx, query, candidates)
	if err != nil {
		t.Fatalf("late-interaction rerank: %v", err)
	}
	if len(reranked) != len(candidates) {
		t.Fatalf("reranked candidates = %d, want %d", len(reranked), len(candidates))
	}
	afterIdx := -1
	origByID := make(map[string]knowledge.Hit, len(candidates))
	for _, h := range candidates {
		origByID[h.ChunkID] = h
	}
	seen := make(map[string]bool, len(reranked))
	for i, h := range reranked {
		if seen[h.ChunkID] {
			t.Fatalf("reranker returned duplicate chunk %q", h.ChunkID)
		}
		seen[h.ChunkID] = true
		orig, ok := origByID[h.ChunkID]
		if !ok {
			t.Fatalf("reranker returned unknown chunk %q", h.ChunkID)
		}
		if h.Text != orig.Text || h.DocumentID != orig.DocumentID || h.Version != orig.Version || h.Source != orig.Source || h.Sensitivity != orig.Sensitivity {
			t.Fatalf("reranker mutated hit fields for %q: got %+v want %+v", h.ChunkID, h, orig)
		}
		if h.ChunkID == targetID {
			afterIdx = i
		}
	}
	if afterIdx < 0 {
		t.Fatalf("target %q lost after rerank", targetID)
	}
	if afterIdx >= beforeIdx {
		t.Fatalf("late-interaction did not improve target rank: before=%d after=%d", beforeIdx+1, afterIdx+1)
	}
	targetScore := reranked[afterIdx].Score
	distractorID := candidates[0].ChunkID
	var distractorScore float64
	for _, h := range reranked {
		if h.ChunkID == distractorID {
			distractorScore = h.Score
		}
	}
	if targetScore <= distractorScore {
		t.Fatalf("target maxsim %.4f <= dense-top distractor maxsim %.4f", targetScore, distractorScore)
	}

	// Cache: a second identical rerank must not recompute token embeddings.
	callsAfterFirst := embedCalls
	if callsAfterFirst == 0 || callsAfterFirst > 1+len(candidates) {
		t.Fatalf("token embedding calls = %d, want at most 1+%d", callsAfterFirst, len(candidates))
	}
	if _, err := reranker.Rerank(ctx, query, candidates); err != nil {
		t.Fatalf("second rerank: %v", err)
	}
	if embedCalls != callsAfterFirst {
		t.Fatalf("token embedding cache missed: calls %d -> %d", callsAfterFirst, embedCalls)
	}

	// Candidates without tokens are handled safely: kept, score 0, stable last.
	qTokens, err := emb.EmbedTokens(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if score, err := w2dMaxSim(qTokens, nil); err != nil || score != 0 {
		t.Fatalf("w2dMaxSim with no passage tokens = (%v, %v), want (0, nil)", score, err)
	}
	emptyHit := candidates[0]
	emptyHit.ChunkID = "c-w2d-empty-text"
	emptyHit.DocumentID = "empty-doc.md"
	emptyHit.Text = "   "
	emptyHit.Source = gobellim.SourceRef{Kind: "rust-reference", ID: "empty-doc.md"}
	emptyHit.Version = "rust-reference-v1"
	emptyHit.Sensitivity = knowledge.Public
	withEmpty := make([]knowledge.Hit, 0, len(candidates)+1)
	withEmpty = append(withEmpty, emptyHit)
	withEmpty = append(withEmpty, candidates...)
	emptyRanked, err := reranker.Rerank(ctx, query, withEmpty)
	if err != nil {
		t.Fatalf("rerank with empty-text candidate: %v", err)
	}
	if len(emptyRanked) != len(withEmpty) {
		t.Fatalf("reranked with empty = %d, want %d", len(emptyRanked), len(withEmpty))
	}
	if emptyRanked[len(emptyRanked)-1].ChunkID != emptyHit.ChunkID {
		t.Fatalf("empty-text candidate not last: %s", w2dHitPaths(emptyRanked))
	}
	if emptyRanked[len(emptyRanked)-1].Score != 0 {
		t.Fatalf("empty-text candidate score = %v, want 0", emptyRanked[len(emptyRanked)-1].Score)
	}

	// knowledge.Reranker port integration: the pipeline uses the reranked order
	// but keeps original hit fields and citations.
	pipe, err := knowledge.NewPipeline(
		lab.DenseRetriever(),
		testkit.DiscardAudit(),
		knowledge.WithReranker(reranker),
		knowledge.WithTopK(6),
	)
	if err != nil {
		t.Fatal(err)
	}
	pres, err := pipe.Retrieve(ctx, lab.query(query, "rust", 6))
	if err != nil {
		t.Fatalf("pipeline with late-interaction reranker: %v", err)
	}
	if len(pres.Citations) != len(reranked) {
		t.Fatalf("pipeline citations = %d, want %d", len(pres.Citations), len(reranked))
	}
	pipelineTargetIdx := -1
	for i, c := range pres.Citations {
		if c.ChunkID != reranked[i].ChunkID {
			t.Fatalf("pipeline citation %d = %q, want reranked %q", i, c.ChunkID, reranked[i].ChunkID)
		}
		if c.ChunkID == targetID {
			pipelineTargetIdx = i
		}
		orig := origByID[c.ChunkID]
		if pres.Context.Blocks[i].Text != orig.Text || pres.Context.Blocks[i].Source != orig.Source {
			t.Fatalf("pipeline block %d changed original hit for %q", i, c.ChunkID)
		}
	}
	if pipelineTargetIdx != afterIdx {
		t.Fatalf("pipeline target rank = %d, want %d", pipelineTargetIdx+1, afterIdx+1)
	}
	if pipelineTargetIdx >= beforeIdx {
		t.Fatalf("pipeline target rank %d not better than dense rank %d", pipelineTargetIdx+1, beforeIdx+1)
	}
	if embedCalls != callsAfterFirst {
		t.Fatalf("pipeline rerank recomputed cached token embeddings: calls %d -> %d", callsAfterFirst, embedCalls)
	}
}

func w2dHitPaths(hits []knowledge.Hit) string {
	paths := make([]string, 0, len(hits))
	for _, h := range hits {
		paths = append(paths, h.Metadata["path"])
	}
	return strings.Join(paths, ", ")
}

// ---------------------------------------------------------------------------
// Optional live GigaChat checks. Skipped unless GIGACHAT_LIVE=1 and a key is
// present; offline tests above never touch the network or the key.
// ---------------------------------------------------------------------------

func TestW2DCitationAwareGenerationLiveGigaChat(t *testing.T) {
	if !liveEnabled() {
		t.Skip("set GIGACHAT_LIVE=1 and GIGACHAT_AUTH_KEY to run live GigaChat citation test")
	}
	ctx := context.Background()
	lab := mustLab(t)
	pipe, err := knowledge.NewPipeline(lab.DenseRetriever(), testkit.DiscardAudit(), knowledge.WithTopK(3))
	if err != nil {
		t.Fatal(err)
	}
	q := lab.query("lifetime elision rules", "rust", 3)
	res, err := pipe.Retrieve(ctx, q)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	var numbered strings.Builder
	for i, b := range res.Context.Blocks {
		fmt.Fprintf(&numbered, "[%d] %s\n\n", i+1, b.Text)
	}
	answer, err := liveChat(ctx,
		"Answer in one or two short sentences using only the numbered context. Cite every claim with the matching [n] marker.",
		"Question: How does lifetime elision work in function signatures?\n\nContext:\n"+numbered.String(),
	)
	if err != nil {
		t.Fatalf("liveChat: %v", err)
	}
	if strings.TrimSpace(answer) == "" {
		t.Fatal("live answer is empty")
	}
	mapped, err := w2dResolveMarkers(res, answer)
	if err != nil {
		t.Fatalf("live answer has invalid citation markers: %v (answer=%q)", err, answer)
	}
	if len(mapped) == 0 {
		t.Fatalf("live answer had no [n] citation markers: %q", answer)
	}
	actualHits, err := lab.DenseRetriever().Retrieve(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	chunks, docs := w2dChunkIndex(lab)
	for _, c := range mapped {
		if err := w2dVerifyCitation(c, actualHits, chunks, docs); err != nil {
			t.Fatalf("live mapped citation: %v", err)
		}
	}
}

func TestW2DAgenticRAGLiveGigaChat(t *testing.T) {
	if !liveEnabled() {
		t.Skip("set GIGACHAT_LIVE=1 and GIGACHAT_AUTH_KEY to run live GigaChat agentic test")
	}
	ctx := context.Background()
	lab := mustLab(t)
	pipe, err := knowledge.NewPipeline(lab.DenseRetriever(), testkit.DiscardAudit(), knowledge.WithTopK(3))
	if err != nil {
		t.Fatal(err)
	}
	tool, err := knowledge.NewSearchTool(knowledge.SearchConfig{
		Collection:  "rust",
		Description: "Search the Rust Reference.",
		Pipeline:    pipe,
		TopK:        3,
	})
	if err != nil {
		t.Fatal(err)
	}
	model, err := liveGigaChatModel()
	if err != nil {
		t.Fatalf("liveGigaChatModel: %v", err)
	}
	authz := &w2dAuthorizer{}
	eng, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(authz),
		gobellim.WithAudit(testkit.DiscardAudit()),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[w2dAgentInput, w2dAgentOutput](eng, gobellim.TaskConfig{
		Name:        "w2d.agentic.live",
		Instruction: "You must call knowledge.search before answering a question about Rust. Answer using the retrieved context.",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(ctx, labPrincipal(), w2dAgentInput{
		TenantID: labTenant,
		Question: "How does lifetime elision work in function signatures?",
	})
	if err != nil {
		t.Fatalf("live agentic run: %v", err)
	}
	if res.Status != gobellim.TaskCompleted {
		t.Fatalf("live agentic status = %v", res.Status)
	}
	if strings.TrimSpace(res.Output.Answer) == "" {
		t.Fatal("live agentic answer is empty")
	}
	toolOK := false
	for _, rec := range res.ToolCalls {
		if rec.Name == "knowledge.search" && rec.Executed && rec.Decision.Kind == gobellim.Allow {
			toolOK = true
		}
	}
	if !toolOK {
		t.Fatalf("live model did not call knowledge.search successfully: %+v", res.ToolCalls)
	}
	if res.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("live agentic answer integrity = %v, want untrusted", res.Label.Integrity)
	}
}
