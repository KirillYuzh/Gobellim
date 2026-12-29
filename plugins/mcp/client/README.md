# plugins/mcp/client

Отдельный Go-модуль: минимальный клиент Model Context Protocol поверх
Streamable HTTP (JSON-RPC 2.0) и обёртка MCP-инструментов в `gobellim.Tool`.

- Конструктор: `New(Config) (*Client, error)`; методы `Initialize(ctx)`,
  `ListTools(ctx) ([]Tool, error)`, `CallTool(ctx, name, args) (CallResult, error)`.
  `ListTools` и `CallTool` сами выполняют handshake, если `Initialize` не был
  вызван; handshake и session id потокобезопасны.
- `Config`: `Endpoint` (обязателен, только `https`; `AllowInsecureHTTP` для
  локальных тестов), `Headers`, `Token` (Bearer, если `Authorization` не задан
  в `Headers`), `ProtocolVersion`, `HTTPClient`, `Timeout` (по умолчанию 30s на
  вызов), `MaxResponseBytes` (1 MiB), `MaxSchemaBytes` (64 KiB), `MaxTools`
  (256), `MaxPages` (16), `MaxArgsBytes` (256 KiB). Ноль берёт значение по
  умолчанию, отрицательное — `ErrInvalidConfig`.
- Транспорт: `initialize` → `notifications/initialized` → `tools/list` с
  пагинацией по `nextCursor` → `tools/call`. Ответ читается как
  `application/json` или `text/event-stream` (ожидается JSON-RPC ответ с
  нужным `id`); `202`/пустое тело допустимы для уведомлений. Повтор курсора,
  дубли имён инструментов и превышение лимитов — ошибки (`ErrProtocol` /
  `ErrInvalidResponse` / `ErrBudget`).
- Обёртка: `NewTool[Args, Result](ToolConfig[Args, Result])`. Приложение явно
  задаёт `Operation`, `Permission` и `Target` (обязателен для всего, кроме
  `Compute`), опционально `Description` и `Decode`. Имя и описание сервера
  ограничены по длине и управляющим символам. Схему аргументов для модели
  по-прежнему задаёт Go-тип `Args`; `Tool.InputSchema` из `tools/list`
  проверяется на размер/объектность, но в prompt не подставляется. `Operation` никогда не
  выводится из `Tool.Annotations`: аннотации сервера считаются недоверенной
  подсказкой и не участвуют в policy. `Run` маршалит аргументы, вызывает
  `CallTool` через обычный `Gate`, `isError` превращается в ошибку без текста
  сервера, результат декодируется через `Decode`, затем `structuredContent`,
  затем единственный текстовый JSON-блок.
- Безопасность: адрес с userinfo/fragment отклоняется, редиректы не уводят
  заголовки на другой origin, `http.Client` не мутируется, плагин ничего не
  логирует, ошибки содержат только метод, HTTP статус, RPC код и размер — не
  заголовки, токены, аргументы, тело ответа или текст ошибки сервера.
- Проходит контракт инструмента через `testkit/contract` (`CheckTool`).

Использование: импортируйте
`github.com/KirillYuzh/Gobellim/plugins/mcp/client` и передайте обёрнутые
инструменты в `gobellim.TaskConfig.Tools`.
