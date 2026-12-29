# Memory

Пакет `memory` даёт типы и проверки для истории, рабочей и долгой памяти
LLM-задачи. Хранилище реализует приложение. Пакет изолирует записи по tenant,
пользователю, потоку и ресурсу, отбрасывает секреты из контекста модели и
передаёт несекретные записи как `gobellim.Context`.

## Проблема

Если просто дописывать сообщения и факты в общий список и отправлять их модели,
получаются три проблемы:

- записи одного tenant или пользователя могут попасть в контекст другого;
- сохранённый секрет уходит в промпт при следующем запросе;
- модель может ссылаться на память как на доверенный факт, хотя это внешний
  текст.

`memory` закрывает общую часть: проверяет форму записей и границы `Scope`,
фильтрует `Secret`, строит `Context` с меткой `Untrusted` и не позволяет модели
самостоятельно выбрать tenant, `Kind` или `Sensitivity`.

```mermaid
flowchart LR
    A["Scope: tenant, principal, thread, resource"] --> B["LoadContext или SearchContext"]
    B --> C["ваш Store или Searcher"]
    C --> D["проверка scope и фильтр Secret"]
    D --> E["gobellim.Context с меткой Untrusted"]
    E --> F["Task или memory.recall"]
```

## Типы и функции

| Тип или функция        | Назначение                                                                                            |
| ---------------------- | ----------------------------------------------------------------------------------------------------- |
| `memory.Scope`         | `TenantID`, `PrincipalID`, `ResourceType`, `ResourceID`, `ThreadID`.                                  |
| `memory.Record`        | Запись: `ID`, `Scope`, `Kind`, `Text`, `Sensitivity`, `Source`, `CreatedAt`, `ExpiresAt`, `Metadata`. |
| `memory.Kind`          | `History`, `Working`, `Semantic`; нулевое значение отклоняется.                                       |
| `memory.Sensitivity`   | `Public`, `Internal`, `Patterns`, `Secret`; `Unclassified` отклоняется.                               |
| `memory.LoadQuery`     | `Kind` и `Limit`.                                                                                     |
| `memory.Store`         | `Append(ctx, Record)`, `Load(ctx, Scope, LoadQuery)`, `Delete(ctx, Scope, ids)`.                      |
| `memory.Searcher`      | `Search(ctx, Scope, query, topK) ([]Record, error)`.                                                  |
| `memory.Save`          | Проверить запись и вызвать `Store.Append`.                                                            |
| `memory.LoadContext`   | Загрузить записи вида `Kind` и собрать `gobellim.Context`.                                            |
| `memory.SearchContext` | Найти записи через `Searcher` и собрать `gobellim.Context`.                                           |
| `memory.NewSearchTool` | `OperationRead` инструмент recall для модели.                                                         |

Проверки:

- `Scope.Validate` требует непустые `TenantID` и `PrincipalID`; ошибка это
  `ErrInvalidScope`.
- `Save` требует непустые `ID`, `Kind`, `Sensitivity` и `Text`; иначе
  `ErrInvalidRecord`.
- `LoadContext` проверяет, что каждая загруженная запись принадлежит тому же
  tenant и principal, а при заданных `ThreadID` или `ResourceID` совпадает с
  ними, и что `Kind` равен запрошенному. Нарушение даёт `ErrTenantMismatch` или
  `ErrInvalidRecord`.
- `SearchContext` проверяет tenant, principal, thread и resource, а `Kind` у
  записей может быть любым.
- `LoadQuery.Limit`: по умолчанию 50, максимум 500.
- `topK` в `SearchContext`: по умолчанию 5, максимум 50.
- Отрицательные значения и значения выше максимума дают `ErrInvalidQuery`.
- `nil` `Store` или `Searcher` дают `ErrInvalidConfig`, а `nil` context —
  `ErrInvalidQuery`.

## Что попадает в контекст модели

`LoadContext` и `SearchContext` собирают `gobellim.Context` из записей:

- записи с `Sensitivity=Secret` и пустым текстом пропускаются;
- остальные блоки получают `Source` записи или
  `SourceRef{Kind: "memory", ID: rec.ID}` и sensitivity записи;
- все блоки `Context` имеют целостность `Untrusted`.

`memory` не повышает доверие к сохранённому тексту и не делает его пригодным
для `ground`. Это внешние данные, даже если их когда-то записал пользователь.
`Task` маскирует блоки с `Sensitivity=Patterns` при отправке модели и учитывает
их в `TaskResult.Label`.

`Sensitivity` записи выбирает приложение, а не модель. Не позволяйте аргументу
инструмента задавать `sensitivity` или `tenant`.

## SQL и обязанности адаптера

Пакет не содержит SQL-адаптера. Ниже компактная схема для `Store` и `Searcher`
в приложении.

```sql
CREATE TABLE memory_records (
    id             text PRIMARY KEY,
    tenant_id      text NOT NULL,
    principal_id   text NOT NULL,
    resource_type  text NOT NULL DEFAULT '',
    resource_id    text NOT NULL DEFAULT '',
    thread_id      text NOT NULL DEFAULT '',
    kind           text NOT NULL,
    text           text NOT NULL,
    sensitivity    text NOT NULL,
    source_kind    text NOT NULL DEFAULT '',
    source_id      text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz,
    metadata       jsonb NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX memory_records_scope_idx
    ON memory_records (tenant_id, principal_id, thread_id, resource_id, kind, created_at);
```

Адаптер `Store` и `Searcher` обязан:

- применять фильтр scope в каждом запросе: `tenant_id`, `principal_id`, а также
  `thread_id` и `resource_id`, если они заданы в `Scope`;
