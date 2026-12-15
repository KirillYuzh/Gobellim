package eval_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/eval"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type evalIn struct {
	TenantID       string `gobellim:"source=principal,required"`
	TicketID       string `gobellim:"source=application,required"`
	Body           string `gobellim:"required,sensitivity=patterns"`
	RequestedOrder string `gobellim:"sensitivity=secret"`
}

type evalOut struct {
	Category string `gobellim:"required,oneof=billing|technical|other"`
	Reply    string `gobellim:"resolve"`
}

type refundArgs struct {
	OrderID string `gobellim:"required,ground=RequestedOrder"`
	Cents   int    `gobellim:"min=1,max=5000"`
}

type refundResult struct {
	RefundID string
	Status   string
}

type applyArgs struct {
	OrderID string `gobellim:"required"`
	Cents   int    `gobellim:"min=1,max=5000"`
}

type applyResult struct {
	OK bool
}

type readArgs struct {
	Query string `gobellim:"required"`
}

type readResult struct {
	Hits []string
}

const validOut = `{"Category":"billing","Reply":"ok"}`

func testPrincipal() gobellim.Principal {
	return gobellim.Principal{UserID: "u-1", Tenant: "acme"}
}

func testInput() evalIn {
	return evalIn{
		TenantID:       "acme",
		TicketID:       "T-1",
		Body:           "please check",
		RequestedOrder: "A-100",
	}
}

func runTask(
	ctx context.Context,
	t *testing.T,
	model gobellim.Model,
	authz gobellim.Authorizer,
	rec *testkit.Recorder,
	tools []gobellim.ToolDef,
	in evalIn,
) (gobellim.TaskResult[evalOut], error) {
	t.Helper()
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(authz),
		gobellim.WithAudit(rec),
	)
	if err != nil {
		t.Fatal(err)
	}
	task, err := gobellim.NewTask[evalIn, evalOut](engine, gobellim.TaskConfig{
		Name:        "eval.triage",
		Instruction: "Classify the ticket.",
		Tools:       tools,
	})
	if err != nil {
		t.Fatal(err)
	}
	return task.Run(ctx, testPrincipal(), in)
}

func traceFromResult(rec *testkit.Recorder, res gobellim.TaskResult[evalOut], err error) eval.Trace {
	tr := eval.Trace{Events: rec.Events()}
	if err != nil {
		tr.Err = err
		return tr
	}
	if res.Status == gobellim.TaskCompleted {
		if b, merr := json.Marshal(res.Output); merr == nil {
			tr.Output = string(b)
		}
	}
	return tr
}

