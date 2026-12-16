package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type p3Args struct {
	Query string `json:"query" gobellim:"required"`
}

type p3ArgsOrder struct {
	OrderID string `json:"order_id" gobellim:"required,ground=order_id"`
}

type p3OptionalOrderArgs struct {
	OrderID string `json:"order_id" gobellim:"ground=order_id"`
}

type p3ArgsToken struct {
	Token string `json:"token" gobellim:"required,ground=token"`
}

type p3In struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Query    string `json:"query" gobellim:"required"`
}

type p3TrustedIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Fixture  string `json:"fixture" gobellim:"source=application,required"`
}

type p3RefIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	OrderID  string `json:"order_id" gobellim:"required,ref"`
}

type p3TwoRefIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	OrderID  string `json:"order_id" gobellim:"required,ref"`
	OtherID  string `json:"other_id" gobellim:"required,ref"`
}

type p3TokenIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Token    string `json:"token" gobellim:"required,sensitivity=secret"`
}

type p3ChildSecretIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Token    string `json:"token" gobellim:"required,sensitivity=secret"`
}

type p3ChildMaybeSecretIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Query    string `json:"query" gobellim:"required"`
	Token    string `json:"token" gobellim:"sensitivity=secret"`
}

type p3ChildTrustedIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Query    string `json:"query" gobellim:"source=application,required"`
}

type p3ChildOrderIn struct {
	TenantID string `json:"tenant_id" gobellim:"source=principal,required"`
	Query    string `json:"query" gobellim:"required"`
	OrderID  string `json:"order_id" gobellim:"required"`
}

type p3Out struct {
	Answer string `json:"answer" gobellim:"required"`
}

type p3ResolveOut struct {
	Answer string `json:"answer" gobellim:"resolve"`
}

type p3SecretOut struct {
	Secret string `json:"secret" gobellim:"sensitivity=secret"`
	Label  string `json:"label"`
}

type p3PatternsOut struct {
	Contact string `json:"contact" gobellim:"sensitivity=patterns"`
	Note    string `json:"note"`
}

type p3InnerArgs struct {
	Query string `json:"query" gobellim:"required"`
}

type p3InnerResult struct {
	Hits []string `json:"hits"`
}

type p3ModelFunc func(context.Context, gobellim.Request) (gobellim.Response, error)

func (f p3ModelFunc) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	return f(ctx, req)
}

func p3SystemPrompt(req gobellim.Request) string {
	for _, m := range req.Messages {
		if m.Role == gobellim.RoleSystem {
			return m.Content
		}
	}
	return ""
}

func p3TaskInput(req gobellim.Request) string {
	for _, m := range req.Messages {
		if m.Role == gobellim.RoleUser && strings.Contains(m.Content, "<task_input>") {
			return m.Content
		}
	}
	return ""
}

func p3HasToolResult(req gobellim.Request) bool {
	for _, m := range req.Messages {
		if m.Role == gobellim.RoleTool {
			return true
		}
	}
	return false
}

func p3Principal() gobellim.Principal {
	return gobellim.Principal{UserID: "u-p3", Tenant: "acme", Roles: []string{"operator"}}
}

func p3Engine(t *testing.T, model gobellim.Model, authz gobellim.Authorizer, sink gobellim.Sink, limits *gobellim.Limits) *gobellim.Engine {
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

func p3Task[In, Out any](t *testing.T, e *gobellim.Engine, name, instr string, tools []gobellim.ToolDef, limits *gobellim.Limits) *gobellim.Task[In, Out] {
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

func p3SubCfg[In any](name string, op gobellim.Operation, input func(context.Context, gobellim.Principal, p3Args) (In, error)) gobellim.SubagentConfig[p3Args, In] {
	cfg := gobellim.SubagentConfig[p3Args, In]{
		Name:        name,
		Description: "nested task tool",
		Operation:   op,
		Input:       input,
	}
	if op == gobellim.Read {
		cfg.Target = func(p gobellim.Principal, a p3Args) gobellim.Resource {
			return gobellim.Resource{Type: "p3", ID: a.Query, TenantID: p.Tenant}
		}
	}
	return cfg
}

func p3ReadTool(name string, executed *atomic.Int64) gobellim.Tool[p3InnerArgs, p3InnerResult] {
	return gobellim.Tool[p3InnerArgs, p3InnerResult]{
		Name:      name,
		Operation: gobellim.Read,
		Target: func(p gobellim.Principal, _ p3InnerArgs) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: "item-1", TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, p3InnerArgs) (p3InnerResult, error) {
			executed.Add(1)
			return p3InnerResult{Hits: []string{"hit"}}, nil
		},
	}
}

func p3WriteTool(name string, executed *atomic.Int64) gobellim.Tool[p3InnerArgs, p3InnerResult] {
	return gobellim.Tool[p3InnerArgs, p3InnerResult]{
		Name:      name,
		Operation: gobellim.Write,
		Target: func(p gobellim.Principal, _ p3InnerArgs) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: "item-1", TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, p3InnerArgs) (p3InnerResult, error) {
			executed.Add(1)
			return p3InnerResult{Hits: []string{"written"}}, nil
		},
	}
}

func p3ModelCallsFor(model *testkit.FakeModel, marker string) int {
	n := 0
	for _, req := range model.Calls() {
		if strings.Contains(p3SystemPrompt(req), marker) {
			n++
		}
	}
	return n
}

func p3JSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func p3AuditJSON(t *testing.T, rec *testkit.Recorder) string {
	t.Helper()
	return p3JSON(t, rec.Events())
}

