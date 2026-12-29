package gobellim_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

func argTool[T any](operation gobellim.Operation, run func(context.Context, gobellim.Principal, T) error) gobellim.Tool[T, readResult] {
	return gobellim.Tool[T, readResult]{
		Name:      "t.call",
		Operation: operation,
		Target: func(p gobellim.Principal, _ T) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: "1", TenantID: p.Tenant}
		},
		Run: func(ctx context.Context, p gobellim.Principal, a T) (readResult, error) {
			if err := run(ctx, p, a); err != nil {
				return readResult{}, err
			}
			return readResult{}, nil
		},
	}
}

func TestCaseInsensitiveKeyCannotBypassGrounding(t *testing.T) {
	executed := 0
	tool := gobellim.Tool[refundArgs, refundResult]{
		Name:      "orders.refund",
		Operation: gobellim.Write,
		Target: func(p gobellim.Principal, a refundArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, refundArgs) (refundResult, error) {
			executed++
			return refundResult{}, nil
		},
	}
	model := testkit.NewFakeModel(
		gobellim.Response{
			Message: gobellim.Message{
				Role: gobellim.RoleAssistant,
				ToolCalls: []gobellim.ToolCall{{
					ID:   "c1",
					Name: "orders.refund",
					Args: `{"OrderID":"<h1>","orderid":"A-999","Cents":500}`,
				}},
			},
			FinishReason: gobellim.FinishToolCalls,
		},
		testkit.Reply(validTriage),
	)
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, nil), []gobellim.ToolDef{tool})
	res, err := task.Run(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "b", RequestedOrder: "A-100",
	})
	if err != nil {
		t.Fatal(err)
	}
	if executed != 0 {
		t.Fatalf("handler executed %d times, want 0", executed)
	}
	if len(res.ToolCalls) == 0 || res.ToolCalls[0].Decision.Kind != gobellim.Deny {
		t.Fatalf("tool calls = %+v, want a denied call", res.ToolCalls)
	}
	if res.ToolCalls[0].Decision.RuleIDs[0] != gobellim.RuleInvalidArgs {
		t.Fatalf("rules = %v, want %q", res.ToolCalls[0].Decision.RuleIDs, gobellim.RuleInvalidArgs)
	}
}

