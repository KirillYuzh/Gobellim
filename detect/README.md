# detect

Необязательный пакет `detect` — детерминированные сигнальные детекторы и
процессор входа/выхода вокруг вызова модели. Он умеет маскировать, повышать
решение до `Escalate` и отказывать (`Deny`). У него нет `Allow`: решение по
действию модели по-прежнему принимает `Gate`, метки не повышаются.

Это не DLP и не полная защита от prompt injection. Regex и эвристики дают
сигнал: пропуск не обещание, инъекцию можно перефразировать или закодировать.
Для полной защиты нужны обычные границы gobellim — `Gate`, метки, egress.

## Правила

Движок адаптирован из `cloud-ru/guardrails-llm-filter`: RE2-правила с
пост-валидаторами (Luhn, СНИЛС, ИНН, ОГРН/ОГРНИП, IBAN mod-97, email ASCII,
форма карты, IP v4/v6 public/private, entropy, banlist, min length), слияние
пересекающихся совпадений в объединённый span, дедупликация одинаковых
оригиналов и нумерация плейсхолдеров с учётом уже присутствующих в тексте
литералов `<TYPE_N>`.

`BuiltinRules()` возвращает каталог из 266 правил: 46 ручных и 220 из gitleaks.
Происхождение и лицензии описаны в [NOTICE](NOTICE).

```go
rules, err := detect.NewBuiltinRuleset()
// или только выбранные группы:
rules, err = detect.NewBuiltinRuleset(detect.WithDataTypes(detect.PersonalData, detect.APIKeys))
```

Свой набор правил собирается через `detect.NewRuleset(rules...)`.

## Процессор и audit

```go
rec := &testkit.Recorder{} // в production — свой gobellim.Sink
proc, err := detect.NewProcessor(detect.ProcessorConfig{
    Sink:  rec,
    Input: []detect.Detector{rules, detect.InjectionDetector{}},
})
insp, err := proc.Inspect(ctx, principal, detect.DirectionInput, text)
```

Приоритет действий: `Deny > Escalate > Mask > None`. Ошибка детектора,
неизвестное действие, `ActionNone` с rule IDs, конфликт mapping или превышение
`MaxBytes` возвращают ошибку (`ErrBudget` для размера) и пишут
`detect.failed`; ничего не «проходит безопасно». События
`detect.masked` / `detect.escalated` / `detect.denied` / `detect.failed`
содержат rule IDs, действие, `Integrity=Untrusted`, principal/tenant и класс
ошибки; сырой текст и оригиналы в audit не попадают.

## Обёртка модели

```go
model, err := detect.WrapModel(inner, proc)
// для StreamingModel; output-детекторы в stream не поддерживаются и отклоняются
streamModel, err := detect.WrapStreamingModel(innerStream, proc)
```

Обёртка маскирует `Request.Messages` (включая JSON аргументов tool calls),
восстанавливает `Response.Message.Content` и `Response.Message.ToolCalls.Args`
обратно, а в `Stream` восстанавливает `TextDelta` и `ArgsDelta` потоково, в том
числе плейсхолдер, разрезанный между чанками. Input-отказ не вызывает модель.
Output-детекторы применяются к финальному ответу `Chat`; для `Stream` их
конфигурация отклоняется явно.

## Ограничения

- Это сигнальный слой, а не DLP; правила — best-effort.
- `InjectionDetector` — набор детерминированных эвристик с `Escalate`, без
  NFKC-нормализации и без обещания поймать любую инъекцию.
- Неизвестный плейсхолдер при восстановлении остаётся как есть: mapping не
  вставляет чужие значения.
