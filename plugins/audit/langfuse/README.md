# plugins/audit/langfuse

Отдельный Go-модуль: неблокирующий `gobellim.Sink` для Langfuse.

- Создаётся через `New(Config) (*Sink, error)` и закрывается `Close(ctx)`.
- Отправляет батчами только поля audit-события: метки, digest, решения и
  счётчики; промпты, сырые аргументы и секреты не передаются.
- `DryRun` пишет payload в `Writer` для локальной проверки.
- Проходит контракт порта через `testkit/contract` (`TestSinkContract`).