func TestP3NewSubagentToolValidation(t *testing.T) {
	e := p3Engine(t, testkit.NewFakeModel(), testkit.AllowAll, nil, nil)
	child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, nil)

	if _, err := gobellim.NewSubagentTool[p3Args, p3In, p3Out](nil, p3SubCfg("child.sub", gobellim.Compute,
		func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		})); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil task error = %v, want ErrInvalidConfig", err)
	}
	for _, op := range []gobellim.Operation{
		gobellim.OperationUnknown, gobellim.OperationWrite, gobellim.OperationSend,
		gobellim.OperationDelete, gobellim.Operation(99),
	} {
		if _, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", op,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			})); !errors.Is(err, gobellim.ErrInvalidConfig) {
			t.Fatalf("operation %s error = %v, want ErrInvalidConfig", op, err)
		}
	}
	if _, err := gobellim.NewSubagentTool(child, p3SubCfg("", gobellim.Compute,
		func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		})); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("empty name error = %v, want ErrInvalidConfig", err)
	}
	if _, err := gobellim.NewSubagentTool(child, p3SubCfg[p3In]("child.sub", gobellim.Compute, nil)); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil Input error = %v, want ErrInvalidConfig", err)
	}
	readNoTarget := p3SubCfg[p3In]("child.read", gobellim.Read, func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
		return p3In{TenantID: p.Tenant, Query: a.Query}, nil
	})
	readNoTarget.Target = nil
	if _, err := gobellim.NewSubagentTool(child, readNoTarget); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("read without Target error = %v, want ErrInvalidConfig", err)
	}

	computeTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
		func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	readTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.read", gobellim.Read,
		func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		}))
	if err != nil {
		t.Fatalf("valid read subagent: %v", err)
	}
	if _, err := gobellim.NewTask[p3In, p3Out](e, gobellim.TaskConfig{
		Name: "parent", Instruction: "parent-instruction", Tools: []gobellim.ToolDef{computeTool, readTool},
	}); err != nil {
		t.Fatalf("same-engine tools: %v", err)
	}
	if _, err := gobellim.NewTask[p3In, p3Out](e, gobellim.TaskConfig{
		Name: "parent", Instruction: "parent-instruction", Tools: []gobellim.ToolDef{computeTool, computeTool},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("duplicate subagent name error = %v, want ErrInvalidConfig", err)
	}
	regularSameName := gobellim.Tool[p3InnerArgs, p3InnerResult]{
		Name: "child.sub", Operation: gobellim.Read,
		Target: func(p gobellim.Principal, _ p3InnerArgs) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: "id", TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, p3InnerArgs) (p3InnerResult, error) {
			return p3InnerResult{}, nil
		},
	}
	if _, err := gobellim.NewTask[p3In, p3Out](e, gobellim.TaskConfig{
		Name: "parent", Instruction: "parent-instruction", Tools: []gobellim.ToolDef{computeTool, regularSameName},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("duplicate with regular tool error = %v, want ErrInvalidConfig", err)
	}

	other := p3Engine(t, testkit.NewFakeModel(), testkit.AllowAll, nil, nil)
	otherChild := p3Task[p3In, p3Out](t, other, "other-child", "other-instruction", nil, nil)
	otherSub, err := gobellim.NewSubagentTool(otherChild, p3SubCfg("other.sub", gobellim.Compute,
		func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gobellim.NewTask[p3In, p3Out](e, gobellim.TaskConfig{
		Name: "parent", Instruction: "parent-instruction", Tools: []gobellim.ToolDef{otherSub},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("different engine at parent NewTask error = %v, want ErrInvalidConfig", err)
	}
	if _, err := gobellim.NewTask[p3In, p3Out](e, gobellim.TaskConfig{
		Name: "child-with-foreign-grandchild", Instruction: "child-instruction", Tools: []gobellim.ToolDef{otherSub},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("foreign engine grandchild at child NewTask error = %v, want ErrInvalidConfig", err)
	}

	orderChild := p3Task[p3In, p3Out](t, e, "order-child", "child-instruction", nil, nil)
	orderSub, err := gobellim.NewSubagentTool(orderChild, gobellim.SubagentConfig[p3ArgsOrder, p3In]{
		Name: "child.order", Operation: gobellim.Compute,
		Input: func(_ context.Context, p gobellim.Principal, a p3ArgsOrder) (p3In, error) {
			return p3In{TenantID: p.Tenant, Query: a.OrderID}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gobellim.NewTask[p3In, p3Out](e, gobellim.TaskConfig{
		Name: "parent", Instruction: "parent-instruction", Tools: []gobellim.ToolDef{orderSub},
	}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("ground bound to missing parent input error = %v, want ErrInvalidConfig", err)
	}
	if _, err := gobellim.NewTask[p3RefIn, p3Out](e, gobellim.TaskConfig{
		Name: "parent", Instruction: "parent-instruction", Tools: []gobellim.ToolDef{orderSub},
	}); err != nil {
		t.Fatalf("ground bound to present parent input: %v", err)
	}

	negative := []struct {
		name string
		l    gobellim.Limits
	}{
		{"MaxSubagentDepth", gobellim.Limits{MaxSubagentDepth: -1}},
		{"MaxSubagentCalls", gobellim.Limits{MaxSubagentCalls: -1}},
		{"MaxModelCalls", gobellim.Limits{MaxModelCalls: -1}},
		{"MaxToolCalls", gobellim.Limits{MaxToolCalls: -1}},
		{"MaxArgBytes", gobellim.Limits{MaxArgBytes: -1}},
		{"MaxInputBytes", gobellim.Limits{MaxInputBytes: -1}},
		{"MaxOutputBytes", gobellim.Limits{MaxOutputBytes: -1}},
		{"MaxContextBytes", gobellim.Limits{MaxContextBytes: -1}},
		{"MaxContextItems", gobellim.Limits{MaxContextItems: -1}},
		{"MaxWallTime", gobellim.Limits{MaxWallTime: -time.Second}},
	}
	for _, tc := range negative {
		lim := tc.l
		if _, err := gobellim.NewTask[p3In, p3Out](e, gobellim.TaskConfig{
			Name: "parent", Instruction: "parent-instruction", Limits: &lim,
		}); !errors.Is(err, gobellim.ErrInvalidConfig) {
			t.Fatalf("negative %s NewTask error = %v, want ErrInvalidConfig", tc.name, err)
		}
		if _, err := gobellim.New(
			gobellim.WithModel(testkit.NewFakeModel()),
			gobellim.WithAuthorizer(testkit.AllowAll),
			gobellim.WithAudit(testkit.DiscardAudit()),
			gobellim.WithLimits(lim),
		); !errors.Is(err, gobellim.ErrInvalidConfig) {
			t.Fatalf("negative %s New engine error = %v, want ErrInvalidConfig", tc.name, err)
		}
	}
}

type p3RecordingAuthz struct {
	mu          sync.Mutex
	permissions []string
	resources   []gobellim.Resource
	principals  []gobellim.Principal
	allow       func(permission string) (bool, error)
}

func (a *p3RecordingAuthz) Allowed(_ context.Context, p gobellim.Principal, permission string, r gobellim.Resource) (bool, error) {
	a.mu.Lock()
	a.permissions = append(a.permissions, permission)
	a.resources = append(a.resources, r)
	a.principals = append(a.principals, p)
	a.mu.Unlock()
	if a.allow != nil {
		return a.allow(permission)
	}
	return true, nil
}

func TestP3SubagentSchemaAndGrounding(t *testing.T) {
	t.Run("schema and parent handle resolve before Input", func(t *testing.T) {
		p := p3Principal()
		var gotArgs p3ArgsOrder
		var inputCalls atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", map[string]string{"order_id": "<h1>"}),
			testkit.Reply(`{"answer":"child-ok"}`),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		authz := &p3RecordingAuthz{}
		e := p3Engine(t, model, authz, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, nil)
		subCfg := gobellim.SubagentConfig[p3ArgsOrder, p3In]{
			Name: "child.sub", Operation: gobellim.Compute,
			Input: func(_ context.Context, p gobellim.Principal, a p3ArgsOrder) (p3In, error) {
				inputCalls.Add(1)
				gotArgs = a
				return p3In{TenantID: p.Tenant, Query: a.OrderID}, nil
			},
		}
		subTool, err := gobellim.NewSubagentTool(child, subCfg)
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3RefIn, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p, p3RefIn{TenantID: p.Tenant, OrderID: "ORD-9"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if inputCalls.Load() != 1 || gotArgs.OrderID != "ORD-9" {
			t.Fatalf("Input calls=%d args=%+v, want one resolved ORD-9", inputCalls.Load(), gotArgs)
		}
		calls := model.Calls()
		if len(calls) != 3 {
			t.Fatalf("model calls = %d, want 3", len(calls))
		}
		first := calls[0]
		if p3TaskInput(first) == "" || !strings.Contains(p3TaskInput(first), "<h1>") {
			t.Fatalf("parent model did not receive a handle for ref input: %s", p3TaskInput(first))
		}
		if strings.Contains(p3TaskInput(first), "ORD-9") {
			t.Fatalf("parent prompt leaked the raw ref value: %s", p3TaskInput(first))
		}
		foundSchema := false
		for _, spec := range first.Tools {
			if spec.Name == "child.sub" {
				if !strings.Contains(string(spec.Schema), `"order_id"`) {
					t.Fatalf("subagent schema missing order_id: %s", spec.Schema)
				}
				foundSchema = true
			}
		}
		if !foundSchema {
			t.Fatalf("child.sub not offered to parent model: %+v", first.Tools)
		}
		if len(authz.permissions) < 1 || authz.permissions[0] != "tool:child.sub" {
			t.Fatalf("authorizer permissions = %v, want tool:child.sub first", authz.permissions)
		}
		if r := authz.resources[0]; r.Type != "" || r.ID != "" || r.TenantID != p.Tenant {
			t.Fatalf("compute subagent resource = %+v, want target-free resource bound to caller tenant", r)
		}
	})

	t.Run("denied arguments never reach Input or the child model", func(t *testing.T) {
		p := p3Principal()
		cases := []struct {
			name       string
			argsType   string
			args       map[string]string
			wantRule   string
			parentType string
		}{
			{"raw value is ungrounded", "order", map[string]string{"order_id": "ORD-9"}, gobellim.RuleUngrounded, "ref"},
			{"unknown handle", "order", map[string]string{"order_id": "<h9>"}, gobellim.RuleUngrounded, "ref"},
			{"handle in nonground field", "query", map[string]string{"query": "<h1>"}, gobellim.RuleUngrounded, "ref"},
			{"wrong handle source binding", "order", map[string]string{"order_id": "<h2>"}, gobellim.RuleUngrounded, "two-ref"},
			{"missing ground argument", "optional", map[string]string{}, gobellim.RuleUngrounded, "ref"},
			{"unknown extra fields rejected", "query", map[string]string{
				"query": "q", "UserID": "root", "Tenant": "other", "Roles": "admin",
			}, gobellim.RuleInvalidArgs, "plain"},
			{"missing required field", "query", map[string]string{}, gobellim.RuleInvalidArgs, "plain"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var inputCalls atomic.Int64
				model := testkit.NewFakeModel(
					testkit.Call("child.sub", tc.args),
					testkit.Reply(`{"answer":"parent-ok"}`),
				)
				rec := &testkit.Recorder{}
				e := p3Engine(t, model, testkit.AllowAll, rec, nil)
				child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, nil)
				var subTool gobellim.ToolDef
				var err error
				switch tc.argsType {
				case "order":
					subTool, err = gobellim.NewSubagentTool(child, gobellim.SubagentConfig[p3ArgsOrder, p3In]{
						Name: "child.sub", Operation: gobellim.Compute,
						Input: func(_ context.Context, p gobellim.Principal, a p3ArgsOrder) (p3In, error) {
							inputCalls.Add(1)
							return p3In{TenantID: p.Tenant, Query: a.OrderID}, nil
						},
					})
				case "optional":
					subTool, err = gobellim.NewSubagentTool(child, gobellim.SubagentConfig[p3OptionalOrderArgs, p3In]{
						Name: "child.sub", Operation: gobellim.Compute,
						Input: func(_ context.Context, p gobellim.Principal, _ p3OptionalOrderArgs) (p3In, error) {
							inputCalls.Add(1)
							return p3In{TenantID: p.Tenant, Query: "q"}, nil
						},
					})
				default:
					subTool, err = gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
						func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
							inputCalls.Add(1)
							return p3In{TenantID: p.Tenant, Query: a.Query}, nil
						}))
				}
				if err != nil {
					t.Fatal(err)
				}
				var run func() (gobellim.TaskResult[p3Out], error)
				switch tc.parentType {
				case "ref":
					parent := p3Task[p3RefIn, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
					run = func() (gobellim.TaskResult[p3Out], error) {
						return parent.Run(context.Background(), p, p3RefIn{TenantID: p.Tenant, OrderID: "ORD-9"})
					}
				case "two-ref":
					parent := p3Task[p3TwoRefIn, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
					run = func() (gobellim.TaskResult[p3Out], error) {
						return parent.Run(context.Background(), p, p3TwoRefIn{TenantID: p.Tenant, OrderID: "ORD-9", OtherID: "ORD-10"})
					}
				default:
					parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
					run = func() (gobellim.TaskResult[p3Out], error) {
						return parent.Run(context.Background(), p, p3In{TenantID: p.Tenant, Query: "q"})
					}
				}
				res, err := run()
				if err != nil {
					t.Fatal(err)
				}
				if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
					t.Fatalf("result = %+v", res)
				}
				if inputCalls.Load() != 0 {
					t.Fatalf("Input called %d times after denial, want 0", inputCalls.Load())
				}
				if len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Deny || res.ToolCalls[0].Executed {
					t.Fatalf("tool call = %+v, want denied and not executed", res.ToolCalls)
				}
				foundRule := false
				for _, rule := range res.ToolCalls[0].Decision.RuleIDs {
					if rule == tc.wantRule {
						foundRule = true
					}
				}
				if !foundRule {
					t.Fatalf("rules = %v, want %s", res.ToolCalls[0].Decision.RuleIDs, tc.wantRule)
				}
				if n := p3ModelCallsFor(model, "child-instruction"); n != 0 {
					t.Fatalf("child model called %d times after denial, want 0", n)
				}
				events := rec.Events()
				denied := false
				childStarted := false
				for _, ev := range events {
					if ev.Kind == gobellim.EventGateDenied && ev.Tool == "child.sub" {
						denied = true
					}
					if ev.Kind == gobellim.EventTaskStarted && ev.Task == "child" {
						childStarted = true
					}
				}
				if !denied {
					t.Fatalf("missing gate.denied for child.sub: %+v", events)
				}
				if childStarted {
					t.Fatalf("child task started despite denied arguments: %+v", events)
				}
				if strings.Contains(p3AuditJSON(t, rec), "ORD-9") || strings.Contains(p3AuditJSON(t, rec), "ORD-10") {
					t.Fatalf("audit leaked a resolved argument value: %s", p3AuditJSON(t, rec))
				}
			})
		}
	})

	t.Run("read subagent target must be bound", func(t *testing.T) {
		p := p3Principal()
		var inputCalls atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.read", map[string]string{"query": "q"}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, nil)
		cfg := p3SubCfg("child.read", gobellim.Read,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				inputCalls.Add(1)
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			})
		cfg.Target = func(gobellim.Principal, p3Args) gobellim.Resource {
			return gobellim.Resource{Type: "p3", ID: "x"} // empty TenantID
		}
		subTool, err := gobellim.NewSubagentTool(child, cfg)
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p, p3In{TenantID: p.Tenant, Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || inputCalls.Load() != 0 {
			t.Fatalf("result=%+v inputCalls=%d, want completed with no Input", res, inputCalls.Load())
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Deny || res.ToolCalls[0].Executed {
			t.Fatalf("tool call = %+v, want denied target-unbound", res.ToolCalls)
		}
		found := false
		for _, rule := range res.ToolCalls[0].Decision.RuleIDs {
			if rule == gobellim.RuleTargetUnbound {
				found = true
			}
		}
		if !found {
			t.Fatalf("rules = %v, want %s", res.ToolCalls[0].Decision.RuleIDs, gobellim.RuleTargetUnbound)
		}
	})
}

func TestP3SubagentSharesPrincipalAndAuditRedaction(t *testing.T) {
	p := gobellim.Principal{UserID: "user-p3", Tenant: "tenant-p3", Roles: []string{"role-marker-p3"}}
	const (
		secretMarker = "SECRET-MARKER-P3-7f9a"
		argMarker    = "RAW-ARG-MARKER-P3"
		parentPrompt = "PARENT-PROMPT-MARKER-P3"
		childPrompt  = "CHILD-PROMPT-MARKER-P3"
	)
	var innerPrincipal, childInputPrincipal gobellim.Principal
	var innerExecuted atomic.Int64
	inner := gobellim.Tool[p3InnerArgs, p3InnerResult]{
		Name:      "inner.read",
		Operation: gobellim.Read,
		Target: func(p gobellim.Principal, _ p3InnerArgs) gobellim.Resource {
			return gobellim.Resource{Type: "item", ID: "item-1", TenantID: p.Tenant}
		},
		Run: func(_ context.Context, gp gobellim.Principal, _ p3InnerArgs) (p3InnerResult, error) {
			innerExecuted.Add(1)
			innerPrincipal = gp
			return p3InnerResult{Hits: []string{"hit"}}, nil
		},
	}
	model := testkit.NewFakeModel(
		testkit.Call("child.sub", p3Args{Query: argMarker}),
		testkit.Call("inner.read", p3InnerArgs{Query: "hello"}),
		testkit.Reply(`{"answer":"child-ok"}`),
		testkit.Reply(`{"answer":"parent-ok"}`),
	)
	rec := &testkit.Recorder{}
	e := p3Engine(t, model, testkit.AllowAll, rec, nil)
	child := p3Task[p3In, p3Out](t, e, "child", childPrompt, []gobellim.ToolDef{inner}, nil)
	subCfg := p3SubCfg("child.sub", gobellim.Compute, func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
		childInputPrincipal = p
		return p3In{TenantID: p.Tenant, Query: a.Query}, nil
	})
	subTool, err := gobellim.NewSubagentTool(child, subCfg)
	if err != nil {
		t.Fatal(err)
	}
	parent := p3Task[p3TokenIn, p3Out](t, e, "parent", parentPrompt, []gobellim.ToolDef{subTool}, nil)
	res, err := parent.Run(context.Background(), p, p3TokenIn{TenantID: p.Tenant, Token: secretMarker})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
		t.Fatalf("result = %+v", res)
	}
	if innerExecuted.Load() != 1 {
		t.Fatalf("inner executed %d times, want 1", innerExecuted.Load())
	}
	if !reflect.DeepEqual(innerPrincipal, p) || !reflect.DeepEqual(childInputPrincipal, p) {
		t.Fatalf("principals: inner=%+v childInput=%+v, want %+v", innerPrincipal, childInputPrincipal, p)
	}
	audit := p3AuditJSON(t, rec)
	for _, marker := range []string{secretMarker, argMarker, parentPrompt, childPrompt, "role-marker-p3", "Authorization"} {
		if strings.Contains(audit, marker) {
			t.Fatalf("audit events leaked %q: %s", marker, audit)
		}
	}
	requests := p3JSON(t, model.Calls())
	if strings.Contains(requests, secretMarker) {
		t.Fatalf("model requests leaked the parent secret: %s", requests)
	}
	if strings.Contains(requests, "role-marker-p3") {
		t.Fatalf("model requests leaked principal roles: %s", requests)
	}
	events := rec.Events()
	var sawParentAllowed, sawInnerAllowed, sawChildTask bool
	for _, ev := range events {
		switch {
		case ev.Kind == gobellim.EventGateAllowed && ev.Tool == "child.sub":
			sawParentAllowed = true
		case ev.Kind == gobellim.EventGateAllowed && ev.Tool == "inner.read":
			sawInnerAllowed = true
		case ev.Kind == gobellim.EventTaskStarted && ev.Task == "child":
			sawChildTask = true
		}
	}
	if !sawParentAllowed || !sawInnerAllowed || !sawChildTask {
		t.Fatalf("audit missing expected decisions: %+v", events)
	}

	t.Run("extra model fields cannot choose a principal", func(t *testing.T) {
		var inputCalls atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", map[string]any{
				"query": "q", "UserID": "root", "Tenant": "other", "Roles": []string{"admin"},
				"Principal": map[string]string{"UserID": "root", "Tenant": "other"},
			}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", childPrompt, nil, nil)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				inputCalls.Add(1)
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", parentPrompt, []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p, p3In{TenantID: p.Tenant, Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if inputCalls.Load() != 0 {
			t.Fatalf("Input called %d times despite principal override fields, want 0", inputCalls.Load())
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Deny || res.ToolCalls[0].Executed {
			t.Fatalf("tool call = %+v, want denied", res.ToolCalls)
		}
		if n := p3ModelCallsFor(model, childPrompt); n != 0 {
			t.Fatalf("child model called %d times after principal override attempt, want 0", n)
		}
	})
}

func TestP3SubagentDepthBudgets(t *testing.T) {
	t.Run("depth 1 blocks grandchild and child huge limits are clamped", func(t *testing.T) {
		var grandInput atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q1"}),
			testkit.Call("grand.sub", p3Args{Query: "q2"}),
			testkit.Reply(`{"answer":"child-ok"}`),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		grand := p3Task[p3In, p3Out](t, e, "grand", "grand-instruction", nil, nil)
		grandCfg := p3SubCfg("grand.sub", gobellim.Compute, func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			grandInput.Add(1)
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		})
		grandTool, err := gobellim.NewSubagentTool(grand, grandCfg)
		if err != nil {
			t.Fatal(err)
		}
		childHuge := &gobellim.Limits{
			MaxModelCalls: 10, MaxToolCalls: 10, MaxSubagentDepth: 10, MaxSubagentCalls: 10,
		}
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{grandTool}, childHuge)
		childTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{childTool},
			&gobellim.Limits{MaxSubagentDepth: 1})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if grandInput.Load() != 0 {
			t.Fatalf("grandchild Input called %d times, want 0", grandInput.Load())
		}
		if n := p3ModelCallsFor(model, "grand-instruction"); n != 0 {
			t.Fatalf("grandchild model called %d times, want 0", n)
		}
		if n := len(model.Calls()); n != 4 {
			t.Fatalf("model calls = %d, want 4", n)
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
	})

	t.Run("depth 2 allows grandchild and blocks great-grandchild", func(t *testing.T) {
		var greatInput atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("grand.sub", p3Args{Query: "q"}),
			testkit.Call("great.sub", p3Args{Query: "q"}),
			testkit.Reply(`{"answer":"grand-ok"}`),
			testkit.Reply(`{"answer":"child-ok"}`),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		great := p3Task[p3In, p3Out](t, e, "great", "great-instruction", nil, nil)
		greatCfg := p3SubCfg("great.sub", gobellim.Compute, func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			greatInput.Add(1)
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		})
		greatTool, err := gobellim.NewSubagentTool(great, greatCfg)
		if err != nil {
			t.Fatal(err)
		}
		grand := p3Task[p3In, p3Out](t, e, "grand", "grand-instruction", []gobellim.ToolDef{greatTool}, nil)
		grandTool, err := gobellim.NewSubagentTool(grand, p3SubCfg("grand.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{grandTool}, nil)
		childTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{childTool},
			&gobellim.Limits{MaxSubagentDepth: 2})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if greatInput.Load() != 0 {
			t.Fatalf("great-grandchild Input called %d times, want 0", greatInput.Load())
		}
		if n := p3ModelCallsFor(model, "great-instruction"); n != 0 {
			t.Fatalf("great-grandchild model called %d times, want 0", n)
		}
		if n := p3ModelCallsFor(model, "grand-instruction"); n != 2 {
			t.Fatalf("grandchild model called %d times, want 2", n)
		}
	})

	t.Run("child tighter depth limit applies to grandchild", func(t *testing.T) {
		var grandInput atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("grand.sub", p3Args{Query: "q"}),
			testkit.Reply(`{"answer":"reply-1"}`),
			testkit.Reply(`{"answer":"reply-2"}`),
			testkit.Reply(`{"answer":"reply-3"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		grand := p3Task[p3In, p3Out](t, e, "grand", "grand-instruction", nil, nil)
		grandCfg := p3SubCfg("grand.sub", gobellim.Compute, func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			grandInput.Add(1)
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		})
		grandTool, err := gobellim.NewSubagentTool(grand, grandCfg)
		if err != nil {
			t.Fatal(err)
		}
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{grandTool},
			&gobellim.Limits{MaxSubagentDepth: 1})
		childTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{childTool},
			&gobellim.Limits{MaxSubagentDepth: 2})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted {
			t.Fatalf("result = %+v", res)
		}
		if grandInput.Load() != 0 {
			t.Fatalf("grandchild Input called %d times despite child MaxSubagentDepth=1, want 0", grandInput.Load())
		}
		if n := p3ModelCallsFor(model, "grand-instruction"); n != 0 {
			t.Fatalf("grandchild model called %d times despite child MaxSubagentDepth=1, want 0", n)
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
	})
}

func TestP3SubagentCallBudgets(t *testing.T) {
	t.Run("second call blocked before child Input or model", func(t *testing.T) {
		var childInput atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "one"}),
			testkit.Reply(`{"answer":"child-one"}`),
			testkit.Call("child.sub", p3Args{Query: "two"}),
			testkit.Reply(`{"answer":"parent-final"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		childHuge := &gobellim.Limits{MaxModelCalls: 10, MaxToolCalls: 10, MaxSubagentDepth: 10, MaxSubagentCalls: 10}
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, childHuge)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				childInput.Add(1)
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxSubagentCalls: 1})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-final" {
			t.Fatalf("result = %+v", res)
		}
		if childInput.Load() != 1 {
			t.Fatalf("child Input called %d times, want 1", childInput.Load())
		}
		if n := p3ModelCallsFor(model, "child-instruction"); n != 1 {
			t.Fatalf("child model called %d times, want 1", n)
		}
		if len(res.ToolCalls) != 2 {
			t.Fatalf("tool calls = %+v", res.ToolCalls)
		}
		if !res.ToolCalls[0].Executed || res.ToolCalls[1].Executed {
			t.Fatalf("tool calls = %+v, want first executed and second not", res.ToolCalls)
		}
		if !strings.Contains(res.ToolCalls[1].Error, gobellim.ErrMaxSteps.Error()) ||
			!strings.Contains(res.ToolCalls[1].Error, "cap 1") {
			t.Fatalf("second call error = %q, want budget error", res.ToolCalls[1].Error)
		}
	})

	t.Run("calls are shared across nested levels", func(t *testing.T) {
		var grandInput atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("grand.sub", p3Args{Query: "q"}),
			testkit.Reply(`{"answer":"child-ok"}`),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		grand := p3Task[p3In, p3Out](t, e, "grand", "grand-instruction", nil, nil)
		grandCfg := p3SubCfg("grand.sub", gobellim.Compute, func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
			grandInput.Add(1)
			return p3In{TenantID: p.Tenant, Query: a.Query}, nil
		})
		grandTool, err := gobellim.NewSubagentTool(grand, grandCfg)
		if err != nil {
			t.Fatal(err)
		}
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{grandTool}, nil)
		childTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{childTool},
			&gobellim.Limits{MaxSubagentCalls: 1, MaxSubagentDepth: 2})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if grandInput.Load() != 0 {
			t.Fatalf("grandchild Input called %d times, want 0", grandInput.Load())
		}
		if n := p3ModelCallsFor(model, "grand-instruction"); n != 0 {
			t.Fatalf("grandchild model called %d times, want 0", n)
		}
		foundFailure := false
		for _, ev := range rec.Events() {
			if ev.Kind == gobellim.EventToolCompleted && ev.Task == "child" && ev.Tool == "grand.sub" && ev.Error != "" {
				foundFailure = true
			}
		}
		if !foundFailure {
			t.Fatalf("nested call denial not audited: %+v", rec.Events())
		}
	})
}

