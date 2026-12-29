# Наблюдаемость и аудит

После запуска нужно понимать, что увидела модель, какие действия она
предложила, что решил `Gate`, сколько стоил вызов и почему он завершился
ошибкой. При этом текст промпта, сырые аргументы и секреты не должны попадать в
логи. В Gobellim эту роль выполняет отдельный audit-слой.

## Проблема

Обычный лог запроса содержит всё: пользовательский текст, аргументы
инструментов, ответ модели. Такой лог сам становится источником утечки и
затрудняет разбор инцидента, потому что секреты и полезные метки смешаны.

Audit в Gobellim не является защитой и не принимает решений. Это запись о том,
что уже произошло: метки, digest, решения, счётчики и классы ошибок. Защиту
обеспечивают `Gate`, метки, handles и одобрения.

## Ключевые понятия

| Понятие | Что это |
| --- | --- |
| `Sink` | Интерфейс приёмника: `Emit(ctx context.Context, e Event)`. |
| `Event` | Одно audit-событие с `Kind` и безопасными полями. |
| `EventKind` | Тип события, например `task.started`, `gate.denied`, `approval.granted`. |
| `PolicyVersion` | Строка `WithPolicyVersion`, которая попадает в каждое событие. |
| `ArgsDigest` | Digest аргументов действия. Позволяет сопоставить события, не храня значения. |
| `SlogSink` | Встроенный sink через `log/slog`. |

## Что попадает в событие

`Event` может содержать:

- `Kind`, `Time`, `RunID`, `Task`, `Flow`, `Step`;
- `PrincipalID`, `Tenant`, `Tool`, `Operation`;
- `Decision`, `Action`, `RuleIDs`, `PolicyVersion`;
- `ArgsDigest`, `Integrity`, `Sensitivity`;
- `Latency`, `Model`, `ModelCalls`, `ToolCalls`;
- `PromptTokens`, `CompletionTokens`, `TotalTokens`;
- `Collection`, `Hits`;
- `Error` как класс ошибки, не как сырой текст.

В событие не попадают текст промпта, сырые аргументы, секреты и карточка
одобрения. `Error` заполняется коротким классом (`budget`, `max-steps`,
`egress`, `approval-replay`, `claim-store-full` и другими), потому что сырой
текст ошибки может содержать данные приложения.

## Какие события пишутся

| Группа | События |
| --- | --- |
| Задача и модель | `task.started`, `task.completed`, `task.suspended`, `task.failed`, `model.completed`, `model.retried` |
| Gate и инструменты | `gate.allowed`, `gate.denied`, `gate.escalated`, `tool.completed` |
| Workflow и одобрение | `workflow.suspended`, `workflow.resumed`, `workflow.expired`, `workflow.failed`, `approval.requested`, `approval.granted`, `approval.denied` |

Завершение запуска всегда пишется одним событием:

- `task.completed` при валидном результате;
- `task.suspended` при `TaskApprovalRequired`;
- `task.failed` при ошибке, панике или незавершённом запуске.

Незавершённый запуск не считается успешным. Паника в инструменте пишется как
`task.failed` с ошибкой `panic`, после чего паника разворачивается дальше в ваш
сервер.

## Подключение sink

`Sink` передаётся в `Engine` и обязателен. В тесте, где audit не проверяется,
используйте явный `SlogSink` с `slog.DiscardHandler`:

```go
gobellim.WithAudit(gobellim.SlogSink{Logger: slog.New(slog.DiscardHandler)})
```

В рабочем коде можно передать `SlogSink` или внешний sink:

```go
sink, err := langfuse.New(langfuse.Config{
	Host:      "https://cloud.langfuse.com",
	PublicKey: os.Getenv("LANGFUSE_PUBLIC_KEY"),
	SecretKey: os.Getenv("LANGFUSE_SECRET_KEY"),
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

Для локального просмотра у Langfuse-sink есть
`langfuse.Config{DryRun: true, Writer: os.Stdout}`. Пакет
`plugins/audit/otel` отдаёт те же события как spans и метрики OpenTelemetry и
не блокирует запуск при недоступном экспортёре.

Требования к своему `Sink`:

- `Emit` вызывается на пути запроса, один раз на вызов модели и один раз на
  решение `Gate`;
- реализация должна быть безопасна для конкурентных вызовов;
- не выполняйте сетевой ввод-вывод в `Emit` синхронно: буферизуйте события и
  предоставьте `Close` для сброса;
- не добавляйте в события текст промпта, аргументы и секреты.

`WithPolicyVersion` штампует события версией политики. Это полезно, когда
правила меняются и нужно сравнить решения до и после изменения.

## Live-eval

`eval.NewLive(eval.Sampler{Every: N, Salt: "..."}, sink)` детерминированно
отбирает запуски по `RunID`, строит безопасный `eval.Record` из audit-событий и
отправляет его только по явному вызову `MaybeEmit`. Продакшн-audit при этом не
меняется.

## Дальше

- [Модели и eval](../guides/models.md)
- [Архитектура вызова](architecture.md)
- [Gate](gate.md)
- [`plugins/audit/langfuse`](../../plugins/audit/langfuse/README.md)
- [`plugins/audit/otel`](../../plugins/audit/otel/README.md)
