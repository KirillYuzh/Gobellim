# AGENTS.md

This repository is **gobellim**: a small in-process execution and policy layer
around an LLM. The specification is `DESIGN.md`. The `docs/` tree is the how-to
layer and must match the current code; if code and `DESIGN.md` disagree, fix both.

## Read order

1. `DESIGN.md` — threat model, invariants, API, workflow, roadmap.
2. `README.md` — install, quickstart, the one call path.
3. `docs/README.md` — task recipes.
4. `examples/README.md` — local Docker Compose scenarios (not tracked in git).

## Rail checks and protocols

- Before handing off, run `make verify` and show the tail of its output. It
  checks every Go module: format, build, vet, test, lint when available.
- Protocols: `docs/agent/PLAN_PROTOCOL.md`, `docs/agent/BUGFIX_PROTOCOL.md`,
  `docs/agent/HARNESS_AUDIT.md`, `docs/agent/FEATURE_MAP.md`,
  `docs/agent/WORKAROUNDS.md`. Every `WORKAROUND(...)` or `shortcut:` marker in
  Go code must be listed in `WORKAROUNDS.md`.
- A repeated review comment becomes a test or linter, not a new paragraph;
  workarounds listed in `BUGFIX_PROTOCOL.md` are forbidden.

## Rules

- The model proposes; the Gate decides. Every model-initiated tool call goes
  through the Gate in `gate.go`. Never call a tool handler directly from the
  model loop.
- `gobellim.New` requires a model, an authorizer and an audit sink; `flow.New`
  requires an authorizer and an audit sink. Each missing one is
  `ErrInvalidConfig`. Do not reintroduce a silent no-op default: a run without an
  audit trail must be an explicit
  `SlogSink{Logger: slog.New(slog.DiscardHandler)}`.
- Unknown tool, invalid arguments, authorizer error, tenant mismatch, a target
  mismatch and ungrounded arguments are `Deny`, never `Allow`.
- Gate order is tenant binding → grounding → `Authorizer` → `Tool.Validate` →
  access ceiling. Do not move `Authorizer` before grounding: an id the model
  invented must not reach the application's ACL, and `Validate` must not run for
  a caller who is already unauthorized.
- `Operation` has no permissive default. The zero value is `OperationUnknown` and
  `NewTask` rejects it; declare `OperationRead`, `OperationWrite`, `OperationSend`,
  `OperationDelete` or `OperationCompute`. `Compute` is target-free; every other class
  requires `Tool.Target` to return a `Resource` with a non-empty `Type`, `ID` and
  `TenantID`.
- An empty label set is `Untrusted`. Do not initialize an accumulator to
  `Trusted` without a non-empty-label check.
- `ground` means "the value must be an existing handle minted for this run, from
  the declared input field". A raw string from the model never grounds an
  argument, and a handle in a non-`ground` field is `ErrUngrounded`. A bare
  `ground` binds to the argument path; `ground=SourceField` binds to another
  input field; `ground=any` is the explicit opt-out. To let the model reference a
  value, mark the input field `ref` (public but addressable) or
  `sensitivity=secret` (confidential). `NewTask` rejects a `ground` argument that
  binds to an input field the task does not declare: a renamed input field must
  fail at startup, not as a runtime `Deny`.
- Labels only worsen. Do not add a path that promotes `Untrusted`/`Derived` to
  `Trusted`. There is no promotion inside the Gate: `Tool.Validate` confirms the
  business meaning, not the origin, so its success raises nothing. `Trusted`
  arrives only from a task input field marked `source=principal` or
  `source=application`, and from the handle minted for such a field. Free model
  text is `Derived`; `oneof` and numeric ranges constrain shape, not truth.
- A tool result re-enters the model context, so `sensitivity` on the result
  struct is honoured before the result is marshalled (`redact.go`). Do not add a
  path that puts a raw `secret` field into a tool message. An unknown tag on a
  result is a configuration error.
- `ApprovalCard.Args` is the masked view, never the executable arguments; the
  real values stay in `PendingAction.Args` on the server. Do not put raw values
  back into the card: an approver endpoint stores, renders and logs it.