type p3ConcurrentModel struct {
	leakedSecret atomic.Bool
}

func (m *p3ConcurrentModel) Chat(_ context.Context, req gobellim.Request) (gobellim.Response, error) {
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, "CHILD-SECRET-P3") {
			m.leakedSecret.Store(true)
		}
	}
	if strings.Contains(p3SystemPrompt(req), "child-instruction") {
		return testkit.Reply(`{"answer":"child-ok"}`), nil
	}
	q := "plain"
	if strings.Contains(p3TaskInput(req), "with-secret") {
		q = "with-secret"
	}
	if p3HasToolResult(req) {
		return testkit.Reply(`{"answer":"parent-ok"}`), nil
	}
	return testkit.Call("child.sub", p3Args{Query: q}), nil
}

func TestP3SubagentBudgetsAndLabelsArePerRun(t *testing.T) {
	var childInput atomic.Int64
	model := &p3ConcurrentModel{}
	rec := &testkit.Recorder{}
	e := p3Engine(t, model, testkit.AllowAll, rec, nil)
	child := p3Task[p3ChildMaybeSecretIn, p3Out](t, e, "child", "child-instruction", nil, nil)
	subCfg := p3SubCfg("child.sub", gobellim.Compute, func(_ context.Context, p gobellim.Principal, a p3Args) (p3ChildMaybeSecretIn, error) {
		childInput.Add(1)
		token := ""
		if a.Query == "with-secret" {
			token = "CHILD-SECRET-P3"
		}
		return p3ChildMaybeSecretIn{TenantID: p.Tenant, Query: a.Query, Token: token}, nil
	})
	subTool, err := gobellim.NewSubagentTool(child, subCfg)
	if err != nil {
		t.Fatal(err)
	}
	parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
		&gobellim.Limits{MaxSubagentCalls: 1})
	queries := []string{"with-secret", "plain", "with-secret", "plain", "with-secret", "plain"}
	type outcome struct {
		query string
		res   gobellim.TaskResult[p3Out]
		err   error
	}
	outcomes := make(chan outcome, len(queries))
	var wg sync.WaitGroup
	for _, q := range queries {
		wg.Add(1)
		go func(q string) {
			defer wg.Done()
			res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: q})
			outcomes <- outcome{query: q, res: res, err: err}
		}(q)
	}
	wg.Wait()
	close(outcomes)
	for out := range outcomes {
		if out.err != nil {
			t.Fatalf("%s: %v", out.query, out.err)
		}
		if out.res.Status != gobellim.TaskCompleted || out.res.Output.Answer != "parent-ok" {
			t.Fatalf("%s: result = %+v", out.query, out.res)
		}
		if len(out.res.ToolCalls) != 1 || !out.res.ToolCalls[0].Executed {
			t.Fatalf("%s: tool call = %+v, want one allowed call in this run's own budget", out.query, out.res.ToolCalls)
		}
		if out.query == "with-secret" && out.res.Label.Sensitivity != gobellim.Secret {
			t.Fatalf("%s: sensitivity = %s, want secret", out.query, out.res.Label.Sensitivity)
		}
		if out.query == "plain" && out.res.Label.Sensitivity != gobellim.Public {
			t.Fatalf("%s: sensitivity = %s, want public (no label leakage)", out.query, out.res.Label.Sensitivity)
		}
		if out.res.Label.Integrity != gobellim.Untrusted {
			t.Fatalf("%s: integrity = %s, want untrusted", out.query, out.res.Label.Integrity)
		}
	}
	if got := childInput.Load(); got != int64(len(queries)) {
		t.Fatalf("child Input calls = %d, want %d", got, len(queries))
	}
	if model.leakedSecret.Load() {
		t.Fatal("child model request contained the raw child secret")
	}
	audit := p3AuditJSON(t, rec)
	if strings.Contains(audit, "CHILD-SECRET-P3") || strings.Contains(audit, "with-secret") {
		t.Fatalf("audit leaked run input or secret: %s", audit)
	}
}

