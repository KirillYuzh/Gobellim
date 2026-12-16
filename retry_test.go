package gobellim_test

import (
	"context"
	"errors"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

func retryCount(n int) *int { return &n }

func TestInvalidJSONRetriesNilUsesDefault(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Reply("not json"),
		testkit.Reply(validTriage),
	)
	rec := &testkit.Recorder{}
	task, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, model, testkit.AllowAll, rec), gobellim.TaskConfig{
		Name:        "ticket.triage",
		Instruction: "i",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), ticketIn{TenantID: "acme", TicketID: "t-1", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.ModelCalls != 2 || len(model.Calls()) != 2 {
		t.Fatalf("status = %v model calls = %d requests = %d", res.Status, res.ModelCalls, len(model.Calls()))
	}
	if got := rec.Count(gobellim.EventModelRetried); got != 1 {
		t.Fatalf("model.retried events = %d, want 1", got)
	}
}

func TestRunStreamInvalidJSONRetriesZeroDisablesRepair(t *testing.T) {
	usage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	model := newStreamingFakeModel(scripted(
		textUpdate("not json"),
		usageUpdate(usage),
		doneUpdate(gobellim.FinishStop, "fake-1", usage),
	))
	rec := &testkit.Recorder{}
	task, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, model, testkit.AllowAll, rec), gobellim.TaskConfig{
		Name:               "ticket.triage",
		Instruction:        "i",
		InvalidJSONRetries: retryCount(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "b",
	}, func(gobellim.StreamUpdate) error { return nil })
	if !errors.Is(err, gobellim.ErrInvalidArgs) {
		t.Fatalf("err = %v, want ErrInvalidArgs", err)
	}
	if res.ModelCalls != 1 || len(model.calls()) != 1 {
		t.Fatalf("model calls = %d stream calls = %d", res.ModelCalls, len(model.calls()))
	}
	if got := rec.Count(gobellim.EventModelRetried); got != 0 {
		t.Fatalf("model.retried events = %d, want 0", got)
	}
}

func TestRunStreamInvalidJSONRetriesTwoAllowsSecondRepair(t *testing.T) {
	usage := gobellim.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	step := func(text string) streamStep {
		return scripted(
			textUpdate(text),
			usageUpdate(usage),
			doneUpdate(gobellim.FinishStop, "fake-1", usage),
		)
	}
	model := newStreamingFakeModel(step("not json"), step("still not json"), step(validTriage))
	rec := &testkit.Recorder{}
	task, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, model, testkit.AllowAll, rec), gobellim.TaskConfig{
		Name:               "ticket.triage",
		Instruction:        "i",
		InvalidJSONRetries: retryCount(2),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.RunStream(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "b",
	}, func(gobellim.StreamUpdate) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Category != "billing" {
		t.Fatalf("status = %v output = %+v", res.Status, res.Output)
	}
	if res.ModelCalls != 3 || len(model.calls()) != 3 {
		t.Fatalf("model calls = %d stream calls = %d", res.ModelCalls, len(model.calls()))
	}
	if got := rec.Count(gobellim.EventModelRetried); got != 2 {
		t.Fatalf("model.retried events = %d, want 2", got)
	}
}

func TestInvalidJSONRetriesZeroDisablesRepair(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Reply("not json"),
		testkit.Reply(validTriage),
	)
	rec := &testkit.Recorder{}
	task, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, model, testkit.AllowAll, rec), gobellim.TaskConfig{
		Name:               "ticket.triage",
		Instruction:        "i",
		InvalidJSONRetries: retryCount(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), ticketIn{TenantID: "acme", TicketID: "t-1", Body: "b"})
	if !errors.Is(err, gobellim.ErrInvalidArgs) {
		t.Fatalf("err = %v, want ErrInvalidArgs", err)
	}
	if res.ModelCalls != 1 || len(model.Calls()) != 1 {
		t.Fatalf("model calls = %d, requests = %d", res.ModelCalls, len(model.Calls()))
	}
	if got := rec.Count(gobellim.EventModelRetried); got != 0 {
		t.Fatalf("model.retried events = %d, want 0", got)
	}
}

