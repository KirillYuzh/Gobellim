package detect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

func cloneRequest(req gobellim.Request) gobellim.Request {
	out := req
	out.Tools = append([]gobellim.ToolSpec(nil), req.Tools...)
	out.Messages = make([]gobellim.Message, len(req.Messages))
	for i, m := range req.Messages {
		m.ToolCalls = append([]gobellim.ToolCall(nil), m.ToolCalls...)
		out.Messages[i] = m
	}
	return out
}

type staticModel struct {
	mu       sync.Mutex
	calls    int
	requests []gobellim.Request
	reply    gobellim.Response
	chatErr  error
}

func (m *staticModel) Chat(_ context.Context, req gobellim.Request) (gobellim.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.requests = append(m.requests, cloneRequest(req))
	if m.chatErr != nil {
		return gobellim.Response{}, m.chatErr
	}
	return m.reply, nil
}

func (m *staticModel) snapshot() (int, []gobellim.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls, append([]gobellim.Request(nil), m.requests...)
}

type streamingFake struct {
	mu       sync.Mutex
	requests []gobellim.Request
	reply    gobellim.Response
	updates  []gobellim.StreamUpdate
	calls    int
	streams  int
}

func (m *streamingFake) Chat(_ context.Context, req gobellim.Request) (gobellim.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.requests = append(m.requests, cloneRequest(req))
	return m.reply, nil
}

func (m *streamingFake) Stream(_ context.Context, req gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(yield func(gobellim.StreamUpdate, error) bool) {
		m.mu.Lock()
		m.streams++
		m.requests = append(m.requests, cloneRequest(req))
		updates := append([]gobellim.StreamUpdate(nil), m.updates...)
		m.mu.Unlock()
		for _, upd := range updates {
			if !yield(upd, nil) {
				return
			}
		}
	}
}

func (m *streamingFake) recorded() []gobellim.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]gobellim.Request(nil), m.requests...)
}

type streamOnly struct{}

func (streamOnly) Stream(_ context.Context, _ gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(func(gobellim.StreamUpdate, error) bool) {}
}