func TestP3SubagentChildLimitsClamped(t *testing.T) {
	huge := &gobellim.Limits{
		MaxModelCalls: 10, MaxToolCalls: 10, MaxInputBytes: 1 << 20, MaxOutputBytes: 1 << 20,
		MaxArgBytes: 1 << 20, MaxContextBytes: 1 << 20, MaxContextItems: 50,
		MaxWallTime: 10 * time.Second, MaxSubagentDepth: 10, MaxSubagentCalls: 10,
	}

	t.Run("max model calls", func(t *testing.T) {
		var innerExecuted atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("inner.read", p3InnerArgs{Query: "q1"}),
			testkit.Call("inner.read", p3InnerArgs{Query: "q2"}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{p3ReadTool("inner.read", &innerExecuted)}, huge)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxModelCalls: 2})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if len(res.ToolCalls) != 1 || !strings.Contains(res.ToolCalls[0].Error, "2 model calls") {
			t.Fatalf("parent tool call = %+v, want clamped model-call cap", res.ToolCalls)
		}
		if innerExecuted.Load() != 2 {
			t.Fatalf("inner executed %d times, want 2", innerExecuted.Load())
		}
	})

	t.Run("max tool calls", func(t *testing.T) {
		var innerExecuted atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("inner.read", p3InnerArgs{Query: "q1"}),
			testkit.Call("inner.read", p3InnerArgs{Query: "q2"}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{p3ReadTool("inner.read", &innerExecuted)}, huge)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxToolCalls: 1})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if len(res.ToolCalls) != 1 || !strings.Contains(res.ToolCalls[0].Error, "cap is 1") {
			t.Fatalf("parent tool call = %+v, want clamped tool-call cap", res.ToolCalls)
		}
		if innerExecuted.Load() != 1 {
			t.Fatalf("inner executed %d times, want 1", innerExecuted.Load())
		}
	})

	t.Run("max output bytes", func(t *testing.T) {
		big := strings.Repeat("o", 200)
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Reply(fmt.Sprintf(`{"answer":"%s"}`, big)),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, huge)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxOutputBytes: 64})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if len(res.ToolCalls) != 1 || !strings.Contains(res.ToolCalls[0].Error, "cap is 64") {
			t.Fatalf("parent tool call = %+v, want clamped output cap", res.ToolCalls)
		}
	})

	t.Run("max input bytes", func(t *testing.T) {
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, huge)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, _ p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: strings.Repeat("x", 300)}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxInputBytes: 128})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if len(res.ToolCalls) != 1 || !strings.Contains(res.ToolCalls[0].Error, "cap is 128") {
			t.Fatalf("parent tool call = %+v, want clamped input cap", res.ToolCalls)
		}
		if n := p3ModelCallsFor(model, "child-instruction"); n != 0 {
			t.Fatalf("child model called %d times over input cap, want 0", n)
		}
	})

	t.Run("max arg bytes", func(t *testing.T) {
		var innerExecuted atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("inner.read", p3InnerArgs{Query: strings.Repeat("z", 200)}),
			testkit.Reply(`{"answer":"child-ok"}`),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{p3ReadTool("inner.read", &innerExecuted)}, huge)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxArgBytes: 64})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if innerExecuted.Load() != 0 {
			t.Fatalf("inner tool executed %d times over arg cap, want 0", innerExecuted.Load())
		}
		denied := false
		for _, ev := range rec.Events() {
			if ev.Kind == gobellim.EventGateDenied && ev.Tool == "inner.read" {
				for _, rule := range ev.RuleIDs {
					if rule == gobellim.RuleInvalidArgs {
						denied = true
					}
				}
			}
		}
		if !denied {
			t.Fatalf("inner arg budget denial not audited: %+v", rec.Events())
		}
	})

	t.Run("max context bytes", func(t *testing.T) {
		var innerExecuted atomic.Int64
		inner := gobellim.Tool[p3InnerArgs, p3InnerResult]{
			Name:      "inner.read",
			Operation: gobellim.Read,
			Target: func(p gobellim.Principal, _ p3InnerArgs) gobellim.Resource {
				return gobellim.Resource{Type: "item", ID: "item-1", TenantID: p.Tenant}
			},
			Run: func(context.Context, gobellim.Principal, p3InnerArgs) (p3InnerResult, error) {
				innerExecuted.Add(1)
				return p3InnerResult{Hits: []string{strings.Repeat("h", 3000)}}, nil
			},
		}
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("inner.read", p3InnerArgs{Query: "q1"}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{inner}, huge)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxContextBytes: 2048})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if len(res.ToolCalls) != 1 || !strings.Contains(res.ToolCalls[0].Error, "cap is 2048") {
			t.Fatalf("parent tool call = %+v, want clamped context cap", res.ToolCalls)
		}
		if innerExecuted.Load() != 1 {
			t.Fatalf("inner executed %d times, want 1", innerExecuted.Load())
		}
		if n := p3ModelCallsFor(model, "child-instruction"); n != 1 {
			t.Fatalf("child model called %d times, want 1 (second request over cap)", n)
		}
	})

	t.Run("max context items", func(t *testing.T) {
		var innerExecuted atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("inner.read", p3InnerArgs{Query: "q1"}),
			testkit.Call("inner.read", p3InnerArgs{Query: "q2"}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{p3ReadTool("inner.read", &innerExecuted)}, huge)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool},
			&gobellim.Limits{MaxContextItems: 4})
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if len(res.ToolCalls) != 1 || !strings.Contains(res.ToolCalls[0].Error, "6 items") ||
			!strings.Contains(res.ToolCalls[0].Error, "cap is 4") {
			t.Fatalf("parent tool call = %+v, want clamped context-item cap", res.ToolCalls)
		}
		if innerExecuted.Load() != 2 {
			t.Fatalf("inner executed %d times, want 2", innerExecuted.Load())
		}
		if n := p3ModelCallsFor(model, "child-instruction"); n != 2 {
			t.Fatalf("child model called %d times, want 2", n)
		}
	})
}

