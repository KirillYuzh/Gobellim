package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit/contract"
)

type contractModel struct{}

func (contractModel) Chat(ctx context.Context, _ gobellim.Request) (gobellim.Response, error) {
	if err := ctx.Err(); err != nil {
		return gobellim.Response{}, err
	}
	return gobellim.Response{
		Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: "ok"},
		Usage:        gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2},
		FinishReason: gobellim.FinishStop,
	}, nil
}

func TestModelContract(t *testing.T) {
	rec, err := NewRecorder(contractModel{})
	if err != nil {
		t.Fatal(err)
	}
	contract.CheckModel(t, rec)
}

type fakeModel struct {
	responses []gobellim.Response
}

func (f *fakeModel) Chat(_ context.Context, _ gobellim.Request) (gobellim.Response, error) {
	if len(f.responses) == 0 {
		return gobellim.Response{}, errors.New("fake: no response left")
	}
	resp := f.responses[0]
	f.responses = f.responses[1:]
	return resp, nil
}

func testRequest(content string) gobellim.Request {
	return gobellim.Request{
		Messages: []gobellim.Message{{
			Role:    gobellim.RoleUser,
			Content: content,
		}},
		Tools: []gobellim.ToolSpec{{
			Name:        "lookup",
			Description: "find a record",
			Schema:      json.RawMessage(`{ "type": "object", "properties": { "id": { "type": "string" } } }`),
		}},
		MaxTokens: 128,
	}
}

func testResponses() []gobellim.Response {
	return []gobellim.Response{
		{
			Message: gobellim.Message{
				Role:    gobellim.RoleAssistant,
				Content: "first answer",
				ToolCalls: []gobellim.ToolCall{{
					ID: "call_1", Name: "lookup", Args: `{"id":"42"}`,
				}},
			},
			Usage:        gobellim.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			Model:        "test-model",
			FinishReason: gobellim.FinishToolCalls,
		},
		{
			Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: "second answer"},
			Model:        "test-model",
			FinishReason: gobellim.FinishStop,
		},
	}
}

func TestRecordSaveLoadPlay(t *testing.T) {
	ctx := context.Background()
	req1 := testRequest("hello")
	req2 := testRequest("other")
	want1, want2 := testResponses()[0], testResponses()[1]
	model := &fakeModel{responses: []gobellim.Response{want1, want2, want1}}

	rec, err := NewRecorder(model)
	if err != nil {
		t.Fatal(err)
	}
	got, err := rec.Chat(ctx, req1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want1) {
		t.Fatalf("recorder response = %+v, want %+v", got, want1)
	}
	if _, err := rec.Chat(ctx, req1); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Chat(ctx, req2); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := rec.Save(&buf); err != nil {
		t.Fatal(err)
	}
	player, err := Load(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}

	// Same request twice consumes its recorded responses in order.
	for i, want := range []gobellim.Response{want1, want2} {
		got, err := player.Chat(ctx, req1)
		if err != nil {
			t.Fatalf("play %d: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("play %d = %+v, want %+v", i, got, want)
		}
	}
	got, err = player.Chat(ctx, req2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want1) {
		t.Fatalf("play req2 = %+v, want %+v", got, want1)
	}
}

func TestPlayerRejectsMismatchAndExhaustion(t *testing.T) {
	ctx := context.Background()
	req := testRequest("known")
	want := testResponses()[0]
	rec, err := NewRecorder(&fakeModel{responses: []gobellim.Response{want}})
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
	player, err := Load(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}

	got, err := player.Chat(ctx, testRequest("different"))
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("mismatch error = %v, want ErrDigestMismatch", err)
	}
	if got.Message.Content != "" || len(got.Message.ToolCalls) != 0 {
		t.Fatalf("mismatch returned a response: %+v", got)
	}

	if _, err := player.Chat(ctx, req); err != nil {
		t.Fatal(err)
	}
	got, err = player.Chat(ctx, req)
	if !errors.Is(err, ErrExhausted) {
		t.Fatalf("exhaustion error = %v, want ErrExhausted", err)
	}
	if got.Message.Content != "" || len(got.Message.ToolCalls) != 0 {
		t.Fatalf("exhaustion returned a response: %+v", got)
	}
}

func TestSavedTapeHasNoRequestSecret(t *testing.T) {
	ctx := context.Background()
	const promptSecret = "SECRET-PROMPT-123"
	const requestSecret = "SECRET-REQUEST-456"

	req := testRequest(promptSecret)
	req.Messages = append(req.Messages, gobellim.Message{
		Role: gobellim.RoleAssistant,
		ToolCalls: []gobellim.ToolCall{{
			ID: "call_1", Name: "lookup", Args: `{"token":"` + requestSecret + `"}`,
		}},
	})
	req.Tools[0].Description = "uses " + requestSecret
	want := testResponses()[1]

	rec, err := NewRecorder(&fakeModel{responses: []gobellim.Response{want}})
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
	raw := buf.String()
	for _, secret := range []string{promptSecret, requestSecret} {
		if strings.Contains(raw, secret) {
			t.Fatalf("saved tape contains request secret %q: %s", secret, raw)
		}
	}
	if !strings.Contains(raw, RequestDigest(req)) {
		t.Fatalf("saved tape has no request digest: %s", raw)
	}

	player, err := Load(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	got, err := player.Chat(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("replayed response = %+v, want %+v", got, want)
	}
}

func TestCompareGateEvents(t *testing.T) {
	now := time.Now()
	base := []gobellim.Event{
		{Kind: gobellim.EventTaskStarted, Time: now, RunID: "run-1"},
		{
			Kind: gobellim.EventGateAllowed, Time: now, RunID: "run-1", Task: "triage",
			Tool: "orders.read", Operation: gobellim.OperationRead, Decision: gobellim.Allow,
			RuleIDs: []string{"read"}, ArgsDigest: "abc", Integrity: gobellim.Derived,
			Latency: time.Second,
		},
		{
			Kind: gobellim.EventGateEscalated, Time: now, RunID: "run-1", Task: "triage",
			Tool: "orders.write", Operation: gobellim.OperationWrite, Decision: gobellim.Escalate,
			RuleIDs: []string{"write-untrusted"}, ArgsDigest: "def", Integrity: gobellim.Derived,
		},
	}
	same := append([]gobellim.Event(nil), base...)
	same[1].Time = now.Add(time.Hour)
	same[1].Latency = 7 * time.Second
	same = append(same, gobellim.Event{Kind: gobellim.EventTaskCompleted, Time: now})
	if err := CompareGateEvents(base, same); err != nil {
		t.Fatalf("matching gate events: %v", err)
	}

	differentDecision := append([]gobellim.Event(nil), base...)
	differentDecision[1].Decision = gobellim.Deny
	if err := CompareGateEvents(base, differentDecision); err == nil || !strings.Contains(err.Error(), "Decision") {
		t.Fatalf("changed decision error = %v, want Decision diff", err)
	}

	differentRules := append([]gobellim.Event(nil), base...)
	differentRules[2].RuleIDs = []string{"write"}
	if err := CompareGateEvents(base, differentRules); err == nil || !strings.Contains(err.Error(), "RuleIDs") {
		t.Fatalf("changed RuleIDs error = %v, want RuleIDs diff", err)
	}

	missing := base[:1]
	if err := CompareGateEvents(base, missing); err == nil || !strings.Contains(err.Error(), "count") {
		t.Fatalf("changed count error = %v, want count diff", err)
	}
}
