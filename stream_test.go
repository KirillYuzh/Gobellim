package gobellim_test

import (
	"context"
	"errors"
	"iter"
	"sync"
	"sync/atomic"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type streamStep func(ctx context.Context, req gobellim.Request, yield func(gobellim.StreamUpdate, error) bool)

// streamingFakeModel implements Model and StreamingModel. Stream plays the
// scripted steps in order; Chat fails loudly because a streaming test must not
// fall back to it.
type streamingFakeModel struct {
	mu          sync.Mutex
	steps       []streamStep
	streamCalls []gobellim.Request
	chatCalls   int
}

func newStreamingFakeModel(steps ...streamStep) *streamingFakeModel {
	return &streamingFakeModel{steps: append([]streamStep(nil), steps...)}
}

func (m *streamingFakeModel) Chat(context.Context, gobellim.Request) (gobellim.Response, error) {
	m.mu.Lock()
	m.chatCalls++
	m.mu.Unlock()
	return gobellim.Response{}, errors.New("test: Chat must not be called")
}

func (m *streamingFakeModel) Stream(ctx context.Context, req gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return func(yield func(gobellim.StreamUpdate, error) bool) {
		m.mu.Lock()
		m.streamCalls = append(m.streamCalls, req)
		var step streamStep
		if len(m.steps) > 0 {
			step = m.steps[0]
			m.steps = m.steps[1:]
		}
		m.mu.Unlock()
		if step == nil {
			yield(gobellim.StreamUpdate{}, errors.New("test: no scripted stream left"))
			return
		}
		step(ctx, req, yield)
	}
}

func (m *streamingFakeModel) calls() []gobellim.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]gobellim.Request(nil), m.streamCalls...)
}

func (m *streamingFakeModel) chats() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chatCalls
}

func scripted(updates ...gobellim.StreamUpdate) streamStep {
	return scriptedErr(nil, updates...)
}

func scriptedErr(streamErr error, updates ...gobellim.StreamUpdate) streamStep {
	return func(_ context.Context, _ gobellim.Request, yield func(gobellim.StreamUpdate, error) bool) {
		for _, upd := range updates {
			if !yield(upd, nil) {
				return
			}
		}
		if streamErr != nil {
			yield(gobellim.StreamUpdate{}, streamErr)
		}
	}
}

func textUpdate(s string) gobellim.StreamUpdate {
	return gobellim.StreamUpdate{Kind: gobellim.StreamTextDelta, Text: s}
}

func doneUpdate(reason gobellim.FinishReason, model string, u gobellim.Usage) gobellim.StreamUpdate {
	return gobellim.StreamUpdate{Kind: gobellim.StreamDone, FinishReason: reason, Model: model, Usage: u}
}

func usageUpdate(u gobellim.Usage) gobellim.StreamUpdate {
	return gobellim.StreamUpdate{Kind: gobellim.StreamUsage, Usage: u}
}

func readTool(executed *int, gotQuery *string) gobellim.Tool[readArgs, readResult] {
	return gobellim.Tool[readArgs, readResult]{
		Name:      "orders.read",
		Operation: gobellim.Read,
		Target:    testResource[readArgs],
		Run: func(_ context.Context, _ gobellim.Principal, a readArgs) (readResult, error) {
			if executed != nil {
				*executed++
			}
			if gotQuery != nil {
				*gotQuery = a.Query
			}
			return readResult{Hits: []string{"ok"}}, nil
		},
	}
}

func toolCallUpdates(id, name string, argChunks ...string) []gobellim.StreamUpdate {
	out := []gobellim.StreamUpdate{{
		Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolCallID: id, ToolName: name,
	}}
	for _, chunk := range argChunks {
		out = append(out, gobellim.StreamUpdate{
			Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ToolCallID: id, ToolName: name, ArgsDelta: chunk,
		})
	}
	return append(out, gobellim.StreamUpdate{
		Kind: gobellim.StreamToolCallEnd, ToolCallIndex: 0, ToolCallID: id, ToolName: name,
	})
}