func TestP3SubagentApprovalAndErrorSafety(t *testing.T) {
	t.Run("child write escalates without executing or propagating approval", func(t *testing.T) {
		var innerExecuted atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("inner.write", p3InnerArgs{Query: "do"}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{p3WriteTool("inner.write", &innerExecuted)}, nil)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" || res.Pending != nil {
			t.Fatalf("result = %+v, want completed without pending", res)
		}
		if innerExecuted.Load() != 0 {
			t.Fatalf("inner write executed %d times, want 0", innerExecuted.Load())
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Executed ||
			!strings.Contains(res.ToolCalls[0].Error, "requires approval") {
			t.Fatalf("parent tool call = %+v, want approval error and no execution", res.ToolCalls)
		}
		escalated := false
		for _, ev := range rec.Events() {
			if ev.Kind == gobellim.EventGateEscalated && ev.Tool == "inner.write" {
				escalated = true
			}
			if ev.Kind == gobellim.EventApprovalGranted || ev.Kind == gobellim.EventApprovalRequested {
				t.Fatalf("nested approval event leaked to parent audit: %+v", ev)
			}
		}
		if !escalated {
			t.Fatalf("inner write did not escalate through Gate: %+v", rec.Events())
		}
	})

	t.Run("child model error leaves handler untouched and audit hides error text", func(t *testing.T) {
		var innerExecuted atomic.Int64
		model := p3ModelFunc(func(_ context.Context, req gobellim.Request) (gobellim.Response, error) {
			sys := p3SystemPrompt(req)
			switch {
			case strings.Contains(sys, "child-instruction"):
				return gobellim.Response{}, errors.New("child model boom-p3")
			case p3HasToolResult(req):
				return testkit.Reply(`{"answer":"parent-ok"}`), nil
			default:
				return testkit.Call("child.sub", p3Args{Query: "q"}), nil
			}
		})
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{p3ReadTool("inner.read", &innerExecuted)}, nil)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if innerExecuted.Load() != 0 {
			t.Fatalf("inner handler executed %d times after child model error, want 0", innerExecuted.Load())
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Executed || !strings.Contains(res.ToolCalls[0].Error, "child model boom-p3") {
			t.Fatalf("parent tool call = %+v, want child model error", res.ToolCalls)
		}
		if strings.Contains(p3AuditJSON(t, rec), "child model boom-p3") {
			t.Fatalf("audit leaked raw model error text: %s", p3AuditJSON(t, rec))
		}
	})

	t.Run("child Input error leaves handler untouched", func(t *testing.T) {
		var innerExecuted atomic.Int64
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{p3ReadTool("inner.read", &innerExecuted)}, nil)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(context.Context, gobellim.Principal, p3Args) (p3In, error) {
				return p3In{}, errors.New("input failed-p3")
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if innerExecuted.Load() != 0 || p3ModelCallsFor(model, "child-instruction") != 0 {
			t.Fatalf("child ran after Input error: handler=%d model=%d", innerExecuted.Load(), p3ModelCallsFor(model, "child-instruction"))
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Executed || !strings.Contains(res.ToolCalls[0].Error, "input failed-p3") {
			t.Fatalf("parent tool call = %+v, want Input error", res.ToolCalls)
		}
	})

	t.Run("panic in child handler propagates", func(t *testing.T) {
		var panics atomic.Int64
		panicTool := gobellim.Tool[p3InnerArgs, p3InnerResult]{
			Name: "inner.panic", Operation: gobellim.Read,
			Target: func(p gobellim.Principal, _ p3InnerArgs) gobellim.Resource {
				return gobellim.Resource{Type: "item", ID: "item-1", TenantID: p.Tenant}
			},
			Run: func(context.Context, gobellim.Principal, p3InnerArgs) (p3InnerResult, error) {
				panics.Add(1)
				panic("boom-p3")
			},
		}
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Call("inner.panic", p3InnerArgs{Query: "q"}),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{panicTool}, nil)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_, _ = parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		}()
		if fmt.Sprint(recovered) != "boom-p3" {
			t.Fatalf("recovered panic = %v, want boom-p3", recovered)
		}
		if panics.Load() != 1 {
			t.Fatalf("panic handler called %d times, want 1", panics.Load())
		}
		failed := 0
		for _, ev := range rec.Events() {
			if ev.Kind == gobellim.EventTaskFailed && ev.Error == "panic" {
				failed++
			}
		}
		if failed < 2 {
			t.Fatalf("panic audit events = %d, want child and parent failed: %+v", failed, rec.Events())
		}
	})
}

