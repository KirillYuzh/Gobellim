# examples/app — типовое HTTP-приложение на gobellim + GigaChat

Демонстрационный сервис поддержки заказов: in-memory заказы и тикеты,
HTTP API, `gobellim.Task` для чтения заказов и triage с возвратом, плюс
одобрение write-действия человеком. Домен и данные синтетические.

> Это учебный пример, а не production-приложение. Заголовки `X-Tenant` и
> `X-User` имитируют аутентификацию; в реальном сервисе `Principal` должен
> приходить из вашей аутентификации/авторизации. Здесь нет TLS, БД, rate limit
> и настоящего хранилища approvals.

## Запуск

Все команды — из корня репозитория.

### Оффлайн, без сети и ключей

```sh
go run ./examples/app -mock -addr :8080
```

`-mock` использует детерминированную mock-модель: она умеет читать/показывать
заказы и для triage сначала читает заказ, затем предлагает `orders.refund`.
Также можно включить `APP_MOCK=1` (переменная окружения или строка в `.env`).

### С настоящим GigaChat

Приложение само читает `.env` (stdlib-парсер `KEY=VALUE`, без сторонних
библиотек). Порядок поиска по умолчанию: `examples/.env`, затем `.env`
относительно `cwd`; можно указать `-env /path/to/file`. Уже заданные переменные
окружения не перезаписываются. Значения ключа, `.env` и заголовок `Authorization`
нигде не печатаются.

Нужные переменные:

```dotenv
GIGACHAT_AUTH_KEY=<ваш ключ из GigaChat Studio>
SCOPE=GIGACHAT_API_PERS
```

```sh
go run ./examples/app -addr :8080
```

Если ключа нет, приложение завершится понятной ошибкой без вывода значений;
для локальной проверки используйте `-mock`. Флаг `-insecure-tls` явно
разрешает пропуск проверки TLS-сертификата GigaChat (по умолчанию выключен;
нужен только в окружении без российского корневого CA).

## API и curl

Во всех `/api/*` эндпоинтах обязательны заголовки `X-Tenant` и `X-User`;
без них — `401`. Неизвестный пользователь — `403`.

Пользователи демо: `agent` (роль `agent`) и `manager` (роль `manager`).

```sh
# health, без авторизации
curl -s http://localhost:8080/healthz

# список заказов текущего tenant
curl -s -H 'X-Tenant: demo' -H 'X-User: agent' \
  http://localhost:8080/api/orders

# один заказ или 404 (чужой tenant тоже даёт 404)
curl -s -H 'X-Tenant: demo' -H 'X-User: agent' \
  http://localhost:8080/api/orders/ORD-1001

# ассистент: список заказов (без order_id mock вызовет orders.list)
curl -s -X POST http://localhost:8080/api/assistant \
  -H 'X-Tenant: demo' -H 'X-User: agent' \
  -H 'Content-Type: application/json' \
  -d '{"message":"Покажи список заказов"}'

# ассистент: чтение заказа. order_id можно передать явно или упомянуть в message
curl -s -X POST http://localhost:8080/api/assistant \
  -H 'X-Tenant: demo' -H 'X-User: agent' \
  -H 'Content-Type: application/json' \
  -d '{"message":"Прочитай заказ ORD-1001","order_id":"ORD-1001"}'

# чужой tenant в запросе заказа: Gate вернёт Deny tenant-mismatch,
# refund/read не исполнится
curl -s -X POST http://localhost:8080/api/assistant \
  -H 'X-Tenant: demo' -H 'X-User: agent' \
  -H 'Content-Type: application/json' \
  -d '{"message":"Прочитай ORD-2001"}'

# triage: модель читает заказ и предлагает возврат -> approval_required
curl -s -X POST http://localhost:8080/api/tickets/triage \
  -H 'X-Tenant: demo' -H 'X-User: agent' \
  -H 'Content-Type: application/json' \
  -d '{"ticket_id":"TKT-1","text":"Please refund 5000"}'
```

Ответ triage при эскалации (`202 Accepted`):

```json
{
  "status": "approval_required",
  "run_id": "r_...",
  "pending_id": "<случайный id>",
  "card": {
    "tool": "orders.refund",
    "operation": "write",
    "args": { "order_id": "ORD-1001", "cents": 5000 },
    "required_permission": "orders:refund",
    "provenance": []
  },
  "tool_calls": []
}
```

`PendingAction` (сырые аргументы, nonce, HMAC-proof) хранится только на сервере
в map с mutex по случайному `pending_id`. Клиент присылает только решение;
поля `PendingAction`/`args` из тела не принимаются (`DisallowUnknownFields`).

