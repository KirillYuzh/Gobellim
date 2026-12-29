# Gobellim

**[English](README.md) · [Русский](README.ru.md)**

![Go](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

![Gobellim](./site/public/gobellim-compact-white.svg)

Gobellim is a Go library: the execution and policy layer for one LLM use case
inside an existing Go service.

## Install

```sh
go get github.com/KirillYuzh/Gobellim
```

## One handler, made safe

An ordinary HTTP handler calls your LLM client directly:

```go
func (h *Handler) Chat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	answer, err := h.llm.Complete(r.Context(), req.Prompt)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]string{"answer": answer})
}
```

The same handler with Gobellim:

```diff
 func (h *Handler) Chat(w http.ResponseWriter, r *http.Request) {
     var req chatRequest
     if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
         http.Error(w, err.Error(), http.StatusBadRequest)
         return
     }
-    answer, err := h.llm.Complete(r.Context(), req.Prompt)
+    res, err := h.task.Run(r.Context(), h.principal(r), TicketInput{
+        TenantID: principalFromRequest(r).Tenant,
+        TicketID: req.TicketID,
+        Body:     req.Prompt,
+    })
     if err != nil {
         http.Error(w, err.Error(), http.StatusBadGateway)
         return
     }
-    writeJSON(w, map[string]string{"answer": answer})
+    if res.Status == gobellim.TaskApprovalRequired {
+        // res.Pending is the escalated action. Nothing was executed.
+        writeJSON(w, map[string]any{"status": "approval_required", "action": res.Pending.Card})
+        return
+    }
+    writeJSON(w, map[string]string{"answer": res.Output.Reply})
 }
```

The handler keeps its `ctx`, its tooling and its business functions. Gobellim
adds one place where every model-initiated call is decided, and one place where
an approval resumes it.

## What Gobellim adds

```mermaid
flowchart LR
    H["your handler"] --> P["Principal"]
    P --> T["Task: typed input<br/>labels, handles, limits"]
    T --> M["model proposes<br/>output or tool call"]
    M --> G{"Gate"}
    G -->|"tenant · grounding · Authorizer · Validate · operation"| A["Allow"]
    G --> D["Deny"]
    G --> E["Escalate"]
    A --> X["your tool handler"]
    X --> R["masked result<br/>back to the model"]
    E --> C["PendingAction<br/>digest · nonce · expiry"]
    C -->|"approver accepts"| EA["ExecuteApproved<br/>Gate re-runs"]
    EA --> X
    G --> AU["audit: labels and digests"]
```

- **Gate.** Every model-initiated tool call is decided in [`gate.go`](./gate.go):
  tenant binding, grounding, your `Authorizer`, `Tool.Validate`, then the
  operation ceiling. Unknown tool, invalid arguments, authorizer error, tenant
  mismatch and an ungrounded argument are `Deny`.
- **Labels and handles.** Inputs carry integrity and sensitivity labels. Secrets
  and detected PII become `<hN>` handles ([`handles.go`](./handles.go),
  [`redact.go`](./redact.go)); `ground` accepts only a handle minted for the
  declared input field. Labels only worsen, so free model text stays `Derived`.
- **Approvals.** `PendingAction` is single-use and HMAC-bound to the issuing
  engine. The nonce is claimed before the handler runs, so a crash loses the
  approval instead of executing it twice. The approver sees a masked card;
  `ExecuteApproved` re-checks tenant binding, RBAC/ACL, `Validate` and the
  argument digest. The operation ceiling is the only check an approval replaces.
- **Workflow.** `flow` adds steps, branches, bounded loops, parallel branches and
  approval boundaries. With `WithRunStore` it checkpoints every step under a
  lease, and `Continue` recovers a run after a crash.
- **Audit and streaming.** `Sink` receives labels, digests, decisions, latency
  and token counts, never prompt text or raw arguments. `Task.RunStream` consumes
  an optional `StreamingModel`; partial tool calls never execute.

## Quickstart

```go
type TicketInput struct {
	TenantID string `gobellim:"source=principal,required"`
	TicketID string `gobellim:"source=application,required"`
	Body     string `gobellim:"required,sensitivity=patterns"`
	OrderID  string `gobellim:"sensitivity=secret"`
}

type TriageOutput struct {
	Category string `gobellim:"required,oneof=billing|technical|other"`
	Reply    string `gobellim:"resolve"`
}

type RefundArgs struct {
	OrderID string `gobellim:"required,ground"`
	Cents   int    `gobellim:"min=1,max=5000"`
}

type RefundResult struct {
	RefundID string
	Status   string
}

refund := gobellim.Tool[RefundArgs, RefundResult]{
	Name:       "orders.refund",
	Operation:  gobellim.Write, // required: the zero value is rejected
	Permission: "orders:refund",
	Target: func(p gobellim.Principal, a RefundArgs) gobellim.Resource {
		return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
	},
	Validate: validateRefundAgainstBusinessRules,
	Run: func(ctx context.Context, p gobellim.Principal, a RefundArgs) (RefundResult, error) {
		return orders.Refund(ctx, p.Tenant, a.OrderID, a.Cents)
	},
}

engine, err := gobellim.New(
	gobellim.WithModel(model),               // your adapter; see plugins/model/gigachat
	gobellim.WithAuthorizer(existing),       // your RBAC/ACL
	gobellim.WithAudit(gobellim.SlogSink{}), // required; or plugins/audit/langfuse
	gobellim.WithLimits(gobellim.Limits{
		MaxInputBytes:  32 << 10,
		MaxOutputBytes: 16 << 10,
		MaxToolCalls:   3,
	}),
)
if err != nil {
	return err
}

task, err := gobellim.NewTask[TicketInput, TriageOutput](engine, gobellim.TaskConfig{
	Name:        "ticket.triage",
	Instruction: "Classify the ticket and propose a reply.",
	Tools:       []gobellim.ToolDef{refund},
})
if err != nil {
	return err
}

res, err := task.Run(ctx, principalFromRequest(r), in)
if err != nil {
	return err
}
if res.Status == gobellim.TaskApprovalRequired {
	// Keep res.Pending on the server. After an approver accepts:
	//   out, rec, err := task.ExecuteApproved(ctx, requester, approver, res.Pending)
}
```

`gobellim.New` requires a model, an authorizer and an audit sink; a missing one
is `ErrInvalidConfig`. Budgets can be tightened per task with
`TaskConfig.Limits`, where a zero field inherits the engine value. The snippet
above is compiled by `Example` in [`example_test.go`](./example_test.go).

## Flow

`flow` wraps the same Gate and approval logic in a multi-step workflow:

```go
type RefundCase struct {
	OrderID string
	Pending *gobellim.PendingAction
}

wf, err := flow.FromEngine[RefundCase](engine, "refund")
wf.Step("propose", proposeRefund).
	ApproveTask("manager", task, flow.ApproveTaskConfig[RefundCase]{
		Pending:          func(s RefundCase) *gobellim.PendingAction { return s.Pending },
		Permission:       "refund:approve",
		ActionPermission: "orders:refund",
		FourEyes:         true,
	}).
	Step("notify", notifyCustomer)

res, err := wf.Run(ctx, requester, RefundCase{})
// res.Status == flow.Suspended; store res.Suspension and res.State server-side.
out, err := wf.Resume(ctx, approver, *res.Suspension, res.State, flow.VerdictApprove)
```

`ApproveTask` takes the card, digest and resolved arguments from
`PendingAction`, so the approver decides on the action that will run. `Resume`
checks the tenant, expiry, workflow version, step id, the approver's permission,
four-eyes, the requester's action permission, the recomputed digest and an
atomic claim. A rejection claims the nonce too, so a "no" cannot be replayed as
a "yes".

Add `flow.WithRunStore(store, ttl)` to checkpoint every step under a lease with
a fencing token. `wf.Continue(ctx, requester, runID)` resumes after a crash
between steps without claiming the approval again.

## Guarantees and non-goals

Guaranteed when the integration is correct:

- a model tool call cannot reach a handler without the Gate;
- free model text never becomes `Trusted` through a schema, a paraphrase or a
  passing validator;
- an approval is bound to the action it showed, re-checks tenant, ACL and
  `Validate`, runs once, and is rejected when the engine did not issue it;
- `Out` resolves handles this run minted only in fields tagged `resolve`;
  everywhere else the tokens are dropped;
- audit events carry labels and digests, and an unfinished run is `task.failed`;
- a completed answer carries `TaskResult.Label`, and `TaskConfig.Egress` can
  refuse it with `ErrEgressDenied`.

Not guaranteed:

- exactly-once for an external side effect: a shared `Store` gives a single-use
  claim, and idempotency belongs to the provider;
- redaction inside an untagged map or a self-marshalling type in a tool result;
- that the model produces no harmful or false text;
- cross-replica single-use resume without a shared `Store`;
- durable recovery of an arbitrary Go function;
- retrieval/RAG and per-reader data ACL. The application filters documents before
  it calls `Task`.

## Documentation

- [`DESIGN.md`](./DESIGN.md): the specification.
- [`docs/README.md`](./docs/README.md): concepts, guides and reference.
- [Production guide](./docs/guides/production.md): topology, wiring, approvals,
  failure modes and upgrade notes.
- `examples/`: local Docker Compose playground and RAG lab (not tracked in git).
- Model adapters: [`plugins/model/gigachat`](./plugins/model/gigachat),
  [`plugins/model/openai`](./plugins/model/openai),
  [`plugins/model/anthropic`](./plugins/model/anthropic).
- Audit sinks: [`plugins/audit/langfuse`](./plugins/audit/langfuse),
  [`plugins/audit/otel`](./plugins/audit/otel).
- [`plugins/mcp/client`](./plugins/mcp/client): MCP Streamable HTTP client.

## Contributing

Gobellim accepts issues, forks and pull requests. Start with
[CONTRIBUTING.md](.github/CONTRIBUTING.md). Report vulnerabilities through
[SECURITY.md](SECURITY.md).

## License

[`MIT`](LICENSE)