func TestRunStreamCollectsUpdates(t *testing.T) {
	usage := gobellim.Usage{PromptTokens: 3, CompletionTokens: 5, TotalTokens: 8}
	model := newStreamingFakeModel(scripted(
		textUpdate(`{"Category":`),
		textUpdate(`"billing","Reply":"ok"}`),
		usageUpdate(usage),
		doneUpdate(gobellim.FinishStop, "fake-1", usage),
	))
	rec := &testkit.Recorder{}
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, rec), nil)

	var updates []gobellim.StreamUpdate
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(u gobellim.StreamUpdate) error {
		updates = append(updates, u)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Category != "billing" {
		t.Fatalf("status = %v output = %+v", res.Status, res.Output)
	}
	if res.ModelCalls != 1 || res.Usage != usage {
		t.Fatalf("model calls = %d usage = %+v", res.ModelCalls, res.Usage)
	}
	if model.chats() != 0 || len(model.calls()) != 1 {
		t.Fatalf("chat calls = %d stream calls = %d", model.chats(), len(model.calls()))
	}
	if len(updates) != 4 {
		t.Fatalf("updates = %+v, want 4", updates)
	}
	wantKinds := []gobellim.StreamUpdateKind{
		gobellim.StreamTextDelta, gobellim.StreamTextDelta, gobellim.StreamUsage, gobellim.StreamDone,
	}
	for i, want := range wantKinds {
		if updates[i].Kind != want {
			t.Fatalf("update[%d].Kind = %q, want %q", i, updates[i].Kind, want)
		}
	}
	if got := updates[0].Text + updates[1].Text; got != validTriage {
		t.Fatalf("accumulated text = %q", got)
	}
	if updates[3].FinishReason != gobellim.FinishStop || updates[3].Model != "fake-1" {
		t.Fatalf("done update = %+v", updates[3])
	}
	if rec.Count(gobellim.EventModelCompleted) != 1 {
		t.Fatalf("model.completed events = %d", rec.Count(gobellim.EventModelCompleted))
	}
}