```sh
# одобрить (approver: роль manager в том же tenant)
curl -s -X POST http://localhost:8080/api/approvals/<pending_id> \
  -H 'X-Tenant: demo' -H 'X-User: manager' \
  -H 'Content-Type: application/json' \
  -d '{"decision":"approve"}'

# повторный approve -> 409 Conflict
curl -s -X POST http://localhost:8080/api/approvals/<pending_id> \
  -H 'X-Tenant: demo' -H 'X-User: manager' \
  -H 'Content-Type: application/json' \
  -d '{"decision":"approve"}'

# отклонить: действие не исполняется, pending помечается rejected
curl -s -X POST http://localhost:8080/api/approvals/<pending_id> \
  -H 'X-Tenant: demo' -H 'X-User: manager' \
  -H 'Content-Type: application/json' \
  -d '{"decision":"reject"}'
```

Чужой tenant или `agent` в роли approver получают `403`. Успешный approve
вызывает `task.ExecuteApproved(ctx, requester, approver, pending)`: Gate заново
проверяет tenant, права requester'а, `Tool.Validate` и digest; nonce
одноразовый через claim store движка.

## Матрица прав

| Роль / пользователь | `orders:read` | `orders:refund` | `orders:refund:approve` |
| ------------------- | ------------- | --------------- | ----------------------- |
| `agent`             | да            | да              | нет                     |
| `manager`           | да            | да              | да                      |

`Authorizer` дополнительно требует, чтобы `Resource.TenantID` совпадал с
`Principal.Tenant`. `Target` инструментов возвращает tenant реального заказа
из стора, а не tenant принципала, поэтому Gate действительно ловит
межтенантный доступ (`tenant-mismatch`), а не проходит проверку по построению.

## Grounding и теги

- `TriageInput.TenantID` — `source=principal`: значение обязано совпасть с
  `Principal.Tenant` и получает `Trusted`.
- `TriageInput.TicketID` — `source=application`: тикет найден в сторе
  приложения, значение доверенное.
- `TriageInput.OrderID` — `source=application,ref`: заказ берётся из тикета в
  сторе, модель видит handle (`<hN>`), а не сырой id. Handle несёт метку
  `Trusted` и источник `application:order_id`.
- `AssistantInput.OrderID` — `ref`: если клиент указал/упомянул id, модель
  получает handle; происхождение остаётся `Untrusted` (текст клиента), но
  значение адресуемо для grounding.
- `TriageInput.Text` / `AssistantInput.Message` — `sensitivity=patterns`:
  поле помечено как потенциально содержащее PII, маскирование выполняет
  gobellim.
- `readOrderArgs.OrderID` и `refundArgs.OrderID` — `required,ground=order_id`:
  аргумент инструмента обязан быть существующим handle именно из поля
  `order_id` этого запуска. Сырая строка от модели не grounds аргумент.
- `refundArgs.Cents` — `min=1,max=50000`; `Tool.Validate` дополнительно
  проверяет реальный заказ и сумму (1..лимит и не больше суммы заказа).
- `orders.refund` объявлен как `OperationWrite`, `Permission: "orders:refund"`,
  `Target` с `TenantID` заказа. Аргументы model-derived, поэтому Gate отдаёт
  `Escalate` и вызывает `Tool.Run` только после одобрения.

## Что mock, а что настоящее

- **Настоящее:** HTTP-сервер с таймаутами и `MaxBytesReader`, in-memory
  стор/бизнес-проверки, `gobellim.Engine`, `Task`, `Tool`, `Gate`, labels/handles,
  grounding, эскалация write-действия, серверное хранилище `PendingAction`,
  `ExecuteApproved`, claim store, audit через `SlogSink`.
- **Mock/учебное:** аутентификация по `X-Tenant`/`X-User` и таблица ролей;
  синтетические заказы/тикеты; deterministic mock-модель при `-mock`; хранение
  pending в памяти процесса (потеряется при рестарте, не шарится между
  репликами).
- **Реальный GigaChat:** при запуске без `-mock` создаётся
  `plugins/model/gigachat.New(Config{AuthKey, Scope, InsecureTLS})`; ключ и
  `Authorization` не логируются. Модель может вести себя иначе, чем mock:
  проверки безопасности всё равно выполняет Gate.

Prompts, сырые аргументы инструментов, значения ключей и содержимое `.env`
приложение не логирует. Audit-события `gobellim` содержат digest, метки,
решения и rule IDs, а не значения.

## Тесты

Тесты stdlib-only, работают без реального порта (`httptest.NewRecorder`,
прямой вызов handler'а). Опциональный live-тест против настоящего GigaChat
включён только при `GIGACHAT_LIVE=1`, по умолчанию пропускается:

```sh
GIGACHAT_LIVE=1 go test ./examples/app -run TestLiveGigaChat -v -count=1
```

```sh
GOCACHE="$PWD/.gocache" go test ./examples/app/... -race -shuffle=on -count=1
```

Покрыты: health/orders/auth/tenant isolation; assistant read через Gate и
Deny для чужого tenant; triage → approval_required → approve/reject,
single-use, чужой approver/tenant; eval-скоринг audit-событий (`eval.RequireGateEvent`,
`eval.RequireRule`, `eval.ToolSequence`, `eval.ForbidRule`); отсутствие
синтетического `SECRET-...` в audit, логах и approval-ответе.
