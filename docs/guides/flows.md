# Многошаговые workflow

Пакет `flow` добавляет последовательности шагов, точки одобрения, ветвления,
циклы и параллельные ветви. Состояние workflow хранит приложение: после
остановки `Flow.Run` возвращает `Suspension` и `State`, а после решения апрувера
`Flow.Resume` продолжает запуск с проверкой прав и одноразового nonce.

## Когда использовать `flow`

- Одно действие с одобрением: достаточно [`Task.ExecuteApproved`](approvals.md).
- Несколько шагов, несколько границ одобрения, ветвления или восстановление после
  падения: используйте `flow`.

`flow` строже одиночного пути: `Resume` проверяет право апрувера через
`Authorizer` и заново проверяет `ActionPermission` requester'а. `flow`
подходит и для одного шага, если нужна эта проверка.

## Предварительные условия

- `Engine` уже собран с моделью, authorizer и audit sink.
- Есть типы состояния и шагов. Состояние должно быть JSON-сериализуемым при
  использовании `Parallel` и `WithRunStore`.
- Если flow запускает `Task`, создавайте его через `flow.FromEngine`: он берёт у
  `Engine` тот же authorizer, audit sink, claim store, часы и ключ подписи.

## Шаг 1. Опишите workflow

```go
type RefundCase struct {
	OrderID string
	Pending *gobellim.PendingAction
}

wf, err := flow.FromEngine[RefundCase](engine, "refund")
if err != nil {
	return err
}

wf.Step("prepare", prepareRefund).
	ApproveTask("manager", task, flow.ApproveTaskConfig[RefundCase]{
		Pending:          func(s RefundCase) *gobellim.PendingAction { return s.Pending },
		Permission:       "refund:approve",
		ActionPermission: "orders:refund",
		FourEyes:         true,
		OnResult: func(ctx context.Context, s *RefundCase, out any, rec gobellim.ToolCallRecord) error {
			return recordRefund(s, rec)
		},
	}).
	Step("notify", notifyCustomer)

if err := wf.Err(); err != nil {
	return err
}
```

`ApproveTask` добавляет границу одобрения и следующий шаг выполнения:

- `Pending` обязателен: он возвращает `PendingAction`, который workflow сохранил
  в состоянии после `Task.Run`;
- карточка, digest и аргументы берутся из `PendingAction`, поэтому апрувер решает
  ровно то действие, которое исполнится;
- `Permission` это право апрувера, по умолчанию `approve:<flow>.<id>`;
- `ActionPermission` заново проверяется у requester'а при `Resume`;
- `FourEyes` требует, чтобы апрувер отличался от requester'а;
- `Target` по умолчанию указывает на `Resource{Type: "task", ID: pending.RunID,
TenantID: pending.Tenant}`; свой `Target` задаёт объект для ACL апрувера;
- `OnResult` получает результат `ExecuteApproved` и запись `ToolCallRecord`.

Для одобрения без `Task` используйте `Approve`:

```go
wf.Approve("review", flow.ApproveConfig[RefundCase]{
	Card: func(ctx context.Context, p gobellim.Principal, s RefundCase) (gobellim.ApprovalCard, error) {
		return buildCard(s)
	},
	Permission:       "review:approve",
	ActionPermission: "review:request",
	FourEyes:         true,
	Target: func(ctx context.Context, p gobellim.Principal, s RefundCase) (gobellim.Resource, error) {
		return gobellim.Resource{Type: "case", ID: s.OrderID, TenantID: p.Tenant}, nil
	},
})
```

`Card` обязан быть детерминированным: `Resume` строит карточку заново и
сравнивает digest. Если задан `Target`, при `Resume` проверяется привязка цели к
tenant: цель другого tenant отклоняется.

## Шаг 2. Запустите workflow и сохраните остановку

```go
res, err := wf.Run(ctx, requester, RefundCase{OrderID: orderID})
if err != nil {
	return err
}
if res.Status == flow.Suspended {
	// Сохраните на сервере: res.Suspension и res.State.
	// Клиенту можно вернуть только непрозрачный id.
	saveFlow(ctx, res.RunID, res.Suspension, res.State)
	return nil
}
```

