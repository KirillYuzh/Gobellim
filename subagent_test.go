package gobellim_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type saArgs struct {
	Query string `gobellim:"required"`
}

type saIn struct {
	TenantID string `gobellim:"source=principal,required"`
	Query    string `gobellim:"required"`
}

type saTrustedIn struct {
	TenantID string `gobellim:"source=principal,required"`
	Fixture  string `gobellim:"source=application,required"`
}

type saTrustedChildIn struct {
	TenantID string `gobellim:"source=principal,required"`
	Query    string `gobellim:"source=application,required"`
}

type saSecretIn struct {
	TenantID string `gobellim:"source=principal,required"`
	Token    string `gobellim:"required,sensitivity=secret"`
}

type saOut struct {
	Answer string `gobellim:"required"`
}

type saSecretOut struct {
	Secret string `gobellim:"sensitivity=secret"`
	Label  string
}

type saInnerArgs struct {
	Query string `gobellim:"required"`
}

type saReadResult struct {
	Hits []string
}

func saConfig(name string, op gobellim.Operation) gobellim.SubagentConfig[saArgs, saIn] {
	cfg := gobellim.SubagentConfig[saArgs, saIn]{
		Name:        name,
		Description: "nested task tool",
		Operation:   op,
		Input: func(_ context.Context, p gobellim.Principal, a saArgs) (saIn, error) {
			return saIn{TenantID: p.Tenant, Query: a.Query}, nil
		},
	}
	if op == gobellim.Read {
		cfg.Target = func(p gobellim.Principal, a saArgs) gobellim.Resource {
			return gobellim.Resource{Type: "sub", ID: a.Query, TenantID: p.Tenant}
		}
	}
	return cfg
}

