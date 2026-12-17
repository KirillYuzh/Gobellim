# examples/rag

Локальная проверка 31 техники RAG на Rust Reference в PostgreSQL + pgvector с
e5 multilingual (CGo ONNX).

## Структура

- `main.go` — вход: HTTP-сервер, `-list` и одноразовый поиск.
- `internal/lab` — общий код: документы, PostgreSQL/pgvector, BM25, ONNX
  эмбеддер, тесты техник.
- `internal/recipes` — список рецептов, описания и сборка поиска.
- `internal/server` — HTTP API и раздача фронтенда.
- `frontend` — React + Vite интерфейс.
- `scripts` — загрузка документации Rust Reference, модели e5 и ONNX Runtime.

## Запуск через Docker Compose

```sh
cd examples
docker compose up --build rag
```

Откройте <http://localhost:8788>. Compose поднимает PostgreSQL с pgvector,
скачивает документацию, модель и ONNX Runtime при сборке образа.

## Локальный запуск

```sh
cd examples/rag
sh scripts/prepare.sh                  # docs, model e5, ONNX Runtime
(cd frontend && npm install && npm run build)
go run .
```

Нужны PostgreSQL 16 + pgvector на порту `55432` (сокет `.pgsock`) или
`RAG_PG_DSN`. Если сервер остановлен:

```sh
/opt/homebrew/opt/postgresql@16/bin/pg_ctl \
  -D .pgdata -l .pglog \
  -o "-k $PWD/.pgsock -c listen_addresses='' -p 55432 -c shared_buffers=32MB -c max_connections=20" start
```

Разработка с горячей перезагрузкой: `go run .` и отдельно
`cd frontend && npm run dev` (Vite проксирует `/api` на `:8788`).

## Одноразовый поиск

```sh
go run . -list
go run . -recipe hybrid -topk 5 -q "operator precedence"
```

## Проверка

```sh
GOCACHE="$PWD/../../.gocache" go test ./... -count=1
(cd frontend && npm run build)
```

Для `sentencewindow`, `raptor`, `latechunk` нужны коллекции, создаваемые
тестами: `go test ./...`.
