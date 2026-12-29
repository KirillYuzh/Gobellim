# Модели и eval

Gobellim не привязан к провайдеру модели. Адаптер реализует порт `Model`,
переводит `Request` и `Response` в формат провайдера и не принимает решений
политики: повтор невалидного JSON, бюджеты и `Gate` остаются задачами ядра.
Готовые адаптеры лежат в отдельных модулях `plugins/model/*`.

## Проблема

Провайдеры отличаются форматом сообщений, tool calls, JSON Schema, OAuth и
потоковым протоколом. Если каждый адаптер сам повторяет неудачный JSON,
урезает промпт или логирует ошибки с телом ответа, поведение системы
различается от модели к модели, а ключи и данные попадают в ошибки и логи.

Gobellim задаёт общий порт и один цикл: адаптер делает один вызов, возвращает
`Response` или ошибку без тела ответа и ключа. `Task` применяет повторы,
бюджеты и `Gate`.

## Интерфейс модели

```go
type Model interface {
	Chat(ctx context.Context, req Request) (Response, error)
}
```

Необязательное расширение:

```go
type StreamingModel interface {
	Stream(ctx context.Context, req Request) iter.Seq2[StreamUpdate, error]
}
```

Адаптер обязан:

- не повторять запросы внутри себя;
- не логировать ключи, промпт и тело ошибки провайдера;
- возвращать ошибку без тела ответа и секретов;
- уважать отмену `ctx` и таймаут;
- проходить контракт `testkit/contract`, если он реализует поток.

Подробнее о потоке и `StreamUpdate`: [Потоковый вывод](../concepts/streaming.md).

## Готовые адаптеры

| Модуль | Провайдер | Особенности |
| --- | --- | --- |
| `plugins/model/gigachat` | GigaChat API | OAuth freemium, legacy `functions`/`function_call`, поток SSE с текстом, `function_call` и usage. |
| `plugins/model/openai` | OpenAI-compatible chat completions | `net/http` без SDK; `Config` задаёт `APIKey`, `BaseURL`, `Model`, `HTTPClient`, `Timeout`; умеет `response_format: json_schema` и поток. |
| `plugins/model/anthropic` | Anthropic Messages API | Системный промпт выносится в top-level `system`; `JSONSchema` дописывается в системный промпт; `tool_use` и `tool_result`; поток SSE. |
| `plugins/model/replay` | Запись и воспроизведение | Детерминированные ответы для тестов и сравнение решений `Gate`. |

Все три сетевых адаптера реализуют `StreamingModel` и не читают переменные
окружения: параметры передаёт приложение. Например:

```go
model, err := openai.New(openai.Config{
	APIKey:  os.Getenv("OPENAI_API_KEY"),
	BaseURL: "https://api.openai.com/v1",
	Model:   "gpt-4o-mini",
})
if err != nil {
	return err
}

engine, err := gobellim.New(
	gobellim.WithModel(model),
	gobellim.WithAuthorizer(authz),
	gobellim.WithAudit(sink),
)
```

Пустой ключ в OpenAI-адаптере отклоняется, если явно не задан `AllowNoAuth`
для локального сервера без аутентификации. Подробности и ограничения
провайдеров смотрите в README модулей:
[`gigachat`](../../plugins/model/gigachat/README.md),
[`openai`](../../plugins/model/openai/README.md),
[`anthropic`](../../plugins/model/anthropic/README.md).

## Запись и воспроизведение

`plugins/model/replay` сохраняет успешные ответы модели и возвращает их без
сети по digest запроса. В запись не попадают сообщения запроса, промпт и
секреты, но попадают ответы модели, поэтому файл записи храните как
чувствительную тестовую фикстуру.

```go
rec, err := replay.NewRecorder(realModel)
if err != nil {
	return err
}
resp, err := rec.Chat(ctx, req)
if err != nil {
	return err
}

var buf bytes.Buffer
if err := rec.Save(&buf); err != nil {
	return err
}

player, err := replay.Load(bytes.NewReader(buf.Bytes()))
if err != nil {
	return err
}
replayed, err := player.Chat(ctx, req)
```

Неизвестный digest даёт `ErrDigestMismatch`, исчерпание записанных ответов
даёт `ErrExhausted`. Чужой ответ молча не подставляется.

Сравнение решений `Gate` по audit-событиям:

```go
if err := replay.CompareGateEvents(recordedEvents, freshEvents); err != nil {
	return err
}
```

Сравниваются только события `gate.allowed`, `gate.denied`, `gate.escalated` по
полям `Kind`, `Tool`, `Operation`, `Decision`, `RuleIDs`, `ArgsDigest` и
`Integrity`. Время, задержка и прочие поля игнорируются. Подробнее:
[`plugins/model/replay`](../../plugins/model/replay/README.md).

## Live-eval

`eval.NewLive(eval.Sampler{Every: N, Salt: "..."}, sink)` детерминированно
отбирает запуски по `RunID`, строит безопасный `eval.Record` из audit-событий и
отправляет его только по явному вызову `MaybeEmit`. Продакшн-audit при этом не
меняется.

## Дальше

- [Наблюдаемость и audit](../concepts/observability.md)
- [Потоковый вывод](../concepts/streaming.md)
- [Архитектура вызова](../concepts/architecture.md)
