# Аудит рельсов

Дата: 2026-12-15.

## Окружение и инструменты

- `go`: go1.24.1 darwin/arm64; в `go.mod` указан `go 1.24.0`.
- `.bin/gofumpt`: v0.7.0 (go1.24.1). Makefile использует fallback на
  `.bin/gofumpt`, если бинаря нет в PATH.
- `.bin/golangci-lint`: v2.13.0. Makefile использует fallback на
  `.bin/golangci-lint`, если бинаря нет в PATH.
- `govulncheck`: в PATH отсутствует. `make vuln` запускает
  `go run ...@latest` и требует сеть, поэтому в `make verify` не входит.

## Единая проверка

- `make verify` — единственная команда локально и в CI (`test` job workflow
  `ci.yml`). Она обходит все `go.mod` (корень, `examples/web`,
  `plugins/model/gigachat`, `plugins/model/replay`, `plugins/model/openai`,
  `plugins/model/anthropic`, `plugins/mcp/client`, `plugins/audit/langfuse`,
  `plugins/audit/otel`): build, vet, test с `-race -shuffle=on -count=1`,
  gofumpt и golangci-lint.
- В CI при отсутствии gofumpt или golangci-lint `make verify` падает; локально
  печатает предупреждение до запуска проверок.
- Не входят в `make verify`: `tidy-check`, `vuln` и бенчмарк из CI.

## Детерминированный слой

- `internal/importrules` проверяет: корень не импортирует optional-пакеты
  (`flow`, `knowledge`, `memory`, `detect`, `httpapproval`, `store/sql`,
  `plugins/*`, `eval`); runtime-пакеты не импортируют друг друга (исключения:
  `store/sql` и `httpapproval` могут импортировать `flow`); у корня нет
  `require` в `go.mod`; плагины лежат только в `plugins/<kind>/<name>`
  отдельными модулями с `README.md` и тестом, импортирующим
  `testkit/contract`.
- Там же структурные запреты: `func init()`, blank-импорты, `reflect` в
  плагинах, исполнение инструмента `.run()` вне `gate.go`, `time.Now()` в
  корне вне файлов настройки часов, `V2`/`Legacy`-дубли, неучтённые маркеры
  `WORKAROUND(...)`/`shortcut:` (см. `docs/agent/WORKAROUNDS.md`).
- `.golangci.yml`: `forbidigo` запрещает `fmt.Print*`/`fmt.Fprint*` и
  `os.Getenv`/`os.LookupEnv` в библиотечном коде (исключения: `examples/`,
  `tools/`, тесты); `depguard` держит границы core и plugin-модулей; `gosec`
  исключение для SQL-адаптера ограничено `store/sql/sql.go`.
- `docs/agent/FEATURE_MAP.md` проверяется в обе стороны: статус «есть» без
  пути роняет тест, Go-каталог без строки в карте тоже.
- `tools/newplugin` создаёт скелет `plugins/<kind>/<name>`: `go.mod`,
  `README.md`, реализацию порта, conformance-тест и строку в карте фич.
- `testkit/contract` покрывает `Model`, `StreamingModel`, `ClaimStore`,
  `Sink` и `Tool`; streaming-адаптеры обязаны пройти `CheckStreamingModel`,
  MCP-обёртки инструментов — `CheckTool`.

## Осознанные ограничения

- Сгенерированный `tools/newplugin` model-плагин — заглушка, проходящая
  conformance по форме; её `Chat` нужно заменить реальным вызовом провайдера.
- `time.Now` в плагинах и `store/sql` не инжектируется часами; структурный
  запрет покрывает корневой пакет, где часы уже есть.
- Контракт `Sink` проверяет конкурентность и отсутствие блокировки; отсутствие
  секретов в конкретном экспортёре проверяется тестами этого экспортёра.
- `plugins/audit/otel` — отдельный модуль с официальным OpenTelemetry SDK;
  корневой `go.mod` остаётся stdlib-only. Проверка отсутствия prompt/аргументов
  в атрибутах живёт в тестах этого модуля.

## Открытые вопросы

- Нужен ли отдельный `verify-go` только для затронутых пакетов и как
  определять затронутые пакеты.
- Стоит ли вынести `Clock` в конфигурацию плагинов и `store/sql`, чтобы
  запретить `time.Now` во всём дереве.
