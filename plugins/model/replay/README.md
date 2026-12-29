# plugins/model/replay

Детерминированная запись и воспроизведение ответов модели (`gobellim.Model`)
без обращения к сети, плюс сравнение Gate-решений по событиям аудита.

## Что хранится в записи

Для каждого успешного вызова модели сохраняются только:

- `digest` — SHA-256 канонизированного запроса (роль, `content`, tool calls,
  описания и схемы инструментов, `JSONSchema`, `MaxTokens`); JSON-схемы и
  `Args` tool calls канонизируются по пробелам, порядку ключей и записи чисел
  (`1`, `1.0`, `1e0` дают один digest);
- `response` — `Message`, `Usage`, `Model`, `FinishReason`.

Сами сообщения запроса, промпт, аргументы запроса и секреты в файл не
попадают. При этом в файле есть ответы модели, включая её `content` и
аргументы созданных ею tool calls, поэтому запись следует хранить и передавать
как чувствительную тестовую фикстуру. Записывайте только тестовые или
обезличенные прогоны.

Tape — детерминированный JSON без времени и случайных данных. `Player`
ищет ответ по digest запроса и расходует записанные ответы для одного digest
по порядку. Неизвестный digest возвращает `ErrDigestMismatch`, исчерпание —
`ErrExhausted`; чужой ответ молча не подставляется.

`Load` строгий: отклоняет неизвестные поля, отсутствующий или `null` массив
`entries`, неверную версию и любой мусор после JSON-объекта tape. Пустой
`digest` отклоняется в `NewPlayer`; несколько записей с одним digest — это
намеренная очередь повторных ответов.

## Пример

```go
ctx := context.Background()

rec, err := replay.NewRecorder(realModel)
if err != nil {
	log.Fatal(err)
}
resp, err := rec.Chat(ctx, req) // записывает ответ вместе с digest запроса
if err != nil {
	log.Fatal(err)
}

var buf bytes.Buffer
if err := rec.Save(&buf); err != nil {
	log.Fatal(err)
}
// buf можно сохранить в тестовую фикстуру.

player, err := replay.Load(bytes.NewReader(buf.Bytes()))
if err != nil {
	log.Fatal(err)
}
replayed, err := player.Chat(ctx, req) // тот же ответ без сети
```

## Сравнение Gate-решений

```go
if err := replay.CompareGateEvents(recordedEvents, freshEvents); err != nil {
	log.Fatal(err) // например: gate event 1 Decision: got "deny", want "allow"
}
```

Сравниваются только Gate-события (`gate.allowed`, `gate.denied`,
`gate.escalated`) по полям `Kind`, `Tool`, `Operation`, `Decision`, `RuleIDs`,
`ArgsDigest`, `Integrity`. `RuleIDs` сравниваются как мультимножество (порядок
не важен, `nil` и пустой список эквивалентны). Время, латентность и прочие
поля/события игнорируются.
