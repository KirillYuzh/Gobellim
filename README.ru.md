# Gobellim

**[Русский](README.ru.md) · [English](README.md)**

![Go](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

![Gobellim](./site/public/gobellim-compact-white.svg)

Gobellim — Go-библиотека: слой исполнения и политики для одного LLM use-case
внутри существующего Go-сервиса.

## Установка

```sh
go get github.com/KirillYuzh/Gobellim
```

## Один хендлер, сделанный безопасным

Обычный HTTP-хендлер вызывает LLM-клиент напрямую:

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

Тот же хендлер с Gobellim:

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
+        // res.Pending — остановленное действие. Ничего не выполнено.
+        writeJSON(w, map[string]any{"status": "approval_required", "action": res.Pending.Card})
+        return
+    }
+    writeJSON(w, map[string]string{"answer": res.Output.Reply})
 }
```

Хендлер сохраняет свой `ctx`, свои инструменты и бизнес-функции. Gobellim
добавляет одно место, где решается судьба каждого модельного вызова, и одно
место, откуда одобренное действие продолжается.

## Что добавляет Gobellim

```mermaid
flowchart LR
    H["ваш handler"] --> P["Principal"]
    P --> T["Task: типизированный вход<br/>labels, handles, лимиты"]
    T --> M["модель предлагает<br/>ответ или tool call"]
    M --> G{"Gate"}
    G -->|"tenant · grounding · Authorizer · Validate · operation"| A["Allow"]
    G --> D["Deny"]
    G --> E["Escalate"]
    A --> X["ваш tool handler"]
    X --> R["замаскированный результат<br/>обратно в модель"]
    E --> C["PendingAction<br/>digest · nonce · expiry"]
    C -->|"апрувер одобрил"| EA["ExecuteApproved<br/>Gate прогоняется снова"]
    EA --> X
    G --> AU["audit: labels и digest"]
```

- **Gate.** Каждый модельный tool call решается в [`gate.go`](./gate.go):
  привязка к tenant, grounding, ваш `Authorizer`, `Tool.Validate`, затем потолок
  операции. Неизвестный инструмент, невалидные аргументы, ошибка authorizer,
  чужой tenant и ungrounded-аргумент получают `Deny`.
- **Метки и handles.** Входные поля несут метки целостности и чувствительности.
  Секреты и найденные PII становятся handle `<hN>` ([`handles.go`](./handles.go),
  [`redact.go`](./redact.go)); `ground` принимает только handle, выпущенный для
  объявленного поля входа. Метки могут только ухудшаться, поэтому свободный
  текст модели остаётся `Derived`.
- **Одобрения.** `PendingAction` одноразовый и привязан HMAC к выпустившему его
  engine. Nonce фиксируется до запуска handler'а, поэтому падение теряет
  одобрение, а не исполняет его дважды. Апрувер видит маскированную карточку;
  `ExecuteApproved` заново проверяет tenant binding, RBAC/ACL, `Validate` и
  digest аргументов. Потолок операции — единственная проверка, которую заменяет
  одобрение.
- **Workflow.** `flow` добавляет шаги, ветвления, ограниченные циклы,
  параллельные ветви и границы одобрения. С `WithRunStore` он сохраняет
  чекпоинт после каждого шага под lease, а `Continue` восстанавливает запуск
  после падения.
- **Audit и streaming.** `Sink` получает метки, digest, решения, задержки и
  счётчики токенов, без текста промпта и сырых аргументов. `Task.RunStream`
  использует опциональный `StreamingModel`; частичные tool calls не исполняются.

## Быстрый старт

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
	Operation:  gobellim.Write, // обязательна: нулевое значение отклоняется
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
	gobellim.WithModel(model),               // ваш адаптер; см. plugins/model/gigachat
	gobellim.WithAuthorizer(existing),       // ваш RBAC/ACL
	gobellim.WithAudit(gobellim.SlogSink{}), // обязателен; или plugins/audit/langfuse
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
	// Храните res.Pending на сервере. После одобрения апрувером:
	//   out, rec, err := task.ExecuteApproved(ctx, requester, approver, res.Pending)
}
```

