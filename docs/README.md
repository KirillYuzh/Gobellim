# Gobellim: как встроить один LLM use-case

`gobellim` это небольшой слой внутри Go-сервиса: типизированный вход и выход,
закрытый набор инструментов, Gate перед каждым side effect и опциональный HITL.
Спецификация лежит в [`DESIGN.md`](../DESIGN.md), запускаемые сценарии в
[`examples/web`](../examples/web/README.md).

## С чего начать

| Задача                                     | Куда смотреть                                                                   |
| ------------------------------------------ | ------------------------------------------------------------------------------- |
| Один безопасный вызов модели               | [Один безопасный вызов](#один-безопасный-вызов)                                 |
| Типизированные инструменты, schema и Gate  | [Теги schema](#теги-schema), [Gate](#gate), [Grounding](#grounding-это-handles) |
| Одобрение действия и многошаговый workflow | [Одобрение и flow](#одобрение-и-flow)                                           |
| Потоковый ответ и tool calls               | [Поток](#поток)                                                                 |
| Метка ответа и запрет по Egress            | [Выход и Egress](#выход-и-egress)                                               |
| Поиск по базе знаний, цитаты, pgvector     | [`knowledge.md`](knowledge.md)                                                  |
| Продвинутые RAG-рецепты                    | [`knowledge.md`](knowledge.md#продвинутые-рецепты)                              |
| История, рабочая и долгая память           | [`memory.md`](memory.md)                                                        |
| PII/секреты, инъекции, masking и restore   | [`guardrails.md`](guardrails.md)                                                |
| HTTP-обработчики одобрения и отказа flow   | [`approval-http.md`](approval-http.md)                                          |
| MCP-клиент и обёртка инструментов          | [`../plugins/mcp/client/README.md`](../plugins/mcp/client/README.md)            |
| Audit, Langfuse, OpenTelemetry             | [Observability](#observability)                                                 |
| Адаптеры моделей                           | [Модели](#модели)                                                               |

## Установка

```sh
go get github.com/KirillYuzh/Gobellim
```

Core не требует сторонних зависимостей. `flow`, `knowledge`, `memory`,
`detect`, `httpapproval`, `store/sql`, `eval` и `plugins/*` это опциональные
пакеты или модули того же репозитория.

## Один безопасный вызов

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
	Operation:  gobellim.Write, // обязателен: zero value отклоняется
	Permission: "orders:refund",
	Target: func(p gobellim.Principal, a RefundArgs) gobellim.Resource {
		return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
	},
	Run: func(ctx context.Context, p gobellim.Principal, a RefundArgs) (RefundResult, error) {
		return orders.Refund(ctx, p.Tenant, a.OrderID, a.Cents)
	},
}

engine, err := gobellim.New(
	gobellim.WithModel(model),               // ваш адаптер; см. plugins/model/gigachat
	gobellim.WithAuthorizer(existing),       // ваш RBAC/ACL
	gobellim.WithAudit(gobellim.SlogSink{}), // обязателен; или plugins/audit/langfuse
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
	// res.Pending это остановленное действие. Ничего не выполнено.
	save(ctx, res.RunID, res.Pending)
}
```

`gobellim.New` требует модель, authorizer и audit sink: каждый пропуск это
`ErrInvalidConfig`, молчаливого запуска без audit нет. В тесте, где audit не
проверяется, передайте
`gobellim.SlogSink{Logger: slog.New(slog.DiscardHandler)}`. Бюджеты уточняются
на задачу через `TaskConfig.Limits`; нулевое поле наследует значение `Engine`.

## Теги schema

Поддерживается маленькое подмножество; неизвестный тег это ошибка на `NewTask`.

| Тег                    | Смысл                                                                |
| ---------------------- | -------------------------------------------------------------------- |
| `required`             | значение не должно быть нулевым (нельзя на `bool`)                   |
| `source=principal`     | строка должна совпадать с полем `Principal`                          |
| `source=application`   | значение из состояния приложения получает `Trusted`                  |
| `ref`                  | выпустить handle, оставив значение публичным                         |
| `resolve`              | (только выход) handle в строке снова становится значением            |
| `sensitivity=patterns` | совпадения e-mail, телефона, карты и документа заменяются на handles |
| `sensitivity=secret`   | всё значение заменяется одним handle                                 |
| `sensitivity=internal` | метка без маскирования                                               |
| `oneof=a\|b`           | строковый enum                                                       |
| `min`, `max`           | числовой диапазон или количество элементов среза                     |
| `ground`               | аргумент обязан быть handle для своего же пути                       |
| `ground=TicketID`      | аргумент обязан быть handle для этого поля входа                     |
| `ground=any`           | аргумент обязан быть handle для любого поля входа                    |

`source`, `ref` и `ground` применимы к `string`. `sensitivity` применима к
`string` и `[]string`. `source` и `ref` ставятся на входное поле задачи,
`ground` на аргумент инструмента. Тег не с той стороны даёт `ErrInvalidConfig`
на `NewTask`.

`time.Time`, `[]byte`, `map`, указатели, вложенные структуры глубже двух уровней
и встроенные struct без явного `json` имени отклоняются на `NewTask`. Те же
`sensitivity`-теги действуют на результат инструмента до возврата в модель:
`secret` становится handle, `patterns` маскируется. Неизвестный тег на
результате это ошибка.

`sensitivity=patterns` это набор регулярных выражений с проверкой контрольной
суммы, а не классификатор. Паспорт, адрес или имя он не распознаёт; промах
остаётся незаметным. Это сокращение объёма данных для модели, а не DLP.

## Gate

Каждый вызов инструмента от модели проходит через Gate в таком порядке:

1. Привязка к tenant: `Resource.TenantID` обязателен для всего, кроме
   `Compute`, и должен совпадать с `Principal.Tenant`. Пустой tenant даёт `Deny`
   с `target-unbound`, а не подстановку из принципала.
2. Grounding: `ground`-поля принимают только handle, выпущенный в этом запуске.
3. `Authorizer`: ошибка или отказ это `Deny`.
4. `Tool.Validate`: бизнес-проверка приложения.
5. Потолок операции.

Grounding идёт раньше `Authorizer`: id, придуманный моделью, не должен доходить
до ACL приложения.

| Худшая целостность аргументов | Read, Compute | Write    | Send     | Delete   |
| ----------------------------- | ------------- | -------- | -------- | -------- |
| `Trusted`                     | allow         | allow    | allow    | escalate |
| `Derived`                     | allow         | escalate | escalate | deny     |
| `Untrusted` или нет меток     | allow         | escalate | deny     | deny     |

Нулевой `Operation` это `OperationUnknown`, а не `Read`. Неизвестный
инструмент, невалидные аргументы, ошибка authorizer и чужой tenant дают `Deny`.
Отказ не валит запуск: он пишется в audit как `gate.denied` и считается в
`TaskResult.Denied`.

`Trusted` приходит только через handle, выпущенный для поля входа с
`source=principal` или `source=application`. Свободный текст модели всегда
`Derived`, и `Tool.Validate` его не повышает: валидатор подтверждает бизнес-смысл,
а не происхождение значения.

`Send` с текстом модели уходит в `Escalate`: `Deny` там не смог бы отменить
даже человек, а сгенерированный ответ это обычный случай операции.

## Grounding это handles

`ground`-поле принимает только handle, созданный рантаймом для этого запуска.
Модель не может выдумать ID или передать доверенную строку.

```go
type TicketInput struct {
	OrderID string `gobellim:"ref,required"`
}
type RefundArgs struct {
	OrderID string `gobellim:"required,ground"`
}
// Модель видит {"OrderID":"<h1>"} и может передать "<h1>" в orders.refund.
```

`ref` выпускает handle для публичного значения; `sensitivity=secret` скрывает
значение и выпускает handle для него. `patterns` маскирует только найденные
фрагменты. `source=application` само по себе даёт метку `Trusted`, но handle не
создаёт. Голый `ground` привязан к пути аргумента, `ground=TicketID` к полю
входа, `ground=any` явно отключает привязку.

## Одобрение и flow

Для одного действия достаточно `task.Run` → `res.Pending` →
`ExecuteApproved`. Храните `PendingAction` на сервере: endpoint одобрения не
должен декодировать его из запроса клиента. Карточка `Pending.Card` маскирована,
исполняемые аргументы лежат в `Pending.Args`.

```go
if res.Status == gobellim.TaskApprovalRequired {
	save(ctx, res.RunID, res.Pending)
}
// позже, после решения аутентифицированного апрувера:
out, rec, err := task.ExecuteApproved(ctx, requester, approver, pending)
```

`ExecuteApproved` заново прогоняет Gate: tenant, RBAC/ACL, `Validate` и digest
аргументов. Одобрение заменяет только потолок операции. Nonce занимается до
запуска обработчика, поэтому повтор даёт `ErrApprovalReplay`, а падение в этом
окне теряет одобрение, а не исполняет действие дважды.

`flow` добавляет шаги и границы одобрения. `flow.FromEngine` берёт authorizer,
audit, claim store, часы и ключ подписи у `Engine`:

```go
wf, err := flow.FromEngine[RefundCase](engine, "refund")
wf.Step("prepare", prepareRefund).
	ApproveTask("manager", task, flow.ApproveTaskConfig[RefundCase]{
		Pending:          func(s RefundCase) *gobellim.PendingAction { return &s.Pending },
		Permission:       "refund:approve",
		ActionPermission: "orders:refund",
		FourEyes:         true,
	}).
	Step("notify", notifyCustomer)

res, err := wf.Run(ctx, requester, RefundCase{})
// res.Status == flow.Suspended. Сохраните res.Suspension и res.State.
out, err := wf.Resume(ctx, approver, *res.Suspension, res.State, flow.VerdictApprove)
```

`ApproveTask` берёт карточку, digest и аргументы из `PendingAction` и добавляет
шаг с `ExecuteApproved`. `Resume` проверяет tenant, expiry, версию flow, id шага,
право апрувера, four-eyes, право requester'а, digest и атомарный claim. Отказ
тоже занимает nonce. `Suspension` подписан ключом выпустившего flow; чужой или
исправленный объект даёт `ErrFlowDrift`.

Для ветвлений, ограниченных циклов и параллельных ветвей есть `.Branch`,
`.Loop` и `.Parallel` с явным `merge`. С `flow.WithRunStore` flow сохраняет
чекпоинт после каждого шага, а `wf.Continue` продолжает запуск после падения;
подробности в [`adr/0002-durable-flow.md`](adr/0002-durable-flow.md). Для
реплик нужен общий `Store` и одинаковый `gobellim.WithApprovalKey`.

## Поток

`gobellim.StreamingModel` это необязательное расширение `Model`. `Task.RunStream`
отдаёт текст, границы tool call и usage; модель без streaming проигрывает ту
же последовательность из ответа `Chat`. Частичный tool call не собирается и не
исполняется, собранные вызовы идут через Gate, а `MaxOutputBytes` прерывает
поток при превышении бюджета.

```go
res, err := task.RunStream(ctx, p, in, func(u gobellim.StreamUpdate) error {
	if u.Kind == gobellim.StreamTextDelta {
		write(u.Text)
	}
	return nil
})
```

`TaskConfig.InvalidJSONRetries` задаёт политику повтора невалидного JSON:
`nil` означает один повтор, `0` отключает, отрицательное значение это
`ErrInvalidConfig`. Повторы видны в audit как `model.retried`. Решение о потоке
описано в [`adr/0001-streaming.md`](adr/0001-streaming.md).

## Выход и Egress

`res.Label` это худшая целостность и худшая чувствительность всего, что видела
модель: входных полей, результатов инструментов и её собственного текста.
Пустые значения в метку не входят. Поле с `sensitivity=secret` делает ответ
`Secret`, даже если модель видела только handle.

Handle возвращается значение только в поле выхода с тегом `resolve`; в
остальных полях токены `<hN>` удаляются. `TaskConfig.Egress` вызывается один раз
перед возвратом готового ответа:

```go
Egress: func(ctx context.Context, p gobellim.Principal, l gobellim.Label) error {
	if l.Sensitivity > gobellim.Internal && !p.HasRole("support") {
		return errors.New("answer may contain personal data")
	}
	return nil
},
```

Отказ это `ErrEgressDenied`: запуск получает `TaskFailed`, а `Out` не
возвращается. Хук не видит текст ответа; приложению хватает метки.

## Knowledge и memory

`knowledge` ищет чанки через ваш `Retriever`, проверяет tenant и sensitivity,
исключает `Secret`, ограничивает контекст и возвращает `Context` для модели и
`Citations` для приложения. Блоки `Context` всегда `Untrusted`; `patterns`
маскируется, а `TaskResult.Label` учитывает блоки. Готовый ретривер на PostgreSQL и pgvector, гибридный
поиск и инструмент поиска описаны в [`knowledge.md`](knowledge.md).

```go
pipe, err := knowledge.NewPipeline(retriever, auditSink, knowledge.WithTopK(5))
res, err := pipe.Retrieve(ctx, knowledge.Query{Text: q, Collection: "kb", Principal: p})
tool, err := knowledge.NewSearchTool(knowledge.SearchConfig{Collection: "kb", Pipeline: pipe})
```

`memory` хранит записи с scope, загружает историю и ищет воспоминания как
недоверенный `Context`; запись из модели делается отдельным `Write` инструментом
через Gate. Scope, SQL-таблица и recall описаны в [`memory.md`](memory.md).

```go
ctxBlock, err := memory.SearchContext(ctx, searcher, memory.Scope{
	TenantID: p.Tenant, PrincipalID: p.UserID,
}, "предпочтения", 5)
recall, err := memory.NewSearchTool(memory.SearchConfig{Searcher: searcher})
```

Оба search-инструмента объявлены как `OperationRead`, привязывают `Target` к
коллекции или scope и берут tenant из `Principal`.

## Observability

Audit `Sink` получает метки, digest, решения, latency и счётчики токенов. Текст
промпта, сырые аргументы и секреты в него не попадают.

```go
sink, err := langfuse.New(langfuse.Config{
	Host:      "https://cloud.langfuse.com",
	PublicKey: os.Getenv("LANGFUSE_PUBLIC_KEY"), SecretKey: os.Getenv("LANGFUSE_SECRET_KEY"),
})
if err != nil {
	return err
}
defer sink.Close(ctx)

engine, err := gobellim.New(
	gobellim.WithModel(model),
	gobellim.WithAuthorizer(authz),
	gobellim.WithAudit(sink),
)
```

Для локального просмотра есть `langfuse.Config{DryRun: true, Writer: os.Stdout}`.
`plugins/audit/otel` отдаёт те же события как spans и метрики OpenTelemetry и не
блокирует запуск при недоступном экспортёре.

## Модели

Отдельные модули адаптеров: `plugins/model/gigachat`, `plugins/model/openai`
(OpenAI-compatible, свой `BaseURL`) и `plugins/model/anthropic`. Все три
реализуют `StreamingModel` и не повторяют запросы внутри адаптера.

`eval.NewLive(eval.Sampler{Every: N, Salt: "..."}, sink)` детерминированно
отбирает запуски по `RunID`, строит безопасный `eval.Record` из audit-событий и
отправляет его только по явному вызову приложения `MaybeEmit`.

## Ограничения

- Нет exactly-once для внешнего эффекта: шаг после approval делайте
  идемпотентным, ключ шага даёт `flow.StepKeyFrom(ctx)`.
- Нет durable recovery произвольной Go-функции; `flow` не заменяет движок
  durable execution.
- Нет маскирования внутри `map` и self-marshalling типа в результате инструмента.
- Нет встроенного data ACL и фильтрации документов: это делает ваш ретривер до
  возврата хитов.
- `sensitivity=patterns` это best-effort слой, а не DLP.
- Модель может написать неверный или вредный текст; ответ несёт метку, но не
  гарантию истинности.