func saEngine(t *testing.T, model gobellim.Model, authz gobellim.Authorizer, sink gobellim.Sink, limits *gobellim.Limits) *gobellim.Engine {
	t.Helper()
	if authz == nil {
		authz = testkit.AllowAll
	}
	if sink == nil {
		sink = testkit.DiscardAudit()
	}
	opts := []gobellim.Option{
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(authz),
		gobellim.WithAudit(sink),
	}
	if limits != nil {
		opts = append(opts, gobellim.WithLimits(*limits))
	}
	e, err := gobellim.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func saTask[In, Out any](t *testing.T, e *gobellim.Engine, name, instr string, tools []gobellim.ToolDef, limits *gobellim.Limits) *gobellim.Task[In, Out] {
	t.Helper()
	task, err := gobellim.NewTask[In, Out](e, gobellim.TaskConfig{
		Name:        name,
		Instruction: instr,
		Tools:       tools,
		Limits:      limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func saReadTool(name string, executed *int) gobellim.Tool[saInnerArgs, saReadResult] {
	return gobellim.Tool[saInnerArgs, saReadResult]{
		Name:      name,
		Operation: gobellim.Read,
		Target:    testResource[saInnerArgs],
		Run: func(context.Context, gobellim.Principal, saInnerArgs) (saReadResult, error) {
			*executed++
			return saReadResult{Hits: []string{"hit"}}, nil
		},
	}
}

func saSystemPrompt(req gobellim.Request) string {
	for _, m := range req.Messages {
		if m.Role == gobellim.RoleSystem {
			return m.Content
		}
	}
	return ""
}

func saModelCallsFor(model *testkit.FakeModel, marker string) int {
	n := 0
	for _, req := range model.Calls() {
		if strings.Contains(saSystemPrompt(req), marker) {
			n++
		}
	}
	return n
}

func TestSubagentHappyPathRunsThroughGate(t *testing.T) {
	var innerExecuted int
	inner := saReadTool("inner.read", &innerExecuted)
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", saArgs{Query: "hello"}),
		testkit.Call("inner.read", saInnerArgs{Query: "hello"}),
		testkit.Reply(`{"Answer":"child answer"}`),
		testkit.Reply(`{"Answer":"parent answer"}`),
	)
	rec := &testkit.Recorder{}
	e := saEngine(t, model, testkit.AllowAll, rec, nil)

	child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{inner}, nil)
	subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
	if err != nil {
		t.Fatal(err)
	}
	parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

	res, err := parent.Run(context.Background(), principal(), saIn{TenantID: "acme", Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent answer" {
		t.Fatalf("result = %+v", res)
	}
	if innerExecuted != 1 {
		t.Fatalf("inner tool executed %d times, want 1", innerExecuted)
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Executed || res.ToolCalls[0].Name != "child.sub" {
		t.Fatalf("parent tool calls = %+v", res.ToolCalls)
	}
	calls := model.Calls()
	if len(calls) != 4 {
		t.Fatalf("model calls = %d, want 4", len(calls))
	}
	foundGate := false
	for _, ev := range rec.Events() {
		if ev.Kind == gobellim.EventGateAllowed && ev.Tool == "inner.read" && ev.ArgsDigest != "" {
			foundGate = true
		}
	}
	if !foundGate {
		t.Fatalf("no gate.allowed event with digest for inner.read: %+v", rec.Events())
	}
	last := calls[len(calls)-1]
	if len(last.Messages) == 0 {
		t.Fatal("last parent model request has no messages")
	}
	toolMsg := last.Messages[len(last.Messages)-1]
	if toolMsg.Role != gobellim.RoleTool || !strings.Contains(toolMsg.Content, "child answer") {
		t.Fatalf("parent model did not receive the subagent output: %+v", toolMsg)
	}
}

func TestNewSubagentToolRejectsInvalidConfig(t *testing.T) {
	model := testkit.NewFakeModel()
	e := saEngine(t, model, testkit.AllowAll, nil, nil)
	child := saTask[saIn, saOut](t, e, "child", "i", nil, nil)

	if _, err := gobellim.NewSubagentTool[saArgs, saIn, saOut](nil, saConfig("child.sub", gobellim.Compute)); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil task error = %v, want ErrInvalidConfig", err)
	}
	for _, op := range []gobellim.Operation{
		gobellim.OperationUnknown, gobellim.OperationWrite, gobellim.OperationSend, gobellim.OperationDelete,
	} {
		if _, err := gobellim.NewSubagentTool(child, saConfig("child.sub", op)); !errors.Is(err, gobellim.ErrInvalidConfig) {
			t.Fatalf("operation %s error = %v, want ErrInvalidConfig", op, err)
		}
	}
	readNoTarget := saConfig("child.read", gobellim.Read)
	readNoTarget.Target = nil
	if _, err := gobellim.NewSubagentTool(child, readNoTarget); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("read without Target error = %v, want ErrInvalidConfig", err)
	}
	noName := saConfig("", gobellim.Compute)
	if _, err := gobellim.NewSubagentTool(child, noName); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("empty name error = %v, want ErrInvalidConfig", err)
	}
	noInput := saConfig("child.sub", gobellim.Compute)
	noInput.Input = nil
	if _, err := gobellim.NewSubagentTool(child, noInput); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil Input error = %v, want ErrInvalidConfig", err)
	}

	// A read subagent with Target is accepted, and its schema/tags are checked
	// by parent NewTask like any other tool.
	subTool, err := gobellim.NewSubagentTool(child, saConfig("child.read", gobellim.Read))
	if err != nil {
		t.Fatalf("valid read subagent: %v", err)
	}
	if _, err := gobellim.NewTask[saIn, saOut](e, gobellim.TaskConfig{
		Name: "parent", Instruction: "i", Tools: []gobellim.ToolDef{subTool},
	}); err != nil {
		t.Fatalf("parent with read subagent: %v", err)
	}
}

func TestSubagentRejectsDifferentEngineAtParentNewTask(t *testing.T) {
	e1 := saEngine(t, testkit.NewFakeModel(), testkit.AllowAll, nil, nil)
	e2 := saEngine(t, testkit.NewFakeModel(), testkit.AllowAll, nil, nil)
	child := saTask[saIn, saOut](t, e2, "child", "i", nil, nil)
	subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
	if err != nil {
		t.Fatal(err)
	}
	_, err = gobellim.NewTask[saIn, saOut](e1, gobellim.TaskConfig{
		Name: "parent", Instruction: "i", Tools: []gobellim.ToolDef{subTool},
	})
	if !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("parent NewTask error = %v, want ErrInvalidConfig", err)
	}
}

