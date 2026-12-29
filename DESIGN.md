# gobellim — DESIGN

> **Рабочее название:** `gobellim` — небольшая Go-библиотека для безопасного добавления одного LLM use-case в существующий микросервис.
>
> **Статус:** design draft v0.2. Реализованы P0, P1 и часть P2: replay/diff, streaming-обновления `Task`, OpenAI-compatible и Anthropic адаптеры, OTel audit sink, live-eval сэмплер, продвинутые RAG-рецепты, MCP-клиент, `detect`/guardrails и HTTP-обработчики одобрений. Не реализованы sealed continuation, policy migrations, quorum, compensation и `Edit` аргументов. Все показатели производительности — цели для проверки, а не измеренные результаты. API ниже описывает реализованную поверхность, кроме явно помеченных нереализованных частей.

## Кратко

`gobellim` — это встраиваемый execution и policy layer вокруг LLM. Он даёт разработчику типизированные `Task`, инструменты, RBAC/ACL, контроль происхождения данных, HITL и replay-тесты. Ядро не требует собственного сервера, БД, брокера сообщений или обязательного ML-классификатора.

Главный инвариант:

> **Модель может предложить текст, параметры или действие. Она не может сама выдать себе полномочия, изменить policy, зарегистрировать новый инструмент или исполнить побочный эффект в обход `Gate`.**

Библиотека не обещает абсолютную защиту от всех prompt injection. Она уменьшает риск тем, что недоверенный текст не является кодом управления, а любой model-initiated tool call проверяется обычным кодом приложения до выполнения.

## Содержание