func TestRunStreamToolCallThroughGate(t *testing.T) {
	var executed int
	var query string
	var authCalls int
	authz := gobellim.AuthorizerFunc(func(_ context.Context, _ gobellim.Principal, permission string, _ gobellim.Resource) (bool, error) {
		if permission != "tool:orders.read" {
			t.Errorf("permission = %q", permission)
		}
		authCalls++
		return true, nil
	})
	read := readTool(&executed, &query)
	streamUsage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3}
	model := newStreamingFakeModel(
		scripted(append(toolCallUpdates("call_1", "orders.read", `{"Query":`, `"hello"}`),
			usageUpdate(streamUsage), doneUpdate(gobellim.FinishToolCalls, "fake-1", streamUsage))...),
		scripted(
			textUpdate(validTriage),
			usageUpdate(streamUsage),
			doneUpdate(gobellim.FinishStop, "fake-1", streamUsage),
		),
	)
	task := newTriageTask(t, newEngine(t, model, authz, nil), []gobellim.ToolDef{read})

	var updates []gobellim.StreamUpdate
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(u gobellim.StreamUpdate) error {
		updates = append(updates, u)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted {
		t.Fatalf("status = %v", res.Status)
	}
	if executed != 1 || query != "hello" || authCalls != 1 {
		t.Fatalf("executed = %d query = %q auth calls = %d", executed, query, authCalls)
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Executed || res.ToolCalls[0].Decision.Kind != gobellim.Allow {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
	if res.ModelCalls != 2 || res.Usage.PromptTokens != 2 || res.Usage.TotalTokens != 6 {
		t.Fatalf("model calls = %d usage = %+v", res.ModelCalls, res.Usage)
	}
	calls := model.calls()
	if len(calls) != 2 {
		t.Fatalf("stream calls = %d", len(calls))
	}
	var assembledArgs string
	for _, msg := range calls[1].Messages {
		for _, tc := range msg.ToolCalls {
			if tc.Name == "orders.read" {
				assembledArgs = tc.Args
			}
		}
	}
	if assembledArgs != `{"Query":"hello"}` {
		t.Fatalf("assembled args = %q", assembledArgs)
	}
	var sawStart, sawEnd, sawDone bool
	for _, u := range updates {
		switch u.Kind {
		case gobellim.StreamToolCallStart:
			sawStart = u.ToolCallID == "call_1" && u.ToolName == "orders.read"
		case gobellim.StreamToolCallEnd:
			sawEnd = true
		case gobellim.StreamDone:
			sawDone = true
		}
	}
	if !sawStart || !sawEnd || !sawDone {
		t.Fatalf("start = %v end = %v done = %v updates = %+v", sawStart, sawEnd, sawDone, updates)
	}
}

func TestRunStreamDeniedToolNotExecuted(t *testing.T) {
	var executed int
	var authCalls int
	authz := gobellim.AuthorizerFunc(func(context.Context, gobellim.Principal, string, gobellim.Resource) (bool, error) {
		authCalls++
		return false, nil
	})
	read := readTool(&executed, nil)
	usage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	model := newStreamingFakeModel(
		scripted(append(toolCallUpdates("call_1", "orders.read", `{"Query":"x"}`),
			usageUpdate(usage), doneUpdate(gobellim.FinishToolCalls, "m", usage))...),
		scripted(textUpdate(validTriage), usageUpdate(usage), doneUpdate(gobellim.FinishStop, "m", usage)),
	)
	task := newTriageTask(t, newEngine(t, model, authz, nil), []gobellim.ToolDef{read})

	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if executed != 0 || authCalls != 1 {
		t.Fatalf("executed = %d authorizer calls = %d", executed, authCalls)
	}
	if res.Denied != 1 || len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Deny || res.ToolCalls[0].Executed {
		t.Fatalf("denied = %d tool calls = %+v", res.Denied, res.ToolCalls)
	}
}

func TestRunStreamRejectsMalformedStreams(t *testing.T) {
	start := gobellim.StreamUpdate{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolCallID: "call_1", ToolName: "orders.read"}
	args := gobellim.StreamUpdate{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `{}`}
	end := gobellim.StreamUpdate{Kind: gobellim.StreamToolCallEnd, ToolCallIndex: 0}
	done := doneUpdate(gobellim.FinishToolCalls, "m", gobellim.Usage{})
	secondStart := gobellim.StreamUpdate{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 1, ToolCallID: "call_1", ToolName: "orders.read"}
	cases := []struct {
		name    string
		updates []gobellim.StreamUpdate
	}{
		{"text-only stream without done", []gobellim.StreamUpdate{textUpdate("hi")}},
		{"start without end before done", []gobellim.StreamUpdate{start, args, done}},
		{"truncated stream", []gobellim.StreamUpdate{start, args}},
		{"duplicate start", []gobellim.StreamUpdate{start, start}},
		{"duplicate tool call id", []gobellim.StreamUpdate{start, secondStart}},
		{"negative start index", []gobellim.StreamUpdate{{Kind: gobellim.StreamToolCallStart, ToolCallIndex: -1, ToolCallID: "call_1", ToolName: "orders.read"}}},
		{"negative args index", []gobellim.StreamUpdate{{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: -1, ArgsDelta: `{}`}}},
		{"negative end index", []gobellim.StreamUpdate{{Kind: gobellim.StreamToolCallEnd, ToolCallIndex: -1}}},
		{"start missing id", []gobellim.StreamUpdate{{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolName: "orders.read"}}},
		{"start missing name", []gobellim.StreamUpdate{{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolCallID: "call_1"}}},
		{"end id mismatch", []gobellim.StreamUpdate{start, {Kind: gobellim.StreamToolCallEnd, ToolCallIndex: 0, ToolCallID: "call_2"}}},
		{"args before start", []gobellim.StreamUpdate{args}},
		{"args after end", []gobellim.StreamUpdate{start, end, args}},
		{"duplicate end", []gobellim.StreamUpdate{start, end, end}},
		{"end before start", []gobellim.StreamUpdate{end}},
		{"unknown kind", []gobellim.StreamUpdate{{Kind: "mystery"}}},
		{"update after done", []gobellim.StreamUpdate{done, textUpdate("late")}},
		{"finish tool_calls without tool calls", []gobellim.StreamUpdate{textUpdate(validTriage), doneUpdate(gobellim.FinishToolCalls, "m", gobellim.Usage{})}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var executed int
			read := readTool(&executed, nil)
			model := newStreamingFakeModel(scripted(tc.updates...))
			task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, nil), []gobellim.ToolDef{read})
			res, err := task.RunStream(context.Background(), principal(), ticketIn{
				TenantID: "acme", TicketID: "t-1", Body: "hello",
			}, func(gobellim.StreamUpdate) error { return nil })
			if err == nil {
				t.Fatal("expected an error")
			}
			if executed != 0 {
				t.Fatalf("handler executed %d times", executed)
			}
			if res.Status != gobellim.TaskFailed {
				t.Fatalf("status = %v, want TaskFailed", res.Status)
			}
		})
	}
}