func TestSubagentSharesPrincipal(t *testing.T) {
	p := gobellim.Principal{UserID: "u-1", Tenant: "acme", Roles: []string{"operator"}}
	var got gobellim.Principal
	inner := gobellim.Tool[saInnerArgs, saReadResult]{
		Name:      "inner.read",
		Operation: gobellim.Read,
		Target:    testResource[saInnerArgs],
		Run: func(_ context.Context, gp gobellim.Principal, _ saInnerArgs) (saReadResult, error) {
			got = gp
			return saReadResult{Hits: []string{"hit"}}, nil
		},
	}
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", saArgs{Query: "hello"}),
		testkit.Call("inner.read", saInnerArgs{Query: "hello"}),
		testkit.Reply(`{"Answer":"child answer"}`),
		testkit.Reply(`{"Answer":"parent answer"}`),
	)
	e := saEngine(t, model, testkit.AllowAll, nil, nil)
	child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{inner}, nil)
	subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
	if err != nil {
		t.Fatal(err)
	}
	parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
	if _, err := parent.Run(context.Background(), p, saIn{TenantID: "acme", Query: "q"}); err != nil {
		t.Fatal(err)
	}
	if got.UserID != p.UserID || got.Tenant != p.Tenant || len(got.Roles) != 1 || got.Roles[0] != p.Roles[0] {
		t.Fatalf("inner principal = %+v, want %+v", got, p)
	}
}

func TestSubagentDepthBudget(t *testing.T) {
	var grandInputCalls int
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", saArgs{Query: "q1"}),
		testkit.Call("grand.sub", saArgs{Query: "q2"}),
		testkit.Reply(`{"Answer":"child-ok"}`),
		testkit.Reply(`{"Answer":"parent-ok"}`),
	)
	rec := &testkit.Recorder{}
	e := saEngine(t, model, testkit.AllowAll, rec, nil)

	grand := saTask[saIn, saOut](t, e, "grand", "grand-instruction", nil, nil)
	grandCfg := saConfig("grand.sub", gobellim.Compute)
	grandCfg.Input = func(_ context.Context, p gobellim.Principal, a saArgs) (saIn, error) {
		grandInputCalls++
		return saIn{TenantID: p.Tenant, Query: a.Query}, nil
	}
	grandTool, err := gobellim.NewSubagentTool(grand, grandCfg)
	if err != nil {
		t.Fatal(err)
	}
	child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{grandTool}, nil)
	childTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
	if err != nil {
		t.Fatal(err)
	}
	parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{childTool},
		&gobellim.Limits{MaxSubagentDepth: 1})

	res, err := parent.Run(context.Background(), principal(), saIn{TenantID: "acme", Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
		t.Fatalf("result = %+v", res)
	}
	if grandInputCalls != 0 {
		t.Fatalf("grandchild Input called %d times, want 0", grandInputCalls)
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Executed {
		t.Fatalf("parent tool calls = %+v", res.ToolCalls)
	}
	if n := len(model.Calls()); n != 4 {
		t.Fatalf("model calls = %d, want 4", n)
	}
	if n := saModelCallsFor(model, "grand-instruction"); n != 0 {
		t.Fatalf("grandchild model called %d times, want 0", n)
	}
	if n := saModelCallsFor(model, "child-instruction"); n != 2 {
		t.Fatalf("child model calls = %d, want 2", n)
	}
	foundFailure := false
	for _, ev := range rec.Events() {
		if ev.Kind == gobellim.EventToolCompleted && ev.Task == "child" && ev.Tool == "grand.sub" && ev.Error != "" {
			foundFailure = true
		}
	}
	if !foundFailure {
		t.Fatalf("grandchild call did not fail inside child: %+v", rec.Events())
	}
}

func TestSubagentCallsBudget(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", saArgs{Query: "one"}),
		testkit.Reply(`{"Answer":"child-one"}`),
		testkit.Call("child.sub", saArgs{Query: "two"}),
		testkit.Reply(`{"Answer":"parent-final"}`),
	)
	e := saEngine(t, model, testkit.AllowAll, nil, nil)
	child := saTask[saIn, saOut](t, e, "child", "child-instruction", nil, nil)
	subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
	if err != nil {
		t.Fatal(err)
	}
	parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
		&gobellim.Limits{MaxSubagentCalls: 1})

	res, err := parent.Run(context.Background(), principal(), saIn{TenantID: "acme", Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-final" {
		t.Fatalf("result = %+v", res)
	}
	if len(res.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
	if !res.ToolCalls[0].Executed {
		t.Fatalf("first subagent call did not execute: %+v", res.ToolCalls[0])
	}
	if res.ToolCalls[1].Executed {
		t.Fatalf("second subagent call executed over budget: %+v", res.ToolCalls[1])
	}
	if !strings.Contains(res.ToolCalls[1].Error, gobellim.ErrMaxSteps.Error()) {
		t.Fatalf("second call error = %q, want ErrMaxSteps", res.ToolCalls[1].Error)
	}
	if n := saModelCallsFor(model, "child-instruction"); n != 1 {
		t.Fatalf("child model called %d times, want 1", n)
	}
}

func TestSubagentChildLimitsAreClamped(t *testing.T) {
	t.Run("tool calls", func(t *testing.T) {
		var innerExecuted int
		inner := saReadTool("inner.read", &innerExecuted)
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", saArgs{Query: "q"}),
			testkit.Call("inner.read", saInnerArgs{Query: "q1"}),
			testkit.Call("inner.read", saInnerArgs{Query: "q2"}),
			testkit.Reply(`{"Answer":"parent-ok"}`),
		)
		e := saEngine(t, model, testkit.AllowAll, nil, nil)
		child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{inner},
			&gobellim.Limits{MaxToolCalls: 10, MaxModelCalls: 10})
		subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
		if err != nil {
			t.Fatal(err)
		}
		parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxToolCalls: 1})

		res, err := parent.Run(context.Background(), principal(), saIn{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted {
			t.Fatalf("result = %+v", res)
		}
		if len(res.ToolCalls) != 1 {
			t.Fatalf("parent tool calls = %+v", res.ToolCalls)
		}
		if !strings.Contains(res.ToolCalls[0].Error, gobellim.ErrMaxSteps.Error()) || !strings.Contains(res.ToolCalls[0].Error, "cap is 1") {
			t.Fatalf("parent tool error = %q, want clamped tool-call cap", res.ToolCalls[0].Error)
		}
		if innerExecuted != 1 {
			t.Fatalf("inner executed %d times, want 1", innerExecuted)
		}
	})

	t.Run("model calls", func(t *testing.T) {
		var innerExecuted int
		inner := saReadTool("inner.read", &innerExecuted)
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", saArgs{Query: "q"}),
			testkit.Call("inner.read", saInnerArgs{Query: "q1"}),
			testkit.Call("inner.read", saInnerArgs{Query: "q2"}),
			testkit.Reply(`{"Answer":"parent-ok"}`),
		)
		e := saEngine(t, model, testkit.AllowAll, nil, nil)
		child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{inner},
			&gobellim.Limits{MaxModelCalls: 10, MaxToolCalls: 10})
		subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
		if err != nil {
			t.Fatal(err)
		}
		parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxModelCalls: 2})

		res, err := parent.Run(context.Background(), principal(), saIn{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if len(res.ToolCalls) != 1 {
			t.Fatalf("parent tool calls = %+v", res.ToolCalls)
		}
		if !strings.Contains(res.ToolCalls[0].Error, gobellim.ErrMaxSteps.Error()) || !strings.Contains(res.ToolCalls[0].Error, "2 model calls") {
			t.Fatalf("parent tool error = %q, want clamped model-call cap", res.ToolCalls[0].Error)
		}
		if innerExecuted != 2 {
			t.Fatalf("inner executed %d times, want 2", innerExecuted)
		}
	})
}