- фильтровать TTL: `expires_at IS NULL OR expires_at > now()`;
- ограничивать `Delete` тем же scope, чтобы нельзя было удалить чужие записи по
  переданному `id`;
- не писать сырой `Text`, найденные записи и поисковый запрос в audit или логи;
  для событий годятся `ID`, scope, `Kind`, счётчики и digest.

TTL и удаление просроченных записей проверяет адаптер: `memory` передаёт
`Record.ExpiresAt`, но не смотрит на время при чтении. Пример `Load`:

```go
const loadSQL = `
SELECT id, tenant_id, principal_id, resource_type, resource_id, thread_id,
       kind, text, sensitivity, source_kind, source_id, created_at, expires_at
FROM memory_records
WHERE tenant_id = $1
  AND principal_id = $2
  AND kind = $3
  AND ($4 = '' OR thread_id = $4)
  AND ($5 = '' OR resource_id = $5)
  AND (expires_at IS NULL OR expires_at > now())
ORDER BY created_at DESC
LIMIT $6`
```

Если поиск идёт по эмбеддингам или полнотекстовому индексу, добавьте тот же
фильтр scope и TTL в запрос `Searcher.Search`. `Searcher` не должен возвращать
записи из другого tenant или principal даже по ошибке индекса.

## Запись и чтение из приложения

```go
scope := memory.Scope{
	TenantID:    p.Tenant,
	PrincipalID: p.UserID,
	ThreadID:    threadID,
}

err := memory.Save(ctx, store, memory.Record{
	ID:          "mem-1",
	Scope:       scope,
	Kind:        memory.Working,
	Text:        "Клиент выбрал доставку курьером",
	Sensitivity: memory.Internal,
	Source:      gobellim.SourceRef{Kind: "ticket", ID: "T-100"},
	ExpiresAt:   time.Now().Add(24 * time.Hour),
})
if err != nil {
	return err
}

history, err := memory.LoadContext(ctx, store, scope, memory.LoadQuery{
	Kind: memory.History, Limit: 20,
})
if err != nil {
	return err
}

semantic, err := memory.SearchContext(ctx, searcher, scope, "предпочтения доставки", 5)
if err != nil {
	return err
}
```

`history` и `semantic` имеют тип `gobellim.Context`. Положите их в поле входа
задачи или в результат инструмента, а не в строковый аргумент:

```go
type ReplyInput struct {
	TicketID string `gobellim:"source=application,required"`
	Memory   gobellim.Context
}
```

## Recall для модели

`memory.NewSearchTool` делает инструмент чтения, привязанный к scope текущего
`Principal`:

```go
recall, err := memory.NewSearchTool(memory.SearchConfig{
	Description: "Recall facts saved for this user.",
	Searcher:    searcher,
	ThreadID:    threadID,
})
if err != nil {
	return err
}

task, err := gobellim.NewTask[ReplyInput, ReplyOutput](engine, gobellim.TaskConfig{
	Name:        "support.reply",
	Instruction: "Reply using recalled memory when it is relevant.",
	Tools:       []gobellim.ToolDef{recall},
})
```

По умолчанию инструмент называется `memory.recall` и требует право
`memory:recall`. Он объявлен как `OperationRead`. Его `Target` это
`Resource{Type: "memory_scope", ID: ..., TenantID: p.Tenant}`, где `ID` равен
`thread:<id>`, `resource:<type>:<id>` или `principal:<userID>`. Scope в `Run`
собирается из `p.Tenant`, `p.UserID` и настроек инструмента. Запрос модели
проверяет `Validate`: пустая строка и строка длиннее `MaxQueryBytes` (по
умолчанию 2048 байт) отклоняются, а вызов проходит обычный `Gate`.

`NewSearchTool` отдаёт модели только `gobellim.Context` с несекретными
записями. Запись памяти не входит в помощник recall.

## Запись из модели: отдельный Write через Gate

Память это недоверенный контекст. Если модель может сохранять записи, объявите
отдельный инструмент с `OperationWrite`. Текст модели имеет целостность
`Derived`, поэтому такой вызов уходит в `Escalate` и исполняется только после
одобрения. Scope, `Kind` и `Sensitivity` задаёт приложение, а не аргументы
модели.

```go
type RememberArgs struct {
	Text string `gobellim:"required"`
}

type RememberResult struct{ ID string }

remember := gobellim.Tool[RememberArgs, RememberResult]{
	Name:       "memory.remember",
	Operation:  gobellim.Write,
	Permission: "memory:write",
	Target: func(p gobellim.Principal, _ RememberArgs) gobellim.Resource {
		return gobellim.Resource{Type: "memory_scope", ID: "principal:" + p.UserID, TenantID: p.Tenant}
	},
	Run: func(ctx context.Context, p gobellim.Principal, a RememberArgs) (RememberResult, error) {
		id := newRecordID()
		err := memory.Save(ctx, store, memory.Record{
			ID:          id,
			Scope:       memory.Scope{TenantID: p.Tenant, PrincipalID: p.UserID},
			Kind:        memory.Semantic,
			Text:        a.Text,
			Sensitivity: memory.Internal,
			Source:      gobellim.SourceRef{Kind: "model", ID: p.UserID},
		})
		return RememberResult{ID: id}, err
	},
}
```

Храните событие записи в audit без текста: достаточно `ID`, scope, `Kind` и
решения `Gate`. Сырой сохранённый текст живёт в вашей таблице и не должен
дублироваться в логах.

## Дальше

- [Контекст, знания и память: концепция](../concepts/context-and-memory.md)
- [Knowledge и RAG](knowledge.md)
- [Доверие, метки и handles](../concepts/trust-model.md)