func TestRunStreamCallbackErrorAborts(t *testing.T) {
	callbackErr := errors.New("consumer stopped")
	var canceled atomic.Bool
	step := func(ctx context.Context, _ gobellim.Request, yield func(gobellim.StreamUpdate, error) bool) {
		if yield(textUpdate("first"), nil) {
			t.Error("yield unexpectedly continued")
		}
		if ctx.Err() != nil {
			canceled.Store(true)
		}
	}
	var executed int
	read := readTool(&executed, nil)
	model := newStreamingFakeModel(step)
	rec := &testkit.Recorder{}
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, rec), []gobellim.ToolDef{read})

	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error {
		return callbackErr
	})
	if !errors.Is(err, callbackErr) {
		t.Fatalf("err = %v, want callback error", err)
	}
	if executed != 0 {
		t.Fatalf("handler executed %d times", executed)
	}
	if !canceled.Load() {
		t.Fatal("stream context was not canceled")
	}
	if res.Status != gobellim.TaskFailed {
		t.Fatalf("status = %v, want TaskFailed", res.Status)
	}
	if rec.Count(gobellim.EventTaskFailed) != 1 {
		t.Fatalf("task.failed events = %d", rec.Count(gobellim.EventTaskFailed))
	}
}

func TestRunStreamMaxOutputBytesCancels(t *testing.T) {
	cancelingStep := func(updates ...gobellim.StreamUpdate) (streamStep, *atomic.Bool) {
		canceled := &atomic.Bool{}
		return func(ctx context.Context, _ gobellim.Request, yield func(gobellim.StreamUpdate, error) bool) {
			for _, u := range updates {
				if !yield(u, nil) {
					if ctx.Err() != nil {
						canceled.Store(true)
					}
					return
				}
			}
		}, canceled
	}
	cases := []struct {
		name  string
		build func() (streamStep, *atomic.Bool)
	}{
		{
			name: "text",
			build: func() (streamStep, *atomic.Bool) {
				return cancelingStep(textUpdate("0123456789"), textUpdate("0123456789"))
			},
		},
		{
			name: "tool call arguments",
			build: func() (streamStep, *atomic.Bool) {
				return cancelingStep(
					gobellim.StreamUpdate{Kind: gobellim.StreamToolCallStart, ToolCallIndex: 0, ToolCallID: "call_1", ToolName: "orders.read"},
					gobellim.StreamUpdate{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: `{"Query":"`},
					gobellim.StreamUpdate{Kind: gobellim.StreamToolCallArgs, ToolCallIndex: 0, ArgsDelta: "01234567890123456789"},
				)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var executed int
			read := readTool(&executed, nil)
			step, canceled := tc.build()
			model := newStreamingFakeModel(step)
			e := newEngine(t, model, testkit.AllowAll, nil)
			task, err := gobellim.NewTask[ticketIn, triageOut](e, gobellim.TaskConfig{
				Name:        "ticket.triage",
				Instruction: "i",
				Tools:       []gobellim.ToolDef{read},
				Limits:      &gobellim.Limits{MaxOutputBytes: 16},
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := task.RunStream(context.Background(), principal(), ticketIn{
				TenantID: "acme", TicketID: "t-1", Body: "hello",
			}, func(gobellim.StreamUpdate) error { return nil })
			if !errors.Is(err, gobellim.ErrBudget) {
				t.Fatalf("err = %v, want ErrBudget", err)
			}
			if executed != 0 {
				t.Fatalf("handler executed %d times", executed)
			}
			if !canceled.Load() {
				t.Fatal("stream context was not canceled")
			}
			if res.Status != gobellim.TaskFailed {
				t.Fatalf("status = %v, want TaskFailed", res.Status)
			}
			if res.Output.Category != "" {
				t.Fatalf("output = %+v, want zero", res.Output)
			}
		})
	}
}

func TestRunStreamErrorPropagatesAndAuditsFailure(t *testing.T) {
	streamErr := errors.New("provider broke")
	var executed int
	read := readTool(&executed, nil)
	updates := append(toolCallUpdates("call_1", "orders.read", `{"Query":"x"}`), gobellim.StreamUpdate{
		Kind: gobellim.StreamToolCallStart, ToolCallIndex: 1, ToolCallID: "call_2", ToolName: "orders.read",
	})
	model := newStreamingFakeModel(scriptedErr(streamErr, updates...))
	rec := &testkit.Recorder{}
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, rec), []gobellim.ToolDef{read})

	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error { return nil })
	if !errors.Is(err, streamErr) {
		t.Fatalf("err = %v, want stream error", err)
	}
	if executed != 0 {
		t.Fatalf("handler executed %d times", executed)
	}
	if res.Status != gobellim.TaskFailed {
		t.Fatalf("status = %v, want TaskFailed", res.Status)
	}
	if rec.Count(gobellim.EventTaskFailed) != 1 {
		t.Fatalf("task.failed events = %d", rec.Count(gobellim.EventTaskFailed))
	}
}

func TestRunStreamCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var executed int
	read := readTool(&executed, nil)
	model := newStreamingFakeModel(scripted(textUpdate("never")))
	rec := &testkit.Recorder{}
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, rec), []gobellim.ToolDef{read})

	res, err := task.RunStream(ctx, principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if executed != 0 {
		t.Fatalf("handler executed %d times", executed)
	}
	if res.Status != gobellim.TaskFailed {
		t.Fatalf("status = %v, want TaskFailed", res.Status)
	}
	if rec.Count(gobellim.EventTaskFailed) != 1 {
		t.Fatalf("task.failed events = %d", rec.Count(gobellim.EventTaskFailed))
	}
}

func TestRunStreamNonStreamingFallback(t *testing.T) {
	var executed int
	var query string
	read := readTool(&executed, &query)
	model := testkit.NewFakeModel(
		testkit.Call("orders.read", map[string]any{"Query": "hello"}),
		testkit.Reply(validTriage),
	)
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, nil), []gobellim.ToolDef{read})

	var updates []gobellim.StreamUpdate
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(u gobellim.StreamUpdate) error {
		updates = append(updates, u)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Category != "billing" {
		t.Fatalf("status = %v output = %+v", res.Status, res.Output)
	}
	if executed != 1 || query != "hello" {
		t.Fatalf("executed = %d query = %q", executed, query)
	}
	var starts, ends, texts, usages, dones int
	var args string
	for _, u := range updates {
		switch u.Kind {
		case gobellim.StreamToolCallStart:
			starts++
			if u.ToolCallID != "call_1" || u.ToolName != "orders.read" {
				t.Fatalf("start = %+v", u)
			}
		case gobellim.StreamToolCallArgs:
			args += u.ArgsDelta
		case gobellim.StreamToolCallEnd:
			ends++
		case gobellim.StreamTextDelta:
			texts++
		case gobellim.StreamUsage:
			usages++
		case gobellim.StreamDone:
			dones++
		}
	}
	if starts != 1 || ends != 1 || texts != 1 || usages != 2 || dones != 2 {
		t.Fatalf("updates = %+v", updates)
	}
	if args != `{"Query":"hello"}` {
		t.Fatalf("synthesized args = %q", args)
	}
}