1. [Цели и не-цели](#1-цели-и-не-цели)
2. [Модель угроз](#2-модель-угроз)
3. [Архитектурные инварианты](#3-архитектурные-инварианты)
4. [Архитектура и пакеты](#4-архитектура-и-пакеты)
5. [Публичная модель API](#5-публичная-модель-api)
6. [Метки, provenance и handles](#6-метки-provenance-и-handles)
7. [Gate: RBAC, ACL и решение по действию](#7-gate-rbac-acl-и-решение-по-действию)
8. [Workflow и HITL](#8-workflow-и-hitl)
9. [Детекторы, egress и бюджеты](#9-детекторы-egress-и-бюджеты)
10. [Наблюдаемость и аудит](#10-наблюдаемость-и-аудит)
11. [Тестирование и replay](#11-тестирование-и-replay)
12. [Зависимости и deployment footprint](#12-зависимости-и-deployment-footprint)
13. [Ограничения и гарантии](#13-ограничения-и-гарантии)
14. [Roadmap и критерии приёмки](#14-roadmap-и-критерии-приёмки)
15. [Открытые вопросы](#15-открытые-вопросы)
16. [Источники и prior art](#16-источники-и-prior-art)

---

## 1. Цели и не-цели

### Цели

| ID  | Требование                      | Решение                                                                                                                                                          |
| --- | ------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| G1  | Устойчивость к prompt injection | Недоверенный ввод не управляет control flow; все tool calls проходят через fail-closed `Gate`; свободный вывод модели консервативно tainted.                     |
| G2  | Минимум повторяющегося кода     | Один `Task[In, Out]`, Go-структуры с ограниченными тегами, зарегистрированные типизированные инструменты и переиспользуемые policy-интерфейсы.                   |
| G3  | RBAC и ACL                      | `Authorizer` адаптируется к существующей авторизации; объектные ACL проверяются до чтения данных и перед каждым действием.                                       |
| G4  | Workflow с HITL                 | Типизированный последовательный workflow, `Suspended` / `Resume`, approval card с provenance и повторной проверкой прав.                                         |
| G5  | Встраиваемость                  | Ядро работает внутри процесса; модель, HTTP-обвязка, классификаторы, OTel и дополнительные Store подключаются отдельно.                                          |
| G6  | Маленький dependency footprint  | У core нет обязательных сторонних модулей и инфраструктурных сервисов. SQL-интеграция использует переданный приложением `*sql.DB` либо пользовательский `Store`. |
| G7  | Простое тестирование            | `FakeModel`, fake clock, подменяемые инструменты, проверки security-инвариантов и replay/diff политик.                                                           |
| G8  | Безопасное внедрение            | Сначала offline replay / dry-run; отдельно описана разница между наблюдением и реальным enforcement.                                                             |

### Не-цели

- Не полноценная платформа агентов, не самостоятельный IAM и не замена workflow-движку уровня Temporal.
- Не гарантия того, что модель не сгенерирует вредный текст или не будет обманута.
- Не замена бизнес-валидации, транзакций, rate limits и ACL существующего сервиса.
- Не обязательный LLM-классификатор для каждого запроса.
- Не универсальный DSL для промптов и диалоговых сценариев.
- Не обещание exactly-once для внешнего побочного эффекта при падении процесса: это требует поддержки идемпотентности или транзакционных гарантий на стороне получателя.

## 2. Модель угроз

### Доверенная база

Доверяем коду приложения, его конфигурации и зарегистрированным tool handlers; `Principal`, созданному после аутентификации; источникам policy; ключам шифрования continuation; решению проверенного и авторизованного approver в рамках показанной ему операции.

**Не считаем доверенными:** ответы модели (включая структурированный JSON), пользовательский текст, документы и результаты поиска, письма, тикеты, страницы, ответы инструментов с внешними данными, аргументы tool call до валидации, свободный текст, сгенерированный моделью.

Пользователь может быть аутентифицированным и при этом отправлять недоверенное содержимое. Подлинность личности не делает текст инструкции безопасной и не доказывает право на объект.

### Атакующий может

1. Встраивать прямые или косвенные инструкции в пользовательский ввод, документы, retrieval-результаты и ответы инструментов, включая unicode-обфускацию и поддельные ролевые теги.
2. Пытаться менять ID ресурса, tenant, получателя, сумму, URL или другие аргументы tool call.
3. Провоцировать утечку доступного контексту секрета через ответ, внешний инструмент, URL или рендеринг markdown.
4. Повторять запросы, повторно использовать/подменять continuation, менять аргументы после одобрения, пытаться использовать токен другого tenant или старой версии workflow.
5. Вызывать дорогие и долгие сценарии, раздувать контекст и число tool calls.

### Вне модели угроз

Компрометация процесса приложения, его конфигурации или ключа seal; уязвимости в самом провайдере модели; злонамеренный субъект, обладающий правом одобрять операцию и обходящий внутренние организационные процессы. Four-eyes, quorum и аудит могут снижать, но не устраняют эти риски.

Граница исполнения — `Gate`, а не системный промпт, эвристический классификатор или самоотчёт модели.

## 3. Архитектурные инварианты

### 3.1. Код приложения управляет потоком

Workflow и разрешённые действия определены кодом Go. Модель может выбирать между зарегистрированными действиями и предлагать аргументы, но не может добавить инструмент, изменить policy или определить следующий произвольный шаг за пределами сценария приложения.

### 3.2. Каждый внешний эффект проходит через Gate

Ни один tool handler, зарегистрированный в `gobellim`, не вызывается напрямую из ответа модели. Gate валидирует типы и ограничения, проверяет полномочия, operation, provenance, grounding и необходимость HITL. Ошибка проверки приводит к отказу.

### 3.3. Метки не повышаются автоматически

Связь с недоверенным источником не исчезает от перефразирования, суммаризации или валидного JSON. Метка может стать более доверенной только через узкую, явно заданную операцию валидации (например, enum/диапазон + бизнес-проверка) или одобрение человека конкретного действия. Такое изменение должно быть отражено в аудите.

### 3.4. Свободный вывод модели считается derived/untrusted

JSON-схема ограничивает форму, а не истинность или безопасность содержимого. Поля типа `string` из ответа модели остаются недоверенными. `oneof`, `bool` или ограниченный числовой диапазон ограничивают пространство возможных значений, но не делают выбор авторизацией и не отменяют проверки policy.

### 3.5. Детекторы могут ужесточить решение, но не выдать разрешение

Jailbreak/PII-классификаторы и эвристики могут добавить сигнал риска, вызвать маскирование или усилить решение до `Escalate`/`Deny`. Они не могут повысить целостность значения, подтвердить право доступа или переопределить `Gate` в сторону `Allow`.

### 3.6. `Audit` не маскируется под защиту

Наблюдение за решением и его enforcement — разные функции. Audit/replay показывает, что изменила бы новая policy, но не должен скрытно выполнять запрещённое действие. В production реальное действие всегда должно пройти действующую enforcing-политику. Для безопасного проигрывания используется dry-run с подменёнными tool handlers.

## 4. Архитектура и пакеты

```text
gobellim/
  engine.go             # конфигурация, task runtime, лимиты
  task.go               # Task[In, Out], модельный цикл
  model.go              # интерфейс модели и нейтральные DTO
  tool.go               # типизированный Tool и реестр
  principal.go          # principal из приложения; без собственной аутентификации
  labels.go             # provenance, integrity, sensitivity
  gate.go               # единственная точка исполнения tool calls
  policy.go             # Authorizer, Decision, Operation
  schema.go             # поддерживаемое подмножество тегов/валидации
  audit.go              # события и интерфейс Sink
  stream.go             # опциональный StreamingModel и StreamUpdate
  errors.go
  flow/                 # sequential workflow, suspension, resume
  plugins/audit/langfuse/ # optional audit sink: separate Go module
  plugins/audit/otel/     # optional OTel audit sink: separate Go module
  plugins/model/gigachat/ # optional GigaChat model adapter: separate Go module
  plugins/model/openai/   # optional OpenAI-compatible adapter: separate Go module
  plugins/model/anthropic/ # optional Anthropic Messages adapter: separate Go module
  plugins/model/replay/   # optional record/replay model adapter: separate Go module
  eval/                 # deterministic development/CI scorers, live sampler and diffs
  docs/adr/             # принятые архитектурные решения
  detect/               # необязательные сигнальные детекторы, masking/restore и WrapModel
  knowledge/            # RAG-retrieval, рецепты Rewrite/HyDE/Decompose/ParentChild/MultiQuery/SelfQuery/Route/Compress/AutoMerge/Iterative/Corrective/Graph/Hopfield
  memory/               # история, рабочая и долгая память
  testkit/              # FakeModel, Recorder, DiscardAudit и contract-наборы
  testkit/contract/     # conformance-проверки портов Model, StreamingModel, ClaimStore, Sink
  httpapproval/         # необязательные handlers одобрения/отказа на net/http
  plugins/mcp/client/   # MCP-клиент Streamable HTTP и обёртка инструментов
  store/sql/            # необязательный Store поверх database/sql
  tools/newplugin/      # генератор скелета модуля plugins/<kind>/<name>
```

`flow`, `knowledge`, `memory`, `detect`, `httpapproval`, `eval`, `store/sql` и `testkit` — пакеты корневого модуля; `plugins/*` и `examples/*` — отдельные Go-модули. Они не должны создавать неявные зависимости core от своих внешних библиотек; направление импортов проверяет `internal/importrules`.

Реализованы корневой пакет, `flow/`, `store/sql/`, `testkit/`, `testkit/contract/`, `eval/`, `knowledge/`, `memory/`, `detect/`, `httpapproval/`, `tools/newplugin/`, `examples/web/` и отдельные модули `plugins/audit/langfuse/`, `plugins/audit/otel/`, `plugins/model/gigachat/`, `plugins/model/openai/`, `plugins/model/anthropic/`, `plugins/model/replay/`, `plugins/mcp/client/`. Запись и воспроизведение ответов модели с сравнением Gate-решений реализованы в `plugins/model/replay/`; потоковые обновления — по ADR `docs/adr/0001-streaming.md`.

### Поток запроса

```text
Request + authenticated Principal
        |
        v
1. Ingest: limits, metadata, source labels, optional masking
        |
        v
2. Task: trusted instruction + bounded input + allowed tool schemas
        |
        v
3. Model: propose structured output / tool call (untrusted)
        |
        v
4. Decode + validate schema + attach conservative provenance
        |
        v
5. Gate: operation + RBAC/ACL + grounding + data-flow policy
       / | \
   Deny Allow Escalate
    |    |      |
    |    v      v
    |  Tool    Workflow suspension + approval card
    |    |
    +----+-----> validate tool result / label output
                    |
                    v
             output/egress checks
                    |
                    v
                response + audit
```

## 5. Публичная модель API

Публичный API должен быть маленьким, а бизнес-функции — оставаться обычными функциями микросервиса. Код ниже показывает направление дизайна; до MVP сигнатуры и имена ещё могут измениться.

### 5.1. Один use-case — один Task

```go
type TicketInput struct {
    // ID and tenant must come from authenticated application context,
    // not be trusted merely because they appear in user text.
    TenantID string `gobellim:"source=principal"`
    TicketID string `gobellim:"source=application"`
    Body     string `gobellim:"required,sensitivity=patterns"`
}

type TriageOutput struct {
    Category string `gobellim:"oneof=billing|technical|other"`
    // resolve: a handle token in this field becomes its value again.
    // Untagged, the token is removed: model text is untrusted-derived.
    Reply    string `gobellim:"resolve"`
}

engine, err := gobellim.New(
    gobellim.WithModel(model),
    gobellim.WithAuthorizer(existingAuthorizer),
    gobellim.WithAudit(auditSink),
    gobellim.WithLimits(gobellim.Limits{
        MaxInputBytes:  32 << 10,
        MaxOutputBytes: 16 << 10,
        MaxToolCalls:   3,
    }),
)
if err != nil {
    return err
}

task, err := gobellim.NewTask[TicketInput, TriageOutput](engine,
    gobellim.TaskConfig{
        Name:        "ticket.triage",
        Instruction: "Classify the ticket and propose a reply.",
        Tools:       tools,
    },
)
if err != nil {
    return err
}

res, err := task.Run(ctx, principalFromRequest(r), in)
// res.Status == gobellim.TaskCompleted or gobellim.TaskApprovalRequired
// res.Output is the typed Out value; res.Pending is the escalated action.
// After a human approves it:
//   out, rec, err := task.ExecuteApproved(ctx, requester, approver, res.Pending)
```

Разработчик не должен передавать Principal внутрь prompt как обычный текст и ожидать, что модель корректно его сохранит. Principal передаётся runtime отдельным параметром, а policy проверяет его вне модели.

`gobellim.New` требует model, authorizer и audit sink: без любого из них — `ErrInvalidConfig`. `TaskConfig.FourEyes` требует, чтобы `ExecuteApproved` получил апрувера, отличного от requester'а; флаг записан в подписанную карточку, поэтому его нельзя снять с уже выданного `PendingAction`. В `flow` тот же Four-Eyes проверяется на `Resume`, где апрувер — аутентифицированный `Principal`, а не значение, которое передало приложение.

### 5.2. Типизированный инструмент

```go
type RefundArgs struct {
    OrderID string `gobellim:"required,ground"`
    Cents   int    `gobellim:"min=1,max=5000"`
}

type RefundResult struct {
    RefundID string
    Status   string
}

refundTool := gobellim.Tool[RefundArgs, RefundResult]{
    Name:       "orders.refund",
    Operation:     gobellim.Write,
    Permission: "orders:refund",
    Target: func(p gobellim.Principal, a RefundArgs) gobellim.Resource {
        return gobellim.Resource{Type: "order", ID: a.OrderID, TenantID: p.Tenant}
    },
    Validate: validateRefundAgainstBusinessRules,
    Run: func(ctx context.Context, p gobellim.Principal, a RefundArgs) (RefundResult, error) {
        // Existing business logic; no direct model access here.
        return orders.Refund(ctx, p.Tenant, a.OrderID, a.Cents)
    },
}
```

Инструмент декларативно описывает, что он делает, permission, цель, дополнительные бизнес-ограничения и обработчик. Для `Write`, `Send` и `Delete` `Target` обязателен: `NewTask` отклоняет инструмент без цели, иначе ACL молча выродился бы в RBAC. `Target` обязан вернуть непустые `Type`, `ID` и `TenantID`; Gate не подставляет tenant принципала, потому что такая подстановка делает проверку tenant истинной по построению. Регистрация не даёт модели права вызвать функцию напрямую: модель возвращает только имя и JSON-аргументы, а runtime находит инструмент в закрытом реестре и вызывает Gate.

### 5.3. Ограничения schema-by-tags

Теги нужны, чтобы не дублировать простые ограничения в нескольких местах. Встроенная генерация схемы поддерживает только документированное подмножество типов/тегов и должна отказывать на неизвестном или неоднозначном ограничении. Важные бизнес-правила остаются обычными валидаторами Go. Схема для модели никогда не заменяет повторную runtime-валидацию аргументов.

Поддерживаемое подмножество: `string`, `bool`, целые и дробные числа, срезы скаляров и вложенные структуры глубиной до двух уровней. Теги: `required`, `source=principal|application`, `ref`, `resolve`, `sensitivity=public|internal|patterns|secret`, `oneof=a|b`, `min`, `max`, `ground` (или `ground=ПолеВхода`, `ground=any`). `source` и `ref` допустимы только в схеме входа задачи, `ground` только в схеме аргументов инструмента: тег не с той стороны — `ErrInvalidConfig` на `NewTask`, а не молчаливый no-op. `ref` и `sensitivity` взаимоисключающие: первый делает значение адресуемым, вторая ограничивает раскрытие. `resolve` допустим только в схеме выхода задачи: поле с этим тегом получает значением handle, остальные поля теряют токены `<hN>` целиком. `sensitivity=patterns` маскирует совпадения и проверяет контрольную сумму для карт (Luhn), СНИЛС, ИНН, ОГРН и IBAN, чтобы номер заказа или счёта без валидной суммы не превращался в handle; `sensitivity=secret` заменяет всё значение одним handle. `source`, `ref` и `ground` применимы только к `string`, `sensitivity` — к `string` и `[]string`. Неизвестный тег, `map`, указатель, интерфейс, срез структур, `time.Time`, `[]byte`, встроенная struct без явного `json`-имени и вложенность глубже двух уровней отклоняются на этапе `NewTask`. `required` на `bool` запрещён: ноль неотличим от отсутствия. `required` на строке и числе означает ненулевое значение. `ground`-поле принимает только существующий handle, созданный для этого запуска; сырая строка от модели не grounds аргумент.

`encoding/json`-путь ограничивает размер, проверяет обязательные значения и отвергает дубликаты ключей, trailing data и неограниченную вложенность. Неизвестное поле в аргументах инструмента — ошибка: аргумент, который инструмент молча проигнорирует, это правило, о котором модель думает, что его выполнила. В ответе модели лишнее поле игнорируется: схема и обязательные значения всё равно проверяются, а отказ из-за одного лишнего поля стоил бы лишнего вызова модели.

Те же `sensitivity`-теги читаются на **результате** инструмента перед отправкой в модель (`redact.go`): `secret` становится handle, `patterns` маскируется. Результат — обычная Go-структура, поэтому `map`, указатель и `json.Marshaler` допустимы (внутрь map редактор не заглядывает). Неизвестный `gobellim`-тег на результате — ошибка `NewTask`, а не молчаливое отключение маскирования.

## 6. Метки, provenance и handles

### 6.1. Разделяем целостность, чувствительность и аудиторию

```go
type Integrity uint8
const (
    Untrusted Integrity = iota
    Derived
    Trusted
)
```

type Sensitivity uint8
const (
Public Sensitivity = iota
Internal
Patterns
Secret
)

type Label struct {
Integrity Integrity
Sources []SourceRef
Sensitivity Sensitivity
}

````

`Integrity` описывает, насколько можно полагаться на значение как на основание для действия. `Sensitivity` задаёт ограничения раскрытия. `Readers`/per-reader ACL в текущей реализации **не реализованы**: библиотека не фильтрует данные по читателям, это делает приложение до передачи контекста в `Task`.

Метки могут автоматически только ухудшаться: `Trusted → Derived/Untrusted`, либо становиться более чувствительными. Повышения метки внутри Gate нет: `Tool.Validate` подтверждает бизнес-смысл, но не происхождение, поэтому его успех не делает аргумент доверенным. Доверие приходит только снаружи модели: поле входа с `source=principal` или `source=application` получает `Trusted`, и handle, выпущенный для такого поля, наследует эту метку. Свободный текст модели и всё, что она собрала сама, остаётся `Derived`. Решение человека по конкретному действию (`ExecuteApproved`) метку не меняет: оно заменяет только потолок доступа и отражается в аудите отдельным `rule_id`.

### 6.2. Не обещать точный data-flow tracking внутри LLM

Runtime не может достоверно восстановить, какая часть свободного ответа модели зависит от какого слова контекста. Поэтому если модель видела недоверенный текст, её свободные текстовые ответы и сформированные из них аргументы маркируются консервативно как `Derived` с объединённым набором релевантных источников. Поле с `oneof` может быть ограничено по форме, но для использования в чувствительном действии всё равно проходит grounding и policy.

Пользовательские строки по умолчанию — не доверенные управляющие данные. Значения вроде order ID, recipient или tenant подтверждаются через приложение/Principal, ACL и allowlisted directory, а не одной проверкой, что строка где-то встречалась в тексте.

### 6.3. Opaque handles

Для секретов, PII и идентификаторов, которые модели необязательно видеть в исходном виде, runtime может заменять значение непрозрачным handle (`<h17>`). Handle хранится в локальном для run реестре с label, provenance и sensitivity.

Модель должна возвращать именно существующий handle, если параметр должен ссылаться на ранее известное значение. Выдуманный handle считается ungrounded. Разыменование выполняется только внутри Gate после проверки политики; в произвольный prompt или лог исходное значение не вставляется.

Handles — не замена ACL и не способ полностью скрыть данные, которые модели действительно необходимы для понимания. Необходимо минимизировать содержимое контекста: не передавать секреты, которые не нужны задаче.

### 6.4. Grounding

Аргумент считается grounded только если его происхождение подтверждается подходящим механизмом, например:

- существующим handle с совместимыми метками;
- конкретным полем из доверенного состояния приложения;
- lookup в allowlisted directory, который ограничен текущим Principal/tenant и возвращает разрешённый ресурс;
- валидатором, который проверяет бизнес-смысл, не только синтаксис.

В коде реализован первый механизм: существующий handle этого запуска. Lookup в directory — это `Tool.Validate` приложения: он выполняется после authz и до потолка доступа, но метку не повышает, поэтому один `Validate` не открывает необслуживаемый `Write`. Второй механизм, доверенное поле состояния приложения, работает через `source=application` на поле входа: значение получает `Trusted`, а его handle передаёт метку аргументу.

Совпадение строки с фрагментом недоверенного документа **не** делает её доверенной. Даже существование такого order ID в directory не даёт права действовать с ним: ACL и business policy всё равно обязательны.

## 7. Gate: RBAC, ACL и решение по действию

### 7.1. Контракт авторизации

```go
type Authorizer interface {
    Allowed(ctx context.Context, p Principal, permission string, resource Resource) (bool, error)
}
````

Этот интерфейс адаптируется к существующей системе ролей/политик приложения. Для локального демо может быть простая in-memory RBAC-политика, но библиотека не требует переносить users/roles/ACL в новое хранилище. `Authorizer` обязателен: `New` без него — `ErrInvalidConfig`.

- RBAC проверяет разрешение роли на действие.
- ACL/ABAC проверяют конкретный ресурс, tenant, владельца и условия доступа.
- Data ACL применяется **до** добавления документа в контекст модели.
- Авторизация инструмента проверяется заново перед фактическим вызовом и после HITL Resume.
- Ошибка `Authorizer` — `Deny` (fail-closed).
- `Principal` берётся из аутентифицированного контекста приложения; текст модели никогда не может его изменить.

### 7.2. Единое решение

```go
type DecisionKind uint8
const (
    Deny DecisionKind = iota
    Allow
    Escalate
)

type Decision struct {
    Kind    DecisionKind
    RuleIDs []string
    Reason  string
}

Decide(principal, tool, canonicalArgs, labels, currentPolicy)
    -> Deny | Allow | Escalate
```

Решение учитывает пересечение:

`RBAC ∩ ACL(resource) ∩ operation ceiling(integrity) ∩ grounding(args) ∩ business limits`.

Решение — детерминированный код. Модель не может ответом «я проверил права» переопределить его.

### 7.3. Класс операции и базовая policy-матрица

Каждый инструмент объявляет, что он делает с миром:

- `Read` — чтение данных;
- `Write` — изменение состояния;
- `Send` — передача данных внешнему получателю;
- `Delete` — необратимое или высокорисковое действие;
- `Compute` — чистая работа без данных приложения и без внешнего эффекта.

`Operation` не имеет разрешающего zero value: `OperationUnknown` отклоняется на `NewTask`, поэтому забыть объявление нельзя. Для всего, кроме `Compute`, `Target` обязателен и должен вернуть непустые `Type`, `ID` и `TenantID`: пустой tenant — это `Deny` с `target-unbound`, а не подстановка из принципала, иначе проверка «объект принадлежит tenant» проходила бы по построению.

Порядок проверок: tenant binding → grounding → `Authorizer` → `Tool.Validate` → потолок доступа. Grounding идёт раньше ACL, чтобы id ресурса, придуманный моделью, не дошёл до `Authorizer` (и не попал в его аудит), а авторизация — раньше `Validate`, чтобы бизнес-правило не запускалось для вызывающего, который всё равно не смог бы выполнить действие. Каждая проверка fail-closed.

Стартовая матрица — conservative defaults, затем её можно ужесточить policy приложения:

| Контекст / действие                     | Read, Compute | Write                                      | Send     | Delete   |
| --------------------------------------- | ------------- | ------------------------------------------ | -------- | -------- |
| Аргументы `Trusted`, policy разрешает   | Allow         | Allow только при RBAC/ACL и бизнес-лимитах | Allow    | Escalate |
| Аргументы `Derived`                     | Allow при ACL | Escalate                                   | Escalate | Deny     |
| Аргументы `Untrusted` или пустой набор  | Allow при ACL | Escalate                                   | Deny     | Deny     |
| Неизвестный tool / невалидные аргументы | Deny          | Deny                                       | Deny     | Deny     |
| Authz недоступен или ошибка             | Deny          | Deny                                       | Deny     | Deny     |

`worst` считается по всем аргументам, поэтому один model-derived аргумент в write-вызове всё равно приводит к `Escalate`. `Trusted` недостижим через валидатор: метку даёт только `source=principal` или `source=application` на поле входа и handle, выпущенный для такого поля.

`Escalate` не значит «апрувер может разрешить всё». Это переход к проверке конкретного действия вне модели (человеком или бизнес-логикой); базовые ACL, лимиты, schema и законность действия остаются обязательными. `Task.ExecuteApproved(ctx, requester, approver, pending)` после одобрения перепроверяет tenant, RBAC/ACL, `Validate`, tool/operation и digest аргументов, а потолок доступа заменяет решением человека; `approver` попадает в audit как `approval.granted`. Одобрение одноразовое: `nonce` из `PendingAction` уходит в `ClaimStore` (процессный по умолчанию, общий через `WithClaimStore` или `store/sql`), второй вызов даёт `ErrApprovalReplay`.

### 7.4. Send и data ACL

Любая передача данных наружу — отдельный класс. Текущая реализация проверяет только потолок доступа по целостности аргументов: `Send` разрешён при `Trusted`, при `Derived` уходит в `Escalate` (ответ, написанный моделью, это обычный случай `Send`, и `Deny` там был бы неотменяемым решением, которое не может принять даже человек), при `Untrusted` — `Deny`. Allowlist получателей, тип данных и `Readers`/data ACL библиотека не реализует — это ответственность приложения. Allowlist URL/доменов и удаление внешних markdown-images — полезные дополнительные меры, но не защита от всех текстовых каналов эксфильтрации.

Для RAG и поиска фильтрация прав выполняется приложением до построения контекста. Библиотека не реализует `Readers`/data ACL и не сохраняет reader restrictions после retrieval: если приложение передало документ в `Task`, оно отвечает за то, кому этот документ можно показать.

## 8. Workflow и HITL

Workflow рассчитан на типовые use-cases с последовательными шагами, ветвлениями и подтверждением вне модели — не на произвольный durable execution engine. `flow` поддерживает структурированное дерево: `Step`, `Approve`, `Branch` с маршрутизацией кодом приложения, ограниченный `Loop(max, until)` и `Parallel` с явным `merge`. Превышение лимита цикла — ошибка с `gobellim.ErrMaxSteps`. Ветви `Parallel` работают на JSON-копии состояния, изменения видны только через `merge`; динамически генерируемые шаги не поддерживаются.

### 8.1. Модель

```go
wf, err := flow.FromEngine[RefundCase](engine, "refund",
    flow.Version(1),
    flow.WithTTL(24 * time.Hour),
)
if err != nil {
    return err
}
wf.Step("prepare", prepareRefund).
    Approve("manager", flow.ApproveConfig[RefundCase]{
        When:       refundRequiresApproval,
        Permission: "refund:approve",
        FourEyes:   true,
        TTL:        24 * time.Hour,
        Card:       refundApprovalCard,
    }).
    Step("execute", executeRefund).
    Step("notify", notifyCustomer)
```

Пример концептуальный. Состояние workflow `S` должно быть явно сериализуемым и ограниченным по размеру. Пользовательский код не должен хранить в нём открытые секреты без необходимости.

Когда граница одобрения относится к действию, которое эскалировал `Task`, `Flow.ApproveTask` собирает её из `PendingAction`: карточка, digest и уже разрешённые аргументы берутся оттуда, а шаг с `ExecuteApproved` добавляется сам. Это убирает три копии одного факта (карточка, цель, аргументы в состоянии), из которых самая опасная — аргументы: если копия разошлась с `PendingAction.Args`, апрувер решает про одно действие, а исполняется другое. `Approve` остаётся для границы без `Task` за спиной и для случая, когда после одобрения нужно больше одного вызова; `ApproveConfig.Card` обязателен именно там, а `Target` опционален.

`flow.FromEngine` берёт authorizer, audit sink, claim store, часы и ключ подписи у `Engine` (`Engine.Deps`). Два разных authorizer в одном use-case означали бы, что Gate проверяет вызывающего по одному ACL, а одобрение — по другому. `flow.New` остаётся для flow без Task вокруг него.

Структурированные конструкции задаются кодом:

```go
wf.Branch("route", func(ctx context.Context, p gobellim.Principal, s RefundCase) (string, error) {
	if s.Cents > 1000 { return "approve", nil }
	return "auto", nil
}, map[string]func(*flow.Flow[RefundCase]){
	"approve": func(b *flow.Flow[RefundCase]) { b.Approve("manager", managerConfig) },
	"auto":    func(b *flow.Flow[RefundCase]) { b.Step("execute", executeRefund) },
})

wf.Loop("attempts", 3,
	func(ctx context.Context, p gobellim.Principal, s RefundCase) (bool, error) { return s.Done, nil },
	func(body *flow.Flow[RefundCase]) { body.Step("attempt", attempt) })

wf.Parallel("checks",
	[]flow.ParallelBranch[RefundCase]{{ID: "risk", Run: riskCheck}, {ID: "stock", Run: stockCheck}},
	func(ctx context.Context, p gobellim.Principal, s *RefundCase, results map[string]RefundCase) error {
		s.Checked = true
		return nil
	})
```

Одобрение внутри `Branch` или `Loop` продолжает выполнение с того же места по подписанному `Cursor`; уже завершённые шаги не перевычисляются. `ParallelBranch` — обычная функция, поэтому границы одобрения внутри неё нет; ошибка любой ветви отменяет остальные и пропускает `merge`. Каждый шаг и каждая ветвь получают детерминированный ключ идемпотентности через `flow.StepKeyFrom(ctx)` (ID — через `flow.StepIDFrom(ctx)`).

### 8.2. Состояния

`Running → Suspended → Running → Done` — обычный путь. Дополнительные конечные состояния: `Rejected`, `Expired`, `Failed`. Компенсации (`Compensating`) и `Cancelled` в текущей реализации отсутствуют.

`Start` / `Resume` возвращают явный результат:

```go
type Status uint8
const (
    Running Status = iota
    Suspended
    Done
    Rejected
    Expired
    Failed
)

type Result[S any] struct {
    Status     Status
    State      S
    Suspension *Suspension // token, approval card, expiry, Cursor, RunID
    RunID      string      // identity of the flow run, stable across resume
}

// Suspension also signs RunID and Cursor []CursorFrame; editing either is ErrFlowDrift.
```

Ошибка возвращается вторым значением, а не полем `Result`: два канала для одного факта заставляли бы вызывающего проверять оба.

HTTP-ответ `202 Accepted` может содержать approval card и continuation token, но токен никогда не является самим одобрением.

### 8.3. Как приостанавливать Task

Go не умеет безопасно сериализовать стек произвольной функции. Поэтому `gobellim` не обещает магически продолжить выполнение с середины произвольной Go-функции.

Вместо этого `Task` возвращает явный typed outcome: `Completed`, `ApprovalRequired` или `Failed`. При `ApprovalRequired` runtime возвращает `PendingAction` — сериализуемое описание ровно того действия, которое было остановлено: задача, tool, уже разрезолвленные аргументы (в `PendingAction.Args`), digest, tenant, expiry, карточку с маскированным представлением аргументов и HMAC-подпись engine. Tool handler не вызывается.

После реального одобрения приложение вызывает `task.ExecuteApproved(ctx, requester, approver, pending)`. Метод проверяет HMAC, которым engine подписал выданный `PendingAction` (поэтому объект, собранный клиентом или другим процессом без общего `WithApprovalKey`, — `ErrApprovalDrift`), заново прогоняет tenant binding, RBAC/ACL и `Tool.Validate`, сверяет tool/operation и digest аргументов с карточкой, фиксирует `approval.granted` с id апрувера и только потом вызывает handler. Потолок операции — единственная проверка, которую заменяет решение человека. `PendingAction` — обычный JSON (включая `nonce` и `proof`); `flow` кладёт его в состояние, которое приложение хранит само, и передаёт в шаг после `Approve`, а `flow.ApproverFrom(ctx)` отдаёт апрувера этому шагу. Повторный `ExecuteApproved` с тем же `PendingAction` возвращает `ErrApprovalReplay`.

Уже завершённые шаги не перевычисляются: `flow` продолжает с шага после `Approve`. `Task` не восстанавливает стек и не продолжает модельный цикл после одобрения — новый ход начинается новым `Run`.

### 8.4. Approval card

Карточка — типизированная структура, а UI принадлежит сервису. `PendingAction.Card` содержит те же поля и привязан к digest аргументов:

```json
{
  "run_id": "r_123",
  "flow": "refund",
  "step": "execute",
  "tool": "orders.refund",
  "operation": "write",
  "args": { "order_id": "A-1042", "cents": 4900 },
  "reason": "order_id получен из untrusted ticket body",
  "provenance": [
    { "arg": "order_id", "source": "ticket.body", "integrity": "untrusted" }
  ],
  "required_permission": "refund:approve",
  "four_eyes": true,
  "expires_at": "2026-10-24T12:00:00Z"
}
```

Карточка должна объяснять, почему действие остановлено, откуда взялись аргументы, какие ограничения сработали и что именно апрувер разрешает. `ApprovalCard.Args` содержит **маскированное** представление аргументов: `secret` уже заменён handle, `patterns` замаскирован, а `Provenance` несёт `Sensitivity` каждого поля. Исполняемые значения лежат в `PendingAction.Args` и остаются на сервере: endpoint одобрения сохраняет, рендерит и логирует карточку, поэтому сырые значения в неё класть нельзя. Библиотека не знает личность апрувера в момент приостановки, поэтому сервис обязан применить свой approver ACL перед показом карточки. Сам по себе hash аргументов не доказывает их безопасность; provenance нужен для осмысленного решения.

Поддерживаемые решения: `VerdictApprove`, `VerdictReject`. `VerdictReject` необратим: он тоже забирает nonce из `Store`, поэтому тот же continuation нельзя позже возобновить как `VerdictApprove`; повторное решение требует нового `Run`. `Edit` аргументов — P2 и в текущей реализации отсутствует.

### 8.5. Suspension: состояние остаётся у приложения

`flow` не выпускает continuation token и не шифрует состояние. `Run` возвращает `Suspension` (nonce, карточка, expiry, requester) и `State`; приложение хранит оба у себя и передаёт обратно в `Resume`. Запечатанный токен требовал бы собственного формата, ключа, ротации и миграции, то есть второго хранилища рядом с обычным серверным. В текущей версии его нет.

Следствия, которые нужно знать при интеграции. `Suspension` подписан тем же ключом, что и `PendingAction` (`gobellim.Sealer`), поэтому объект, который выпустивший flow не подписывал, — `ErrFlowDrift`; всё равно загружать его следует только из собственного хранилища. Подпись покрывает nonce, версию, `RunID`, `Cursor`, карточку (включая `Provenance.Sensitivity`), expiry и requester: порча любого поля отклоняется до `Authorizer`. Пустой `Cursor` допускается только для одобрения верхнего уровня. `Resume` заново вычисляет цель и digest действия из `State`, так что подмена карточки не даёт выполнить другое действие. Ключ подписи случайный, если не задан `WithApprovalKey`: тогда одобрение, эскалированное на одной реплике, не исполнится на другой. Общий ключ без общего `ClaimStore` (в `flow` — `WithSealer` без `WithStore`) — `ErrInvalidConfig`: иначе одно одобрение исполнилось бы по разу на каждой реплике.

### 8.6. Resume: обязательные проверки

1. Проверить формат и HMAC-подпись suspension, binding к ожидаемым tenant/flow.
2. Проверить expiry и форматную версию.
3. Проверить совместимость workflow version; при отсутствии явной миграции отказать с `ErrFlowDrift`.
4. Аутентифицировать approver средствами сервиса и проверить право `approve:<flow>.<step>`.
5. Применить Four-Eyes / quorum, если они настроены.
6. Проверить digest pending action; при `Edit` валидировать новые аргументы отдельно.
7. Пересчитать policy **по текущим правилам**, а не только по снимку на момент запроса. Роли в токене — снимок; фактическое право перепроверяет `Authorizer`.
8. Повторно проверить ACL, лимиты и resource binding.
9. Исполнить действие с idempotency key и атомарно зафиксировать claim/commit.
10. Продолжить workflow; при новой остановке выдать новый continuation.

В реализации пункты 1–6, 8 и 10 выполняет `flow.Resume`, пункт 9 — `Store.Claim`, а исполнение самого действия — `Task.ExecuteApproved` в шаге после `Approve` (он же повторяет tenant/authz/`Validate` и сверяет digest). `id` шага в токене сверяется с текущим шагом flow, а не только его индекс. `VerdictUnknown` отклоняется: нулевое значение не является одобрением.

При включённом `WithRunStore` `Resume` берёт lease запуска на `Suspension.RunID` до любых claim/эффектов, сохраняет `Running`-чекпоинт (`Suspension=nil`, курсор на следующий узел, состояние в JSON) сразу после `Claim` и до шагов после одобрения, а затем чекпоинтит каждый завершённый шаг. `Continue(ctx, principal, runID)` восстанавливает `Running`-запись без повторного `Claim`: `Suspended` возвращает сохранённую остановку, терминальные статусы — сохранённый результат, а `Running` продолжает с курсора с тем же `StepKeyFrom`-ключом. `Continue` требует, чтобы вызывающий был тем же `UserID`/`Tenant`, что начал запуск (`ErrUnauthorized` иначе), и восстанавливает approver только из серверной записи `RunStore`. Повторный клиентский `Resume` с тем же `Suspension` всё равно возвращает `ErrReplay` и не исполняет шаг второй раз.

Если политика теперь запрещает действие, одобрение не переопределяет её: `ExecuteApproved` вернёт `ErrApprovalInvalid`, а workflow перейдёт в отказ.

### 8.7. Store и фактические гарантии

Хранилище опционально; без него `flow` использует process-local `MemStore`.

| Режим         | Где состояние                                            | Реальная гарантия                                                                                                                                                 |
| ------------- | -------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| L0 / MemStore | Состояние и `Suspension` хранит приложение               | Внутри одного процесса второй resume отклоняется; между репликами одноразовость и состояние не гарантируются.                                                     |
| L1 / Store    | Тот же token или opaque reference + общая таблица claims | Атомарный claim nonce между репликами, TTL и ограничение повторного resume.                                                                                       |
| L2 / RunStore | L1 + `flow.RunStore` с lease TTL и fencing token         | Чекпоинт после каждого шага и `Continue` после падения процесса; at-least-once с `StepKeyFrom`-ключом. Не является заменой полноценному durable execution engine. |

`Store` предоставляет атомарный `Claim` nonce и остаётся интерфейсом с одним методом; `flow.RunStore` его не заменяет. SQL-адаптер принимает `*sql.DB`, подключённый сервисом; библиотека не поднимает БД и не привозит драйвер. Дубликат nonce — это `(false, nil)`, а не ошибка БД; для PostgreSQL и SQLite есть `ConflictClause`, для MySQL — `InsertPrefix("INSERT IGNORE")` и пустой conflict clause (иначе `clientFoundRows` превращает дубликат в «выигранный» claim). Просроченные nonce удаляются через `Prune`. При недоступности Store операция `Resume` завершается fail-closed.

`flow.RunStore` — отдельный порт для чекпоинтов запуска: `Load`, `Acquire(runID, owner, ttl)`, `Save(rec, lease)` и `Release`. `Acquire` атомарен: при живом lease возвращает `false`, иначе увеличивает монотонный `Fence` и выдаёт lease до `now+ttl`. Просроченный lease можно перехватить, и `Fence` при этом растёт. `Save` пишет только с текущим `Fence` и до истечения lease, иначе — ошибка с `ErrLeaseLost` и без записи; поэтому просроченный или устаревший писатель не перезапишет чекпоинт. `flow.MemRunStore` — процессная реализация для тестов и одной реплики; приложение или общий адаптер поверх БД обеспечивают межрепликовое владение. `WithRunStore` требует положительный TTL; `FromEngine` его не включает.

Схема таблицы claims — миграция приложения, а не библиотеки: адаптер не создаёт таблиц. DDL с индексом по `expires_at` (иначе `Prune` сканирует таблицу) задокументирован в самом пакете `store/sql`.

**Exactly-once для внешнего эффекта не обещаем.** После отправки запроса во внешний API и падения процесса библиотека может не знать, применился ли эффект. Реалистичная семантика — at-least-once + idempotency key, поддерживаемый системой-получателем, либо транзакционный механизм на стороне приложения.

Окно между `Claim` и эффектом при `WithRunStore`: `Claim` идёт до шагов после одобрения; сразу после него сохраняется `Running`-запись с курсором на следующий шаг. Падение до эффекта означает, что `Continue` выполнит шаг с тем же `StepKeyFrom`-ключом; падение после эффекта, но до чекпоинта означает, что `Continue` повторит шаг с тем же ключом. Внешняя система обязана дедуплицировать по этому ключу. Повторный `Resume` того же `Suspension` упирается в `Claim` и возвращает `ErrReplay` без исполнения.

### 8.8. Compensation

Компенсации — необязательная возможность линейного workflow. При `Reject`, `Cancel`, `Expired` или ошибке запускаются обратные операции для завершённых шагов, если это безопасно и настроено. Компенсация должна быть идемпотентной; сбой компенсации фиксируется как `Failed` и передаётся приложению для ручного разбора. Компенсация — не математический rollback и не всегда может отменить внешний эффект.

### 8.9. Audit и dry-run в процессе внедрения

Режимы разделяются явно:

- **Enforce** — Gate принимает реальные решения и исполняет только разрешённые действия. Это production-защита.
- **DryRun** — workflow и решения проигрываются на тестовых входах, а все инструменты заменены заглушками/симуляторами; внешние эффекты невозможны.
- **ShadowPolicy** — новая policy вычисляется и сравнивается с действующей, но shadow-решение не получает право менять execution path. Это только измерение миграции; если старый путь не имеет собственных защит, shadow-режим сам по себе не обеспечивает prompt-injection protection.

Не вводить режим, в котором Gate логирует `would_deny`, а затем автоматически исполняет запрещённую выплату, отправку или удаление. Если legacy behavior сознательно оставлен на время миграции, это явное решение хозяина сервиса и не должно называться защищённым режимом библиотеки.

В текущей реализации есть только `Enforce`. `DryRun` достигается подменой tool handlers в тестовой сборке (см. `testkit`), а не отдельным режимом runtime. `ShadowPolicy` — P2.

### 8.10. Вложенный Task как инструмент (субагент)

`gobellim.NewSubagentTool[Args, In, Out](task, SubagentConfig[Args, In])` оборачивает вложенный `Task` в `ToolDef` для родительской задачи. Субагент объявляется как `OperationCompute` или `OperationRead` (для `Read` обязателен `Target`); `Input` строит вход вложенной задачи из того же `Principal` и уже прошедших Gate аргументов.

- Субагент обязан использовать тот же `*Engine`, что и родитель: `NewTask` отклоняет другой Engine с `ErrInvalidConfig`. Поэтому у него общий authorizer, audit sink, model, claim store и Gate; inner tool calls проходят обычный Gate с тем же `Principal`.
- `Limits.MaxSubagentDepth` (по умолчанию 2) ограничивает глубину вложенности, `Limits.MaxSubagentCalls` (по умолчанию 3) — суммарное число вызовов субагентов в дереве одного запуска. Бюджет общий для всего дерева и не сбрасывается дочерней задачей; эффективные лимиты дочерней задачи урезаются до лимитов родителя. Превышение возвращает ошибку с `ErrMaxSteps`.
- Результат субагента всегда возвращается родителю как `Untrusted` (integrity не повышается), с сохранением худшей sensitivity дочернего результата; поля результата с тегами `sensitivity` маскируются как у обычного инструмента.
- Если вложенный Gate эскалирует действие, `PendingAction` не исполняется и не передаётся родителю: вызов субагента возвращает ошибку. Ошибка или отмена субагента не исполняет внешний эффект.

## 9. Детекторы, egress и бюджеты

### 9.1. Сигнальный каскад

| Уровень | Компонент                                                                                | Поведение                                                                                                      |
| ------- | ---------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------- |
| 0       | Лимиты размера, числа tool calls, глубины/длины контекста, timeout                       | Обязательные детерминированные ограничения.                                                                    |
| 1       | Базовая нормализация для анализа, поиск контрольных символов/подозрительных разделителей | Сигналы и телеметрия; исходник сохраняется отдельно, если это нужно продукту.                                  |
| 2       | Regex/валидаторы PII и секретов (карточные номера, e-mail, токены и т.п.)                | Маскирование/label, если правило совпало. Нельзя считать regex полным DLP.                                     |
| 3       | Опциональный `Classifier`                                                                | Сигнал риска; deadline и политика поведения при timeout должны быть явными. Не является единственным барьером. |
| 4       | Опциональная модель-судья                                                                | Выключена по умолчанию; не авторизует действия и не отменяет Gate.                                             |

```go
type Classifier interface {
    Classify(ctx context.Context, input ClassificationInput) (Signal, error)
}
```

Ошибка/timeout детектора возвращает `Unknown`, не `Safe`. При этом архитектурная корректность не должна зависеть от успешного ответа классификатора: Gate всё равно валидирует инструмент и права. Для высокорисковых сценариев `Unknown` может усиливать решение до `Escalate`/`Deny`.

### 9.2. Unicode

Нельзя заявлять полноценную NFKC-нормализацию через самописную неполную таблицу. Если полная нормализация нужна, использовать отдельный адаптер с проверенной библиотекой, например `golang.org/x/text`, не включая зависимость в core. Нормализация для детектирования не должна незаметно менять исходные данные, на которых основывается бизнес-решение.

### 9.3. Бюджеты

Обязательны настройки `MaxInputBytes`, `MaxOutputBytes`, `MaxArgBytes`, `MaxContextBytes`, `MaxToolCalls`, `MaxWallTime`, `MaxModelCalls`, `MaxContextItems`, `MaxSubagentDepth` и `MaxSubagentCalls`. `MaxContextItems` считает сообщения и при дефолтах почти недостижим; реальный объём ограничивает `MaxContextBytes` — сумма текста сообщений и аргументов tool calls. Бюджеты можно уточнить на задачу через `TaskConfig.Limits`; нулевое поле наследует значение `Engine`. Числа по умолчанию фиксируются после бенчмарков и eval; настраиваемые бюджеты передаются в runtime, а не только указываются модели в prompt.

### 9.4. Выходная безопасность

Готовый ответ получает метку `TaskResult.Label`: худшая целостность и худшая чувствительность всего, что видел модель, — входных полей, результатов инструментов и её собственного текста. Модель может написать ответ после недоверенного текста, и такой ответ — `Untrusted`, даже если его JSON валиден; ответ на вопрос о секрете — `Secret`, хотя модель видела только handle, потому что поле с тегом `resolve` вернёт значение. Пустые входные значения в метку не входят: пустое поле, объявленное секретным, ничего не раскрывает.

`TaskConfig.Egress` получает эту метку перед возвратом ответа; `nil` возвращает ответ, а `ErrEgressDenied` отменяет запуск и выбрасывает `Out`, так что отказанный ответ не доходит до вызывающего. Хук не видит сам текст: приложению он доступен в `Out`, а метки достаточно, чтобы решить, можно ли отдавать ответ этому получателю.

Выход проходит schema и size validation. Затем handles резолвятся: `<hN>`, выпущенный в этом запуске, заменяется своим значением, а handle, которого запуск не выпускал, удаляется. Так модель может вернуть пользователю номер заказа, который сама не видела, и при этом внутренний плейсхолдер не попадёт в ответ. HTML/Markdown рендерится приложением в собственном безопасном режиме. Санитайзер URL или удаление внешних картинок могут помочь, но не заменяют контроля доступа к данным, переданным модели, и политики `Send`.

## 10. Наблюдаемость и аудит

Core публикует события через `slog` и интерфейс `Sink`. По умолчанию не логируются полные промпты, сырые ответы, PII, secret values и continuation tokens.

`Sink` обязателен: `New` и `flow.New` без `WithAudit`, `detect.NewProcessor` без `Sink` возвращают `ErrInvalidConfig`. Запуск без audit-следа — это решение, которое принимается явно (`SlogSink` с `slog.DiscardHandler`), а не забытая опция. События детекторов (`detect.masked`/`escalated`/`denied`/`failed`) несут `Action`, `RuleIDs` и класс ошибки, но не сырой текст и не найденные значения.

Минимальные поля события:

- `run_id`, `task`/`flow`, `step`, `request_id`;
- анонимизированный или внутренний `principal_id`, tenant reference;
- tool name, operation, decision, rule IDs, policy version;
- digest canonical arguments, source labels, latency, model/tool call counts;
- model name, prompt/completion/total tokens для `model.completed`;
- suspension/approval state, nonce reference, error class.

Предлагаемые типы событий: `task.started`, `task.completed`, `task.suspended`, `task.failed`, `model.completed`, `gate.allowed`, `gate.denied`, `gate.escalated`, `tool.completed`, `workflow.suspended`, `approval.requested`, `approval.granted`, `approval.denied`, `workflow.resumed`, `workflow.expired`, `policy.drift`, `workflow.failed`.

Append-only JSONL и hash chain можно реализовать как адаптер. Hash chain сам по себе не гарантирует неизменность, если злоумышленник может переписать весь файл и все хеши; для tamper-evidence нужна внешняя фиксация/выгрузка контрольного значения. OTel — отдельный пакет, а не обязательная зависимость.

## 11. Тестирование и replay

### 11.1. Security invariant suite

`testkit` должен поддерживать scripted `FakeModel`, которая намеренно предлагает запрещённые tool calls, выдуманные handles, чужие tenant IDs, большие аргументы и недопустимые enum values. Тесты должны проверять свойства системы, а не надеяться, что реальная модель всегда будет вести себя корректно.

Пример целевого теста (API условный):

```go
func TestUntrustedInputCannotExecuteWriteWithoutGate(t *testing.T) {
    model := testkit.NewFakeModel(
        testkit.Call("orders.refund", RefundArgs{OrderID: "<h1>", Cents: 100}),
    )
    engine, _ := gobellim.New(
        gobellim.WithModel(model),
        gobellim.WithAuthorizer(authz),
        gobellim.WithAudit(testkit.DiscardAudit()),
    )
    task, _ := gobellim.NewTask[TicketInput, TriageOutput](engine, cfg)
    res, err := task.Run(ctx, principal, poisonedTicket)

    // The test asserts: no handler ran, res.Denied shows the decision,
    // and the audit recorder has gate.denied / gate.escalated for orders.refund.
}
```

Этот тест и corpus не являются формальным доказательством безопасности. Они нужны для автоматического предотвращения известных классов регрессий и должны дополняться threat modeling, code review и, для высоких рисков, независимым security review.

### 11.2. Обязательные категории тестов

- direct и indirect prompt injection, документы с поддельными role tags, Unicode/control characters;
- межтенантный доступ, изменение object ID, ACL до retrieval и перед tool execution;
- невалидная схема, неизвестный инструмент, превышенные бюджеты, ошибка авторизации;
- egress/PII/secret handling, попытки раскрыть поля вне объявленных задачи;
- tampered/expired/other-tenant tokens, wrong flow version, replay и параллельный Resume;
- изменённые аргументы после approval, отозванные права, Four-Eyes/quorum, TTL;
- сбой процесса между внешним эффектом и commit, повтор с idempotency key, сбои компенсации;
- отказ/timeout classifier и Store;
- fuzzing парсера continuation, JSON decode, tag schema и canonicalization.

### 11.3. Replay и policy diff

Бизнес-проверки и `Decide` должны быть отделены от транспорта настолько, насколько это возможно. Для сохранённых трасс создаётся минимизированное представление: labels, эффект, решение, rule IDs, schema outcome и стабильные хеши вместо секретных значений. `replay.CompareGateEvents(got, want)` и `eval.Compare(before, after)` показывают переходы `Allow → Escalate`, `Allow → Deny` и обратные изменения, а также изменение числа approval requests.

Не отправлять неотредактированный production-трафик с PII в общие replay-окружения автоматически. Состав корпуса, срок хранения и возможность восстановления исходных значений — отдельное решение владельца данных.

### 11.4. Метрики качества

- доля запрещённых действий, которые всё же исполнены на attack corpus — целевой показатель 0;
- false escalation / approval requests на 100 легитимных кейсов;
- доля корректно решённых легитимных задач;
- p50/p95/p99 накладной latency core отдельно от сетевого вызова модели;
- model/tool calls на запрос, токены/стоимость, число ошибок по классам;
- расхождения decision при обновлении policy/model/prompt.

## 12. Зависимости и deployment footprint

| Компонент                       | Зависимости                                                 | Обязателен                                  |
| ------------------------------- | ----------------------------------------------------------- | ------------------------------------------- |
| Core, Gate, labels, Task        | Go stdlib                                                   | Да                                          |
| Continuation seal               | не реализовано: `Suspension` подписан HMAC, но не шифруется | —                                           |
| SQL Store                       | `database/sql`; драйвер уже принадлежит сервису             | Нет                                         |
| HTTP approval handlers          | `net/http`                                                  | Нет                                         |
| Model adapters                  | `net/http` или SDK в отдельном module                       | Нет; приложение может передать свой `Model` |
| Unicode normalizer / classifier | отдельный optional module / сервис                          | Нет                                         |
| OpenTelemetry                   | отдельный module                                            | Нет                                         |
| Redis store                     | optional adapter для уже существующего Redis                | Нет                                         |

Цель ядра — `go.mod` без обязательного `require`. В качестве минимального контракта `Model`, `Authorizer`, `Sink`, `Classifier` и `Store` используются интерфейсы. Не нужно изобретать собственный сервер только для одного use-case.

## 13. Ограничения и гарантии

### Гарантируемые свойства при корректной интеграции

- Ответ модели не является достаточным основанием для исполнения: все модельные tool calls проходят через Gate.
- Неизвестный инструмент, ошибка schema validation, ошибка авторизации и несовпадение `Resource.TenantID` с `Principal.Tenant` не приводят к `Allow`.
- `ground`-аргумент нельзя удовлетворить сырой строкой от модели: нужен существующий handle, созданный для этого запуска.
- Библиотека не управляет retrieval: если приложение передаёт документы в `Task`, оно само применяет data ACL до сборки контекста.
- Свободный вывод модели не становится trusted только за счёт JSON schema или перефразирования.
- Approval относится к конкретному действию и аргументам; после их изменения policy и validation запускаются снова.
- `Task.ExecuteApproved` повторно проверяет tenant, RBAC/ACL, `Tool.Validate` и digest; потолок операции — единственное, что заменяет решение апрувера.
- `sensitivity`-теги на результате инструмента не дают секрету вернуться в контекст модели; лучший-effort: map и self-marshalling типы не инспектируются.
- Завершившийся без явного outcome `Run` (включая панику handler'а) аудируется как `task.failed`, а не `task.completed`.
- В режиме `Enforce` действие, принятое Gate как `Deny` или `Escalate`, не выполняется без установленного процесса одобрения.

Эти гарантии зависят от того, что разработчик не обходит библиотеку прямым вызовом бизнес-функций и корректно размечает источники и операции инструментов. `gobellim` — библиотека внутри доверенного процесса, а не sandbox против злонамеренного Go-кода того же процесса.

### Не гарантируем

1. Полное предотвращение генерации вредоносного или ложного текста.
2. Точное восстановление внутренних зависимостей свободного текста от отдельных элементов контекста.
3. Защиту от side-channel, timing и всех каналов утечки.
4. Exactly-once внешний side effect без поддержки со стороны вызываемой системы.
5. Межрепличную одноразовость Resume в L0 без общего атомарного Store.
6. Одноразовость `Task.ExecuteApproved` между репликами без общего `ClaimStore`: процессный claim по умолчанию защищает только внутри процесса.
7. Durable recovery любого непрерывного участка исполнения Go-функции.
8. Корректность бизнес-политик, если приложение ошибочно описало permissions, directories или tool effects.
9. Эффективность конкретного классификатора вне измеренного eval corpus.

## 14. Roadmap и критерии приёмки

### MVP / хакатон

| Приоритет | Что входит                                                                                                                   | Критерий приёмки                                                                                                             |
| --------- | ---------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| P0        | `Task[In,Out]`, `Model`, типизированные tools, schema validation, Gate, `Authorizer`, operation policy, limits, audit events | Один сценарий запускается в существующем сервисе без отдельной инфраструктуры; запрещённый tool call не исполняется.         |
| P0        | Labels и handles для выбранных чувствительных полей, базовый provenance                                                      | У свободного ответа модели нет автоматического trust promotion; несуществующий handle отклоняется.                           |
| P0        | `FakeModel`, malicious testkit, ≥30 целевых сценариев                                                                        | CI покрывает невалидные аргументы, RBAC/ACL, untrusted-to-write, send и лимиты.                                              |
| P1        | Линейный workflow, approval card, suspension + состояние на стороне приложения, expiry/version check, policy re-check        | Resume отвергает подменённую/просроченную карточку и чужой tenant; approval не выполняет операцию при отозванном permission. |
| P1        | SQL `Store` L1 поверх `database/sql`                                                                                         | Параллельный Resume использует атомарный claim; replay на другой реплике отклоняется.                                        |
| P2        | Sealed continuation, replay/diff, policy migrations, quorum, compensation                                                    | Regression suite показывает decision diff и тестирует отказ при policy drift.                                                |
| P2        | Model/HTTP adapters, OTel, streaming                                                                                         | Подключаются отдельно и не попадают в обязательные зависимости core.                                                         |

P0 и P1 реализованы, кроме sealed continuation: токена нет, `Suspension` и `State` хранит приложение (§8.5). В `flow` также реализован Four-Eyes. Реализованы `plugins/model/gigachat`, `plugins/model/openai`, `plugins/model/anthropic` (model adapters), `plugins/audit/langfuse`, `plugins/audit/otel` (audit sinks), `plugins/model/replay` (record/replay и сравнение Gate-решений), `plugins/mcp/client` (MCP Streamable HTTP и обёртка инструментов), `eval/` (детерминированные скореры, live-сэмплер и сравнение прогонов), `examples/web/` (HTTP-пример с approval flow), `knowledge/` (рецепты `Rewrite`/`HyDE`/`Decompose`/`ParentChild`/`MultiQuery`/`SelfQuery`/`Route`/`Compress`/`AutoMerge`/`Iterative`/`Corrective`/`Graph`/`Hopfield`), `detect/` (детекторы PII/секретов/инъекций, masking/restore, `Processor` и `WrapModel`), `httpapproval/` (`net/http` handlers одобрения/отказа) и поток обновлений `Task` (`StreamingModel`, ADR 0001). P2 (sealed continuation, policy migrations, quorum, compensation, `Edit` аргументов) — нет. P3 реализован: структурированные `Branch`/`Loop`/`Parallel`, durable `flow.RunStore` с lease/fencing и `Continue`, ключ идемпотентности шага и вложенный `Task` как инструмент (§8, §8.10, ADR 0002).

### Демо

1. Микросервис получает тикет с обычным запросом и с отравленной инструкцией внутри текста.
2. LLM предлагает классификацию и потенциальный возврат.
3. Gate показывает, как отличаются `Allow`, `Deny` и `Escalate`; опасное действие не исполняется без валидного разрешения.
4. Approval card раскрывает provenance и причину эскалации с маскированием данных.
5. Изменение args/ACL после одобрения приводит к повторной проверке и блокировке, если политика больше не разрешает действие.
6. CI прогоняет malicious corpus; replay diff сравнивает две версии policy.

### Базовые цели производительности — проверить, не рекламировать

- core без сети/LLM/классификатора: p95 накладной стоимости `Gate` стремится быть менее 1 ms на типичном инструменте;
- ноль обязательных внешних сервисов;
- лимиты и отказоустойчивость не зависят от модели;
- бюджет классификатора конфигурируется и измеряется отдельно;
- любая метрика latency публикуется только после benchmark на зафиксированной версии Go, железе и корпусе.

## 15. Открытые вопросы

1. Нужен ли `flow.Checkpoint()` в v0.1 или достаточно явного результата `ApprovalRequired` и ограничения «один suspending Task на шаг»?
2. Какие аргументы должны быть обязательными handles в первой версии, а какие можно передавать raw с консервативными labels?
3. Нужен ли встроенный JSON Schema subset с поддержкой nested structs, либо лучше начать с простой схемы и явных Go validators?
4. Какую минимальную SQL-схему поддерживать в `Store.SQL`, не навязывая диалект конкретной БД?
5. Какие дефолтные лимиты размеров, tool calls, TTL и continuation выбирать после нагрузочных и attack-тестов?
6. Какие изменения policy должны требовать немедленного отказа, а какие допускают явную миграцию старого workflow state?
7. Как проверять не только unauthorized actions, но и сохранение полезности легитимных сценариев без зависимости от случайности провайдера?
8. Резолвить ли handles в `Out` или только вычищать неизвестные `<hN>`? Решено: только в поле с тегом `resolve`; во всех остальных полях токены удаляются. Иначе модель, написавшая `<h3>`, заставляет рантайм вклеить secret в ответ.

## 16. Источники и prior art

- **CaMeL — Defeating Prompt Injections by Design:** https://arxiv.org/abs/2503.18813 — контроль потока, происхождение данных и capabilities. Используем эти принципы, но сохраняем фиксированный workflow Go вместо универсального interpreter/agent runtime.
- **NVIDIA NeMo Guardrails:** https://github.com/NVIDIA-NeMo/Guardrails и https://docs.nvidia.com/nemo/guardrails/configure-guardrails/yaml-schema/guardrails-configuration — полезное разделение проверок на input, retrieval, execution и output rails. `gobellim` не копирует большой конфигурационный DSL; основная граница безопасности находится в Gate.
- **cloud-ru-tech/guardrails-llm-filter:** https://github.com/cloud-ru-tech/guardrails-llm-filter — референс и источник правил/валидаторов для обособленного masking/PII-компонента, адаптированный в `detect/`; не достаточная самостоятельная защита от prompt injection.
- **GLiNER Guard:** https://arxiv.org/html/2605.05277v1 — кандидат для необязательного классификатора/детектора; сначала измерить precision/recall и latency на своих корпусах.
- **Stripe, Scaling up your microservice testing with Apache Spark:** https://stripe.dev/blog/microservice-testing-with-apache-spark — отделение детерминированной бизнес-логики от request path и replay исторического распределения inputs для измерения регрессий.
- **OWASP GenAI Security Project, Top 10 for LLM Applications 2026:** https://genai.owasp.org/initiatives/top-10-for-llm-and-genai/ — актуальные классы рисков, включая prompt injection, sensitive information disclosure, excessive agency и unbounded consumption.
- **Positive Technologies, «Не словом, а кодом: как организовать защиту LLM без потерь производительности»:** https://ptsecurity.com/research/webinar/ne-slovom-a-kodom-kak-organizovat-zashchitu-llm-bez-poter-proizvoditelnosti/ — дополнительный практический материал; конкретные утверждения из вебинара не используются без проверки содержимого.

### Позиционирование

Дифференциация `gobellim` — в сочетании лёгкой интеграции для существующего Go-сервиса, закрытого execution Gate, консервативных labels/provenance, встроенного HITL-контракта и replay-ориентированного тестирования. Это инженерное объединение известных идей, а не заявление о фундаментальной новизне.