func TestInvalidJSONRetriesTwoAllowsSecondRepair(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Reply("not json"),
		testkit.Reply("still not json"),
		testkit.Reply(validTriage),
	)
	rec := &testkit.Recorder{}
	task, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, model, testkit.AllowAll, rec), gobellim.TaskConfig{
		Name:               "ticket.triage",
		Instruction:        "i",
		InvalidJSONRetries: retryCount(2),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), ticketIn{TenantID: "acme", TicketID: "t-1", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Category != "billing" {
		t.Fatalf("status = %v output = %+v", res.Status, res.Output)
	}
	if res.ModelCalls != 3 || len(model.Calls()) != 3 {
		t.Fatalf("model calls = %d, requests = %d", res.ModelCalls, len(model.Calls()))
	}
	if got := rec.Count(gobellim.EventModelRetried); got != 2 {
		t.Fatalf("model.retried events = %d, want 2", got)
	}
}

func TestInvalidJSONRetriesNegativeIsRejected(t *testing.T) {
	e := newEngine(t, testkit.NewFakeModel(testkit.Reply(validTriage)), testkit.AllowAll, nil)
	if _, err := gobellim.NewTask[ticketIn, triageOut](e, gobellim.TaskConfig{
		Name:               "ticket.triage",
		Instruction:        "i",
		InvalidJSONRetries: retryCount(-1),
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("err = %v, want ErrInvalidConfig", err)
	}
}

func TestInvalidJSONRetriesDoNotRepairBudget(t *testing.T) {
	cases := []struct {
		name   string
		reply  gobellim.Response
		limits *gobellim.Limits
	}{
		{
			name: "truncated by finish length",
			reply: gobellim.Response{
				Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: validTriage},
				FinishReason: gobellim.FinishLength,
			},
		},
		{
			name:   "output exceeds cap",
			reply:  testkit.Reply(validTriage),
			limits: &gobellim.Limits{MaxOutputBytes: 8},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := testkit.NewFakeModel(tc.reply, testkit.Reply(validTriage))
			rec := &testkit.Recorder{}
			task, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, model, testkit.AllowAll, rec), gobellim.TaskConfig{
				Name:               "ticket.triage",
				Instruction:        "i",
				InvalidJSONRetries: retryCount(2),
				Limits:             tc.limits,
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := task.Run(context.Background(), principal(), ticketIn{TenantID: "acme", TicketID: "t-1", Body: "b"})
			if !errors.Is(err, gobellim.ErrBudget) {
				t.Fatalf("err = %v, want ErrBudget", err)
			}
			if res.ModelCalls != 1 || len(model.Calls()) != 1 {
				t.Fatalf("model calls = %d, requests = %d", res.ModelCalls, len(model.Calls()))
			}
			if got := rec.Count(gobellim.EventModelRetried); got != 0 {
				t.Fatalf("model.retried events = %d, want 0", got)
			}
		})
	}
}

func TestInvalidJSONRetriesBoundedByMaxModelCalls(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Reply("not json"),
		testkit.Reply("still not json"),
		testkit.Reply(validTriage),
	)
	rec := &testkit.Recorder{}
	task, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, model, testkit.AllowAll, rec), gobellim.TaskConfig{
		Name:               "ticket.triage",
		Instruction:        "i",
		InvalidJSONRetries: retryCount(5),
		Limits:             &gobellim.Limits{MaxModelCalls: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), ticketIn{TenantID: "acme", TicketID: "t-1", Body: "b"})
	if !errors.Is(err, gobellim.ErrInvalidArgs) {
		t.Fatalf("err = %v, want ErrInvalidArgs", err)
	}
	if res.ModelCalls != 2 || len(model.Calls()) != 2 {
		t.Fatalf("model calls = %d, requests = %d", res.ModelCalls, len(model.Calls()))
	}
	if got := rec.Count(gobellim.EventModelRetried); got != 1 {
		t.Fatalf("model.retried events = %d, want 1", got)
	}
}
