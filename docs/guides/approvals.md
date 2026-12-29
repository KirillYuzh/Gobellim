# Одобрение одного действия

Когда модель предлагает одно действие с побочным эффектом, `Task.Run`
останавливает его и возвращает `PendingAction`. Ваше приложение хранит
остановку на сервере, получает решение доверенного апрувера и исполняет
действие через `Task.ExecuteApproved`. Этот путь подходит, когда шаг один, а
состояние workflow не требуется.

## Предварительные условия

- `Engine` создан с моделью, `Authorizer` и audit sink.
- Есть `Task` с инструментом, который может вернуть `Escalate`.
- Приложение умеет сохранить `PendingAction` и загрузить его по id.
- Приложение аутентифицирует и requester'а, и апрувера.

Понятия и инварианты: [Одобрение и workflow](../concepts/human-in-the-loop.md).

## Шаг 1. Настройте политику

Если апрувер не должен совпадать с requester'ом, включите four-eyes на задаче:

```go
task, err := gobellim.NewTask[TicketInput, TriageOutput](engine, gobellim.TaskConfig{
	Name:        "ticket.triage",
	Instruction: "Classify the ticket and propose a reply.",
	Tools:       []gobellim.ToolDef{refund},
	FourEyes:    true,
})
```

Срок жизни одобрения задаётся на `Engine`:

```go
gobellim.WithApprovalTTL(30 * time.Minute)
```

По умолчанию `PendingAction` действует один час. Отрицательный TTL это
`ErrInvalidConfig`.

## Шаг 2. Запустите Task и сохраните остановку

```go
res, err := task.Run(ctx, requester, in)
if err != nil {
	return err
}

if res.Status == gobellim.TaskApprovalRequired {
	// res.Pending это остановленное действие. Ничего не выполнено.
	save(ctx, res.RunID, res.Pending)
	return nil
}
```

`PendingAction` это JSON, но поля `PendingAction` не должны приходить из
запроса клиента. Endpoint одобрения загружает остановку из своего хранилища по
id и проверяет права апрувера.

## Шаг 3. Покажите карточку

Карточка `pending.Card` это маскированное представление:

- `Args` не содержит сырых секретов;
- `Digest` связывает одобрение с конкретными аргументами;
- `Provenance` показывает источник, целостность и чувствительность каждого
  аргумента;
- `RequiredPermission`, `FourEyes` и `ExpiresAt` описывают условия решения.

Сырые исполняемые аргументы лежат в `pending.Args` на сервере. Не добавляйте их
в ответ endpoint'а, не логируйте и не сохраняйте карточку как источник
исполняемых данных.

## Шаг 4. Исполните одобренное действие

```go
out, rec, err := task.ExecuteApproved(ctx, requester, approver, pending)
```

`requester` это вызывающий исходного запуска, а `approver` это `Principal`
апрувера. Оба должны быть аутентифицированы приложением: `ExecuteApproved`
доверяет переданным `Principal`. Если нужна проверка права апрувера через
`Authorizer`, используйте путь [`flow`](flows.md): он проверяет права через тот
же authorizer.

Что делает `ExecuteApproved`:

1. Проверяет подпись `pending.Proof` выпустившего `Engine`. Объект, который
   `Engine` не выпускал, отклоняется как `ErrApprovalDrift`.
2. Сверяет задачу, tenant, инструмент, операцию, run id и срок с карточкой.
3. Проверяет срок и four-eyes.
4. Заново разбирает аргументы и сверяет digest с `pending.Digest`.
5. Запускает `Gate` без проверки grounding и потолка операции: tenant, ACL и
   `Validate` продолжают действовать, а одобрение заменяет только потолок.
6. Занимает nonce в `ClaimStore` до вызова handler.
7. Вызывает handler и пишет `approval.granted`, `gate.allowed` и
   `tool.completed`.

Действие выполняется один раз: повторный вызов с тем же `PendingAction`
возвращает `ErrApprovalReplay`. Падение между захватом nonce и внешним эффектом
теряет одобрение, а не исполняет действие дважды. Если контекст уже отменён до
захвата nonce, одобрение остаётся доступным для повтора.

## Ошибки

| Ошибка | Причина |
| --- | --- |
| `ErrApprovalReplay` | `PendingAction` уже исполнялось или было отклонено через `flow`. |
| `ErrApprovalExpired` | Истёк `ExpiresAt`. |
| `ErrApprovalDrift` | Подпись не принадлежит этому `Engine`, аргументы или поля карточки изменились. |
| `ErrApprovalInvalid` | Неполная остановка, несоответствие four-eyes, отказ `Gate` или ошибка разбора аргументов. |
| `ErrClaimStoreFull` | В локальном `MemClaims` закончились записи. |

Отказ `Gate` при одобрении тоже пишется в audit как `gate.denied`. Одобрение не
отменяет tenant, ACL и бизнес-проверку.

## Несколько реплик

По умолчанию `Engine` использует process-local `MemClaims`. Если действие может
быть одобрено на другой реплике, передайте общий claim store и одинаковый ключ
подписи:

```go
engine, err := gobellim.New(
	gobellim.WithModel(model),
	gobellim.WithAuthorizer(authz),
	gobellim.WithAudit(sink),
	gobellim.WithClaimStore(sqlStore),
	gobellim.WithApprovalKey(key32),
)
```

`WithApprovalKey` требует `WithClaimStore`: общий ключ при локальном claim
store позволил бы исполнить одно одобрение на каждой реплике. Без явного ключа
`Engine` генерирует случайный ключ процесса, поэтому одобрение, выпущенное на
одной реплике, примет только она.

`MemClaims` хранит ограниченное число nonce и закрывается ошибкой
`ErrClaimStoreFull` при переполнении. Для больших объёмов и TTL используйте
`store/sql`; его `Prune` удаляет истёкшие записи.

## Дальше

- [Многошаговые workflow](flows.md)
- [HTTP-обработчики одобрения](approval-http.md)
- [Одобрение и workflow: концепция](../concepts/human-in-the-loop.md)
- [Gate](../concepts/gate.md)
