# examples/web — веб-плейграунд gobellim + GigaChat

Минимальный UI на `juce-ui` (React 19 + Vite) и Go-сервер с SSE. Один сценарий
на страницу, сообщения запускает человек из suggestions над полем ввода, трейс
шагов в стиле opencode, потоковый ответ и одобрение write-действия.

## Запуск

Через Docker Compose из папки `examples/`:

```sh
cd examples
docker compose up --build web
```

Откройте <http://localhost:8787>.

Или локально:

```sh
cd examples/web
(cd frontend && npm install && npm run build)
go run .
```

Откройте <http://localhost:8787>. Ключ читается из `examples/.env`
(`GIGACHAT_AUTH_KEY`, `SCOPE`). Если TLS падает на российском корневом CA:
`go run . -insecure-tls` или `GIGACHAT_INSECURE_TLS=1`. Оффлайн без ключа:
`go run . -mock`.

Разработка с горячей перезагрузкой: `go run . -mock` и отдельно
`cd frontend && npm run dev` (Vite проксирует `/api` на `:8787`).

## Страницы

| Путь         | Сценарий                                                                   |
| ------------ | -------------------------------------------------------------------------- |
| `/stream`    | прямой поток токенов через `StreamingModel`                                |
| `/assistant` | `Task` + tools `orders.list` / `orders.read`: tool call, Gate, результат   |
| `/approval`  | `Task` → `Escalate` → карточка → Одобрить/Отклонить → `ExecuteApproved`    |
| `/flow`      | `flow.FromEngine` + `ApproveTask`: `Suspension`, `Resume`, replay          |
| `/lab`       | оффлайн `testkit.FakeModel`: unknown tool, сырой id, handle, write, tenant |

Домен синтетический: заказы `ORD-1001..1003` в tenant `demo`, `ORD-2001` в
`other`. Модель — `plugins/model/gigachat`; на `/lab` — детерминированный
`testkit.FakeModel`, сеть не нужна. SSE-события несут только шаги трейса и
маскированную карточку одобрения (`ApprovalCard.Args`), а не исполняемые
аргументы.

## Файлы

| Файл           | Что внутри                                                              |
| -------------- | ----------------------------------------------------------------------- |
| `scenario.go`  | SSE-события, `runSession`, audit sink, общий `runTask`                  |
| `domain.go`    | заказы, инструменты, authorizer                                         |
| `stream.go`    | `/stream`: прямой `StreamingModel`                                      |
| `assistant.go` | `/assistant`: `Task` с `orders.list` и `orders.read`                    |
| `approval.go`  | `/approval`: `Escalate`, карточка, `ExecuteApproved`                    |
| `flow.go`      | `/flow`: `flow.FromEngine`, `Suspension`, `Resume`                      |
| `lab.go`       | `/lab`: пять отказов и разрешений Gate на `FakeModel`                   |
| `app.go`       | HTTP-роуты и SSE                                                        |
| `frontend/src` | `App.tsx` (раскладка), `Chat.tsx`, `Tour.tsx`, `scenarios.ts`, `api.ts` |

## Проверка

```sh
GOCACHE="$PWD/../../.gocache" go test ./... -race -count=1
(cd frontend && npm run build)
```