func TestSubagentResultIsUntrusted(t *testing.T) {
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", saArgs{Query: "q"}),
		testkit.Reply(`{"Answer":"child-ok"}`),
		testkit.Reply(`{"Answer":"parent-ok"}`),
	)
	e := saEngine(t, model, testkit.AllowAll, nil, nil)
	child := saTask[saTrustedChildIn, saOut](t, e, "child", "child-instruction", nil, nil)
	cfg := gobellim.SubagentConfig[saArgs, saTrustedChildIn]{
		Name:      "child.sub",
		Operation: gobellim.Compute,
		Input: func(_ context.Context, p gobellim.Principal, a saArgs) (saTrustedChildIn, error) {
			return saTrustedChildIn{TenantID: p.Tenant, Query: a.Query}, nil
		},
	}
	subTool, err := gobellim.NewSubagentTool(child, cfg)
	if err != nil {
		t.Fatal(err)
	}
	parent := saTask[saTrustedIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

	res, err := parent.Run(context.Background(), principal(), saTrustedIn{TenantID: "acme", Fixture: "A-1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
		t.Fatalf("result = %+v", res)
	}
	if res.Label.Integrity != gobellim.Untrusted {
		t.Fatalf("parent label integrity = %s, want untrusted", res.Label.Integrity)
	}
}

func TestSubagentPropagatesSensitivity(t *testing.T) {
	t.Run("from child task label", func(t *testing.T) {
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", saArgs{Query: "q"}),
			testkit.Reply(`{"Answer":"child-ok"}`),
			testkit.Reply(`{"Answer":"parent-ok"}`),
		)
		e := saEngine(t, model, testkit.AllowAll, nil, nil)
		child := saTask[saSecretIn, saOut](t, e, "child", "child-instruction", nil, nil)
		cfg := gobellim.SubagentConfig[saArgs, saSecretIn]{
			Name:      "child.sub",
			Operation: gobellim.Compute,
			Input: func(_ context.Context, p gobellim.Principal, _ saArgs) (saSecretIn, error) {
				return saSecretIn{TenantID: p.Tenant, Token: "4111 1111 1111 1111"}, nil
			},
		}
		subTool, err := gobellim.NewSubagentTool(child, cfg)
		if err != nil {
			t.Fatal(err)
		}
		parent := saTask[saTrustedIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

		res, err := parent.Run(context.Background(), principal(), saTrustedIn{TenantID: "acme", Fixture: "A-1"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted {
			t.Fatalf("result = %+v", res)
		}
		if res.Label.Sensitivity != gobellim.Secret {
			t.Fatalf("parent label sensitivity = %s, want secret", res.Label.Sensitivity)
		}
	})

	t.Run("from secret output field", func(t *testing.T) {
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", saArgs{Query: "q"}),
			testkit.Reply(`{"Secret":"top-secret-value","Label":"ok"}`),
			testkit.Reply(`{"Answer":"parent-ok"}`),
		)
		rec := &testkit.Recorder{}
		e := saEngine(t, model, testkit.AllowAll, rec, nil)
		child := saTask[saTrustedChildIn, saSecretOut](t, e, "child", "child-instruction", nil, nil)
		cfg := gobellim.SubagentConfig[saArgs, saTrustedChildIn]{
			Name:      "child.sub",
			Operation: gobellim.Compute,
			Input: func(_ context.Context, p gobellim.Principal, a saArgs) (saTrustedChildIn, error) {
				return saTrustedChildIn{TenantID: p.Tenant, Query: a.Query}, nil
			},
		}
		subTool, err := gobellim.NewSubagentTool(child, cfg)
		if err != nil {
			t.Fatal(err)
		}
		parent := saTask[saTrustedIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

		res, err := parent.Run(context.Background(), principal(), saTrustedIn{TenantID: "acme", Fixture: "A-1"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted {
			t.Fatalf("result = %+v", res)
		}
		if res.Label.Sensitivity != gobellim.Secret {
			t.Fatalf("parent label sensitivity = %s, want secret", res.Label.Sensitivity)
		}
		calls := model.Calls()
		if len(calls) != 3 {
			t.Fatalf("model calls = %d, want 3", len(calls))
		}
		last := calls[len(calls)-1]
		toolMsg := last.Messages[len(last.Messages)-1]
		if toolMsg.Role != gobellim.RoleTool {
			t.Fatalf("last message is not a tool result: %+v", toolMsg)
		}
		if strings.Contains(toolMsg.Content, "top-secret-value") {
			t.Fatalf("raw secret reached the parent model: %s", toolMsg.Content)
		}
		if !strings.Contains(toolMsg.Content, "<h") {
			t.Fatalf("secret was not masked into a handle: %s", toolMsg.Content)
		}
		for _, ev := range rec.Events() {
			if strings.Contains(fmt.Sprintf("%+v", ev), "top-secret-value") {
				t.Fatalf("audit event carries a secret: %+v", ev)
			}
		}
	})
}

func TestSubagentApprovalRequiredDoesNotExecute(t *testing.T) {
	var innerExecuted int
	innerWrite := gobellim.Tool[saInnerArgs, saReadResult]{
		Name:      "inner.write",
		Operation: gobellim.Write,
		Target:    testResource[saInnerArgs],
		Run: func(context.Context, gobellim.Principal, saInnerArgs) (saReadResult, error) {
			innerExecuted++
			return saReadResult{}, nil
		},
	}
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", saArgs{Query: "do"}),
		testkit.Call("inner.write", saInnerArgs{Query: "do"}),
		testkit.Reply(`{"Answer":"parent-ok"}`),
	)
	rec := &testkit.Recorder{}
	e := saEngine(t, model, testkit.AllowAll, rec, nil)
	child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{innerWrite}, nil)
	subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
	if err != nil {
		t.Fatal(err)
	}
	parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

	res, err := parent.Run(context.Background(), principal(), saIn{TenantID: "acme", Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if innerExecuted != 0 {
		t.Fatalf("inner write executed %d times, want 0", innerExecuted)
	}
	if res.Status != gobellim.TaskCompleted || res.Pending != nil {
		t.Fatalf("parent result = %+v, want completed with no pending action", res)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Executed {
		t.Fatalf("parent tool calls = %+v", res.ToolCalls)
	}
	if !strings.Contains(res.ToolCalls[0].Error, "requires approval") {
		t.Fatalf("parent tool error = %q, want approval error", res.ToolCalls[0].Error)
	}
	escalated := false
	for _, ev := range rec.Events() {
		if ev.Kind == gobellim.EventGateEscalated && ev.Tool == "inner.write" {
			escalated = true
		}
		if ev.Kind == gobellim.EventApprovalGranted {
			t.Fatalf("approval was granted for a nested action: %+v", ev)
		}
	}
	if !escalated {
		t.Fatalf("inner write did not escalate through the Gate: %+v", rec.Events())
	}
}

func TestSubagentInnerToolDeniedByGate(t *testing.T) {
	var innerExecuted int
	inner := saReadTool("inner.read", &innerExecuted)
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", saArgs{Query: "q"}),
		testkit.Call("inner.read", saInnerArgs{Query: "q"}),
		testkit.Reply(`{"Answer":"child-after-denial"}`),
		testkit.Reply(`{"Answer":"parent-ok"}`),
	)
	authz := gobellim.AuthorizerFunc(func(_ context.Context, _ gobellim.Principal, perm string, _ gobellim.Resource) (bool, error) {
		return perm == "tool:child.sub", nil
	})
	rec := &testkit.Recorder{}
	e := saEngine(t, model, authz, rec, nil)
	child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{inner}, nil)
	subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
	if err != nil {
		t.Fatal(err)
	}
	parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

	res, err := parent.Run(context.Background(), principal(), saIn{TenantID: "acme", Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
		t.Fatalf("result = %+v", res)
	}
	if innerExecuted != 0 {
		t.Fatalf("denied inner tool executed %d times, want 0", innerExecuted)
	}
	denied := false
	for _, ev := range rec.Events() {
		if ev.Kind == gobellim.EventGateDenied && ev.Tool == "inner.read" {
			denied = true
		}
	}
	if !denied {
		t.Fatalf("inner tool denial is not in the audit: %+v", rec.Events())
	}
}

type saCancelAfter struct {
	fake   *testkit.FakeModel
	cancel context.CancelFunc
	after  int
	calls  int
}

func (m *saCancelAfter) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	resp, err := m.fake.Chat(ctx, req)
	m.calls++
	if m.calls == m.after {
		m.cancel()
	}
	return resp, err
}

func TestSubagentCancellation(t *testing.T) {
	t.Run("before run", func(t *testing.T) {
		var inputCalls int
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", saArgs{Query: "q"}),
			testkit.Reply(`{"Answer":"parent-ok"}`),
		)
		e := saEngine(t, model, testkit.AllowAll, nil, nil)
		child := saTask[saIn, saOut](t, e, "child", "child-instruction", nil, nil)
		cfg := saConfig("child.sub", gobellim.Compute)
		cfg.Input = func(_ context.Context, p gobellim.Principal, a saArgs) (saIn, error) {
			inputCalls++
			return saIn{TenantID: p.Tenant, Query: a.Query}, nil
		}
		subTool, err := gobellim.NewSubagentTool(child, cfg)
		if err != nil {
			t.Fatal(err)
		}
		parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := parent.Run(ctx, principal(), saIn{TenantID: "acme", Query: "q"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if inputCalls != 0 {
			t.Fatalf("subagent Input called %d times after cancellation, want 0", inputCalls)
		}
		for _, call := range res.ToolCalls {
			if call.Executed {
				t.Fatalf("tool calls = %+v, want no execution", res.ToolCalls)
			}
		}
	})

	t.Run("during child run", func(t *testing.T) {
		fake := testkit.NewFakeModel(
			testkit.Call("child.sub", saArgs{Query: "q"}),
			testkit.Reply(`{"Answer":"child-ok"}`),
			testkit.Reply(`{"Answer":"parent-ok"}`),
		)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		model := &saCancelAfter{fake: fake, cancel: cancel, after: 2}
		e := saEngine(t, model, testkit.AllowAll, nil, nil)
		child := saTask[saIn, saOut](t, e, "child", "child-instruction", nil, nil)
		subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
		if err != nil {
			t.Fatal(err)
		}
		parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

		res, err := parent.Run(ctx, principal(), saIn{TenantID: "acme", Query: "q"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Executed {
			t.Fatalf("tool calls = %+v", res.ToolCalls)
		}
		if !strings.Contains(res.ToolCalls[0].Error, context.Canceled.Error()) {
			t.Fatalf("tool error = %q, want context canceled", res.ToolCalls[0].Error)
		}
	})

	t.Run("during child model before inner tool", func(t *testing.T) {
		var innerExecuted int
		inner := saReadTool("inner.read", &innerExecuted)
		fake := testkit.NewFakeModel(
			testkit.Call("child.sub", saArgs{Query: "q"}),
			testkit.Call("inner.read", saInnerArgs{Query: "q"}),
			testkit.Reply(`{"Answer":"child-ok"}`),
			testkit.Reply(`{"Answer":"parent-ok"}`),
		)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		model := &saCancelAfter{fake: fake, cancel: cancel, after: 2}
		e := saEngine(t, model, testkit.AllowAll, nil, nil)
		child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{inner}, nil)
		subTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
		if err != nil {
			t.Fatal(err)
		}
		parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)

		res, err := parent.Run(ctx, principal(), saIn{TenantID: "acme", Query: "q"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if innerExecuted != 0 {
			t.Fatalf("inner tool executed %d times after cancellation, want 0", innerExecuted)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Executed ||
			!strings.Contains(res.ToolCalls[0].Error, context.Canceled.Error()) {
			t.Fatalf("parent tool calls = %+v, want canceled without execution", res.ToolCalls)
		}
	})
}

func TestSubagentChildTighterDepthLimit(t *testing.T) {
	var grandInputCalls, grandModelCalls int
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", saArgs{Query: "q"}),
		testkit.Call("grand.sub", saArgs{Query: "q"}),
		testkit.Reply(`{"Answer":"reply-1"}`),
		testkit.Reply(`{"Answer":"reply-2"}`),
		testkit.Reply(`{"Answer":"reply-3"}`),
	)
	rec := &testkit.Recorder{}
	e := saEngine(t, model, testkit.AllowAll, rec, nil)
	grand := saTask[saIn, saOut](t, e, "grand", "grand-instruction", nil, nil)
	grandCfg := saConfig("grand.sub", gobellim.Compute)
	grandCfg.Input = func(_ context.Context, p gobellim.Principal, a saArgs) (saIn, error) {
		grandInputCalls++
		return saIn{TenantID: p.Tenant, Query: a.Query}, nil
	}
	grandTool, err := gobellim.NewSubagentTool(grand, grandCfg)
	if err != nil {
		t.Fatal(err)
	}
	child := saTask[saIn, saOut](t, e, "child", "child-instruction", []gobellim.ToolDef{grandTool},
		&gobellim.Limits{MaxSubagentDepth: 1})
	childTool, err := gobellim.NewSubagentTool(child, saConfig("child.sub", gobellim.Compute))
	if err != nil {
		t.Fatal(err)
	}
	parent := saTask[saIn, saOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{childTool},
		&gobellim.Limits{MaxSubagentDepth: 2})

	res, err := parent.Run(context.Background(), principal(), saIn{TenantID: "acme", Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted {
		t.Fatalf("result = %+v", res)
	}
	if grandInputCalls != 0 {
		t.Fatalf("grandchild Input called %d times despite child MaxSubagentDepth=1, want 0", grandInputCalls)
	}
	for _, req := range model.Calls() {
		if strings.Contains(saSystemPrompt(req), "grand-instruction") {
			grandModelCalls++
		}
	}
	if grandModelCalls != 0 {
		t.Fatalf("grandchild model called %d times despite child MaxSubagentDepth=1, want 0", grandModelCalls)
	}
	foundFailure := false
	for _, ev := range rec.Events() {
		if ev.Kind == gobellim.EventToolCompleted && ev.Task == "child" && ev.Tool == "grand.sub" && ev.Error != "" {
			foundFailure = true
		}
	}
	if !foundFailure {
		t.Fatalf("grandchild denial not audited inside child: %+v", rec.Events())
	}
}