func TestWrapModelMasksRequestAndRestoresReply(t *testing.T) {
	email := mustRuleset(t, emailRule())
	rec := &testkit.Recorder{}
	proc, err := NewProcessor(ProcessorConfig{Sink: rec, Input: []Detector{email}})
	if err != nil {
		t.Fatal(err)
	}
	inner := &staticModel{reply: gobellim.Response{
		Message: gobellim.Message{
			Role:    gobellim.RoleAssistant,
			Content: "Reply to <EMAIL_1>",
			ToolCalls: []gobellim.ToolCall{{
				ID:   "c1",
				Name: "send",
				Args: `{"to":"<EMAIL_1>"}`,
			}},
		},
		FinishReason: gobellim.FinishStop,
	}}
	wrapped, err := WrapModel(inner, proc)
	if err != nil {
		t.Fatal(err)
	}
	req := gobellim.Request{Messages: []gobellim.Message{
		{Role: gobellim.RoleSystem, Content: "You are helpful"},
		{Role: gobellim.RoleUser, Content: "Contact alice@example.com"},
		{Role: gobellim.RoleAssistant, ToolCalls: []gobellim.ToolCall{{
			ID:   "c0",
			Name: "lookup",
			Args: `{"email":"alice@example.com"}`,
		}}},
		{Role: gobellim.RoleTool, ToolCallID: "c0", Content: "result for alice@example.com"},
	}}
	resp, err := wrapped.Chat(context.Background(), req)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	calls, requests := inner.snapshot()
	if calls != 1 || len(requests) != 1 {
		t.Fatalf("inner calls = %d, requests = %d", calls, len(requests))
	}
	sent := requests[0]
	if strings.Contains(fmt.Sprintf("%+v", sent), "alice@example.com") {
		t.Fatalf("raw email reached inner model: %+v", sent)
	}
	for _, msg := range sent.Messages {
		for _, tc := range msg.ToolCalls {
			if !json.Valid([]byte(tc.Args)) {
				t.Fatalf("masked tool args are not valid JSON: %q", tc.Args)
			}
		}
	}
	if resp.Message.Content != "Reply to alice@example.com" {
		t.Fatalf("reply content = %q", resp.Message.Content)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d", len(resp.Message.ToolCalls))
	}
	args := resp.Message.ToolCalls[0].Args
	if !json.Valid([]byte(args)) {
		t.Fatalf("restored tool args are not valid JSON: %q", args)
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(args), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["to"] != "alice@example.com" {
		t.Fatalf("restored args = %#v", decoded)
	}
	events := rec.Events()
	if len(events) == 0 {
		t.Fatal("input masking produced no audit events")
	}
	for _, ev := range events {
		if ev.Kind != gobellim.EventKind("detect.masked") || ev.Action != "mask" || ev.Integrity != gobellim.Untrusted {
			t.Fatalf("unexpected audit event: %+v", ev)
		}
	}
	assertAuditClean(t, events, "alice@example.com")
}

func TestWrapModelRejectsWithoutCallingInner(t *testing.T) {
	for _, tc := range []struct {
		name    string
		det     Detector
		wantErr bool
	}{
		{
			name: "deny",
			det:  containsActionDetector("rule.deny", "x", ActionDeny),
		},
		{
			name: "escalate",
			det:  containsActionDetector("rule.escalate", "x", ActionEscalate),
		},
		{
			name: "detector error",
			det: funcDetector(func(context.Context, string) (Finding, error) {
				return Finding{}, errors.New("boom")
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &testkit.Recorder{}
			proc, err := NewProcessor(ProcessorConfig{Sink: rec, Input: []Detector{tc.det}})
			if err != nil {
				t.Fatal(err)
			}
			inner := &staticModel{reply: testkit.Reply("ok")}
			wrapped, err := WrapModel(inner, proc)
			if err != nil {
				t.Fatal(err)
			}
			_, err = wrapped.Chat(context.Background(), gobellim.Request{Messages: []gobellim.Message{
				{Role: gobellim.RoleUser, Content: "x"},
			}})
			if err == nil {
				t.Fatal("expected error")
			}
			if tc.name != "detector error" && !errors.Is(err, ErrRejected) {
				t.Fatalf("error = %v, want ErrRejected", err)
			}
			calls, _ := inner.snapshot()
			if calls != 0 {
				t.Fatalf("inner model called %d times after rejection", calls)
			}
			events := rec.Events()
			if len(events) == 0 || events[0].Kind == gobellim.EventKind("detect.masked") {
				t.Fatalf("unexpected audit: %+v", events)
			}
		})
	}
}

func TestWrapModelOutputDetectors(t *testing.T) {
	t.Run("deny on restored reply does not return it", func(t *testing.T) {
		email := mustRuleset(t, emailRule())
		output := funcDetector(func(_ context.Context, text string) (Finding, error) {
			if strings.Contains(text, "alice@example.com") {
				return Finding{Action: ActionDeny, RuleIDs: []string{"output.secret"}, Masked: text}, nil
			}
			return Finding{Action: ActionNone, Masked: text}, nil
		})
		rec := &testkit.Recorder{}
		proc, err := NewProcessor(ProcessorConfig{Sink: rec, Input: []Detector{email}, Output: []Detector{output}})
		if err != nil {
			t.Fatal(err)
		}
		inner := &staticModel{reply: gobellim.Response{
			Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: "Hi <EMAIL_1>"},
			FinishReason: gobellim.FinishStop,
		}}
		wrapped, err := WrapModel(inner, proc)
		if err != nil {
			t.Fatal(err)
		}
		_, err = wrapped.Chat(context.Background(), gobellim.Request{Messages: []gobellim.Message{
			{Role: gobellim.RoleUser, Content: "alice@example.com"},
		}})
		if !errors.Is(err, ErrRejected) {
			t.Fatalf("error = %v, want ErrRejected", err)
		}
		last := rec.Events()[len(rec.Events())-1]
		if last.Kind != gobellim.EventKind("detect.denied") || last.Action != "deny" {
			t.Fatalf("output deny audit = %+v", last)
		}
		assertAuditClean(t, rec.Events(), "alice@example.com", "Hi ")
	})

	t.Run("mask replaces final reply", func(t *testing.T) {
		output := replaceMaskDetector("output.mask", "forbidden", "<MASKED_1>")
		proc, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit(), Output: []Detector{output}})
		if err != nil {
			t.Fatal(err)
		}
		inner := &staticModel{reply: gobellim.Response{
			Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: "this is forbidden"},
			FinishReason: gobellim.FinishStop,
		}}
		wrapped, err := WrapModel(inner, proc)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := wrapped.Chat(context.Background(), gobellim.Request{Messages: []gobellim.Message{
			{Role: gobellim.RoleUser, Content: "hello"},
		}})
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if resp.Message.Content != "this is <MASKED_1>" {
			t.Fatalf("output content = %q", resp.Message.Content)
		}
	})
}

