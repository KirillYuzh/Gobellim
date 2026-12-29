# Gobellim

Gobellim это небольшая Go-библиотека, которая ставит детерминированный слой
политики между вашим сервисом и языковой моделью. Вы описываете один use case
как типизированную задачу с закрытым набором инструментов. Модель предлагает
ответ или вызов инструмента, а `Gate` решает, выполнить его, отклонить или
отправить на одобрение. Каждое решение попадает в audit без текста промпта и
сырых значений.

Библиотека не заменяет ваш HTTP-сервер, базу данных, аутентификацию или
`context.Context`. Она фиксирует путь вызова модели внутри вашего сервиса.

## Проблема

Обычная интеграция LLM в Go-сервис начинается с одного вызова:

```go
answer, err := llm.Complete(ctx, prompt)
```

Пока модель только пишет текст, этого достаточно. Сложности появляются, когда
модель начинает предлагать действия:

- она может выдумать номер заказа, которого не существует, или взять его из
  текста пользователя и передать в опасное действие;
- в промпт попадают персональные данные, номера карт и секреты, а в логах
  оказывается всё, что модель видела;
- вызов инструмента меняет состояние: списание, отправка письма, удаление. Кто
  проверит tenant, RBAC, ACL и бизнес-правила перед выполнением;
- действие с побочным эффектом не должно исполняться без одобрения человека, а
  одобрение должно относиться к тому действию, которое человек видел;
- после инцидента нужно объяснить, почему действие было разрешено или
  отклонено, не сохраняя при этом сам промпт и аргументы.

Промпт не решает эти задачи. Правила должны жить в коде, вне модели, и
применяться до того, как вызов инструмента дойдёт до вашего handler.

## Что делает Gobellim

Gobellim закрывает этот разрыв на уровне одного вызова задачи:

- **Типизированный вход и выход.** `In` и `Out` это Go-структуры. Из их тегов
  `gobellim:"..."` строится JSON Schema для модели, а runtime проверяет
  декодирование и ограничения.
- **Закрытый набор инструментов.** Модель видит только инструменты,
  объявленные в `TaskConfig.Tools`. Любой другой вызов это `Deny`.
- **Gate перед каждым действием.** Tenant, grounding, `Authorizer`, `Validate`
  и потолок операции проверяются в фиксированном порядке.
- **Метки и handles.** Значения получают целостность и чувствительность.
  Секреты и найденные шаблоны персональных данных заменяются непрозрачными
  ссылками `<hN>`, а модель может использовать только эти ссылки.
- **Одобрение и workflow.** `PendingAction` связывает решение человека с
  конкретными аргументами, digest, nonce и сроком действия. `flow` добавляет
  многошаговые сценарии, ветвления и durable-чекпоинты.
- **Audit.** `Sink` получает метки, digest, решения, задержки и счётчики
  токенов. Текст промпта, сырые аргументы и секреты в события не попадают.

## Ключевые понятия

| Понятие              | Что это                                                                                                                             |
| -------------------- | ----------------------------------------------------------------------------------------------------------------------------------- |
| `Principal`          | Кто вызывает сервис: `UserID`, `Tenant`, роли. Приходит из вашего слоя аутентификации, никогда из текста модели.                    |
| `Engine`             | Настроенный runtime: модель, authorizer, audit sink, лимиты, claim store и ключ подписи.                                            |
| `Task[In, Out]`      | Один use case: типы входа и выхода, инструкция, закрытый список инструментов и границы бюджета.                                     |
| `Model`              | Адаптер языковой модели. Получает `Request` и возвращает `Response`; может реализовывать `StreamingModel`.                          |
| `Tool[Args, Result]` | Типизированное действие приложения: операция, право, цель, валидация и handler.                                                     |
| `Gate`               | Единственное место, где вызов инструмента превращается в `Allow`, `Deny` или `Escalate`.                                            |
| `Label`              | Метка значения: целостность (`Untrusted`, `Derived`, `Trusted`), чувствительность (`Public` ... `Secret`) и источники.              |
| Handle и grounding   | Handle это ссылка `<hN>` на значение внутри запуска. `ground` разрешает аргументу принять только handle из объявленного поля входа. |
| `Context`            | Недоверенные внешние блоки текста: результаты поиска, память. Всегда `Untrusted` и не может обосновать аргумент.                    |
| `PendingAction`      | Остановленное действие для одобрения: аргументы, digest, nonce, срок и подпись выпустившего `Engine`.                               |
| `Flow`               | Опциональный пакет для многошагового workflow с точками одобрения, `Suspension` и durable-запуском.                                 |
| `Sink`               | Приёмник audit-событий. Не маскирует данные и не заменяет защиту; получает только безопасные поля.                                  |

## Как проходит вызов

```mermaid
flowchart LR
    H["ваш handler"] --> P["Principal"]
    P --> T["Task.Run"]
    T --> I["типизированный вход<br/>метки · handles · лимиты"]
    I --> M["модель предлагает<br/>ответ или вызов инструмента"]
    M --> G{"Gate"}
    G -->|"Allow"| A["ваш tool handler"]
    G -->|"Deny"| D["отказ<br/>gate.denied"]
    G -->|"Escalate"| C["PendingAction<br/>digest · nonce · expiry · HMAC"]
    C -->|"апрувер принял"| EA["ExecuteApproved<br/>Gate снова проверяется"]
    EA --> A
    A --> R["результат с маскированием<br/>снова в контекст модели"]
    G --> AU["audit: метки, digest, решения"]
```

Порядок шагов внутри одного запуска:

1. `Task.Run` проверяет `Principal`, вход и бюджеты.
2. Поля входа получают метки, а значения с `ref` или `sensitivity` заменяются
   handle по объявленным тегам.
3. Модель отвечает текстом или предлагает вызов инструмента.
4. Каждый вызов проходит через `Gate`: привязка к tenant, grounding,
   `Authorizer`, `Tool.Validate`, потолок операции.
5. `Allow` выполняет handler и возвращает результат в модель после маскирования
   по `sensitivity`-тегам результата.
6. `Deny` не валит запуск: он пишется в audit как `gate.denied` и считается в
   `TaskResult.Denied`.
7. `Escalate` возвращает `TaskApprovalRequired` и `PendingAction`. Ничего не
   выполнено, пока доверенный апрувер не вызовет `ExecuteApproved` или
   `flow.Resume`.
8. Готовый ответ получает `TaskResult.Label` и проходит `TaskConfig.Egress`
   до возврата вызывающему коду.

Подробное устройство каждого шага разобрано в разделе
[Concepts](concepts/architecture.md).

## Установка

```sh
go get github.com/KirillYuzh/Gobellim
```

Корневой модуль не требует сторонних зависимостей. `flow`, `knowledge`,
`memory`, `detect`, `httpapproval`, `store/sql`, `eval`, `testkit` и `plugins/*`
это необязательные пакеты или отдельные модули того же репозитория. Они не
импортируются корневым пакетом; направление импортов проверяет
`internal/importrules`.

## Быстрый старт

[Quickstart](get-started/quickstart.md) показывает один законченный use case:
приём тикета, инструмент возврата и обработку запроса на одобрение.

```go
engine, err := gobellim.New(
    gobellim.WithModel(model),
    gobellim.WithAuthorizer(authz),
    gobellim.WithAudit(gobellim.SlogSink{}),
)
if err != nil {
    return err
}

task, err := gobellim.NewTask[TicketInput, TriageOutput](engine, gobellim.TaskConfig{
    Name:        "ticket.triage",
    Instruction: "Classify the ticket and propose a reply.",
    Tools:       []gobellim.ToolDef{refund},
})
```

`gobellim.New` требует модель, authorizer и audit sink. Отсутствие любого из
них это `ErrInvalidConfig`: молчаливого запуска без audit или без проверки прав
нет. В тесте, где audit не проверяется, передайте явный
`gobellim.SlogSink{Logger: slog.New(slog.DiscardHandler)}`.

## Документация

### Get started

- [Quickstart](get-started/quickstart.md): один безопасный вызов от типов до
  результата.

### Concepts

- [Архитектура вызова](concepts/architecture.md): `Engine`, `Task`, `Model`,
  `Tool` и путь запроса.
- [Инструменты и типы](concepts/tools-and-schema.md): типизированные действия,
  схема из тегов, операции и валидация.
- [Доверие, метки и handles](concepts/trust-model.md): целостность,
  чувствительность, grounding, ответ и egress.
- [Gate](concepts/gate.md): порядок проверок, потолок операций и матрица
  решений.
- [Одобрение и workflow](concepts/human-in-the-loop.md): `PendingAction`,
  `ExecuteApproved`, `Suspension` и `flow`.
- [Контекст, знания и память](concepts/context-and-memory.md): `Context`,
  RAG-пайплайн, память и цитаты.
- [Потоковый вывод](concepts/streaming.md): `StreamingModel`, `RunStream` и
  сборка tool calls.
- [Наблюдаемость и audit](concepts/observability.md): события, метки, digest и
  подключение sinks.

### Guides

- [Одобрение одного действия](guides/approvals.md)
- [Многошаговые workflow](guides/flows.md)
- [HTTP-обработчики одобрения](guides/approval-http.md)
- [Production: развёртывание и интеграция](guides/production.md)
- [Knowledge и RAG](guides/knowledge.md)
- [Memory](guides/memory.md)
- [Детекторы и guardrails](guides/guardrails.md)
- [Модели и eval](guides/models.md)

### Reference

- [Теги schema](reference/schema-tags.md)
- [Ограничения и гарантии](reference/limitations.md)
- [Спецификация `DESIGN.md`](../DESIGN.md)
- [ADR 0001: streaming](adr/0001-streaming.md)
- [ADR 0002: durable flow](adr/0002-durable-flow.md)

### В репозитории

- [`DESIGN.md`](../DESIGN.md): полная спецификация и модель угроз.
- [`docs/adr/`](adr/): архитектурные решения.
- `examples/`: локальная Docker Compose-среда с веб-плейграундом и
  RAG-лабораторией (не входит в git).
- [`plugins/mcp/client`](../plugins/mcp/client/README.md): MCP-клиент.
- [`plugins/audit/langfuse`](../plugins/audit/langfuse/README.md),
  [`plugins/audit/otel`](../plugins/audit/otel/README.md): audit sinks.
- [`plugins/model/gigachat`](../plugins/model/gigachat/README.md),
  [`plugins/model/openai`](../plugins/model/openai/README.md),
  [`plugins/model/anthropic`](../plugins/model/anthropic/README.md): адаптеры
  моделей.

## Гарантии и границы

Кратко: модель не добирается до handler в обход `Gate`, неизвестный инструмент
и невалидные аргументы никогда не становятся `Allow`, одобрение привязано к
показанному действию и исполняется один раз, а audit не содержит сырых значений.

Полный список свойств и осознанных не-целей (exactly-once для внешнего эффекта,
DLP внутри `map`, data ACL и другие) вынесен в
[Reference: ограничения и гарантии](reference/limitations.md).
