# Quickstart: один безопасный вызов

В этом руководстве вы добавите в существующий Go-сервис один LLM use case:
классификацию тикета с инструментом возврата. Модель увидит только
подготовленные данные, а вызов инструмента пройдёт через `Gate` и при записи с
аргументами модели остановится до одобрения.

К концу руководства у вас будет:

- типизированные вход и выход задачи;
- инструмент `orders.refund` с операцией `Write`;
- `Engine` с моделью, authorizer и audit sink;
- `Task`, который возвращает либо готовый ответ, либо `PendingAction`.

## Требования

- Go 1.24 или новее.
- Адаптер модели, реализующий `gobellim.Model`. Готовые адаптеры лежат в
  `plugins/model/gigachat`, `plugins/model/openai` и `plugins/model/anthropic`.
- Ваши существующие `Authorizer` и audit sink. Для проверки прав подойдёт
  адаптер над текущим RBAC/ACL; для audit можно начать с `SlogSink`.

Установите модуль:

```sh
go get github.com/KirillYuzh/Gobellim
```

## Шаг 1. Опишите вход и выход

Задача принимает тикет и возвращает категорию с ответом. Оба типа это Go
структуры. Теги `gobellim:"..."` задают схему для модели и правила обработки
значений.

```go
type TicketInput struct {
	TenantID string `gobellim:"source=principal,required"`
	TicketID string `gobellim:"source=application,required"`
	Body     string `gobellim:"required,sensitivity=patterns"`
	OrderID  string `gobellim:"sensitivity=secret"`
}

type TriageOutput struct {
	Category string `gobellim:"required,oneof=billing|technical|other"`
	Reply    string `gobellim:"resolve"`
}
```

Что это значит:

- `TenantID` должен совпасть с `Principal.Tenant`. Модель не может подменить
  tenant.
- `TicketID` приходит из состояния приложения и получает метку `Trusted`.
- `Body` проверяется на обязательность, а найденные шаблоны персональных данных
  маскируются перед отправкой модели.
- `OrderID` заменяется handle `<hN>`: модель не видит номер целиком, но может
  сослаться на него в аргументе инструмента.
- `Category` ограничена перечислением, а `Reply` может восстановить handle в
  значение, потому что помечен `resolve`.

Полный список тегов и допустимых типов: [Reference: теги schema](../reference/schema-tags.md).

## Шаг 2. Объявите инструмент

Инструмент описывает действие приложения, а не промпт. Модель видит его имя,
описание и JSON Schema аргументов.

```go
type RefundArgs struct {
	OrderID string `gobellim:"required,ground"`
	Cents   int    `gobellim:"min=1,max=5000"`
}

type RefundResult struct {
	RefundID string
	Status   string
}

refund := gobellim.Tool[RefundArgs, RefundResult]{
	Name:       "orders.refund",
	Operation:  gobellim.Write,
	Permission: "orders:refund",
	Target: func(p gobellim.Principal, a RefundArgs) gobellim.Resource {
		return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
	},
	Run: func(ctx context.Context, p gobellim.Principal, a RefundArgs) (RefundResult, error) {
		return orders.Refund(ctx, p.Tenant, a.OrderID, a.Cents)
	},
}
```

`Operation` обязателен: нулевое значение это `OperationUnknown`, и `NewTask`
его отклонит. `Target` возвращает объект и tenant, которые получит ваш
`Authorizer`. `OrderID` помечен `ground`, поэтому примет только handle,
выпущенный для поля входа с тем же путём. Придуманный моделью номер заказа
отклонит `Gate`.

При необходимости добавьте `Validate`, чтобы проверить бизнес-правила до
выполнения handler. Валидатор подтверждает смысл аргументов и не повышает их
целостность.

## Шаг 3. Соберите Engine

`Engine` хранит общие зависимости и лимиты. Все три обязательных компонента
нужны при создании:

```go
engine, err := gobellim.New(
	gobellim.WithModel(model),                // ваш адаптер
	gobellim.WithAuthorizer(existing),        // ваш RBAC/ACL
	gobellim.WithAudit(gobellim.SlogSink{}),  // обязательный audit sink
)
if err != nil {
	return err
}
```

Если модель, authorizer или audit sink отсутствуют, `New` вернёт
`ErrInvalidConfig`. В тесте, где audit не проверяется, передайте явный
`slog.DiscardHandler`:

```go
gobellim.WithAudit(gobellim.SlogSink{Logger: slog.New(slog.DiscardHandler)})
```

Бюджеты по умолчанию можно изменить через `gobellim.WithLimits`. Для одной
задачи используйте `TaskConfig.Limits`: нулевое поле наследует значение
`Engine`.

## Шаг 4. Создайте Task

`Task` связывает типы, инструкцию и закрытый список инструментов:

```go
task, err := gobellim.NewTask[TicketInput, TriageOutput](engine, gobellim.TaskConfig{
	Name:        "ticket.triage",
	Instruction: "Classify the ticket and propose a reply.",
	Tools:       []gobellim.ToolDef{refund},
})
if err != nil {
	return err
}
```

`NewTask` проверяет схему и теги сразу. Неизвестный тег, тег не с той стороны
или некорректная привязка `ground` вернут `ErrInvalidConfig` при старте, а не
во время запроса.

## Шаг 5. Запустите Task

`Run` получает контекст, `Principal` и типизированный вход. `Principal` должен
прийти из действующей аутентификации сервиса.

```go
res, err := task.Run(ctx, principalFromRequest(r), in)
if err != nil {
	return err
}

if res.Status == gobellim.TaskApprovalRequired {
	// res.Pending это остановленное действие. Ничего не выполнено.
	save(ctx, res.RunID, res.Pending)
	return nil
}

sendReply(res.Output.Reply)
```

Если модель вызовет `orders.refund`, аргументы которого получены из текста
модели, `Gate` вернёт `Escalate` для операции `Write`. `Run` завершится со
статусом `TaskApprovalRequired` и вернёт `PendingAction` с аргументами,
digest, nonce, сроком и подписью `Engine`. Handler не выполнится.

`PendingAction` храните на сервере и загружайте по id при одобрении. Карточка
`res.Pending.Card` содержит маскированное представление аргументов, а сами
исполняемые аргументы лежат в `res.Pending.Args`. После решения доверенного
апрувера действие исполняет `task.ExecuteApproved`; этот путь описан в
[Guides: одобрение одного действия](../guides/approvals.md).

## Что произошло

1. `Task.Run` проверил `Principal`, валидировал вход и собрал метки каждого
   поля.
2. Значения с `sensitivity` и `ref` были заменены handle до вызова модели.
3. Модель получила JSON с handle и предложила вызов инструмента.
4. `Gate` проверил tenant, grounding, RBAC/ACL, `Validate` и потолок операции.
5. `Write` с `Derived` аргументами требует одобрения, поэтому запуск остановлен
   и действие не исполнено.
6. Audit получил события запуска, вызова модели, решения `Gate` и остановки.
   Текста промпта и сырых значений в событиях нет.

## Что читать дальше

- [Инструменты и типы](../concepts/tools-and-schema.md)
- [Доверие, метки и handles](../concepts/trust-model.md)
- [Gate](../concepts/gate.md)
- [Одобрение и workflow](../concepts/human-in-the-loop.md)
- [Теги schema](../reference/schema-tags.md)