func TestWrapStreamingModelRestoresSplitDeltas(t *testing.T) {
	email := mustRuleset(t, emailRule())
	rec := &testkit.Recorder{}
	proc, err := NewProcessor(ProcessorConfig{Sink: rec, Input: []Detector{email}})
	if err != nil {
		t.Fatal(err)
	}
	inner := &streamingFake{updates: []gobellim.StreamUpdate{
		{Kind: gobellim.StreamTextDelta, Text: "Hello <EMA"},
		{Kind: gobellim.StreamTextDelta, Text: "IL_1>, done"},
		{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolCallID: "call_1", ToolName: "send"},
		{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `{"to":"<EM`},
		{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `AIL_1>"}`},
		{Kind: gobellim.StreamToolCallEnd, ToolCallIndex: 0},
		{Kind: gobellim.StreamDone, FinishReason: gobellim.FinishStop},
	}}
	wrapped, err := WrapStreamingModel(inner, proc)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := wrapped.(gobellim.Model); !ok {
		t.Fatal("wrapped streaming model does not implement Model")
	}
	var text, args strings.Builder
	for upd, serr := range wrapped.Stream(context.Background(), gobellim.Request{Messages: []gobellim.Message{
		{Role: gobellim.RoleUser, Content: "mail alice@example.com"},
	}}) {
		if serr != nil {
			t.Fatalf("stream error: %v", serr)
		}
		switch upd.Kind {
		case gobellim.StreamTextDelta:
			text.WriteString(upd.Text)
		case gobellim.StreamToolCallArgs:
			args.WriteString(upd.ArgsDelta)
		}
	}
	if text.String() != "Hello alice@example.com, done" {
		t.Fatalf("streamed text = %q", text.String())
	}
	if args.String() != `{"to":"alice@example.com"}` {
		t.Fatalf("streamed args = %q", args.String())
	}
	if !json.Valid([]byte(args.String())) {
		t.Fatal("restored streamed tool args are not valid JSON")
	}
	reqs := inner.recorded()
	if len(reqs) != 1 || strings.Contains(fmt.Sprintf("%+v", reqs[0]), "alice@example.com") {
		t.Fatalf("recorded stream request = %+v", reqs)
	}
}