func TestP3SubagentCancellationAndDeadline(t *testing.T) {
	newChain := func(t *testing.T, model gobellim.Model, parentLimits, childLimits *gobellim.Limits, executed *atomic.Int64) *gobellim.Task[p3In, p3Out] {
		t.Helper()
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{p3ReadTool("inner.read", executed)}, childLimits)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, parentLimits)
		return parent
	}

	blocking := func() gobellim.Model {
		return p3ModelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
			if err := ctx.Err(); err != nil {
				return gobellim.Response{}, err
			}
			if strings.Contains(p3SystemPrompt(req), "child-instruction") {
				<-ctx.Done()
				return gobellim.Response{}, ctx.Err()
			}
			if p3HasToolResult(req) {
				return testkit.Reply(`{"answer":"never"}`), nil
			}
			return testkit.Call("child.sub", p3Args{Query: "q"}), nil
		})
	}

	t.Run("parent context deadline cancels child with huge wall time", func(t *testing.T) {
		var executed atomic.Int64
		huge := &gobellim.Limits{MaxWallTime: 10 * time.Second, MaxModelCalls: 10, MaxToolCalls: 10}
		parent := newChain(t, blocking(), &gobellim.Limits{MaxWallTime: 10 * time.Second}, huge, &executed)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		res, err := parent.Run(ctx, p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context deadline exceeded", err)
		}
		if res.Status != gobellim.TaskFailed {
			t.Fatalf("status = %v, want failed", res.Status)
		}
		if executed.Load() != 0 {
			t.Fatalf("handler executed %d times after deadline, want 0", executed.Load())
		}
	})

	t.Run("parent MaxWallTime cancels child with larger child limit", func(t *testing.T) {
		var executed atomic.Int64
		huge := &gobellim.Limits{MaxWallTime: 10 * time.Second, MaxModelCalls: 10, MaxToolCalls: 10}
		parent := newChain(t, blocking(), &gobellim.Limits{MaxWallTime: 60 * time.Millisecond}, huge, &executed)
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context deadline exceeded", err)
		}
		if res.Status != gobellim.TaskFailed {
			t.Fatalf("status = %v, want failed", res.Status)
		}
		if executed.Load() != 0 {
			t.Fatalf("handler executed %d times after wall time, want 0", executed.Load())
		}
	})

	t.Run("canceled context fails with no handler", func(t *testing.T) {
		var executed atomic.Int64
		parent := newChain(t, blocking(), nil, nil, &executed)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := parent.Run(ctx, p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context canceled", err)
		}
		if res.Status != gobellim.TaskFailed {
			t.Fatalf("status = %v, want failed", res.Status)
		}
		if executed.Load() != 0 {
			t.Fatalf("handler executed %d times after cancel, want 0", executed.Load())
		}
	})

	t.Run("cancel during child model stops before handler", func(t *testing.T) {
		var executed atomic.Int64
		ctx, cancel := context.WithCancel(context.Background())
		model := p3ModelFunc(func(ctx2 context.Context, req gobellim.Request) (gobellim.Response, error) {
			if err := ctx2.Err(); err != nil {
				return gobellim.Response{}, err
			}
			if strings.Contains(p3SystemPrompt(req), "child-instruction") {
				cancel()
				return testkit.Call("inner.read", p3InnerArgs{Query: "q"}), nil
			}
			if p3HasToolResult(req) {
				return testkit.Reply(`{"answer":"parent-ok"}`), nil
			}
			return testkit.Call("child.sub", p3Args{Query: "q"}), nil
		})
		parent := newChain(t, model, nil, nil, &executed)
		res, err := parent.Run(ctx, p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context canceled", err)
		}
		if res.Status != gobellim.TaskFailed {
			t.Fatalf("status = %v, want failed", res.Status)
		}
		if executed.Load() != 0 {
			t.Fatalf("handler executed %d times after cancel during child model, want 0", executed.Load())
		}
	})
}