`Suspension` не шифруется и не является bearer token'ом: храните его на сервере
и не принимайте поля `Suspension` из запроса клиента. `Proof` привязывает
остановку к выпустившему flow; потеря подписи или изменение любого поля дают
`ErrFlowDrift`.

## Шаг 3. Примите решение и продолжите

```go
out, err := wf.Resume(ctx, approver, *suspension, state, flow.VerdictApprove)
```

`VerdictApprove` продолжает шаги после одобрения, `VerdictReject` завершает
workflow статусом `Rejected`. `VerdictUnknown` это `ErrVerdict`; он ничего не
одобряет. Отказ тоже занимает nonce, поэтому решение нельзя повторить как
одобрение.

`Resume` проверяет:

- подпись `Suspension` и совпадение версии flow;
- tenant, срок действия и шаг, на который указывает подпись;
- право апрувера через `Authorizer`;
- four-eyes;
- `ActionPermission` requester'а;
- `Card`, digest и `Target`;
- одноразовый nonce в `Store`.

Ошибки `flow`: `ErrReplay` при повторном nonce, `ErrExpired` при истёкшем сроке,
`ErrFlowDrift` при чужой или изменённой остановке, `ErrUnauthorized` при отказе
проверок прав, `ErrVerdict` при неизвестном решении. Durable-запуск добавляет
`ErrLeaseLost` (lease перехвачен или истёк), `ErrRunNotFound` (неизвестный run)
и `ErrRunBusy` (run уже обрабатывает другая реплика).

В шагах после одобрения доступны `flow.ApproverFrom(ctx)` и
`flow.StepIDFrom(ctx)`. До одобрения `ApproverFrom` отсутствует.

## Ветвления, циклы и параллельные ветви

```go
wf.Branch("route", func(ctx context.Context, p gobellim.Principal, s RefundCase) (string, error) {
	return s.Kind, nil
}, map[string]func(*flow.Flow[RefundCase]){
	"standard": func(f *flow.Flow[RefundCase]) { f.Step("standard", handleStandard) },
	"manual":   func(f *flow.Flow[RefundCase]) { f.Step("manual", handleManual) },
})

wf.Loop("retry", 3, func(ctx context.Context, p gobellim.Principal, s RefundCase) (bool, error) {
	return s.Done, nil
}, func(f *flow.Flow[RefundCase]) {
	f.Step("attempt", attempt)
})

wf.Parallel("checks", []flow.ParallelBranch[RefundCase]{
	{ID: "fraud", Run: checkFraud},
	{ID: "stock", Run: checkStock},
}, func(ctx context.Context, p gobellim.Principal, s *RefundCase, results map[string]RefundCase) error {
	return mergeChecks(s, results)
})
```

- `Branch` маршрутизируется кодом приложения. Неизвестный ключ это ошибка
  запуска (`Failed` и `workflow.failed`), а не пропуск шага.
- `Loop` выполняет тело не более `max` раз и после каждой итерации спрашивает
  `until`. Исчерпание лимита это ошибка, оборачивающая `gobellim.ErrMaxSteps`.
- `Parallel` запускает ветви конкурентно, каждая получает свою JSON-копию
  состояния. Первая ошибка отменяет остальные ветви, `merge` не вызывается,
  запуск завершается ошибкой. Изменения ветвей попадают в родителя только через
  `merge`.

Внутри `ParallelBranch` нет границ одобрения: ветвь это обычная функция.

## Durable workflow: `WithRunStore` и `Continue`

`WithRunStore(store, leaseTTL)` сохраняет чекпоинты после каждого завершённого
шага, ветви, итерации цикла и `merge`, а также сохраняет `Suspension` при
остановке. TTL lease должен быть положительным; положительный TTL без store и
store с TTL `<= 0` дают `ErrInvalidConfig`. `FromEngine` не включает `RunStore`.

Порт `flow.RunStore`:

```go
type RunStore interface {
	Load(ctx context.Context, runID string) (RunRecord, bool, error)
	Acquire(ctx context.Context, runID, owner string, ttl time.Duration) (Lease, bool, error)
	Save(ctx context.Context, runID string, rec RunRecord, lease Lease) error
	Release(ctx context.Context, runID string, lease Lease) error
}
```