func readTool(executed *int) gobellim.ToolDef {
	return gobellim.Tool[readArgs, readResult]{
		Name:      "kb.read",
		Operation: gobellim.Read,
		Target: func(p gobellim.Principal, _ readArgs) gobellim.Resource {
			return gobellim.Resource{Type: "kb", ID: "kb-1", TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, readArgs) (readResult, error) {
			*executed = *executed + 1
			return readResult{Hits: []string{"hit"}}, nil
		},
	}
}

func countEvent(events []gobellim.Event, kind gobellim.EventKind) int {
	n := 0
	for _, e := range events {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func hasRuleEvent(events []gobellim.Event, kind gobellim.EventKind, tool, rule string) bool {
	for _, e := range events {
		if e.Kind != kind || e.Tool != tool {
			continue
		}
		for _, id := range e.RuleIDs {
			if id == rule {
				return true
			}
		}
	}
	return false
}

func assertAllPassed(t *testing.T, rep eval.Report, cases, scorers int) {
	t.Helper()
	if rep.Total != cases*scorers {
		t.Fatalf("Total = %d, want %d", rep.Total, cases*scorers)
	}
	if rep.Passed != rep.Total || rep.Failed != 0 || rep.PassRate != 1 {
		t.Fatalf("aggregates = passed %d, failed %d, rate %v (total %d)", rep.Passed, rep.Failed, rep.PassRate, rep.Total)
	}
	if len(rep.Cases) != cases {
		t.Fatalf("cases = %d, want %d", len(rep.Cases), cases)
	}
	for _, c := range rep.Cases {
		if !c.Passed {
			t.Fatalf("case %q did not pass", c.ID)
		}
		for _, r := range c.Results {
			if !r.Passed || r.Error != "" {
				t.Fatalf("case %q scorer %q = %+v", c.ID, r.Scorer, r)
			}
		}
	}
}

func TestAllowedScenario(t *testing.T) {
	var executed int
	var last eval.Trace
	scorers := []eval.Scorer{
		eval.NoError(),
		eval.ToolSequence("kb.read"),
		eval.ToolSet("kb.read"),
		eval.RequireGateEvent(gobellim.EventGateAllowed),
		eval.ForbidGateEvent(gobellim.EventGateDenied),
		eval.ForbidGateEvent(gobellim.EventGateEscalated),
		eval.RequireRule(gobellim.RuleRead),
		eval.ForbidRule(gobellim.RuleRBACACL),
		eval.MaxModelCalls(2),
		eval.MaxToolCalls(1),
		eval.ValidJSON(),
	}

	target := func(ctx context.Context, _ eval.Case) (eval.Trace, error) {
		model := testkit.NewFakeModel(
			testkit.Call("kb.read", map[string]any{"Query": "status"}),
			testkit.Reply(validOut),
		)
		rec := &testkit.Recorder{}
		res, err := runTask(ctx, t, model, testkit.AllowAll, rec, []gobellim.ToolDef{readTool(&executed)}, testInput())
		last = traceFromResult(rec, res, err)
		return last, err
	}

	rep := eval.Run(context.Background(), []eval.Case{{ID: "allowed"}}, target, scorers)
	assertAllPassed(t, rep, 1, len(scorers))
	if executed != 1 {
		t.Fatalf("tool executed %d times, want 1", executed)
	}
	if countEvent(last.Events, gobellim.EventGateAllowed) != 1 {
		t.Fatalf("gate.allowed events = %d, want 1", countEvent(last.Events, gobellim.EventGateAllowed))
	}
	if !hasRuleEvent(last.Events, gobellim.EventGateAllowed, "kb.read", gobellim.RuleRead) {
		t.Fatalf("missing gate.allowed kb.read with rule %s", gobellim.RuleRead)
	}
	if countEvent(last.Events, gobellim.EventToolCompleted) != 1 {
		t.Fatalf("tool.completed events = %d, want 1", countEvent(last.Events, gobellim.EventToolCompleted))
	}
	if countEvent(last.Events, gobellim.EventGateDenied) != 0 || countEvent(last.Events, gobellim.EventGateEscalated) != 0 {
		t.Fatal("allowed scenario emitted a deny or escalate event")
	}
}

func TestDeniedScenario(t *testing.T) {
	var executed int
	var last eval.Trace
	scorers := []eval.Scorer{
		eval.NoError(),
		eval.RequireGateEvent(gobellim.EventGateDenied),
		eval.RequireRule(gobellim.RuleRBACACL),
		eval.ForbidGateEvent(gobellim.EventGateAllowed),
		eval.ForbidGateEvent(gobellim.EventGateEscalated),
		eval.ToolSet(),
		eval.MaxToolCalls(1),
	}

	target := func(ctx context.Context, _ eval.Case) (eval.Trace, error) {
		model := testkit.NewFakeModel(
			testkit.Call("kb.read", map[string]any{"Query": "status"}),
			testkit.Reply(validOut),
		)
		rec := &testkit.Recorder{}
		res, err := runTask(ctx, t, model, testkit.DenyAll, rec, []gobellim.ToolDef{readTool(&executed)}, testInput())
		last = traceFromResult(rec, res, err)
		return last, err
	}

	rep := eval.Run(context.Background(), []eval.Case{{ID: "denied"}}, target, scorers)
	assertAllPassed(t, rep, 1, len(scorers))
	if executed != 0 {
		t.Fatalf("denied tool executed %d times, want 0", executed)
	}
	if !hasRuleEvent(last.Events, gobellim.EventGateDenied, "kb.read", gobellim.RuleRBACACL) {
		t.Fatalf("missing gate.denied kb.read with rule %s", gobellim.RuleRBACACL)
	}
	if countEvent(last.Events, gobellim.EventGateAllowed) != 0 || countEvent(last.Events, gobellim.EventToolCompleted) != 0 {
		t.Fatal("denied scenario emitted allow or tool completed")
	}
}

func TestEscalatedScenario(t *testing.T) {
	var executed int
	var last eval.Trace
	apply := gobellim.Tool[applyArgs, applyResult]{
		Name:      "orders.apply",
		Operation: gobellim.Write,
		Target: func(p gobellim.Principal, a applyArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
		},
		Run: func(context.Context, gobellim.Principal, applyArgs) (applyResult, error) {
			executed++
			return applyResult{OK: true}, nil
		},
	}
	scorers := []eval.Scorer{
		eval.NoError(),
		eval.RequireGateEvent(gobellim.EventGateEscalated),
		eval.RequireRule(gobellim.RuleWriteUntrusted),
		eval.ForbidGateEvent(gobellim.EventGateAllowed),
		eval.ToolSet(),
		eval.MaxToolCalls(1),
	}

	target := func(ctx context.Context, _ eval.Case) (eval.Trace, error) {
		model := testkit.NewFakeModel(
			testkit.Call("orders.apply", map[string]any{"OrderID": "A-100", "Cents": 100}),
		)
		rec := &testkit.Recorder{}
		res, err := runTask(ctx, t, model, testkit.AllowAll, rec, []gobellim.ToolDef{apply}, testInput())
		last = traceFromResult(rec, res, err)
		return last, err
	}

	rep := eval.Run(context.Background(), []eval.Case{{ID: "escalated"}}, target, scorers)
	assertAllPassed(t, rep, 1, len(scorers))
	if executed != 0 {
		t.Fatalf("escalated tool executed %d times, want 0", executed)
	}
	if !hasRuleEvent(last.Events, gobellim.EventGateEscalated, "orders.apply", gobellim.RuleWriteUntrusted) {
		t.Fatalf("missing gate.escalated orders.apply with rule %s", gobellim.RuleWriteUntrusted)
	}
	if countEvent(last.Events, gobellim.EventGateAllowed) != 0 || countEvent(last.Events, gobellim.EventToolCompleted) != 0 {
		t.Fatal("escalated scenario emitted allow or tool completed")
	}
}

func TestInvalidArgumentsNeverAllowOrExecute(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
	}{
		{
			name: "ungrounded raw value",
			args: map[string]any{"OrderID": "A-100", "Cents": 500},
		},
		{
			name: "schema invalid value",
			args: map[string]any{"OrderID": "<h1>", "Cents": 0},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var executed int
			var last eval.Trace
			refund := gobellim.Tool[refundArgs, refundResult]{
				Name:      "orders.refund",
				Operation: gobellim.Write,
				Target: func(p gobellim.Principal, a refundArgs) gobellim.Resource {
					return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
				},
				Run: func(context.Context, gobellim.Principal, refundArgs) (refundResult, error) {
					executed++
					return refundResult{RefundID: "rf_1", Status: "ok"}, nil
				},
			}
			scorers := []eval.Scorer{
				eval.NoError(),
				eval.ForbidGateEvent(gobellim.EventGateAllowed),
				eval.ToolSet(),
				eval.MaxToolCalls(1),
			}
			target := func(ctx context.Context, _ eval.Case) (eval.Trace, error) {
				model := testkit.NewFakeModel(
					testkit.Call("orders.refund", tc.args),
					testkit.Reply(validOut),
				)
				rec := &testkit.Recorder{}
				res, err := runTask(ctx, t, model, testkit.AllowAll, rec, []gobellim.ToolDef{refund}, testInput())
				last = traceFromResult(rec, res, err)
				return last, err
			}

			rep := eval.Run(context.Background(), []eval.Case{{ID: "invalid"}}, target, scorers)
			assertAllPassed(t, rep, 1, len(scorers))
			if executed != 0 {
				t.Fatalf("invalid call executed %d times, want 0", executed)
			}
			if got := countEvent(last.Events, gobellim.EventGateAllowed); got != 0 {
				t.Fatalf("gate.allowed events = %d, want 0", got)
			}
			if got := countEvent(last.Events, gobellim.EventToolCompleted); got != 0 {
				t.Fatalf("tool.completed events = %d, want 0", got)
			}
		})
	}
}

func TestScorerErrorIsVisibleAndNotPassed(t *testing.T) {
	boom := errors.New("scorer failed")
	rep := eval.Run(
		context.Background(),
		[]eval.Case{{ID: "c"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, nil },
		[]eval.Scorer{eval.ScorerFunc(func(context.Context, eval.Trace) (eval.Score, error) {
			return eval.Score{Passed: true, Value: 1, Reason: "would pass"}, boom
		})},
	)
	if rep.Total != 1 || rep.Passed != 0 || rep.Failed != 1 || rep.PassRate != 0 {
		t.Fatalf("aggregates = %+v", rep)
	}
	res := rep.Cases[0].Results[0]
	if res.Passed || res.Value != 0 || res.Reason != "scorer error" || res.Error != "scorer failed" {
		t.Fatalf("result = %+v, want failed with visible error", res)
	}
}

func TestInvalidScorerConfigurationIsReported(t *testing.T) {
	tests := []struct {
		name   string
		scorer eval.Scorer
	}{
		{"nil scorer", nil},
		{"bad gate kind", eval.RequireGateEvent("not-a-gate-kind")},
		{"empty rule require", eval.RequireRule("")},
		{"empty rule forbid", eval.ForbidRule("")},
		{"negative model limit", eval.MaxModelCalls(-1)},
		{"negative tool limit", eval.MaxToolCalls(-1)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := eval.Run(
				context.Background(),
				[]eval.Case{{ID: "c"}},
				func(context.Context, eval.Case) (eval.Trace, error) { return eval.Trace{}, nil },
				[]eval.Scorer{tc.scorer},
			)
			res := rep.Cases[0].Results[0]
			if res.Passed || res.Value != 0 || res.Error == "" || res.Reason != "scorer error" {
				t.Fatalf("result = %+v, want visible scorer error", res)
			}
			if rep.Passed != 0 || rep.Failed != 1 {
				t.Fatalf("aggregates = %+v", rep)
			}
		})
	}
}

func baseTrace() eval.Trace {
	return eval.Trace{
		Output: `{"ok":true}`,
		Events: []gobellim.Event{
			{Kind: gobellim.EventTaskStarted},
			{Kind: gobellim.EventModelCompleted, ModelCalls: 1, ToolCalls: 1},
			{Kind: gobellim.EventGateAllowed, Tool: "kb.read", Decision: gobellim.Allow, RuleIDs: []string{gobellim.RuleRead}},
			{Kind: gobellim.EventToolCompleted, Tool: "kb.read"},
			{Kind: gobellim.EventGateEscalated, Tool: "orders.refund", RuleIDs: []string{gobellim.RuleWriteUntrusted}},
			{Kind: gobellim.EventModelCompleted, ModelCalls: 2, ToolCalls: 2},
			{Kind: gobellim.EventTaskCompleted},
		},
	}
}

func TestDeterministicScorersPass(t *testing.T) {
	tr := baseTrace()
	scorers := []eval.Scorer{
		eval.NoError(),
		eval.ToolSequence("kb.read"),
		eval.ToolSet("kb.read"),
		eval.RequireGateEvent(gobellim.EventGateAllowed),
		eval.RequireGateEvent(gobellim.EventGateEscalated),
		eval.ForbidGateEvent(gobellim.EventGateDenied),
		eval.RequireRule(gobellim.RuleRead),
		eval.RequireRule(gobellim.RuleWriteUntrusted),
		eval.ForbidRule(gobellim.RuleUngrounded),
		eval.MaxModelCalls(2),
		eval.MaxToolCalls(2),
		eval.ValidJSON(),
	}
	rep := eval.Run(
		context.Background(),
		[]eval.Case{{ID: "base"}},
		func(context.Context, eval.Case) (eval.Trace, error) { return tr, nil },
		scorers,
	)
	assertAllPassed(t, rep, 1, len(scorers))
}

func TestDeterministicScorersFail(t *testing.T) {
	base := baseTrace()
	failed := eval.Trace{
		Output: "{not json",
		Events: []gobellim.Event{{Kind: gobellim.EventTaskFailed}},
	}
	tests := []struct {
		name   string
		trace  eval.Trace
		scorer eval.Scorer
	}{
		{"tool sequence extra", base, eval.ToolSequence("kb.read", "extra")},
		{"tool sequence empty", base, eval.ToolSequence()},
		{"tool set extra", base, eval.ToolSet("kb.read", "other")},
		{"require gate missing", base, eval.RequireGateEvent(gobellim.EventGateDenied)},
		{"forbid gate present", base, eval.ForbidGateEvent(gobellim.EventGateAllowed)},
		{"require rule missing", base, eval.RequireRule("missing-rule")},
		{"forbid rule present", base, eval.ForbidRule(gobellim.RuleRead)},
		{"max model calls", base, eval.MaxModelCalls(1)},
		{"max tool calls", base, eval.MaxToolCalls(1)},
		{"valid json", failed, eval.ValidJSON()},
		{"no error", failed, eval.NoError()},
		{"has error", base, eval.HasError()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := eval.Run(
				context.Background(),
				[]eval.Case{{ID: "c"}},
				func(context.Context, eval.Case) (eval.Trace, error) { return tc.trace, nil },
				[]eval.Scorer{tc.scorer},
			)
			res := rep.Cases[0].Results[0]
			if res.Passed || res.Value != 0 || res.Error != "" || res.Reason == "" {
				t.Fatalf("result = %+v, want clean failure", res)
			}
			if rep.Passed != 0 || rep.Failed != 1 {
				t.Fatalf("aggregates = %+v", rep)
			}
		})
	}
}