func TestP3SubagentGateDecisionsDoNotInvokeHandlers(t *testing.T) {
	p := p3Principal()
	t.Run("unknown parent tool and denied parent authorizer", func(t *testing.T) {
		t.Run("unknown tool", func(t *testing.T) {
			model := testkit.NewFakeModel(
				testkit.Call("ghost.parent", p3Args{Query: "q"}),
				testkit.Reply(`{"answer":"parent-ok"}`),
			)
			rec := &testkit.Recorder{}
			e := p3Engine(t, model, testkit.AllowAll, rec, nil)
			parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", nil, nil)
			res, err := parent.Run(context.Background(), p, p3In{TenantID: p.Tenant, Query: "q"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != gobellim.TaskCompleted || len(res.ToolCalls) != 1 ||
				res.ToolCalls[0].Decision.Kind != gobellim.Deny || res.ToolCalls[0].Executed {
				t.Fatalf("result = %+v", res)
			}
			found := false
			for _, ev := range rec.Events() {
				if ev.Kind == gobellim.EventGateDenied && ev.Tool == "ghost.parent" {
					found = true
				}
			}
			if !found {
				t.Fatalf("unknown tool denial missing in audit: %+v", rec.Events())
			}
		})

		t.Run("authorizer deny", func(t *testing.T) {
			var inputCalls atomic.Int64
			model := testkit.NewFakeModel(
				testkit.Call("child.sub", p3Args{Query: "q"}),
				testkit.Reply(`{"answer":"parent-ok"}`),
			)
			rec := &testkit.Recorder{}
			authz := gobellim.AuthorizerFunc(func(context.Context, gobellim.Principal, string, gobellim.Resource) (bool, error) {
				return false, nil
			})
			e := p3Engine(t, model, authz, rec, nil)
			child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, nil)
			subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
				func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
					inputCalls.Add(1)
					return p3In{TenantID: p.Tenant, Query: a.Query}, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
			res, err := parent.Run(context.Background(), p, p3In{TenantID: p.Tenant, Query: "q"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != gobellim.TaskCompleted || inputCalls.Load() != 0 || p3ModelCallsFor(model, "child-instruction") != 0 {
				t.Fatalf("result=%+v inputCalls=%d childModel=%d", res, inputCalls.Load(), p3ModelCallsFor(model, "child-instruction"))
			}
			if len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Deny || res.ToolCalls[0].Executed {
				t.Fatalf("tool calls = %+v, want denied", res.ToolCalls)
			}
			found := false
			for _, ev := range rec.Events() {
				if ev.Kind == gobellim.EventGateDenied && ev.Tool == "child.sub" {
					found = true
				}
			}
			if !found {
				t.Fatalf("authorizer denial missing in audit: %+v", rec.Events())
			}
		})

		t.Run("authorizer error", func(t *testing.T) {
			var inputCalls atomic.Int64
			model := testkit.NewFakeModel(
				testkit.Call("child.sub", p3Args{Query: "q"}),
				testkit.Reply(`{"answer":"parent-ok"}`),
			)
			rec := &testkit.Recorder{}
			authz := gobellim.AuthorizerFunc(func(context.Context, gobellim.Principal, string, gobellim.Resource) (bool, error) {
				return false, errors.New("acl backend down")
			})
			e := p3Engine(t, model, authz, rec, nil)
			child := p3Task[p3In, p3Out](t, e, "child", "child-instruction", nil, nil)
			subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
				func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
					inputCalls.Add(1)
					return p3In{TenantID: p.Tenant, Query: a.Query}, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
			res, err := parent.Run(context.Background(), p, p3In{TenantID: p.Tenant, Query: "q"})
			if err != nil {
				t.Fatal(err)
			}
			if inputCalls.Load() != 0 || len(res.ToolCalls) != 1 || res.ToolCalls[0].Decision.Kind != gobellim.Deny {
				t.Fatalf("result=%+v inputCalls=%d", res, inputCalls.Load())
			}
			foundAuthzError := false
			for _, rule := range res.ToolCalls[0].Decision.RuleIDs {
				if rule == gobellim.RuleAuthzError {
					foundAuthzError = true
				}
			}
			if !foundAuthzError {
				t.Fatalf("rules = %v, want %s", res.ToolCalls[0].Decision.RuleIDs, gobellim.RuleAuthzError)
			}
			if strings.Contains(p3AuditJSON(t, rec), "acl backend down") {
				t.Fatalf("audit leaked authorizer error: %s", p3AuditJSON(t, rec))
			}
		})
	})

	t.Run("inner tool denied by Gate without executing", func(t *testing.T) {
		cases := []struct {
			name       string
			innerCall  gobellim.Response
			authzAllow func(string) (bool, error)
		}{
			{
				name:      "authorizer deny",
				innerCall: testkit.Call("inner.read", p3InnerArgs{Query: "q"}),
				authzAllow: func(permission string) (bool, error) {
					return permission == "tool:child.sub", nil
				},
			},
			{
				name:      "unknown inner tool",
				innerCall: testkit.Call("ghost.inner", p3Args{Query: "q"}),
				authzAllow: func(permission string) (bool, error) {
					return true, nil
				},
			},
			{
				name:      "invalid inner arguments",
				innerCall: testkit.Call("inner.read", map[string]string{"query": "q", "extra": "x"}),
				authzAllow: func(permission string) (bool, error) {
					return true, nil
				},
			},
			{
				name:      "ungrounded inner ground field",
				innerCall: testkit.Call("inner.order", map[string]string{"order_id": "ORD-9"}),
				authzAllow: func(permission string) (bool, error) {
					return true, nil
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var innerExecuted atomic.Int64
				model := testkit.NewFakeModel(
					testkit.Call("child.sub", p3Args{Query: "q"}),
					tc.innerCall,
					testkit.Reply(`{"answer":"child-after-denial"}`),
					testkit.Reply(`{"answer":"parent-ok"}`),
				)
				authz := gobellim.AuthorizerFunc(func(_ context.Context, _ gobellim.Principal, permission string, _ gobellim.Resource) (bool, error) {
					return tc.authzAllow(permission)
				})
				rec := &testkit.Recorder{}
				e := p3Engine(t, model, authz, rec, nil)
				innerRead := p3ReadTool("inner.read", &innerExecuted)
				innerOrder := gobellim.Tool[p3ArgsOrder, p3InnerResult]{
					Name: "inner.order", Operation: gobellim.Read,
					Target: func(p gobellim.Principal, a p3ArgsOrder) gobellim.Resource {
						return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
					},
					Run: func(context.Context, gobellim.Principal, p3ArgsOrder) (p3InnerResult, error) {
						innerExecuted.Add(1)
						return p3InnerResult{Hits: []string{"hit"}}, nil
					},
				}
				child := p3Task[p3ChildOrderIn, p3Out](t, e, "child", "child-instruction", []gobellim.ToolDef{innerRead, innerOrder}, nil)
				subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
					func(_ context.Context, p gobellim.Principal, a p3Args) (p3ChildOrderIn, error) {
						return p3ChildOrderIn{TenantID: p.Tenant, Query: a.Query, OrderID: "ORD-9"}, nil
					}))
				if err != nil {
					t.Fatal(err)
				}
				parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
				res, err := parent.Run(context.Background(), p, p3In{TenantID: "acme", Query: "q"})
				if err != nil {
					t.Fatal(err)
				}
				if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
					t.Fatalf("result = %+v", res)
				}
				if innerExecuted.Load() != 0 {
					t.Fatalf("inner handler executed %d times on denial, want 0", innerExecuted.Load())
				}
				denied := false
				for _, ev := range rec.Events() {
					if ev.Kind == gobellim.EventGateDenied && (ev.Tool == "inner.read" || ev.Tool == "inner.order" || ev.Tool == "ghost.inner") {
						denied = true
					}
				}
				if !denied {
					t.Fatalf("inner denial missing from audit: %+v", rec.Events())
				}
			})
		}
	})
}

