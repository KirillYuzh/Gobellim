# Детекторы и guardrails

Пакет `detect` — необязательный сигнальный слой вокруг вызова модели: маскирует
PII/секреты в запросе, может повысить решение до `Escalate` или `Deny` и
восстанавливает оригиналы в ответе. Он не возвращает `Allow` и не повышает
метки: решение по действию модели принимает `Gate`.

> Это не DLP и не полная защита от prompt injection. Regex и эвристики дают
> сигнал, а не гарантию. Границы защиты — `Gate`, метки и egress gobellim.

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
`Deny`, `Escalate` или ошибку, модель не вызывается и возвращается ошибка.
Output-детекторы применяются к финальному ответу `Chat`.

Для `StreamingModel` используйте `detect.WrapStreamingModel`: дельты
восстанавливаются потоково, в том числе разрезанный между чанками плейсхолдер.
Output-детекторы в потоковой обёртке не поддерживаются и отклоняются при
создании.

## Руками

```go
insp, err := proc.Inspect(ctx, principal, detect.DirectionInput, text)
if err != nil {
	return err
}
switch insp.Action {
case detect.ActionMask:
	text = insp.Masked
	// insp.Mapping.Restore / RestoreJSON — вернуть оригиналы там, где это нужно
case detect.ActionEscalate, detect.ActionDeny:
	// запрос не идёт к модели как есть
}
```

Приоритет: `Deny > Escalate > Mask > None`. Каждое срабатывание и ошибка пишут
audit-событие (`detect.masked`, `detect.escalated`, `detect.denied`,
`detect.failed`) с rule IDs, действием, `Integrity=Untrusted` и principal/tenant;
текст и оригиналы в audit не попадают. Превышение `MaxBytes` возвращает
`gobellim.ErrBudget`.

## Встроенные правила

`BuiltinRules()` содержит 266 правил (46 ручных + 220 из gitleaks) с
валидаторами контрольных сумм, энтропии и форматов. Выбрать группы можно
опцией `detect.WithDataTypes(...)`, свой набор собрать через
`detect.NewRuleset(...)`. Происхождение правил и лицензии — в
`detect/NOTICE`.