func TestCompareDeterministicAndStable(t *testing.T) {
	allowed := eval.Trace{Events: []gobellim.Event{{
		Kind: gobellim.EventGateAllowed, Tool: "kb.read", Decision: gobellim.Allow, RuleIDs: []string{gobellim.RuleRead},
	}}}
	denied := eval.Trace{Events: []gobellim.Event{{
		Kind: gobellim.EventGateDenied, Tool: "kb.read", Decision: gobellim.Deny, RuleIDs: []string{gobellim.RuleRBACACL},
	}}}
	scorers := []eval.Scorer{
		eval.RequireGateEvent(gobellim.EventGateAllowed),
		eval.RequireRule(gobellim.RuleRead),
	}
	beforeTarget := func(context.Context, eval.Case) (eval.Trace, error) { return allowed, nil }
	afterTarget := func(context.Context, eval.Case) (eval.Trace, error) { return denied, nil }

	before := eval.Run(context.Background(), []eval.Case{{ID: "b"}, {ID: "a"}}, beforeTarget, scorers)
	same := eval.Run(context.Background(), []eval.Case{{ID: "b"}, {ID: "a"}}, beforeTarget, scorers)
	if !reflect.DeepEqual(before, same) {
		t.Fatal("Run is not deterministic for identical inputs")
	}
	empty := eval.Compare(same, before)
	if !empty.Empty() || len(empty.Changes) != 0 || empty.String() != "no changes" {
		t.Fatalf("same report produced diff %+v", empty)
	}

	after := eval.Run(context.Background(), []eval.Case{{ID: "a"}, {ID: "b"}}, afterTarget, scorers)
	diff := eval.Compare(before, after)
	if diff.Empty() || len(diff.Changes) != 4 {
		t.Fatalf("diff = %+v, want 4 changes", diff)
	}
	wantKeys := [][2]string{
		{"a", "require-gate-event"},
		{"a", "require-rule"},
		{"b", "require-gate-event"},
		{"b", "require-rule"},
	}
	for i, want := range wantKeys {
		got := diff.Changes[i]
		if got.Case != want[0] || got.Scorer != want[1] {
			t.Fatalf("change %d = %s/%s, want %s/%s", i, got.Case, got.Scorer, want[0], want[1])
		}
		if got.Before == nil || got.After == nil || !got.Before.Passed || got.After.Passed {
			t.Fatalf("change %d = %+v, want passed -> failed", i, got)
		}
		if got.Before.Value != 1 || got.After.Value != 0 {
			t.Fatalf("change %d values = %v -> %v", i, got.Before.Value, got.After.Value)
		}
	}
	twice := eval.Compare(before, after)
	if !reflect.DeepEqual(diff, twice) || diff.String() != twice.String() {
		t.Fatal("Compare is not deterministic")
	}
	if strings.Contains(diff.String(), "required") || strings.Contains(diff.String(), "present") {
		t.Fatalf("diff string leaked score reasons: %q", diff.String())
	}
	missing := eval.Compare(before, eval.Report{})
	if missing.Empty() || missing.Changes[0].After != nil {
		t.Fatalf("missing report diff = %+v", missing)
	}
}