func TestP3SubagentLabelsRedactionAndResolve(t *testing.T) {
	const secret = "TOP-SECRET-P3-4c2a"

	t.Run("trusted parent and child still yield Untrusted", func(t *testing.T) {
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Reply(`{"answer":"child-ok"}`),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		e := p3Engine(t, model, testkit.AllowAll, nil, nil)
		child := p3Task[p3ChildTrustedIn, p3Out](t, e, "child", "child-instruction", nil, nil)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3ChildTrustedIn, error) {
				return p3ChildTrustedIn{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3TrustedIn, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p3Principal(), p3TrustedIn{TenantID: "acme", Fixture: "A-1"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if res.Label.Integrity != gobellim.Untrusted {
			t.Fatalf("integrity = %s, want untrusted even with trusted inputs", res.Label.Integrity)
		}
	})

	t.Run("secret child output redacted from model and audit with sensitivity propagated", func(t *testing.T) {
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Reply(fmt.Sprintf(`{"secret":%q,"label":"ok"}`, secret)),
			testkit.Reply(`{"answer":"done"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		child := p3Task[p3In, p3SecretOut](t, e, "child", "child-instruction", nil, nil)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Label.Sensitivity != gobellim.Secret {
			t.Fatalf("result = %+v, want completed with secret sensitivity", res)
		}
		if res.Label.Integrity != gobellim.Untrusted {
			t.Fatalf("integrity = %s, want untrusted", res.Label.Integrity)
		}
		calls := model.Calls()
		if len(calls) != 3 {
			t.Fatalf("model calls = %d, want 3", len(calls))
		}
		last := calls[len(calls)-1]
		if len(last.Messages) == 0 {
			t.Fatal("parent model request has no messages")
		}
		toolMsg := last.Messages[len(last.Messages)-1]
		if toolMsg.Role != gobellim.RoleTool {
			t.Fatalf("last parent message is not a tool result: %+v", toolMsg)
		}
		if strings.Contains(toolMsg.Content, secret) {
			t.Fatalf("raw secret reached the parent model: %s", toolMsg.Content)
		}
		if !strings.Contains(toolMsg.Content, "<h") {
			t.Fatalf("secret was not masked into a handle: %s", toolMsg.Content)
		}
		if strings.Contains(p3JSON(t, calls), secret) {
			t.Fatalf("raw secret appears in model requests: %s", p3JSON(t, calls))
		}
		if strings.Contains(p3AuditJSON(t, rec), secret) {
			t.Fatalf("audit leaked secret: %s", p3AuditJSON(t, rec))
		}
	})

	t.Run("patterns child output masked and sensitivity propagated", func(t *testing.T) {
		const email = "user.p3@example.com"
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", p3Args{Query: "q"}),
			testkit.Reply(fmt.Sprintf(`{"contact":%q,"note":"ok"}`, email)),
			testkit.Reply(`{"answer":"done"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		child := p3Task[p3In, p3PatternsOut](t, e, "child", "child-instruction", nil, nil)
		subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
			func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
				return p3In{TenantID: p.Tenant, Query: a.Query}, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Label.Sensitivity < gobellim.Patterns {
			t.Fatalf("result = %+v, want sensitivity at least patterns", res)
		}
		calls := model.Calls()
		last := calls[len(calls)-1]
		toolMsg := last.Messages[len(last.Messages)-1]
		if strings.Contains(toolMsg.Content, email) || !strings.Contains(toolMsg.Content, "<h") {
			t.Fatalf("patterns result was not masked: %s", toolMsg.Content)
		}
		if strings.Contains(p3AuditJSON(t, rec), email) {
			t.Fatalf("audit leaked pattern value: %s", p3AuditJSON(t, rec))
		}
	})

	t.Run("parent nonresolve answer loses handle and resolve restores only minted handle", func(t *testing.T) {
		t.Run("non-resolve strips", func(t *testing.T) {
			model := testkit.NewFakeModel(
				testkit.Call("child.sub", p3Args{Query: "q"}),
				testkit.Reply(fmt.Sprintf(`{"secret":%q,"label":"ok"}`, secret)),
				testkit.Reply(`{"answer":"<h1>"}`),
			)
			e := p3Engine(t, model, testkit.AllowAll, nil, nil)
			child := p3Task[p3In, p3SecretOut](t, e, "child", "child-instruction", nil, nil)
			subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
				func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
					return p3In{TenantID: p.Tenant, Query: a.Query}, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			parent := p3Task[p3In, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
			res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Output.Answer != "" {
				t.Fatalf("non-resolve answer = %q, want handle stripped to empty", res.Output.Answer)
			}
		})

		t.Run("resolve restores minted handle only", func(t *testing.T) {
			model := testkit.NewFakeModel(
				testkit.Call("child.sub", p3Args{Query: "q"}),
				testkit.Reply(fmt.Sprintf(`{"secret":%q,"label":"ok"}`, secret)),
				testkit.Reply(`{"answer":"<h1>"}`),
			)
			e := p3Engine(t, model, testkit.AllowAll, nil, nil)
			child := p3Task[p3In, p3SecretOut](t, e, "child", "child-instruction", nil, nil)
			subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
				func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
					return p3In{TenantID: p.Tenant, Query: a.Query}, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			parent := p3Task[p3In, p3ResolveOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
			res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Output.Answer != secret {
				t.Fatalf("resolve answer = %q, want restored declared value", res.Output.Answer)
			}
		})

		t.Run("resolve strips unminted handle", func(t *testing.T) {
			model := testkit.NewFakeModel(
				testkit.Call("child.sub", p3Args{Query: "q"}),
				testkit.Reply(fmt.Sprintf(`{"secret":%q,"label":"ok"}`, secret)),
				testkit.Reply(`{"answer":"<h99>"}`),
			)
			e := p3Engine(t, model, testkit.AllowAll, nil, nil)
			child := p3Task[p3In, p3SecretOut](t, e, "child", "child-instruction", nil, nil)
			subTool, err := gobellim.NewSubagentTool(child, p3SubCfg("child.sub", gobellim.Compute,
				func(_ context.Context, p gobellim.Principal, a p3Args) (p3In, error) {
					return p3In{TenantID: p.Tenant, Query: a.Query}, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			parent := p3Task[p3In, p3ResolveOut](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
			res, err := parent.Run(context.Background(), p3Principal(), p3In{TenantID: "acme", Query: "q"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Output.Answer != "" {
				t.Fatalf("unminted resolve answer = %q, want empty", res.Output.Answer)
			}
		})
	})

	t.Run("parent secret arg resolves for child Input and follows child tags", func(t *testing.T) {
		const parentSecret = "PARENT-SECRET-P3-91bd"
		var gotToken string
		model := testkit.NewFakeModel(
			testkit.Call("child.sub", map[string]string{"token": "<h1>"}),
			testkit.Reply(`{"answer":"child-ok"}`),
			testkit.Reply(`{"answer":"parent-ok"}`),
		)
		rec := &testkit.Recorder{}
		e := p3Engine(t, model, testkit.AllowAll, rec, nil)
		child := p3Task[p3ChildSecretIn, p3Out](t, e, "child", "child-instruction", nil, nil)
		subCfg := gobellim.SubagentConfig[p3ArgsToken, p3ChildSecretIn]{
			Name: "child.sub", Operation: gobellim.Compute,
			Input: func(_ context.Context, p gobellim.Principal, a p3ArgsToken) (p3ChildSecretIn, error) {
				gotToken = a.Token
				return p3ChildSecretIn{TenantID: p.Tenant, Token: a.Token}, nil
			},
		}
		subTool, err := gobellim.NewSubagentTool(child, subCfg)
		if err != nil {
			t.Fatal(err)
		}
		parent := p3Task[p3TokenIn, p3Out](t, e, "parent", "parent-instruction", []gobellim.ToolDef{subTool}, nil)
		res, err := parent.Run(context.Background(), p3Principal(), p3TokenIn{TenantID: "acme", Token: parentSecret})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != gobellim.TaskCompleted || res.Output.Answer != "parent-ok" {
			t.Fatalf("result = %+v", res)
		}
		if gotToken != parentSecret {
			t.Fatalf("child Input token = %q, want resolved parent secret", gotToken)
		}
		if res.Label.Sensitivity != gobellim.Secret {
			t.Fatalf("parent label sensitivity = %s, want secret", res.Label.Sensitivity)
		}
		if strings.Contains(p3JSON(t, model.Calls()), parentSecret) {
			t.Fatalf("parent secret appeared in model requests: %s", p3JSON(t, model.Calls()))
		}
		if strings.Contains(p3AuditJSON(t, rec), parentSecret) {
			t.Fatalf("audit leaked parent secret: %s", p3AuditJSON(t, rec))
		}
		calls := model.Calls()
		childReq := calls[1]
		if !strings.Contains(p3TaskInput(childReq), "<h") {
			t.Fatalf("child model did not receive a handle for secret child input: %s", p3TaskInput(childReq))
		}
	})
}
