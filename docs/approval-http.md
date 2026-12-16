# HTTP-обработчики одобрения

Пакет `httpapproval` даёт два `net/http` обработчика для остановки `flow`:
`Approve` и `Reject`. Клиент отправляет только `POST` с пустым телом. Обработчик
берёт `Suspension` и состояние по id из вашего серверного хранилища, сам
подставляет `VerdictApprove` или `VerdictReject` и вызывает `Flow.Resume`.
`PendingAction`, аргументы, карточка, nonce и решение из запроса не читаются.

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

`Authenticate` это единственный источник аутентификации: ошибка или
недопустимый `Principal` дают `401`. Права апрувера проверяет `flow.Resume` через
authorizer, который уже настроен у `Flow`; второй authorizer не строится.

Необязательные поля `Config`: `ID` (по умолчанию `r.PathValue("id")`),
`Timeout` (по умолчанию 30 секунд) и `MaxIDBytes` (по умолчанию 128). Id должен
быть непустым и состоять из `[A-Za-z0-9._:-]`.

## Ответы

Успешный ответ `200` содержит статус, identity запуска и карточку:

```json
{"status":"done","run_id":"run_...","card":{"tool":"orders.refund","operation":"write","digest":"..."}}
```

Карточка приходит из серверной `Suspension`: её `Args` это маскированное
представление, сырые аргументы и состояние workflow в ответ не попадают.
Карточка на `Reject` уходит с `"status":"rejected"`.

| Код | Причина                                                              |
| --- | -------------------------------------------------------------------- |
| 400 | невалидный id или непустое тело                                      |
| 401 | ошибка `Authenticate` или невалидный `Principal`                     |
| 403 | `flow.ErrUnauthorized` (tenant, роль, four-eyes)                     |
| 404 | id не найден в `Store`                                               |
| 405 | метод не `POST`; заголовок `Allow: POST`                             |
| 409 | `flow.ErrReplay`, `flow.ErrFlowDrift`, `flow.ErrRunBusy`             |
| 410 | `flow.ErrExpired`                                                    |
| 500 | ошибка `Store` или `Flow`; тело без внутренних деталей               |

`Reject` тоже забирает nonce через `ClaimStore`, поэтому повторное решение по
тому же id получает `409`. Ответы содержат `Cache-Control: no-store` и
`X-Content-Type-Options: nosniff`; ошибки отдаются как `{"error":"..."}` без
текста исключений и значений из состояния.
