# plugins/model/anthropic

Отдельный Go-модуль: адаптер `gobellim.Model` для Anthropic Messages API.

- Реализует `gobellim.Model` через `New(Config) (*Model, error)` и
  `Chat(ctx, gobellim.Request) (gobellim.Response, error)`.
- Использует только стандартную библиотеку (`net/http`), без SDK.
- Обязательные поля `Config`: `APIKey` и `Model`. `BaseURL` по умолчанию
  `https://api.anthropic.com`, `AnthropicVersion` — `2023-06-01`,
  `Timeout` — 60 секунд, `MaxTokens` — 1024 (если `Request.MaxTokens <= 0`).
- Системные сообщения уходят в top-level `system`; запрошенная `JSONSchema`
  дописывается в конец системного промпта с инструкцией вернуть один JSON-объект
  по схеме, потому что у Messages API нет нативного `response_format`.
- `ToolCall` ассистента становятся блоками `tool_use` (аргументы обязаны быть
  валидным JSON-объектом), результаты инструментов — блоками `tool_result`;
  подряд идущие сообщения одной роли объединяются в одно.
- Инструменты передаются как `{name, description, input_schema}` без изменения
  смысла JSON-схемы.
- Реализует `Stream(ctx, gobellim.Request) iter.Seq2[gobellim.StreamUpdate, error]`
  (`gobellim.StreamingModel`): POST с `stream: true`, разбор SSE
  (`message_start`, `content_block_start/delta/stop`, `message_delta`,
  `message_stop`, `error`) в `StreamTextDelta`, `StreamToolCallStart/Args/End`,
  `StreamUsage` и один финальный `StreamDone`. Усечённый поток и незакрытый
  tool call дают ошибку.
- Один HTTP-вызов на `Chat` и на `Stream`, без внутренних повторов. Ошибки
  провайдера содержат только HTTP-статус и тип ошибки (для `event: error`), без
  тела ответа, промпта и ключа. Таймаут и отмена `ctx` пробрасываются.
- Не логирует ключи и тела ошибок провайдера.
- Проходит контракт порта через `testkit/contract` (`TestModelContract`).

Использование: импортируйте
`github.com/KirillYuzh/Gobellim/plugins/model/anthropic` и передайте модель в
`gobellim.WithModel`, либо подключите модуль через `require`/`replace` из
собственного модуля.