func TestRunStreamRepairOnInvalidJSON(t *testing.T) {
	usage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	model := newStreamingFakeModel(
		scripted(
			textUpdate("Sure! Here it is:\n```json\n{\"Category\":\"billing\"}\n```"),
			usageUpdate(usage),
			doneUpdate(gobellim.FinishStop, "fake-1", usage),
		),
		scripted(
			textUpdate(validTriage),
			usageUpdate(usage),
			doneUpdate(gobellim.FinishStop, "fake-1", usage),
		),
	)
	rec := &testkit.Recorder{}
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, rec), nil)

	var updates []gobellim.StreamUpdate
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(u gobellim.StreamUpdate) error {
		updates = append(updates, u)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Category != "billing" {
		t.Fatalf("status = %v output = %+v", res.Status, res.Output)
	}
	if res.ModelCalls != 2 || len(model.calls()) != 2 {
		t.Fatalf("model calls = %d stream calls = %d", res.ModelCalls, len(model.calls()))
	}
	if got := rec.Count(gobellim.EventModelRetried); got != 1 {
		t.Fatalf("model.retried events = %d, want 1", got)
	}
	calls := model.calls()
	last := calls[1].Messages[len(calls[1].Messages)-1]
	if last.Role != gobellim.RoleUser || last.Content == "" {
		t.Fatalf("repair message = %+v", last)
	}
	textCount := 0
	for _, u := range updates {
		if u.Kind == gobellim.StreamTextDelta {
			textCount++
		}
	}
	if textCount < 2 {
		t.Fatalf("expected updates from both streamed calls, got %+v", updates)
	}
}

func TestRunStreamNilSequence(t *testing.T) {
	task := newTriageTask(t, newEngine(t, nilStreamModel{}, testkit.AllowAll, nil), nil)
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error { return nil })
	if err == nil {
		t.Fatal("expected an error for a nil sequence")
	}
	if res.Status != gobellim.TaskFailed {
		t.Fatalf("status = %v, want TaskFailed", res.Status)
	}
}

type nilStreamModel struct{}

func (nilStreamModel) Chat(context.Context, gobellim.Request) (gobellim.Response, error) {
	return gobellim.Response{}, errors.New("test: Chat must not be called")
}

func (nilStreamModel) Stream(context.Context, gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error] {
	return nil
}

func TestRunStreamMaxToolCallsEnforced(t *testing.T) {
	var executed atomic.Int64
	read := gobellim.Tool[readArgs, readResult]{
		Name:      "orders.read",
		Operation: gobellim.Read,
		Target:    testResource[readArgs],
		Run: func(context.Context, gobellim.Principal, readArgs) (readResult, error) {
			executed.Add(1)
			return readResult{}, nil
		},
	}
	usage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	first := append(toolCallUpdates("call_1", "orders.read", `{"Query":"x"}`),
		usageUpdate(usage), doneUpdate(gobellim.FinishToolCalls, "m", usage))
	second := append(toolCallUpdates("call_2", "orders.read", `{"Query":"y"}`),
		usageUpdate(usage), doneUpdate(gobellim.FinishToolCalls, "m", usage))
	model := newStreamingFakeModel(scripted(first...), scripted(second...))
	e := newEngine(t, model, testkit.AllowAll, nil)
	task, err := gobellim.NewTask[ticketIn, triageOut](e, gobellim.TaskConfig{
		Name:        "ticket.triage",
		Instruction: "i",
		Tools:       []gobellim.ToolDef{read},
		Limits:      &gobellim.Limits{MaxToolCalls: 1, MaxModelCalls: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error { return nil })
	if !errors.Is(err, gobellim.ErrMaxSteps) {
		t.Fatalf("err = %v, want ErrMaxSteps", err)
	}
	if executed.Load() != 1 {
		t.Fatalf("executed = %d, want 1", executed.Load())
	}
	if res.ModelCalls != 2 || len(model.calls()) != 2 {
		t.Fatalf("model calls = %d stream calls = %d", res.ModelCalls, len(model.calls()))
	}
}

func TestRunStreamTruncatedToolCallIsRejected(t *testing.T) {
	var executed atomic.Int64
	read := gobellim.Tool[readArgs, readResult]{
		Name:      "orders.read",
		Operation: gobellim.Read,
		Target:    testResource[readArgs],
		Run: func(context.Context, gobellim.Principal, readArgs) (readResult, error) {
			executed.Add(1)
			return readResult{}, nil
		},
	}
	usage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	updates := append(toolCallUpdates("call_1", "orders.read", `{"Query":"x"}`),
		usageUpdate(usage), doneUpdate(gobellim.FinishLength, "m", usage))
	model := newStreamingFakeModel(scripted(updates...))
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, nil), []gobellim.ToolDef{read})
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error { return nil })
	if !errors.Is(err, gobellim.ErrBudget) {
		t.Fatalf("err = %v, want ErrBudget", err)
	}
	if executed.Load() != 0 {
		t.Fatalf("handler executed %d times", executed.Load())
	}
	if res.Status != gobellim.TaskFailed {
		t.Fatalf("status = %v, want TaskFailed", res.Status)
	}
}