- `Out` is restored only in a field tagged `resolve`: there a handle this run
  minted becomes its value. Every other field loses all `<hN>` tokens, minted or
  not. Do not pass an unresolved handle to the caller, do not restore a handle
  the run did not mint, and do not make restoration the default: a model that
  types `<h3>` must not make the runtime paste a secret into a reply.
- `TaskResult.Label` is the worst integrity and the highest sensitivity among the
  non-empty input values, the tool results and the model's own text. The model's
  text sets the ceiling at `Derived`, and an empty input value never counts.
  `TaskConfig.Egress` runs once on a completed answer and may refuse it with
  `ErrEgressDenied`; a refused answer is `TaskFailed` and `Out` is not returned.
  Do not add a path that returns `Out` before the hook runs.
- `StreamingModel` is an optional extension of `Model`; `Run` still calls `Chat`
  and only `Task.RunStream` consumes `Stream`. A partial tool call is never
  assembled or executed: it needs a matching start/end before `StreamDone`, and
  assembled calls still go through the Gate. `MaxOutputBytes` is enforced while
  the stream accumulates; an error, truncation or callback error fails the run
  with no handler call. `TaskConfig.InvalidJSONRetries` is the task policy for
  invalid JSON repair (nil = one, 0 = off); adapters do not retry invalid JSON.
- `WithApprovalKey` requires `WithClaimStore` (and `flow.WithSealer` requires
  `flow.WithStore`): a shared signing key with a per-process claim store lets one
  approval execute once per replica. Both `New`s reject that combination.
- `Target` is required for every operation except `OperationCompute`: without a
  non-empty `Resource` the ACL check silently degrades to RBAC only. An empty
  target is `Deny` with rule `target-unbound`.
- `PendingAction` is single-use. `Task.ExecuteApproved` claims its nonce in the
  `Engine` ClaimStore before the handler runs; a second call is
  `ErrApprovalReplay`. Claim before the effect is deliberate: a crash loses the
  approval instead of double-executing it. A `PendingAction` also carries an HMAC
  from the issuing `Engine`; an object the engine did not issue is
  `ErrApprovalDrift`, so an approval endpoint must never decode one from a
  client. `flow.VerdictReject` claims the nonce too, so a rejection is final.
- `Readers` / per-reader ACL is not implemented. Do not claim it exists. The
  application owns its data ACL.
- `Resource.TenantID` must match `Principal.Tenant`; the Gate enforces this
  before the `Authorizer`. An empty `TenantID` on a non-`Compute` target is
  `Deny` with `target-unbound`; `flow.Resume` applies the same rule to an
  approval step that declares `Target`. Do not fill it from the principal: that
  makes the tenant check pass by construction.
- The core `go.mod` has no required dependencies. Do not add one without an ADR
  and a benchmark; put optional code in its own package or module.
- `flow`, `knowledge`, `memory`, `detect`, `httpapproval`, `eval`, `store/sql`
  and `testkit` are optional packages of the root module. `plugins/*` and
  `examples/*` are separate Go modules. The root package must not import any
  of them; `internal/importrules` enforces the package graph.
- `flow.Store` has one method: `Claim`. Do not reintroduce `Commit`; `Claim`
  already consumes the nonce.
- `flow.FromEngine` is the intended wiring when a flow resumes a `Task`: it shares
  the `Engine`'s authorizer, audit sink, claim store, clock and sealer. Do not
  build a second authorizer for the approval path; the Gate and the approval
  must check the same ACL.
- A `Suspension` is signed with the same `Sealer` as a `PendingAction`, and
  `Resume` rejects an object the flow did not issue with `ErrFlowDrift`. Do not
  drop the proof to make a round-trip through a client work.
- Tests use the standard library only. Validate with `make verify` (same command
  in CI) and paste the tail of its output. `testkit.DiscardAudit()` is the explicit
  sink for a test that ignores audit.
- Plugins are separate modules at `plugins/<kind>/<name>` with their own `go.mod`,
  `README.md` and a `testkit/contract` test. Create them with `tools/newplugin`;
  do not hand-roll a plugin module.
