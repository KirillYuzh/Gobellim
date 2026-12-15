package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
)

func TestLoadRejectsCorruptTape(t *testing.T) {
	valid := `{"version":1,"entries":[]}`
	ctx := context.Background()
	req := testRequest("hello")
	resp := testResponses()[0]

	rec, err := NewRecorder(&fakeModel{responses: []gobellim.Response{resp}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Chat(ctx, req); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := rec.Save(&buf); err != nil {
		t.Fatal(err)
	}
	saved := buf.String()

	cases := map[string]string{
		"trailing object":     saved + `{}`,
		"trailing garbage":    saved + ` trailing`,
		"unknown top field":   `{"version":1,"entries":[],"extra":true}`,
		"unknown entry field": `{"version":1,"entries":[{"digest":"` + RequestDigest(req) + `","response":{},"extra":1}]}`,
		"missing entries":     `{"version":1}`,
		"null entries":        `{"version":1,"entries":null}`,
		"wrong version":       `{"version":2,"entries":[]}`,
		"missing version":     `{"entries":[]}`,
		"empty input":         ``,
		"empty digest":        `{"version":1,"entries":[{"digest":"","response":{}}]}`,
		"null entry":          `{"version":1,"entries":[null]}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(strings.NewReader(raw)); err == nil {
				t.Fatalf("Load(%q) succeeded, want error", raw)
			}
		})
	}

	if _, err := Load(strings.NewReader(valid)); err != nil {
		t.Fatalf("Load(valid empty tape): %v", err)
	}
	if _, err := Load(strings.NewReader(saved)); err != nil {
		t.Fatalf("Load(saved tape): %v", err)
	}
}

func TestSaveEmptyTapeIsArrayAndDeterministic(t *testing.T) {
	rec, err := NewRecorder(&fakeModel{})
	if err != nil {
		t.Fatal(err)
	}
	var a, b bytes.Buffer
	if err := rec.Save(&a); err != nil {
		t.Fatal(err)
	}
	if err := rec.Save(&b); err != nil {
		t.Fatal(err)
	}
	if a.String() != b.String() {
		t.Fatalf("repeated Save differs:\n%s\n%s", a.String(), b.String())
	}
	if !strings.Contains(a.String(), `"entries":[]`) {
		t.Fatalf("empty tape entries = %s, want []", a.String())
	}
	p, err := Load(bytes.NewReader(a.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Chat(context.Background(), testRequest("unrecorded")); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("empty tape replay error = %v, want ErrDigestMismatch", err)
	}
}

type shortWriter struct{ n int }

func (w shortWriter) Write(p []byte) (int, error) {
	n := len(p) / 2
	if w.n > 0 {
		n = min(n, w.n)
	}
	return n, nil
}

func TestSaveDetectsShortWrite(t *testing.T) {
	rec, err := NewRecorder(&fakeModel{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Save(shortWriter{}); err == nil {
		t.Fatal("Save to short writer succeeded, want error")
	}
}

func TestRequestDigestCanonicalJSON(t *testing.T) {
	reqWithSchema := func(schema string) gobellim.Request {
		r := testRequest("hello")
		r.JSONSchema = json.RawMessage(schema)
		return r
	}
	reqWithToolSchema := func(schema string) gobellim.Request {
		r := testRequest("hello")
		r.Tools = []gobellim.ToolSpec{{
			Name:        "lookup",
			Description: "find a record",
			Schema:      json.RawMessage(schema),
		}}
		return r
	}
	reqWithArgs := func(args string) gobellim.Request {
		r := testRequest("hello")
		r.Messages[0].ToolCalls = []gobellim.ToolCall{{ID: "c1", Name: "lookup", Args: args}}
		return r
	}

	equalCases := []struct {
		name string
		a, b gobellim.Request
	}{
		{"schema whitespace", reqWithSchema(`{"type":"object","properties":{"id":{"type":"string"}}}`), reqWithSchema(" {\n \"properties\" : { \"id\" : { \"type\" : \"string\" } },\n \"type\":\"object\" } ")},
		{"schema key order", reqWithSchema(`{"a":1,"b":2}`), reqWithSchema(`{"b":2,"a":1}`)},
		{"number int float", reqWithSchema(`{"n":1}`), reqWithSchema(`{"n":1.0}`)},
		{"number exponent", reqWithSchema(`{"n":100}`), reqWithSchema(`{"n":1e2}`)},
		{"number trailing zeros", reqWithSchema(`{"n":1.5}`), reqWithSchema(`{"n":1.500}`)},
		{"negative zero", reqWithSchema(`{"n":-0}`), reqWithSchema(`{"n":0}`)},
		{"tool schema", reqWithToolSchema(`{"type":"object","properties":{"id":{"type":"string"}}}`), reqWithToolSchema(" {\n \"properties\" : { \"id\" : { \"type\" : \"string\" } },\n \"type\":\"object\" } ")},
		{"args whitespace", reqWithArgs(`{"id":"42"}`), reqWithArgs(" { \"id\" : \"42\" } ")},
		{"nil vs empty messages", gobellim.Request{}, gobellim.Request{Messages: []gobellim.Message{}}},
		{"nil vs empty tools", gobellim.Request{}, gobellim.Request{Tools: []gobellim.ToolSpec{}}},
		{"nil vs empty tool calls", func() gobellim.Request {
			r := testRequest("x")
			r.Messages[0].ToolCalls = nil
			return r
		}(), func() gobellim.Request {
			r := testRequest("x")
			r.Messages[0].ToolCalls = []gobellim.ToolCall{}
			return r
		}()},
		{"nil vs empty schema", func() gobellim.Request {
			r := testRequest("x")
			r.JSONSchema = nil
			return r
		}(), func() gobellim.Request {
			r := testRequest("x")
			r.JSONSchema = json.RawMessage{}
			return r
		}()},
	}
	for _, tc := range equalCases {
		t.Run("equal/"+tc.name, func(t *testing.T) {
			if RequestDigest(tc.a) != RequestDigest(tc.b) {
				t.Fatalf("digest differs:\n a=%s\n b=%s", RequestDigest(tc.a), RequestDigest(tc.b))
			}
		})
	}

	diffCases := []struct {
		name string
		a, b gobellim.Request
	}{
		{"schema number vs string", reqWithSchema(`{"n":1}`), reqWithSchema(`{"n":"1"}`)},
		{"schema values differ", reqWithSchema(`{"n":1}`), reqWithSchema(`{"n":2}`)},
		{"schema huge ints differ", reqWithSchema(`{"n":9007199254740992}`), reqWithSchema(`{"n":9007199254740993}`)},
		{"schema nil vs empty object", func() gobellim.Request {
			r := testRequest("x")
			r.JSONSchema = nil
			return r
		}(), func() gobellim.Request {
			r := testRequest("x")
			r.JSONSchema = json.RawMessage(`{}`)
			return r
		}()},
		{"schema trailing garbage differs", reqWithSchema(`{"a":1}`), reqWithSchema(`{"a":1} garbage`)},
		{"tool schema nil vs empty object", reqWithToolSchema(``), reqWithToolSchema(`{}`)},
		{"args value differs", reqWithArgs(`{"id":"42"}`), reqWithArgs(`{"id":"43"}`)},
		{"nil vs non-empty tool calls", testRequest("x"), func() gobellim.Request {
			r := testRequest("x")
			r.Messages[0].ToolCalls = []gobellim.ToolCall{{ID: "c1", Name: "lookup", Args: `{}`}}
			return r
		}()},
	}
	for _, tc := range diffCases {
		t.Run("diff/"+tc.name, func(t *testing.T) {
			if RequestDigest(tc.a) == RequestDigest(tc.b) {
				t.Fatalf("digest collides: %s", RequestDigest(tc.a))
			}
		})
	}
}

func TestRequestDigestSensitiveFields(t *testing.T) {
	base := testRequest("secret-prompt")
	base.Messages = append(base.Messages, gobellim.Message{
		Role:       gobellim.RoleTool,
		Content:    "tool result",
		ToolCallID: "call_1",
		Name:       "lookup",
		ToolCalls:  []gobellim.ToolCall{{ID: "tc1", Name: "lookup", Args: `{"id":"1"}`}},
	})
	base.JSONSchema = json.RawMessage(`{"type":"object"}`)
	baseDigest := RequestDigest(base)

	if len(baseDigest) != 64 {
		t.Fatalf("digest length = %d, want 64", len(baseDigest))
	}
	for _, r := range baseDigest {
		if !strings.ContainsRune("0123456789abcdef", r) {
			t.Fatalf("digest %q is not lowercase hex", baseDigest)
		}
	}
	if strings.Contains(baseDigest, "secret-prompt") {
		t.Fatalf("digest contains raw request text: %s", baseDigest)
	}

	clone := func() gobellim.Request {
		r := base
		r.Messages = append([]gobellim.Message(nil), base.Messages...)
		for i := range r.Messages {
			r.Messages[i].ToolCalls = append([]gobellim.ToolCall(nil), r.Messages[i].ToolCalls...)
		}
		r.Tools = append([]gobellim.ToolSpec(nil), base.Tools...)
		return r
	}

	mutations := map[string]func(*gobellim.Request){
		"message content":  func(r *gobellim.Request) { r.Messages[0].Content = "other" },
		"message role":     func(r *gobellim.Request) { r.Messages[0].Role = gobellim.RoleSystem },
		"message tool id":  func(r *gobellim.Request) { r.Messages[1].ToolCallID = "call_2" },
		"message name":     func(r *gobellim.Request) { r.Messages[1].Name = "other" },
		"tool call id":     func(r *gobellim.Request) { r.Messages[1].ToolCalls[0].ID = "tc2" },
		"tool call name":   func(r *gobellim.Request) { r.Messages[1].ToolCalls[0].Name = "other" },
		"tool call args":   func(r *gobellim.Request) { r.Messages[1].ToolCalls[0].Args = `{"id":"2"}` },
		"tool name":        func(r *gobellim.Request) { r.Tools[0].Name = "other" },
		"tool description": func(r *gobellim.Request) { r.Tools[0].Description = "other" },
		"tool schema":      func(r *gobellim.Request) { r.Tools[0].Schema = json.RawMessage(`{"type":"array"}`) },
		"json schema":      func(r *gobellim.Request) { r.JSONSchema = json.RawMessage(`{"type":"array"}`) },
		"max tokens":       func(r *gobellim.Request) { r.MaxTokens++ },
		"append message": func(r *gobellim.Request) {
			r.Messages = append(r.Messages, gobellim.Message{Role: gobellim.RoleUser, Content: "x"})
		},
		"append tool": func(r *gobellim.Request) { r.Tools = append(r.Tools, r.Tools[0]) },
		"append tool calls": func(r *gobellim.Request) {
			r.Messages[1].ToolCalls = append(r.Messages[1].ToolCalls, r.Messages[1].ToolCalls[0])
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			r := clone()
			mutate(&r)
			if RequestDigest(r) == baseDigest {
				t.Fatalf("digest did not change after mutating %s", name)
			}
		})
	}
}

func TestCompareGateEventsRuleIDsAndIgnoredFields(t *testing.T) {
	base := []gobellim.Event{
		{
			Kind:          gobellim.EventGateAllowed,
			RunID:         "run-1",
			Task:          "triage",
			PrincipalID:   "alice",
			Tenant:        "t1",
			Tool:          "orders.read",
			Operation:     gobellim.OperationRead,
			Decision:      gobellim.Allow,
			RuleIDs:       []string{"a", "b"},
			ArgsDigest:    "abc",
			Integrity:     gobellim.Derived,
			Sensitivity:   gobellim.Public,
			PolicyVersion: "v1",
		},
	}

	reordered := []gobellim.Event{base[0]}
	reordered[0].RuleIDs = []string{"b", "a"}
	if err := CompareGateEvents(base, reordered); err != nil {
		t.Fatalf("RuleIDs order should be ignored: %v", err)
	}

	ignored := []gobellim.Event{base[0]}
	ignored[0].RunID = "run-2"
	ignored[0].Task = "other-task"
	ignored[0].PrincipalID = "bob"
	ignored[0].Tenant = "t2"
	ignored[0].Sensitivity = gobellim.Secret
	ignored[0].PolicyVersion = "v2"
	ignored[0].Flow = "flow-x"
	ignored[0].Step = "step-x"
	ignored[0].Model = "m"
	ignored[0].Error = "err"
	if err := CompareGateEvents(base, ignored); err != nil {
		t.Fatalf("documented ignored fields should not differ: %v", err)
	}

	nilRules := []gobellim.Event{base[0]}
	nilRules[0].RuleIDs = nil
	emptyRules := []gobellim.Event{base[0]}
	emptyRules[0].RuleIDs = []string{}
	if err := CompareGateEvents(nilRules, emptyRules); err != nil {
		t.Fatalf("nil and empty RuleIDs should match: %v", err)
	}

	dupRules := []gobellim.Event{base[0]}
	dupRules[0].RuleIDs = []string{"a", "a"}
	singleRule := []gobellim.Event{base[0]}
	singleRule[0].RuleIDs = []string{"a"}
	if err := CompareGateEvents(singleRule, dupRules); err == nil {
		t.Fatal("RuleIDs multiplicity difference should be reported")
	}
}

func TestPlayerAliasingAndCancellation(t *testing.T) {
	ctx := context.Background()
	req := testRequest("known")
	recs := []Record{{
		Digest: RequestDigest(req),
		Response: gobellim.Response{
			Message: gobellim.Message{
				Role:      gobellim.RoleAssistant,
				Content:   "answer",
				ToolCalls: []gobellim.ToolCall{{ID: "c1", Name: "lookup", Args: `{"id":"1"}`}},
			},
		},
	}}
	p, err := NewPlayer(recs)
	if err != nil {
		t.Fatal(err)
	}
	// Mutating the input records must not affect the player.
	recs[0].Response.Message.Content = "mutated"
	recs[0].Response.Message.ToolCalls[0].Name = "mutated"

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.Chat(canceled, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx error = %v, want context.Canceled", err)
	}
	got, err := p.Chat(ctx, req)
	if err != nil {
		t.Fatalf("chat after canceled ctx: %v", err)
	}
	if got.Message.Content != "answer" || got.Message.ToolCalls[0].Name != "lookup" {
		t.Fatalf("player response was mutated through input alias: %+v", got)
	}
	got.Message.ToolCalls[0].Name = "caller-mutated"
	if _, err := p.Chat(ctx, req); !errors.Is(err, ErrExhausted) {
		t.Fatalf("second chat error = %v, want ErrExhausted", err)
	}
}

func TestPlayerConcurrentChat(t *testing.T) {
	req := testRequest("concurrent")
	digest := RequestDigest(req)
	const n = 64
	recs := make([]Record, 0, n)
	for i := 0; i < n; i++ {
		recs = append(recs, Record{
			Digest:   digest,
			Response: gobellim.Response{Message: gobellim.Message{Role: gobellim.RoleAssistant, Content: string(rune('A'+i%26)) + string(rune('0'+i/26))}},
		})
	}
	p, err := NewPlayer(recs)
	if err != nil {
		t.Fatal(err)
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		seen = make(map[string]int, n)
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := p.Chat(context.Background(), req)
			if err != nil {
				t.Errorf("concurrent chat: %v", err)
				return
			}
			mu.Lock()
			seen[resp.Message.Content]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(seen) != n {
		t.Fatalf("concurrent chats returned %d distinct responses, want %d", len(seen), n)
	}
	for content, count := range seen {
		if count != 1 {
			t.Fatalf("response %q returned %d times, want once", content, count)
		}
	}
	if _, err := p.Chat(context.Background(), req); !errors.Is(err, ErrExhausted) {
		t.Fatalf("after draining error = %v, want ErrExhausted", err)
	}
}

func TestRecorderContracts(t *testing.T) {
	t.Run("model error is not recorded", func(t *testing.T) {
		rec, err := NewRecorder(failingModel{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rec.Chat(context.Background(), testRequest("x")); err == nil {
			t.Fatal("Chat succeeded, want model error")
		}
		var buf bytes.Buffer
		if err := rec.Save(&buf); err != nil {
			t.Fatal(err)
		}
		p, err := Load(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Chat(context.Background(), testRequest("x")); !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("replay after failed model call = %v, want ErrDigestMismatch", err)
		}
	})

	t.Run("returned response mutation is isolated", func(t *testing.T) {
		want := testResponses()[0]
		expected := want
		expected.Message.ToolCalls = append([]gobellim.ToolCall(nil), want.Message.ToolCalls...)
		rec, err := NewRecorder(&fakeModel{responses: []gobellim.Response{want}})
		if err != nil {
			t.Fatal(err)
		}
		got, err := rec.Chat(context.Background(), testRequest("x"))
		if err != nil {
			t.Fatal(err)
		}
		got.Message.ToolCalls[0].Name = "mutated"
		got.Message.ToolCalls = append(got.Message.ToolCalls, gobellim.ToolCall{ID: "extra"})
		got.Message.Content = "mutated"

		var buf bytes.Buffer
		if err := rec.Save(&buf); err != nil {
			t.Fatal(err)
		}
		p, err := Load(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		replayed, err := p.Chat(context.Background(), testRequest("x"))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(replayed, expected) {
			t.Fatalf("recorded response changed through returned alias: got %+v, want %+v", replayed, expected)
		}
	})

	t.Run("empty non-nil tool calls round-trip", func(t *testing.T) {
		want := gobellim.Response{
			Message: gobellim.Message{
				Role:      gobellim.RoleAssistant,
				Content:   "no tools",
				ToolCalls: []gobellim.ToolCall{},
			},
		}
		rec, err := NewRecorder(&fakeModel{responses: []gobellim.Response{want}})
		if err != nil {
			t.Fatal(err)
		}
		req := testRequest("empty calls")
		if _, err := rec.Chat(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := rec.Save(&buf); err != nil {
			t.Fatal(err)
		}
		p, err := Load(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		got, err := p.Chat(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("empty tool calls round-trip = %#v, want %#v", got, want)
		}
	})

	t.Run("recorders are independent", func(t *testing.T) {
		rec1, _ := NewRecorder(&fakeModel{responses: []gobellim.Response{testResponses()[0]}})
		rec2, _ := NewRecorder(&fakeModel{responses: []gobellim.Response{testResponses()[1]}})
		if _, err := rec1.Chat(context.Background(), testRequest("one")); err != nil {
			t.Fatal(err)
		}
		if _, err := rec2.Chat(context.Background(), testRequest("two")); err != nil {
			t.Fatal(err)
		}
		var b1, b2 bytes.Buffer
		if err := rec1.Save(&b1); err != nil {
			t.Fatal(err)
		}
		if err := rec2.Save(&b2); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(b1.String(), RequestDigest(testRequest("two"))) {
			t.Fatal("recorder 1 contains recorder 2 entry")
		}
		if !strings.Contains(b2.String(), RequestDigest(testRequest("two"))) {
			t.Fatal("recorder 2 lost its entry")
		}
	})

	t.Run("concurrent chat and save", func(t *testing.T) {
		const n = 32
		model := &echoModel{}
		rec, err := NewRecorder(model)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if _, err := rec.Chat(context.Background(), testRequest("req")); err != nil {
					t.Errorf("chat: %v", err)
				}
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				if err := rec.Save(io.Discard); err != nil {
					t.Errorf("save: %v", err)
					return
				}
			}
		}()
		wg.Wait()
		var buf bytes.Buffer
		if err := rec.Save(&buf); err != nil {
			t.Fatal(err)
		}
		p, err := Load(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if _, err := p.Chat(context.Background(), testRequest("req")); err != nil {
				t.Fatalf("replay %d: %v", i, err)
			}
		}
		if _, err := p.Chat(context.Background(), testRequest("req")); !errors.Is(err, ErrExhausted) {
			t.Fatalf("extra replay error = %v, want ErrExhausted", err)
		}
	})
}

type failingModel struct{}

func (failingModel) Chat(context.Context, gobellim.Request) (gobellim.Response, error) {
	return gobellim.Response{}, errors.New("model failed")
}

type echoModel struct {
	n atomic.Int64
}

func (m *echoModel) Chat(_ context.Context, _ gobellim.Request) (gobellim.Response, error) {
	id := m.n.Add(1)
	return gobellim.Response{
		Message: gobellim.Message{Role: gobellim.RoleAssistant, Content: string(rune('a' + id%26))},
		Model:   "echo",
	}, nil
}
