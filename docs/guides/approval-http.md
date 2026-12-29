# HTTP-обработчики одобрения

Пакет `httpapproval` даёт два готовых `net/http` обработчика для остановки
`flow`: `Approve` и `Reject`. Клиент отправляет только `POST` с пустым телом.
Обработчик загружает `Suspension` и состояние по id из вашего серверного
хранилища, сам выбирает `VerdictApprove` или `VerdictReject` и вызывает
`Flow.Resume`.

## Проблема

Endpoint одобрения часто принимает от клиента и идентификатор остановки, и
аргументы, и digest, и решение. Тогда клиент может подменить аргументы или
подставить чужой `PendingAction`. Карточка, аргументы, nonce и решение должны
приходить из серверной остановки, а клиент передаёт только непрозрачный id и
аутентификацию.

`httpapproval` фиксирует этот контракт: из запроса читаются метод, id в пути и
`Principal` через `Authenticate`. `PendingAction`, аргументы, карточка, nonce и
решение из тела не читаются.

## Предварительные условия

- Есть `flow.Flow[S]`, созданный через `flow.FromEngine` или `flow.New`.
- Есть server-side хранилище, которое по id возвращает сохранённые `Suspension`,
  состояние workflow и признак наличия записи.
- Для цепочки одобрений хранилище дополнительно реализует `httpapproval.Saver[S]`.
- Есть аутентификация запроса, возвращающая `gobellim.Principal`.

## Подключение

```go
type approvals struct {
	// ваше хранилище: id -> flow.Suspension и состояние workflow
}

func (a *approvals) Load(ctx context.Context, id string) (flow.Suspension, RefundCase, bool, error) {
	// вернуть остановку и state, которые приложение сохранило после Run
}

h, err := httpapproval.New(httpapproval.Config[RefundCase]{
	Flow:  wf,
	Store: store,
	Authenticate: func(r *http.Request) (gobellim.Principal, error) {
		return principalFromSession(r)
	},
})
if err != nil {
	return err
}

mux.HandleFunc("POST /approvals/{id}/approve", h.Approve)
mux.HandleFunc("POST /approvals/{id}/reject", h.Reject)
```

`Authenticate` это единственный источник аутентификации: ошибка или недопустимый
`Principal` дают `401`. Права апрувера проверяет `flow.Resume` через authorizer,
который уже настроен у `Flow`. Второй authorizer не строится: `Gate` и
одобрение должны проверять один и тот же ACL.

Необязательные поля `Config`:

- `ID`: извлечение id из запроса; по умолчанию `r.PathValue("id")`;
- `Timeout`: таймаут обработчика, по умолчанию 30 секунд;
- `MaxIDBytes`: максимальная длина id, по умолчанию 128.

Id обязан быть непустым и состоять из символов `[A-Za-z0-9._:-]`.

## Следующая остановка и `Saver`

Если `Resume` после одобрения сразу упирается в следующую границу одобрения,
он возвращает `Suspended` с новой `Suspension` и новым nonce. Чтобы обработчик
мог сохранить её и вернуть новую карточку, хранилище должно реализовать
необязательный интерфейс:

```go
type Saver[S any] interface {
	Save(ctx context.Context, id string, susp flow.Suspension, state S) error
}
```

Обработчик сохраняет новую остановку под тем же id, заменяя старую запись, и
отвечает `200` с карточкой из новой `Suspension`. Без `Saver` он возвращает
`409`, потому что первое решение уже израсходовало nonce, а вернуть старую
карточку было бы неверно. `Save` вызывается после `Resume`; ошибка `Save` даёт
`500`, и следующая остановка в хранилище не попадает.

## Ответы

Успешный ответ `200` содержит статус, identity запуска и карточку:

```json
{
  "status": "done",
  "run_id": "run_...",
  "card": { "tool": "orders.refund", "operation": "write", "digest": "..." }
}
```

Карточка приходит из серверной `Suspension`: её `Args` это маскированное
представление, сырые аргументы и состояние workflow в ответ не попадают.
Ответ `Reject` содержит `"status":"rejected"`. Если одобрение привело к
следующей остановке и работает `Saver`, ответ содержит `"status":"suspended"`
и карточку нового шага.

| Код | Причина                                                                                       |
| --- | --------------------------------------------------------------------------------------------- |
| 400 | Невалидный id или непустое тело запроса.                                                      |
| 401 | Ошибка `Authenticate` или невалидный `Principal`.                                             |
| 403 | `flow.ErrUnauthorized`: tenant, роль или four-eyes.                                           |
| 404 | Id не найден в `Store`.                                                                       |
| 405 | Метод не `POST`; заголовок `Allow: POST`.                                                     |
| 409 | `flow.ErrReplay`, `flow.ErrFlowDrift`, `flow.ErrRunBusy` или следующая остановка без `Saver`. |
| 410 | `flow.ErrExpired`.                                                                            |
| 500 | Ошибка `Store`, `Saver.Save` или `Flow`; тело без внутренних деталей.                         |

`Reject` тоже забирает nonce через `ClaimStore`, поэтому повторное решение по
тому же id получает `409`. Ответы содержат `Cache-Control: no-store` и
`X-Content-Type-Options: nosniff`. Ошибки отдаются как `{"error":"..."}` без
текста исключений и значений из состояния.

## Дальше

- [Многошаговые workflow](flows.md)
- [Одобрение и workflow: концепция](../concepts/human-in-the-loop.md)
- [Одобрение одного действия](approvals.md)