- Never log or persist prompt text, raw arguments, secrets or approval nonces.
  Audit events carry digests and labels, not values.
- The `gobellim:"..."` tag subset is documented in `DESIGN.md` §5.3 and
  `README.md`. Rejecting an unknown tag is intentional. Every tag a page or a
  notebook shows must parse: `TestDocumentedTagsParse`.
- `source`, `ref` and `ground` apply to strings only, on opposite sides of the
  boundary: `source` and `ref` on a task input field, `ground` on a tool
  argument. A tag on the wrong side is `ErrInvalidConfig` at `NewTask`, never a
  silent no-op. `ref` and `sensitivity` are mutually exclusive: one makes a value
  addressable, the other limits disclosure.
  `sensitivity` applies to strings and `[]string` on task input and tool
  arguments; a tool result field may also be `[]byte` or `map[string]string`.
  `time.Time`, `[]byte`, maps, pointers and embedded structs without an explicit
  `json` name are rejected as task input at `NewTask`.
- `DESIGN.md` lists remaining P2 work (sealed continuation, policy migrations,
  quorum, compensation, editing approved arguments) that is not implemented. Do
  not claim it exists. Implemented P2 pieces are record/replay and decision diff
  in `plugins/model/replay/`, the streaming port in `stream.go`, the live-eval
  sampler in `eval/live.go`, OpenAI/Anthropic model adapters, the OTel audit
  sink, `detect/` guardrails, `httpapproval/` handlers, MCP in
  `plugins/mcp/client/` and the advanced recipes in `knowledge/`.

## Layout

| Path                       | What                                                                                                   |
| -------------------------- | ------------------------------------------------------------------------------------------------------ |
| `*.go`                     | the root `gobellim` package: `Engine`, `Task`, `Tool`, `Gate`, labels, handles, schema, audit          |
| `flow/`                    | sequential workflow, approval card, `Suspension` the application stores, `Store` interface, `MemStore` |
| `knowledge/`               | RAG retrieval pipeline, hybrid RRF, search tool and advanced recipes                                   |
| `memory/`                  | scoped history, working and semantic memory plus recall tool                                           |
| `detect/`                  | deterministic PII/secret rules, masking/restore, detectors, processor and model wrapper                |
| `httpapproval/`            | `net/http` approve/reject handlers over a server-side suspension store                                 |
| `store/sql/`               | `database/sql` claims adapter with `Prune`                                                             |
| `stream.go`                | optional `StreamingModel` port, `StreamUpdate` and stream assembly                                     |
| `plugins/audit/langfuse/`  | separate module: Langfuse audit sink (batched, dry-run)                                                |
| `plugins/audit/otel/`      | separate module: OTel audit sink with spans and metrics                                                |
| `plugins/model/gigachat/`  | separate module: GigaChat model adapter (OAuth, function calling, streaming)                           |
| `plugins/model/openai/`    | separate module: OpenAI-compatible model adapter (net/http, streaming)                                 |
| `plugins/model/anthropic/` | separate module: Anthropic Messages model adapter (net/http, streaming)                                |
| `plugins/model/replay/`    | separate module: record/replay model adapter and Gate decision diff                                    |
| `plugins/mcp/client/`      | separate module: MCP Streamable HTTP client and MCP tool wrapper                                       |
| `eval/`                    | deterministic development/CI scorers, experiment reports and diffs                                     |
| `testkit/`                 | fake model, authorizers, audit recorder                                                                |
| `testkit/contract/`        | conformance checks for Model, StreamingModel, ClaimStore and Sink ports                                |
| `tools/newplugin/`         | generator for new plugin modules under `plugins/<kind>/<name>`                                         |
| `examples/`                | local (gitignored) Docker Compose demos: `web/` playground and `rag/` lab, each a separate module      |
| `internal/importrules/`    | stdlib-only dependency, structure and documentation checks                                             |
| `internal/docscheck/`      | documentation guard against retired API names                                                          |
| `DESIGN.md`                | the specification                                                                                      |
| `docs/`                    | how-to documentation and ADRs (`docs/adr/`)                                                            |
| `site/`                    | docs site                                                                                              |