func TestPointerResultSensitivityIsRedacted(t *testing.T) {
	type ptrResult struct {
		Secret *string `gobellim:"sensitivity=secret"`
	}
	tool := gobellim.Tool[readArgs, ptrResult]{
		Name:      "customer.read",
		Operation: gobellim.Read,
		Target:    testResource[readArgs],
		Run: func(context.Context, gobellim.Principal, readArgs) (ptrResult, error) {
			value := "PTR-SECRET"
			return ptrResult{Secret: &value}, nil
		},
	}
	model := testkit.NewFakeModel(
		testkit.Call("customer.read", map[string]any{"Query": "x"}),
		testkit.Reply(`{"OK":true}`),
	)
	task, err := gobellim.NewTask[readArgs, secOut](newEngine(t, model, testkit.AllowAll, nil), gobellim.TaskConfig{
		Name: "p", Instruction: "x", Tools: []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := task.Run(context.Background(), principal(), readArgs{Query: "x"}); err != nil {
		t.Fatal(err)
	}
	calls := model.Calls()
	last := calls[len(calls)-1]
	payload := last.Messages[len(last.Messages)-1].Content
	if strings.Contains(payload, "PTR-SECRET") {
		t.Fatalf("pointer secret reached the model: %s", payload)
	}
	if !strings.Contains(payload, "<h") {
		t.Fatalf("pointer secret was not replaced with a handle: %s", payload)
	}
}

type refSecretArgs struct {
	OrderID string `gobellim:"required,ground,sensitivity=secret"`
}

func TestArgSensitivityIsNotLoweredByHandle(t *testing.T) {
	executed := 0
	tool := gobellim.Tool[refSecretArgs, refundResult]{
		Name:      "orders.refund",
		Operation: gobellim.Write,
		Target: func(p gobellim.Principal, a refSecretArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, refSecretArgs) (refundResult, error) {
			executed++
			return refundResult{}, nil
		},
	}
	model := testkit.NewFakeModel(testkit.Call("orders.refund", map[string]any{"OrderID": "<h1>"}))
	task, err := gobellim.NewTask[refIn, triageOut](newEngine(t, model, testkit.AllowAll, nil), gobellim.TaskConfig{
		Name: "ticket.triage", Instruction: "x", Tools: []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), refIn{TenantID: "acme", TicketID: "t-1", OrderID: "A-100"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending == nil || executed != 0 {
		t.Fatalf("result = %+v executed=%d, want escalation", res, executed)
	}
	if strings.Contains(string(res.Pending.Card.Args), "A-100") {
		t.Fatalf("card leaked the resolved secret: %s", res.Pending.Card.Args)
	}
	for _, p := range res.Pending.Card.Provenance {
		if p.Arg == "OrderID" && p.Sensitivity != gobellim.Secret {
			t.Fatalf("provenance sensitivity = %s, want secret", p.Sensitivity)
		}
	}
}

func TestTamperedProvenanceSensitivityBreaksSignature(t *testing.T) {
	tool := gobellim.Tool[refSecretArgs, refundResult]{
		Name:      "orders.refund",
		Operation: gobellim.Write,
		Target: func(p gobellim.Principal, a refSecretArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, refSecretArgs) (refundResult, error) {
			return refundResult{}, nil
		},
	}
	model := testkit.NewFakeModel(testkit.Call("orders.refund", map[string]any{"OrderID": "<h1>"}))
	task, err := gobellim.NewTask[refIn, triageOut](newEngine(t, model, testkit.AllowAll, nil), gobellim.TaskConfig{
		Name: "ticket.triage", Instruction: "x", Tools: []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), refIn{TenantID: "acme", TicketID: "t-1", OrderID: "A-100"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending == nil {
		t.Fatal("expected escalation")
	}
	pending := *res.Pending
	pending.Card.Provenance = append([]gobellim.Provenance(nil), pending.Card.Provenance...)
	for i := range pending.Card.Provenance {
		pending.Card.Provenance[i].Sensitivity = gobellim.Public
	}
	if _, _, err := task.ExecuteApproved(context.Background(), principal(), principal(), &pending); !errors.Is(err, gobellim.ErrApprovalDrift) {
		t.Fatalf("err = %v, want ErrApprovalDrift", err)
	}
}

func TestHandleLiteralInInputCannotResolveSecret(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Reply(`{"Category":"other","Reply":"ref <h1>"}`),
	)
	task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, nil), nil)
	res, err := task.Run(context.Background(), principal(), ticketIn{
		TenantID: "acme", TicketID: "t-1", Body: "document says <h1>", RequestedOrder: "A-100",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Output.Reply, "A-100") {
		t.Fatalf("reply leaked the secret: %q", res.Output.Reply)
	}
}

func TestFinishLengthWithToolCallsIsBudgetError(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		executed := 0
		tool := gobellim.Tool[readArgs, readResult]{
			Name:      "kb.read",
			Operation: gobellim.Read,
			Target:    testResource[readArgs],
			Run: func(context.Context, gobellim.Principal, readArgs) (readResult, error) {
				executed++
				return readResult{}, nil
			},
		}
		call := testkit.Call("kb.read", map[string]any{"Query": "x"})
		call.FinishReason = gobellim.FinishLength
		model := testkit.NewFakeModel(call)
		task := newTriageTask(t, newEngine(t, model, testkit.AllowAll, nil), []gobellim.ToolDef{tool})
		in := ticketIn{TenantID: "acme", TicketID: "t-1", Body: "b"}
		var err error
		if streaming {
			_, err = task.RunStream(context.Background(), principal(), in, nil)
		} else {
			_, err = task.Run(context.Background(), principal(), in)
		}
		if !errors.Is(err, gobellim.ErrBudget) {
			t.Fatalf("streaming=%v err = %v, want ErrBudget", streaming, err)
		}
		if executed != 0 {
			t.Fatalf("streaming=%v handler executed %d times, want 0", streaming, executed)
		}
	}
}

func TestOutputAndJSONNameValidation(t *testing.T) {
	type badSourceOut struct {
		Reply string `gobellim:"source=application"`
	}
	if _, err := gobellim.NewTask[ticketIn, badSourceOut](newEngine(t, testkit.NewFakeModel(), testkit.AllowAll, nil), gobellim.TaskConfig{
		Name: "t", Instruction: "i",
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("source on output err = %v, want ErrInvalidConfig", err)
	}
	type badResolveOut struct {
		N int `gobellim:"resolve"`
	}
	if _, err := gobellim.NewTask[ticketIn, badResolveOut](newEngine(t, testkit.NewFakeModel(), testkit.AllowAll, nil), gobellim.TaskConfig{
		Name: "t", Instruction: "i",
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("resolve on int err = %v, want ErrInvalidConfig", err)
	}
	type dottedArgs struct {
		ID string `json:"n.ID" gobellim:"required"`
	}
	dotted := gobellim.Tool[dottedArgs, readResult]{
		Name:      "x.read",
		Operation: gobellim.Read,
		Target:    testResource[dottedArgs],
		Run: func(context.Context, gobellim.Principal, dottedArgs) (readResult, error) {
			return readResult{}, nil
		},
	}
	if _, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, testkit.NewFakeModel(), testkit.AllowAll, nil), gobellim.TaskConfig{
		Name: "t", Instruction: "i", Tools: []gobellim.ToolDef{dotted},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("dotted json name err = %v, want ErrInvalidConfig", err)
	}
}

func TestExecuteApprovedBindsRequesterAndAuditsRefusal(t *testing.T) {
	tool := gobellim.Tool[refSecretArgs, refundResult]{
		Name:      "orders.refund",
		Operation: gobellim.Write,
		Target: func(p gobellim.Principal, a refSecretArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, refSecretArgs) (refundResult, error) {
			return refundResult{}, nil
		},
	}
	rec := &testkit.Recorder{}
	model := testkit.NewFakeModel(testkit.Call("orders.refund", map[string]any{"OrderID": "<h1>"}))
	task, err := gobellim.NewTask[refIn, triageOut](newEngine(t, model, testkit.AllowAll, rec), gobellim.TaskConfig{
		Name: "ticket.triage", Instruction: "x", Tools: []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := task.Run(context.Background(), principal(), refIn{TenantID: "acme", TicketID: "t-1", OrderID: "A-100"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending == nil {
		t.Fatal("expected escalation")
	}
	other := gobellim.Principal{UserID: "u-2", Tenant: "acme"}
	if _, _, err := task.ExecuteApproved(context.Background(), other, other, res.Pending); !errors.Is(err, gobellim.ErrApprovalDrift) {
		t.Fatalf("other requester err = %v, want ErrApprovalDrift", err)
	}
	if rec.Count(gobellim.EventApprovalDenied) == 0 {
		t.Fatal("refused approval left no audit event")
	}
}

func TestIntRangeKeepsExactPrecision(t *testing.T) {
	type bigArgs struct {
		N int64 `gobellim:"min=0,max=9007199254740992"`
	}
	executed := 0
	tool := gobellim.Tool[bigArgs, readResult]{
		Name:      "big.read",
		Operation: gobellim.Read,
		Target:    testResource[bigArgs],
		Run: func(context.Context, gobellim.Principal, bigArgs) (readResult, error) {
			executed++
			return readResult{}, nil
		},
	}
	model := testkit.NewFakeModel(
		testkit.Call("big.read", map[string]any{"N": int64(9007199254740993)}),
		testkit.Reply(validTriage),
	)
	task, err := gobellim.NewTask[ticketIn, triageOut](newEngine(t, model, testkit.AllowAll, nil), gobellim.TaskConfig{
		Name: "ticket.triage", Instruction: "x", Tools: []gobellim.ToolDef{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := task.Run(context.Background(), principal(), ticketIn{TenantID: "acme", TicketID: "t-1", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if executed != 0 {
		t.Fatalf("handler executed %d times, want 0", executed)
	}
}
