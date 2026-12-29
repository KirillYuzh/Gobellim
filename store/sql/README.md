# store/sql

Необязательный пакет `store/sql` — адаптер поверх `database/sql` для двух портов
`flow`:

- `Store` (`gobellim.ClaimStore`) хранит одноразовые approval nonce: `Claim`
  атомарно вставляет nonce, дубликат это `(false, nil)`, `Prune` удаляет
  истёкшие;
- `RunStore` (`flow.RunStore`) хранит durable-чекпоинты workflow с lease и
  fencing: `Load`, `Acquire`, `Save`, `Release`.

Пакет не поднимает БД, не импортирует драйвер и не создаёт таблицы: схемы это
миграции приложения. Он работает с тем `*sql.DB`, который передал сервис.

## Схема

PostgreSQL:

```sql
CREATE TABLE gobellim_claims (
    nonce      TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX gobellim_claims_expires_at ON gobellim_claims (expires_at);

CREATE TABLE gobellim_runs (
    run_id      TEXT PRIMARY KEY,
    fence       BIGINT NOT NULL,
    lease_until TIMESTAMPTZ,
    record      JSONB,
    updated_at  TIMESTAMPTZ NOT NULL
);
```

SQLite:

```sql
CREATE TABLE gobellim_claims (
    nonce      TEXT PRIMARY KEY,
    expires_at TIMESTAMP NOT NULL
);
CREATE INDEX gobellim_claims_expires_at ON gobellim_claims (expires_at);

CREATE TABLE gobellim_runs (
    run_id      TEXT PRIMARY KEY,
    fence       INTEGER NOT NULL,
    lease_until TIMESTAMP,
    record      TEXT,
    updated_at  TIMESTAMP NOT NULL
);
```

`record` это JSON-кодированный `flow.RunRecord`. `NULL` значит, что запуск ещё
не сохранял чекпоинт: `Acquire` создаёт строку, но `Load` после него и до
первого `Save` возвращает `(zero, false, nil)`. `lease_until` и `updated_at`
драйвер должен читать как `time.Time`; в SQLite объявляйте колонки
`TIMESTAMP`, чтобы драйвер разбирал их в время.

## Подключение

Для PostgreSQL передайте `$N`-плейсхолдеры, для SQLite достаточно значения по
умолчанию `?`:

```go
claims, err := sqlstore.New(db, sqlstore.Placeholder(func(i int) string {
    return fmt.Sprintf("$%d", i)
}))
if err != nil {
    return err
}
runs, err := sqlstore.NewRunStore(db, sqlstore.RunPlaceholder(func(i int) string {
    return fmt.Sprintf("$%d", i)
}))
if err != nil {
    return err
}

engine, err := gobellim.New(
    gobellim.WithModel(model),
    gobellim.WithAuthorizer(authz),
    gobellim.WithAudit(audit),
    gobellim.WithClaimStore(claims),
)
if err != nil {
    return err
}
wf, err := flow.FromEngine[RefundCase](engine, "refund",
    flow.WithRunStore(runs, 30*time.Second),
)
```

`flow.FromEngine` берёт claim store и sealer у `Engine`, но `RunStore` нужно
передать явно через `flow.WithRunStore`. Для нескольких реплик общими должны
быть и `claims`, и `runs`, и ключ подписи `Engine`.

## Поведение `RunStore`

- `Acquire` выполняет один оператор `INSERT ... ON CONFLICT (run_id) DO UPDATE
  SET ... WHERE lease_until IS NULL OR lease_until <= now RETURNING fence,
  lease_until`. Живой lease даёт `(zero, false, nil)`, иначе `fence` растёт
  монотонно и возвращается lease до `now+ttl`. Отменённый контекст возвращает
  `ctx.Err()` без запроса.
- `Save` пишет только при совпадающих `run_id`, `fence` и `lease_until =
  lease.ExpiresAt`, и только если `lease_until > now`; иначе ошибка оборачивает
  `flow.ErrLeaseLost` и строка не меняется. `RowsAffected == 0` это
  `ErrLeaseLost`. Отменённый контекст тоже оборачивает `ErrLeaseLost` и
  `ctx.Err()`. `Save` сам проставляет `RunID`, `Fence` и `UpdatedAt` записи.
- `Release` очищает lease при совпадении `run_id` и `fence`; истёкший, но
  совпадающий fence тоже освобождается. Чужой `RunID` или отсутствующая
  строка — `ErrLeaseLost`.
- Время нормализуется к UTC и микросекундам. PostgreSQL `TIMESTAMPTZ` хранит
  микросекунды, поэтому сравнение `lease_until = ExpiresAt` переживает
  round-trip через драйвер.
- `Save` кодирует запись через `encoding/json` без HTML-экранирования:
  `Suspension.Card.Args` это raw JSON, и превращение `<hN>` в `\u003c...`
  сломало бы проверку подписи `Suspension` после `Load`.
- `owner` из `Acquire` не сохраняется в строке: владение определяется `fence` и
  сроком lease, как и в `flow.MemRunStore`.

## Совместимость и ограничения

- `RunStore` требует `ON CONFLICT ... DO UPDATE ... WHERE ... RETURNING`:
  PostgreSQL 9.5+ и SQLite 3.35+ (upsert с 3.24, `RETURNING` с 3.35). MySQL не
  поддерживается, потому что в нём нет `RETURNING` и другой синтаксис upsert.
- `Store` для claims поддерживает MySQL сочетанием
  `InsertPrefix("INSERT IGNORE")` и `ConflictClause("")`.
- Схема и SQL проверяются unit-тестами с fake-БД, без живого сервера: перед
  production прогоните миграции и интеграционный тест на своей версии
  PostgreSQL/SQLite и драйвера.
- `encoding/json` уплотняет пробелы внутри `json.RawMessage`; gobellim строит
  `Suspension.Card.Args` компактно, и приложение должно сохранять это свойство,
  если карточка собирается вручную. Подпись `Suspension` покрывает байты
  `Card.Args`.
- В `record` лежат состояние workflow и `Suspension` с маскированными
  аргументами. Таблица должна быть защищена как серверное хранилище состояния:
  наружу её содержимое не отдаётся и не логируется.