`Acquire` атомарно выдаёт lease с монотонным fencing token. Запись с истёкшим
или чужим lease отклоняется `ErrLeaseLost`. `MemRunStore` подходит для тестов и
одной реплики.

### SQL-хранилище чекпоинтов

Для нескольких реплик используйте `store/sql.RunStore` поверх общего `*sql.DB`.
Таблицу `gobellim_runs` держите в миграциях приложения: адаптер не поднимает БД
и не создаёт схем.

```sql
CREATE TABLE gobellim_runs (
    run_id      TEXT PRIMARY KEY,
    fence       BIGINT NOT NULL,
    lease_until TIMESTAMPTZ,
    record      JSONB,
    updated_at  TIMESTAMPTZ NOT NULL
);
```

```go
runs, err := sqlstore.NewRunStore(db, sqlstore.RunPlaceholder(func(i int) string {
    return fmt.Sprintf("$%d", i) // PostgreSQL; SQLite использует "?" по умолчанию
}))
if err != nil {
    return err
}
wf, err := flow.FromEngine[RefundCase](engine, "refund",
    flow.WithRunStore(runs, 30*time.Second),
)
```

`Acquire` выполняет один `INSERT ... ON CONFLICT DO UPDATE ... WHERE ...
RETURNING` (PostgreSQL 9.5+, SQLite 3.35+). `Save` пишет запись только при
совпадающем `fence`, неистёкшем lease и точном совпадении `lease_until` с
`ExpiresAt`; время хранится с точностью до микросекунд. MySQL не
поддерживается: в нём нет `RETURNING` и другой синтаксис upsert. Схема для
PostgreSQL и SQLite, проводка claim-store и ограничения — в
[README store/sql](../../store/sql/README.md).

`Resume` берёт lease до `Claim` и внешних эффектов. Два конкурентных `Resume`
одного запуска: один побеждает, второй получает `ErrRunBusy` или `ErrReplay`.
После успешного `Claim` и до шагов после одобрения сохраняется запись
`Running` без `Suspension` и с курсором на следующий узел.

`Continue(ctx, requester, runID)` восстанавливает запуск после падения:

- требует `WithRunStore`, берёт lease и сверяет `principal` с сохранённым
  `Requester` (UserID и Tenant), иначе `ErrUnauthorized` до декодирования
  состояния;
- `Suspended` возвращает сохранённые `Suspension` и `State` без исполнения и без
  выдачи нового `Suspension`;
- `Running` декодирует состояние и продолжает с курсора без повторного `Claim`;
- терминальные `Done`, `Rejected`, `Expired`, `Failed` возвращают статус и
  состояние; для `Failed` сохраняется ошибка;
- несовпадение `Flow` или `Version` записи с текущим flow это `ErrFlowDrift`;
- после одобрения восстанавливает `ApproverFrom` из `RunRecord.Approver`.

Exactly-once для внешнего эффекта не обещается. Внешний эффект должен быть
идемпотентным по ключу `flow.StepKeyFrom(ctx)`. Ключ это SHA-256 от `RunID`, ID
шага и пути в дереве, поэтому повтор шага после падения получает тот же ключ, а
разные итерации цикла и ветви получают разные ключи. Секреты и значения
состояния в ключ не входят.

Окно между `Claim` и эффектом:

- падение после `Claim` до внешнего эффекта: `Continue` выполнит шаг с тем же
  ключом, эффект ещё не произошёл;
- падение после внешнего эффекта до чекпоинта: `Continue` выполнит шаг снова с
  тем же ключом, и внешняя система должна дедуплицировать по нему.

Подробное обоснование: [ADR 0002](../adr/0002-durable-flow.md).

## Несколько реплик

Для реплик нужен общий `RunStore` и общий `ClaimStore` с одинаковым ключом
подписи. `WithSealer` требует `WithStore`: общий ключ без общего claim store
позволил бы продолжить одну остановку на каждой реплике. При использовании
`FromEngine` это уже обеспечено зависимостями `Engine`.

## Дальше

- [Одобрение и workflow: концепция](../concepts/human-in-the-loop.md)
- [Одобрение одного действия](approvals.md)
- [HTTP-обработчики одобрения](approval-http.md)
- [ADR 0002: durable flow](../adr/0002-durable-flow.md)
