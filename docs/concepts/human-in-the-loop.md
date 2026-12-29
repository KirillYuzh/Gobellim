# Одобрение и workflow

Некоторые действия модель может предложить, но человек должен решить, выполнять
ли их. В Gobellim такое действие останавливается, возвращается приложению как
`PendingAction`, а исполняется только после решения доверенного апрувера. Для
многошаговых сценариев есть пакет `flow`.

## Проблема

Одобрение легко сделать небезопасным:

- если endpoint принимает поля `PendingAction` из тела запроса, клиент может
  подменить аргументы, digest или nonce;
- если карточка одобрения показывает сырые секреты, они попадают в интерфейс,
  логи и хранилище;
- если одобрение не привязано к конкретным аргументам, между показом карточки и
  выполнением действие может измениться;
- если один и тот же nonce можно использовать повторно, одобрение исполняется
  дважды;
- если модель или вызывающий код решают, было ли одобрение, проверка
  превращается в формальность.

Gobellim отделяет решение человека от действия модели: модель только предлагает,
`Gate` останавливает действие, приложение хранит остановку на сервере, а
исполнение проверяет подпись, digest, срок, права и одноразовость.

## Ключевые понятия

| Понятие | Что это |
| --- | --- |
| `TaskApprovalRequired` | Статус `TaskResult`, когда модель предложила действие, а `Gate` вернул `Escalate`. |
| `PendingAction` | Остановленное действие: `RunID`, `Task`, `Tenant`, `Tool`, `Nonce`, `Args`, `Digest`, `ExpiresAt`, `Card`, `Proof`. |
| `ApprovalCard` | Маскированное представление для человека: инструмент, операция, `Args`, `Digest`, `Reason`, `Provenance`, `RequiredPermission`, `FourEyes`, `ExpiresAt`. |
| `Provenance` | Для каждого аргумента: имя, источник, целостность и чувствительность. |
| `Digest` | SHA-256 инструмента и исполняемых аргументов. Одобрение относится именно к этому действию. |
| `Nonce` | Одноразовый идентификатор одобрения. Занимается в `ClaimStore` до запуска handler. |
| `Proof` | HMAC выпустившего `Engine`. Чужое действие отклоняется как `ErrApprovalDrift`. |
| `ExecuteApproved` | Метод `Task`, который исполняет одобренное действие после повторной проверки `Gate`. |
| `Flow` | Опциональный пакет для пошаговых workflow с `Suspension` и точками одобрения. |
| `Suspension` | Подписанное состояние остановленного workflow, которое приложение хранит между `Run` и `Resume`. |

## Остановленное действие

`Task.Run` возвращает `TaskApprovalRequired` и `PendingAction`, когда `Gate`
вернул `Escalate`. В этот момент handler не вызван, побочного эффекта нет.

```go
if res.Status == gobellim.TaskApprovalRequired {
	save(ctx, res.RunID, res.Pending)
	return nil
}
```

`PendingAction` это обычный JSON, но хранить и загружать его должно
приложение. Endpoint одобрения не должен декодировать `PendingAction` из
запроса клиента. Карточка `Pending.Card` маскирована: секрет показан handle,
`patterns`-аргумент замаскирован, а `Provenance` объясняет происхождение
каждого поля. Исполняемые значения лежат в `Pending.Args` на сервере.

После решения апрувера действие исполняет `ExecuteApproved`:

```go
out, rec, err := task.ExecuteApproved(ctx, requester, approver, pending)
```

`ExecuteApproved` принимает `Principal` requester'а и `Principal` апрувера.
Приложение обязано аутентифицировать обоих. Метод проверяет:

- подпись `Proof` выпустившего `Engine`;
- совпадение задачи, tenant, инструмента, операции, run id и срока с карточкой;
- срок `ExpiresAt`;
- four-eyes, если он включён: апрувер не равен requester'у;
- digest исполняемых аргументов;
- `Gate` заново: tenant, ACL, `Validate` и привязку цели. Одобрение заменяет
  только потолок операции;
- захват nonce в `ClaimStore` до вызова handler.

Повторный вызов с тем же `PendingAction` возвращает `ErrApprovalReplay`. Захват
nonce до запуска handler означает, что падение между захватом и внешним
эффектом теряет одобрение, а не исполняет действие дважды.

`WithApprovalTTL` задаёт срок жизни одобрения. Значение по умолчанию один час;
отрицательное значение это `ErrInvalidConfig`.

## Один шаг или workflow

Для одного действия достаточно `Task.Run`, серверного хранения `PendingAction`
и `ExecuteApproved`.

`flow` нужен, когда действий несколько или между одобрением и продолжением есть
состояние:

```go
wf, err := flow.FromEngine[RefundCase](engine, "refund")
if err != nil {
	return err
}

wf.Step("prepare", prepareRefund).
	ApproveTask("manager", task, flow.ApproveTaskConfig[RefundCase]{
		Pending:          func(s RefundCase) *gobellim.PendingAction { return &s.Pending },
		Permission:       "refund:approve",
		ActionPermission: "orders:refund",
		FourEyes:         true,
	}).
	Step("notify", notifyCustomer)

res, err := wf.Run(ctx, requester, RefundCase{})
// res.Status == flow.Suspended. Сохраните res.Suspension и res.State.
out, err := wf.Resume(ctx, approver, *res.Suspension, res.State, flow.VerdictApprove)
```

`flow.FromEngine` берёт у `Engine` authorizer, audit sink, claim store, часы и
ключ подписи. Это важно: `Gate` и одобрение должны проверять один и тот же ACL.

`ApproveTask` берёт карточку, digest и аргументы из `PendingAction` и добавляет
шаг с `ExecuteApproved`. `Resume` проверяет tenant, срок, версию flow, id шага,
право апрувера, four-eyes, право requester'а, digest и атомарный claim.
`Suspension` подписан тем же ключом, что и `PendingAction`; чужой или
исправленный объект даёт `ErrFlowDrift`. Отказ `VerdictReject` тоже занимает
nonce, поэтому решение нельзя воспроизвести как одобрение.

В `flow` есть ветвления, ограниченные циклы и параллельные ветви, а с
`flow.WithRunStore` workflow сохраняет чекпоинты и умеет продолжаться после
падения. Подробности: [Многошаговые workflow](../guides/flows.md) и
[ADR 0002](../adr/0002-durable-flow.md).

## Несколько реплик и общий store

По умолчанию `Engine` использует process-local `MemClaims`. Для нескольких
реплик:

- передайте общий `WithClaimStore`;
- задайте одинаковый `WithApprovalKey` на всех репликах;
- `WithApprovalKey` без `WithClaimStore` это `ErrInvalidConfig`: общий ключ при
  локальных claims позволил бы исполнить одно одобрение на каждой реплике.

`MemClaims` хранит ограниченное число nonce и при переполнении закрывается
ошибкой `ErrClaimStoreFull`. Для нагрузки выше процесса используйте
`store/sql`.

`flow` требует свой `Store` для состояния и одобрений. Для реплик нужен общий
`flow.Store` и одинаковый ключ подписи.

## Что не гарантируется

Exactly-once для внешнего побочного эффекта не обещается. После одобрения
handler может выполниться, а внешний сервис не ответить. Делайте шаг
идемпотентным; ключ шага доступен через `flow.StepKeyFrom(ctx)`.

## Дальше

- [Одобрение одного действия](../guides/approvals.md)
- [Многошаговые workflow](../guides/flows.md)
- [HTTP-обработчики одобрения](../guides/approval-http.md)
- [Gate](gate.md)
- [Reference: ограничения](../reference/limitations.md)
