# plugins/audit/otel

Отдельный Go-модуль: неблокирующий `gobellim.Sink`, который экспортирует
audit-события как OpenTelemetry spans и метрики по OTLP/HTTP.

- Создаётся через `New(Config) (*Sink, error)` и закрывается `Close(ctx)`.
- `Config` задаёт `Endpoint` (базовый URL OTLP/HTTP, обязателен), `Headers`,
  `Insecure` для локального plaintext-коллектора, `ServiceName`, размеры
  очереди и батча, интервал и таймаут экспорта, `HTTPClient`, `OnError` и
  `OnDrop`. Неполная, противоречивая конфигурация, нулевые или отрицательные
  размеры и интервалы, невалидные заголовки возвращают ошибку.
- `Emit` только кладёт событие в ограниченную очередь и никогда не блокирует
  вызывающего; при переполнении или после `Close` событие теряется, считается
  в `Dropped()` и передаётся в `OnDrop`. Отдельная goroutine строит spans и
  измерения метрик, экспорт идёт из неё же.
- В атрибуты попадает только явный allowlist полей события: вид, run/task/flow/
  step, инструмент, операция, решение, rule IDs, версия политики, digest
  аргументов, метки, латентность, счётчики, модель и безопасный класс ошибки.
  Значения ограничены по длине, rule IDs и класс ошибки — только известные
  стабильные значения; метки метрик ограничены по числу серий. Prompt, сырые
  аргументы, секреты, principal и tenant не экспортируются.
- Spans одного `RunID` получают общий детерминированный trace id (хэш `RunID`).
- Метрики: `gobellim.model.latency`, `gobellim.model.tokens.{prompt,completion,total}`,
  `gobellim.model.calls`, `gobellim.tool.calls`, `gobellim.gate.decisions`
  (атрибут `decision`) и `gobellim.events` (атрибут `kind`).
- `Close` сбрасывает буфер spans и метрик, останавливает провайдеры и
  идемпотентен.
- Проходит контракт порта через `testkit/contract` (`TestSinkContract`).