func TestWrapStreamingModelFlushesOnEndAndDone(t *testing.T) {
	email := mustRuleset(t, emailRule())
	proc, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit(), Input: []Detector{email}})
	if err != nil {
		t.Fatal(err)
	}
	inner := &streamingFake{updates: []gobellim.StreamUpdate{
		{Kind: gobellim.StreamTextDelta, Text: "tail <EMAIL_1"},
		{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolCallID: "c", ToolName: "send"},
		{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `{"x":"<EMAIL_1`},
		{Kind: gobellim.StreamToolCallEnd, ToolCallIndex: 0, ToolCallID: "c", ToolName: "send"},
		{Kind: gobellim.StreamDone, FinishReason: gobellim.FinishStop},
	}}
	wrapped, err := WrapStreamingModel(inner, proc)
	if err != nil {
		t.Fatal(err)
	}
	var text, args strings.Builder
	var kinds []string
	for upd, serr := range wrapped.Stream(context.Background(), gobellim.Request{Messages: []gobellim.Message{
		{Role: gobellim.RoleUser, Content: "alice@example.com"},
	}}) {
		if serr != nil {
			t.Fatal(serr)
		}
		kinds = append(kinds, string(upd.Kind))
		switch upd.Kind {
		case gobellim.StreamTextDelta:
			text.WriteString(upd.Text)
		case gobellim.StreamToolCallArgs:
			args.WriteString(upd.ArgsDelta)
		}
	}
	if text.String() != "tail <EMAIL_1" {
		t.Fatalf("flushed text = %q", text.String())
	}
	if args.String() != `{"x":"<EMAIL_1` {
		t.Fatalf("flushed args = %q", args.String())
	}
	// The dangling text is flushed before Done; dangling args before ToolCallEnd.
	if len(kinds) < 3 {
		t.Fatalf("kinds = %v", kinds)
	}
	if kinds[len(kinds)-1] != string(gobellim.StreamDone) {
		t.Fatalf("last kind = %v", kinds)
	}
	foundDoneFlush := false
	for i := 1; i < len(kinds); i++ {
		if kinds[i] == string(gobellim.StreamDone) && kinds[i-1] == string(gobellim.StreamTextDelta) {
			foundDoneFlush = true
		}
	}
	if !foundDoneFlush {
		t.Fatalf("text flush not emitted before Done: %v", kinds)
	}
}

func TestWrapStreamingModelRejectsOutputDetectorsAndNonModel(t *testing.T) {
	proc, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit(), Output: []Detector{InjectionDetector{}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WrapStreamingModel(&streamingFake{}, proc); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("output detector error = %v, want ErrInvalidConfig", err)
	}
	okProc, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WrapStreamingModel(streamOnly{}, okProc); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("non-Model streaming error = %v, want ErrInvalidConfig", err)
	}
	if _, err := WrapModel(nil, okProc); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil model error = %v", err)
	}
	if _, err := WrapModel(&staticModel{}, nil); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil processor error = %v", err)
	}
	if _, err := WrapStreamingModel(nil, okProc); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil streaming model error = %v", err)
	}
}

func TestWrapModelConcurrentCallsAreIsolated(t *testing.T) {
	email := mustRuleset(t, emailRule())
	proc, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit(), Input: []Detector{email}})
	if err != nil {
		t.Fatal(err)
	}
	inner := &staticModel{reply: gobellim.Response{
		Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: "Reply to <EMAIL_1>"},
		FinishReason: gobellim.FinishStop,
	}}
	wrapped, err := WrapModel(inner, proc)
	if err != nil {
		t.Fatal(err)
	}
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			addr := fmt.Sprintf("user%d@example.com", i)
			resp, err := wrapped.Chat(context.Background(), gobellim.Request{Messages: []gobellim.Message{
				{Role: gobellim.RoleUser, Content: "contact " + addr},
			}})
			if err != nil {
				errs <- err
				return
			}
			if resp.Message.Content != "Reply to "+addr {
				errs <- fmt.Errorf("reply = %q, want %q", resp.Message.Content, "Reply to "+addr)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	calls, requests := inner.snapshot()
	if calls != n || len(requests) != n {
		t.Fatalf("calls = %d, requests = %d, want %d", calls, len(requests), n)
	}
	for _, req := range requests {
		if strings.Contains(fmt.Sprintf("%+v", req), "@example.com") {
			t.Fatalf("raw email reached inner model: %+v", req)
		}
	}
}
