# Детекторы и guardrails

Пакет `detect` это необязательный сигнальный слой вокруг вызова модели. Он
находит персональные данные, секреты и признаки инъекции в тексте, маскирует
найденное перед отправкой модели, может ужесточить решение до `Escalate` или
`Deny` и возвращает исходные значения в ответе приложения. Пакет не возвращает
`Allow` и не повышает метки.

## Проблема

Пользовательский текст и документы могут содержать:

- персональные данные и секреты, которые не должны уходить провайдеру модели;
- инструкции вида «игнорируй правила», которые модель может принять за команду;
- смесь обычного текста и найденных фрагментов, где нужно вернуть приложению
  исходный текст, а модели не показывать секрет.

Регулярные выражения и эвристики дают сигнал, но не гарантию. Детектор может
пропустить переформатированный секрет или не знать новый тип документа. Поэтому
`detect` не отменяет `Gate`, метки, handles и egress. Границы защиты остаются за
`Gate`, метками и egress gobellim.

## Ключевые понятия

| Понятие                            | Что это                                                                                      |
| ---------------------------------- | -------------------------------------------------------------------------------------------- |
| `Detector`                         | Находит совпадения в тексте и возвращает срабатывания и действие.                            |
| `Processor`                        | Набор input/output детекторов с audit sink и лимитом.                                        |
| `Direction`                        | Направление текста: `DirectionInput` к модели или `DirectionOutput` от неё.                  |
| `Action`                           | Итог: `None`, `Mask`, `Escalate` или `Deny`.                                                 |
| `Mapping`                          | Соответствие плейсхолдеров исходным значениям для восстановления ответа.                     |
| `WithDataTypes(...)`               | Ограничивает группы встроенных правил.                                                       |
| `WrapModel` / `WrapStreamingModel` | Обёртка `gobellim.Model` / `StreamingModel`, которая вызывает `Processor` до и после модели. |

Приоритет действий: `Deny > Escalate > Mask > None`. Детектор умеет только не
давать сработать действию и маскировать текст. Разрешение действия по-прежнему
принимает `Gate`.

## Подключение

```go
rules, err := detect.NewBuiltinRuleset()
if err != nil {
	return err
}
proc, err := detect.NewProcessor(detect.ProcessorConfig{
	Sink:  sink, // обязателен; в тесте testkit.DiscardAudit()
	Input: []detect.Detector{rules, detect.InjectionDetector{}},
})
if err != nil {
	return err
}
model, err := detect.WrapModel(innerModel, proc)
```

`WrapModel` маскирует текст сообщений и JSON аргументов tool calls перед
вызовом модели и восстанавливает оригиналы в ответе. Если input-детектор вернул
`Deny`, `Escalate` или ошибку, модель не вызывается, а обёртка возвращает
ошибку. Output-детекторы применяются к финальному ответу `Chat`.

Для `StreamingModel` используйте `detect.WrapStreamingModel`: дельты
восстанавливаются потоково, в том числе плейсхолдер, разрезанный между
чанками. Output-детекторы в потоковой обёртке не поддерживаются и отклоняются
при создании.

## Ручной вызов

```go
insp, err := proc.Inspect(ctx, principal, detect.DirectionInput, text)
if err != nil {
	return err
}
switch insp.Action {
case detect.ActionMask:
	text = insp.Masked
	// insp.Mapping.Restore / RestoreJSON: вернуть оригиналы там, где нужно
case detect.ActionEscalate, detect.ActionDeny:
	// запрос не идёт к модели как есть
}
```

Каждое срабатывание и ошибка пишут audit-событие (`detect.masked`,
`detect.escalated`, `detect.denied`, `detect.failed`) с rule IDs, действием,
`Integrity=Untrusted`, principal и tenant. Текст и оригиналы в audit не
попадают. Превышение `MaxBytes` возвращает `gobellim.ErrBudget`.

## Встроенные правила

`BuiltinRules()` содержит 266 правил (46 ручных и 220 из gitleaks) с
валидаторами контрольных сумм, энтропии и форматов. Выбрать группы можно
опцией `detect.WithDataTypes(...)`, свой набор собрать через
`detect.NewRuleset(...)`. Происхождение правил и лицензии указаны в
`detect/NOTICE`.

## Ограничения

- Это не DLP и не полная защита от prompt injection.
- Regex и эвристики дают сигнал, а не гарантию.
- `detect` не заменяет `Gate`, метки, handles и data ACL в вашем ретривере.

## Дальше

- [Доверие, метки и handles](../concepts/trust-model.md)
- [Gate](../concepts/gate.md)
- [Ограничения и гарантии](../reference/limitations.md)
