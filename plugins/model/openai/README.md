# plugins/model/openai

Отдельный Go-модуль: адаптер `gobellim.Model` для OpenAI-compatible API
chat completions (`net/http`, без SDK и внешних зависимостей).

- Конструктор: `New(Config) (*Model, error)`; вызов: `Chat(ctx, gobellim.Request)`.
- `Config`: `APIKey`, `AllowNoAuth`, `BaseURL` (по умолчанию
  `https://api.openai.com/v1`), `Model`, `HTTPClient`, `Timeout` (по умолчанию
  60s), `DisableStreamUsage`. Адаптер не читает переменные окружения: все
  параметры передаёт приложение. Пустой ключ отклоняется, если явно не задан
  `AllowNoAuth` для локального сервера без аутентификации.
- Сообщения `system`/`user`/`assistant`/`tool`, tool calls и `tool_call_id`
  переводятся в формат OpenAI без изменения смысла. Пустая JSON-схема
  инструмента заменяется на `{"type":"object","properties":{}}`, остальные
  схемы передаются как есть.
- `JSONSchema` запроса отправляется в `response_format` с типом `json_schema`
  и именем `response`. `strict: true` выставляется только если схема уже
  удовлетворяет строгому подмножеству OpenAI (во всех объектах
  `additionalProperties: false` и перечислены все `properties`); иначе
  отправляется `strict: false` с исходной схемой, потому что переписывание
  схемы изменило бы семантику валидации. Невалидный JSON схемы — ошибка до
  отправки запроса.
- `finish_reason` (`stop`, `tool_calls`, `length`, прочие) маппится в
  константы ядра; наличие tool calls всегда даёт `FinishToolCalls`.
  `Usage` нормализуется: отрицательные значения обнуляются, `total_tokens`
  не меньше суммы prompt и completion.
- Сбой провайдера возвращает ошибку только со статусом HTTP: тело ответа,
  ключ и промпт в ошибку не попадают. Ответ читается с лимитом, `ctx` и
  `Timeout` прерывают вызов, повторов внутри адаптера нет (политика повторов
  принадлежит конфигурации задачи). Адаптер ничего не логирует.
- `Stream(ctx, req)` реализует `gobellim.StreamingModel`: тот же запрос, что и
  `Chat`, с `stream: true` и `stream_options: {"include_usage": true}`
  (последнее можно отключить через `DisableStreamUsage` для совместимых
  серверов, которые это поле не принимают). SSE читается построчно с
  ограничениями на длину строки и тела; `data: ...` превращается в дельты
  текста, старт/аргументы/конец tool calls, `usage` и финальный `StreamDone`.
  Поток обязан завершиться `[DONE]`; обрыв, битый JSON, `error`-payload
  провайдера или неполный tool call дают ошибку без `StreamDone`. Ошибки
  провайдера не содержат тело ответа и ключ, повторов нет, отмена `ctx` и
  `Timeout` прерывают чтение.
- Проходит контракты портов через `testkit/contract` (`TestModelContract`,
  `TestStreamingContract`).

Использование: импортируйте
`github.com/KirillYuzh/Gobellim/plugins/model/openai` и передайте модель в
`gobellim.WithModel`, либо подключите модуль через `require`/`replace` из
собственного модуля.