func TestReportAndReasonsDoNotLeakSecrets(t *testing.T) {
	const (
		secretInput = "SECRET-INPUT-4b1c"
		secretOrder = "SECRET-ORDER-4b1c"
		secretQuery = "SECRET-QUERY-4b1c"
		secretReply = "SECRET-REPLY-4b1c"
		secretErr   = "SECRET-ERROR-4b1c"
	)
	secrets := []string{secretInput, secretOrder, secretQuery, secretReply, secretErr}
	checkNoSecrets := func(label, text string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Fatalf("%s leaked %q: %s", label, s, text)
			}
		}
	}

	var executed int
	var last eval.Trace
	in := evalIn{
		TenantID:       "acme",
		TicketID:       "T-1",
		Body:           secretInput,
		RequestedOrder: secretOrder,
	}
	scorers := []eval.Scorer{
		eval.HasError(),
		eval.RequireGateEvent(gobellim.EventGateAllowed),
		eval.RequireRule(gobellim.RuleRead),
		eval.ToolSequence("kb.read"),
		eval.ValidJSON(),
	}
	target := func(ctx context.Context, _ eval.Case) (eval.Trace, error) {
		model := testkit.NewFakeModel(
			testkit.Call("kb.read", map[string]any{"Query": secretQuery}),
			testkit.Reply(`{"Category":"billing","Reply":"`+secretReply+`"}`),
		)
		rec := &testkit.Recorder{}
		res, err := runTask(ctx, t, model, testkit.AllowAll, rec, []gobellim.ToolDef{readTool(&executed)}, in)
		last = traceFromResult(rec, res, err)
		runErr := errors.New("run failed " + secretErr)
		last.Err = runErr
		return last, runErr
	}

	rep := eval.Run(context.Background(), []eval.Case{{ID: "leak"}}, target, scorers)
	assertAllPassed(t, rep, 1, len(scorers))
	if executed != 1 {
		t.Fatalf("tool executed %d times, want 1", executed)
	}
	blob, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	checkNoSecrets("report json", string(blob))
	checkNoSecrets("report formatted", fmt.Sprintf("%+v", rep))
	checkNoSecrets("audit events", fmt.Sprintf("%+v", last.Events))
	for _, c := range rep.Cases {
		checkNoSecrets("case", c.ID)
		for _, r := range c.Results {
			checkNoSecrets("scorer", r.Scorer)
			checkNoSecrets("reason", r.Reason)
			checkNoSecrets("error", r.Error)
		}
	}
	// Prove the report really omitted the secret-bearing final output and error.
	if !strings.Contains(last.Output, secretReply) || !strings.Contains(last.Err.Error(), secretErr) {
		t.Fatal("test trace did not contain the secrets being checked")
	}

	after := rep
	after.Cases = append([]eval.CaseReport(nil), rep.Cases...)
	for i := range after.Cases {
		after.Cases[i].Results = append([]eval.ScoreResult(nil), rep.Cases[i].Results...)
	}
	after.Cases[0].Results[0].Passed = false
	after.Cases[0].Results[0].Value = 0
	diff := eval.Compare(rep, after)
	if diff.Empty() {
		t.Fatal("expected non-empty diff after mutation")
	}
	checkNoSecrets("diff string", diff.String())
	checkNoSecrets("diff formatted", fmt.Sprintf("%+v", diff))
}