func TestRunStreamMaxModelCallsEnforced(t *testing.T) {
	var executed atomic.Int64
	read := gobellim.Tool[readArgs, readResult]{
		Name:      "orders.read",
		Operation: gobellim.Read,
		Target:    testResource[readArgs],
		Run: func(context.Context, gobellim.Principal, readArgs) (readResult, error) {
			executed.Add(1)
			return readResult{}, nil
		},
	}
	usage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	updates := append(toolCallUpdates("call_1", "orders.read", `{"Query":"x"}`),
		usageUpdate(usage), doneUpdate(gobellim.FinishToolCalls, "m", usage))
	model := newStreamingFakeModel(scripted(updates...), scripted(textUpdate(validTriage)))
	e := newEngine(t, model, testkit.AllowAll, nil)
	task, err := gobellim.NewTask[ticketIn, triageOut](e, gobellim.TaskConfig{
		Name:        "ticket.triage",
		Instruction: "i",
		Tools:       []gobellim.ToolDef{read},
		Limits:      &gobellim.Limits{MaxModelCalls: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error { return nil })
	if !errors.Is(err, gobellim.ErrMaxSteps) {
		t.Fatalf("err = %v, want ErrMaxSteps", err)
	}
	if res.ModelCalls != 1 || len(model.calls()) != 1 {
		t.Fatalf("model calls = %d stream calls = %d", res.ModelCalls, len(model.calls()))
	}
	if executed.Load() != 1 {
		t.Fatalf("executed = %d, want 1", executed.Load())
	}
}

func TestRunStreamToolExecutesOnlyAfterStreamCompletes(t *testing.T) {
	var handlerCalled atomic.Bool
	var streamReturned atomic.Bool
	var sawHandlerEarly atomic.Bool
	var sawHandlerBeforeStreamEnd atomic.Bool
	read := gobellim.Tool[readArgs, readResult]{
		Name:      "orders.read",
		Operation: gobellim.Read,
		Target:    testResource[readArgs],
		Run: func(context.Context, gobellim.Principal, readArgs) (readResult, error) {
			handlerCalled.Store(true)
			if !streamReturned.Load() {
				sawHandlerBeforeStreamEnd.Store(true)
			}
			return readResult{}, nil
		},
	}
	usage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	callUpdates := append(toolCallUpdates("call_1", "orders.read", `{"Query":"x"}`),
		usageUpdate(usage), doneUpdate(gobellim.FinishToolCalls, "m", usage))
	step := func(_ context.Context, _ gobellim.Request, yield func(gobellim.StreamUpdate, error) bool) {
		for _, u := range callUpdates {
			if u.Kind != gobellim.StreamDone && handlerCalled.Load() {
				sawHandlerEarly.Store(true)
			}
			if !yield(u, nil) {
				return
			}
		}
		streamReturned.Store(true)
	}
	model := newStreamingFakeModel(step, scripted(textUpdate(validTriage),
		usageUpdate(usage), doneUpdate(gobellim.FinishStop, "m", usage)))
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, nil), []gobellim.ToolDef{read})

	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "hello",
	}, func(gobellim.StreamUpdate) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted {
		t.Fatalf("status = %v", res.Status)
	}
	if !handlerCalled.Load() {
		t.Fatal("handler was not called")
	}
	if sawHandlerEarly.Load() {
		t.Fatal("handler ran while the stream was still producing updates")
	}
	if sawHandlerBeforeStreamEnd.Load() {
		t.Fatal("handler ran before the stream completed")
	}
}
