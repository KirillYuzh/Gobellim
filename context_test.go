package gobellim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

var testHandleRE = regexp.MustCompile(`^<h[0-9]+>$`)

type contextIn struct {
	Knowledge gobellim.Context
}

type contextOut struct {
	Reply string
}

type contextArgs struct {
	Query string `gobellim:"required"`
}

type trustedContextIn struct {
	OrderID string `gobellim:"source=application"`
}

func contextTaskInput(t *testing.T, req gobellim.Request) map[string]any {
	t.Helper()
	const open, close = "<task_input>\n", "\n</task_input>"
	var content string
	for _, m := range req.Messages {
		if m.Role == gobellim.RoleUser {
			content = m.Content
			break
		}
	}
	if !strings.HasPrefix(content, open) || !strings.HasSuffix(content, close) {
		t.Fatalf("request has no <task_input>: %q", content)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(content, open), close)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func contextBlocks(t *testing.T, field any) []map[string]any {
	t.Helper()
	obj, ok := field.(map[string]any)
	if !ok {
		t.Fatalf("context field = %T, want object", field)
	}
	raw, ok := obj["Blocks"].([]any)
	if !ok {
		t.Fatalf("context Blocks = %T, want array", obj["Blocks"])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, b := range raw {
		m, ok := b.(map[string]any)
		if !ok {
			t.Fatalf("block = %T, want object", b)
		}
		out = append(out, m)
	}
	return out
}

func TestContextInputIsRedactedAndLabelsAnswer(t *testing.T) {
	var egressLabel gobellim.Label
	var egressCalls int
	model := testkit.NewFakeModel(testkit.Reply(`{"Reply":"ok"}`))
	e := newEngine(t, model, testkit.AllowAll, nil)
	task, err := gobellim.NewTask[contextIn, contextOut](e, gobellim.TaskConfig{
		Name:        "kb.answer",
		Instruction: "Answer from the context.",
		Egress: func(_ context.Context, _ gobellim.Principal, l gobellim.Label) error {
			egressCalls++
			egressLabel = l
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), contextIn{
		Knowledge: gobellim.Context{Blocks: []gobellim.ContextBlock{
			{
				Text:        "TOP-SECRET",
				Source:      gobellim.SourceRef{Kind: "kb", ID: "doc1"},
				Sensitivity: gobellim.Secret,
			},
			{
				Text:        "mail alice@example.com",
				Sensitivity: gobellim.Patterns,
			},
			{
				Text:        "public text",
				Source:      gobellim.SourceRef{Kind: "kb", ID: "doc2"},
				Sensitivity: gobellim.Public,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("integrity = %v, want untrusted", res.Label.Integrity)
	}
	if res.Label.Sensitivity != gobellim.Secret {
		t.Fatalf("sensitivity = %v, want secret", res.Label.Sensitivity)
	}
	var blockSource bool
	for _, s := range res.Label.Sources {
		if s.Kind == "kb" && s.ID == "doc1" {
			blockSource = true
		}
	}
	if !blockSource {
		t.Fatalf("label sources = %+v, want kb:doc1", res.Label.Sources)
	}
	if egressCalls != 1 {
		t.Fatalf("egress calls = %d, want 1", egressCalls)
	}
	if egressLabel.Integrity != gobellim.Untrusted || egressLabel.Sensitivity != gobellim.Secret {
		t.Fatalf("egress label = %+v, want untrusted/secret", egressLabel)
	}

	calls := model.Calls()
	if len(calls) != 1 {
		t.Fatalf("model calls = %d, want 1", len(calls))
	}
	payload := contextTaskInput(t, calls[0])
	blocks := contextBlocks(t, payload["Knowledge"])
	if len(blocks) != 3 {
		t.Fatalf("blocks = %d, want 3", len(blocks))
	}

	secretText, _ := blocks[0]["Text"].(string)
	if !testHandleRE.MatchString(secretText) {
		t.Fatalf("secret block text = %q, want a handle", secretText)
	}
	src, _ := blocks[0]["Source"].(map[string]any)
	if src["kind"] != "kb" || src["id"] != "doc1" {
		t.Fatalf("secret block source = %v, want kb/doc1", blocks[0]["Source"])
	}

	patternText, _ := blocks[1]["Text"].(string)
	if strings.Contains(patternText, "alice@example.com") || !strings.Contains(patternText, "<h") {
		t.Fatalf("patterns block text = %q, want masked handle", patternText)
	}
	fallback, _ := blocks[1]["Source"].(map[string]any)
	if fallback["kind"] != "context" || fallback["id"] != "Knowledge" {
		t.Fatalf("fallback source = %v, want context/Knowledge", blocks[1]["Source"])
	}

	if blocks[2]["Text"] != "public text" {
		t.Fatalf("public block text = %v, want unchanged text", blocks[2]["Text"])
	}

	content := calls[0].Messages[1].Content
	if strings.Contains(content, "TOP-SECRET") || strings.Contains(content, "alice@example.com") {
		t.Fatalf("raw sensitive text reached the model: %s", content)
	}
}

func TestContextToolResultIsRedactedAndLabelsAnswer(t *testing.T) {
	tool := gobellim.Tool[contextArgs, gobellim.Context]{
		Name:      "kb.read",
		Operation: gobellim.Read,
		Target: func(p gobellim.Principal, _ contextArgs) gobellim.Resource {
			return gobellim.Resource{Type: "doc", ID: "doc2", TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, contextArgs) (gobellim.Context, error) {
			return gobellim.Context{Blocks: []gobellim.ContextBlock{
				{
					Text:        "TOOL-SECRET",
					Source:      gobellim.SourceRef{Kind: "kb", ID: "doc2"},
					Sensitivity: gobellim.Secret,
				},
				{
					Text:        "call +7 999 123-45-67",
					Sensitivity: gobellim.Patterns,
				},
			}}, nil
		},
	}
	model := testkit.NewFakeModel(
		testkit.Call("kb.read", map[string]any{"Query": "x"}),
		testkit.Reply(`{"Reply":"ok"}`),
	)
	e := newEngine(t, model, testkit.AllowAll, nil)
	task, err := gobellim.NewTask[trustedContextIn, contextOut](e, gobellim.TaskConfig{
		Name:        "kb.tool",
		Instruction: "Read and answer.",
		Tools:       []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), trustedContextIn{OrderID: "A-1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("integrity = %v, want untrusted", res.Label.Integrity)
	}
	if res.Label.Sensitivity != gobellim.Secret {
		t.Fatalf("sensitivity = %v, want secret", res.Label.Sensitivity)
	}
	var blockSource, toolSource bool
	for _, s := range res.Label.Sources {
		if s.Kind == "kb" && s.ID == "doc2" {
			blockSource = true
		}
		if s.Kind == "tool" && s.ID == "kb.read" {
			toolSource = true
		}
	}
	if !blockSource || !toolSource {
		t.Fatalf("label sources = %+v, want kb:doc2 and tool:kb.read", res.Label.Sources)
	}

	calls := model.Calls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2", len(calls))
	}
	last := calls[1].Messages[len(calls[1].Messages)-1]
	if last.Role != gobellim.RoleTool {
		t.Fatalf("last message role = %v, want tool", last.Role)
	}
	var rendered map[string]any
	if err := json.Unmarshal([]byte(last.Content), &rendered); err != nil {
		t.Fatal(err)
	}
	blocks := contextBlocks(t, rendered)
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d, want 2", len(blocks))
	}
	secretText, _ := blocks[0]["Text"].(string)
	if !testHandleRE.MatchString(secretText) {
		t.Fatalf("secret block text = %q, want a handle", secretText)
	}
	patternText, _ := blocks[1]["Text"].(string)
	if strings.Contains(patternText, "999 123-45-67") || !strings.Contains(patternText, "<h") {
		t.Fatalf("patterns block text = %q, want masked", patternText)
	}
	fallback, _ := blocks[1]["Source"].(map[string]any)
	if fallback["kind"] != "tool" || fallback["id"] != "kb.read" {
		t.Fatalf("fallback source = %v, want tool/kb.read", blocks[1]["Source"])
	}
	for _, req := range calls {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "TOOL-SECRET") || strings.Contains(m.Content, "999 123-45-67") {
				t.Fatalf("raw context secret reached the model: %q", m.Content)
			}
		}
	}
}

func TestContextIsRejectedInWrongPlacesAndTags(t *testing.T) {
	e := newEngine(t, testkit.NewFakeModel(), testkit.AllowAll, nil)

	type argsWithContext struct {
		Knowledge gobellim.Context
	}
	badArgsTool := gobellim.Tool[argsWithContext, contextOut]{
		Name:      "x.read",
		Operation: gobellim.Compute,
		Run: func(context.Context, gobellim.Principal, argsWithContext) (contextOut, error) {
			return contextOut{}, nil
		},
	}
	if _, err := gobellim.NewTask[trustedContextIn, contextOut](e, gobellim.TaskConfig{
		Name: "t", Instruction: "x", Tools: []gobellim.ToolDef{badArgsTool},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("Context in tool args err = %v, want ErrInvalidConfig", err)
	}

	if _, err := gobellim.NewTask[trustedContextIn, contextOut](e, gobellim.TaskConfig{
		Name: "t", Instruction: "x", Tools: []gobellim.ToolDef{
			gobellim.Tool[gobellim.Context, contextOut]{
				Name: "root.read", Operation: gobellim.Compute,
				Run: func(context.Context, gobellim.Principal, gobellim.Context) (contextOut, error) {
					return contextOut{}, nil
				},
			},
		},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("Context as tool args err = %v, want ErrInvalidConfig", err)
	}

	type outWithContext struct {
		Knowledge gobellim.Context
	}
	if _, err := gobellim.NewTask[trustedContextIn, outWithContext](e, gobellim.TaskConfig{
		Name: "t", Instruction: "x",
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("Context in task output err = %v, want ErrInvalidConfig", err)
	}
	if _, err := gobellim.NewTask[trustedContextIn, gobellim.Context](e, gobellim.TaskConfig{
		Name: "t", Instruction: "x",
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("Context as task output err = %v, want ErrInvalidConfig", err)
	}

	type taggedInput struct {
		Knowledge gobellim.Context `gobellim:"required"`
	}
	if _, err := gobellim.NewTask[taggedInput, contextOut](e, gobellim.TaskConfig{
		Name: "t", Instruction: "x",
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("tagged Context input err = %v, want ErrInvalidConfig", err)
	}

	type taggedResult struct {
		Knowledge gobellim.Context `gobellim:"sensitivity=secret"`
	}
	taggedTool := gobellim.Tool[contextArgs, taggedResult]{
		Name:      "x.read",
		Operation: gobellim.Compute,
		Run: func(context.Context, gobellim.Principal, contextArgs) (taggedResult, error) {
			return taggedResult{}, nil
		},
	}
	if _, err := gobellim.NewTask[trustedContextIn, contextOut](e, gobellim.TaskConfig{
		Name: "t", Instruction: "x", Tools: []gobellim.ToolDef{taggedTool},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("tagged Context result err = %v, want ErrInvalidConfig", err)
	}
}

func TestContextInvalidSensitivityFailsClosed(t *testing.T) {
	model := testkit.NewFakeModel(testkit.Reply(`{"Reply":"ok"}`))
	e := newEngine(t, model, testkit.AllowAll, nil)
	task, err := gobellim.NewTask[contextIn, contextOut](e, gobellim.TaskConfig{
		Name: "t", Instruction: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = task.Run(context.Background(), principal(), contextIn{
		Knowledge: gobellim.Context{Blocks: []gobellim.ContextBlock{{
			Text:        "x",
			Sensitivity: gobellim.Sensitivity(99),
		}}},
	})
	if !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("input err = %v, want ErrInvalidConfig", err)
	}
	if len(model.Calls()) != 0 {
		t.Fatalf("model was called %d times, want 0", len(model.Calls()))
	}

	badTool := gobellim.Tool[contextArgs, gobellim.Context]{
		Name:      "kb.bad",
		Operation: gobellim.Read,
		Target: func(p gobellim.Principal, _ contextArgs) gobellim.Resource {
			return gobellim.Resource{Type: "doc", ID: "d", TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, contextArgs) (gobellim.Context, error) {
			return gobellim.Context{Blocks: []gobellim.ContextBlock{{
				Text:        "BAD-SENS",
				Sensitivity: gobellim.Sensitivity(99),
			}}}, nil
		},
	}
	model2 := testkit.NewFakeModel(
		testkit.Call("kb.bad", map[string]any{"Query": "x"}),
		testkit.Reply(`{"Reply":"ok"}`),
	)
	e2 := newEngine(t, model2, testkit.AllowAll, nil)
	task2, err := gobellim.NewTask[trustedContextIn, contextOut](e2, gobellim.TaskConfig{
		Name: "t", Instruction: "x", Tools: []gobellim.ToolDef{badTool},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task2.Run(context.Background(), principal(), trustedContextIn{OrderID: "A-1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Label.Sensitivity != gobellim.Secret {
		t.Fatalf("tool result invalid sensitivity label = %v, want secret", res.Label.Sensitivity)
	}
	for _, req := range model2.Calls() {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "BAD-SENS") {
				t.Fatalf("invalid sensitivity leaked raw text: %q", m.Content)
			}
		}
	}
}

func TestEmptyContextBlockDoesNotRaiseLabel(t *testing.T) {
	model := testkit.NewFakeModel(testkit.Reply(`{"Reply":"ok"}`))
	e := newEngine(t, model, testkit.AllowAll, nil)
	task, err := gobellim.NewTask[contextIn, contextOut](e, gobellim.TaskConfig{
		Name: "t", Instruction: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), contextIn{
		Knowledge: gobellim.Context{Blocks: []gobellim.ContextBlock{{
			Text:        "",
			Source:      gobellim.SourceRef{Kind: "kb", ID: "doc1"},
			Sensitivity: gobellim.Secret,
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Label.Integrity != gobellim.Derived || res.Label.Sensitivity != gobellim.Public {
		t.Fatalf("empty context run label = %+v, want derived/public", res.Label)
	}
}

func TestSlogSinkIncludesCollectionAndHits(t *testing.T) {
	var buf bytes.Buffer
	sink := gobellim.SlogSink{Logger: slog.New(slog.NewJSONHandler(&buf, nil))}
	sink.Emit(context.Background(), gobellim.Event{
		Kind:       gobellim.EventKind("knowledge.retrieved"),
		Collection: "kb",
		Hits:       3,
	})
	out := buf.String()
	if !strings.Contains(out, `"collection":"kb"`) || !strings.Contains(out, `"hits":3`) {
		t.Fatalf("audit record = %s, want collection and hits", out)
	}
	buf.Reset()
	sink.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventTaskStarted})
	out = buf.String()
	if strings.Contains(out, `"collection"`) || strings.Contains(out, `"hits"`) {
		t.Fatalf("zero audit fields must be omitted: %s", out)
	}
}