`gobellim.New` требует модель, authorizer и audit sink; отсутствие любого из них
даёт `ErrInvalidConfig`. Бюджеты можно ужесточить на задаче через
`TaskConfig.Limits`: нулевое поле наследует значение engine. Приведённый выше
код компилируется в `Example` из [`example_test.go`](./example_test.go).

## Flow

`flow` оборачивает тот же Gate и ту же логику одобрений в многошаговый workflow:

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
// res.Status == flow.Suspended; res.Suspension и res.State храните на сервере.
out, err := wf.Resume(ctx, approver, *res.Suspension, res.State, flow.VerdictApprove)
```

`ApproveTask` берёт карточку, digest и разрешённые аргументы из
`PendingAction`, поэтому апрувер решает ровно про то действие, которое
исполнится. `Resume` проверяет tenant, expiry, версию workflow, id шага, право
апрувера, four-eyes, право requester'а, пересчитанный digest и атомарный claim.
Отказ тоже забирает nonce, поэтому «нет» нельзя позже повторить как «да».

Добавьте `flow.WithRunStore(store, ttl)`, чтобы сохранять чекпоинт каждого шага
под lease с fencing token. `wf.Continue(ctx, requester, runID)` продолжает запуск
после падения между шагами без повторного claim одобрения.

## Гарантии и non-goals

Гарантируется при корректной интеграции:

- модельный tool call не доходит до handler'а без Gate;
- свободный текст модели не становится `Trusted` ни через schema, ни через
  пересказ, ни через прошедший валидатор;
- одобрение привязано к показанному действию, заново проверяет tenant, ACL и
  `Validate`, исполняется один раз и отклоняется, если engine его не выпускал;
- `Out` резолвит handle'ы, выпущенные этим запуском, только в полях с тегом
  `resolve`; в остальных полях токены удаляются;
- события audit несут метки и digest, а незавершённый запуск — это `task.failed`;
- готовый ответ несёт `TaskResult.Label`, а `TaskConfig.Egress` может отказать
  в нём с `ErrEgressDenied`.

Не гарантируется:

- exactly-once для внешнего side effect: общий `Store` даёт одноразовый claim,
  а идемпотентность обеспечивает провайдер;
- редактирование внутри непомеченного map или self-marshalling типа в результате;
- отсутствие вредного или ложного текста модели;
- одноразовость resume между репликами без общего `Store`;
- durable recovery произвольной Go-функции;
- retrieval/RAG и per-reader data ACL. Приложение фильтрует документы до вызова
  `Task`.

## Документация

- [`DESIGN.md`](./DESIGN.md): спецификация.
- [`docs/README.md`](./docs/README.md): концепции, руководства и справочник.
- [Production: развёртывание и интеграция](./docs/guides/production.md):
  топология, проводка, одобрения, режимы отказа и обновление.
- `examples/`: локальный Docker Compose-плейграунд и RAG-лаборатория (не входит в git).
- Адаптеры моделей: [`plugins/model/gigachat`](./plugins/model/gigachat),
  [`plugins/model/openai`](./plugins/model/openai),
  [`plugins/model/anthropic`](./plugins/model/anthropic).
- Audit sinks: [`plugins/audit/langfuse`](./plugins/audit/langfuse),
  [`plugins/audit/otel`](./plugins/audit/otel).
- [`plugins/mcp/client`](./plugins/mcp/client): MCP Streamable HTTP клиент.

## Участие

Gobellim принимает issues, форки и pull requests. Начните с
[CONTRIBUTING.md](.github/CONTRIBUTING.md). Об уязвимостях сообщайте через
[SECURITY.md](SECURITY.md).

## Лицензия

[`MIT`](LICENSE)
