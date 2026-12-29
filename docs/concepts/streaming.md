# Потоковый вывод

Интерфейсу бывает нужно показывать текст ответа по мере генерации. При этом
модель может во время потока предложить вызов инструмента, и частично
полученный аргумент не должен попасть в handler. `Task.RunStream` отдаёт
потоковые обновления, сохраняя ту же проверку `Gate`, что и обычный `Run`.

## Проблема

Потоковый протокол провайдера несёт больше, чем текст: фрагменты аргументов
tool call, служебные события и usage. Если выполнять вызовы инструментов прямо
по мере прихода дельт, модель может успеть передать усечённый аргумент или
обойти обычную проверку. Если отдельный потоковый адаптер сам решает, что делать
с ошибкой провайдера, поведение `Run` и `RunStream` расходится.

Gobellim держит один путь:

- поток даёт обновления, но не вызывает handler;
- tool call собирается только после полного набора событий;
- собранный вызов идёт через тот же `Gate`, что и в обычном запуске;
- бюджет ограничивает объём по мере накопления, а не после ответа;
- модель без потоковой реализации всё равно отдаёт ту же последовательность
  обновлений.

## Ключевые понятия

| Понятие | Что это |
| --- | --- |
| `StreamingModel` | Необязательное расширение `Model`: `Stream(ctx, req) iter.Seq2[StreamUpdate, error]`. |
| `StreamUpdate` | Одно обновление с полем `Kind`; неиспользуемые поля равны нулю. |
| `StreamTextDelta` | Очередной фрагмент текста в `Text`. |
| `StreamToolCallStart` | Открытие tool call: индекс, id и имя. |
| `StreamToolCallArgs` | Фрагмент аргументов для индекса в `ArgsDelta`. |
| `StreamToolCallEnd` | Закрытие tool call. |
| `StreamUsage` | Usage вызова модели. |
| `StreamDone` | Завершение потока с `FinishReason` и `Model`. |
| `RunStream` | Метод `Task`, принимающий callback `func(StreamUpdate) error`. |

## Использование

```go
res, err := task.RunStream(ctx, p, in, func(u gobellim.StreamUpdate) error {
	switch u.Kind {
	case gobellim.StreamTextDelta:
		write(u.Text)
	case gobellim.StreamToolCallStart:
		startToolCall(u.ToolCallIndex, u.ToolName)
	case gobellim.StreamToolCallArgs:
		writeArgs(u.ToolCallIndex, u.ArgsDelta)
	case gobellim.StreamToolCallEnd:
		endToolCall(u.ToolCallIndex)
	}
	return nil
})
```

Если модель реализует `StreamingModel`, `Task` вызывает `Stream`. Если нет,
`Task` получает ответ через `Chat` и проигрывает его той же последовательностью
обновлений: текст, границы tool calls, usage и `StreamDone`.

Callback получает те же обновления в порядке потока. Если callback вернул
ошибку, запуск завершается ошибкой и `task.failed`, частичные обновления не
превращаются в успешный ответ.

## Инварианты потока

- Поток завершается ровно одним `StreamDone`, и это последнее обновление.
  Обновление после `StreamDone` это ошибка.
- Tool call существует только после пары `StreamToolCallStart` и
  `StreamToolCallEnd`. Незавершённый, дублирующийся или неизвестный tool call
  валит запуск до вызова handler.
- Отрицательный или дублирующийся индекс, отсутствие id или имени, аргументы
  для незапущенного вызова и несовпадающие id/имя в `End` это ошибки потока.
- Собранные tool calls исполняются только через обычный путь `runToolCall` и
  `Gate`.
- `Limits.MaxOutputBytes` проверяется по мере накопления текста и аргументов.
  Превышение отменяет поток, возвращает `ErrBudget` и не запускает handler.
- Ошибка потока, обрыв без `StreamDone`, `FinishReason` длины с tool calls или
  ошибка callback отменяют контекст и завершают запуск как `task.failed`.

## Невалидный JSON и повторы

Политика повтора невалидного JSON задаётся на задаче:

- `TaskConfig.InvalidJSONRetries == nil`: один повтор по умолчанию;
- `0`: повторы отключены;
- отрицательное значение: `ErrInvalidConfig`;
- положительное значение ограничено `Limits.MaxModelCalls`.

Повтор работает одинаково для `Run` и `RunStream` и пишется в audit как
`model.retried`. Адаптеры моделей не повторяют невалидный JSON внутри себя.

## Audit

Отдельного потокового события нет. После успешно завершённого потока пишется
`model.completed`; ошибка потока попадает в `task.failed`. Решение и
обоснование формата потока: [ADR 0001](../adr/0001-streaming.md).

## Дальше

- [Архитектура вызова](architecture.md)
- [Наблюдаемость и audit](observability.md)
- [Модели и eval](../guides/models.md)
