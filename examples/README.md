# examples

Все примеры запускаются через Docker Compose:

```sh
# из папки examples/
cd examples
docker compose up --build
```

- `http://localhost:8787` — веб-плейграунд gobellim.
- `http://localhost:8788` — локальная RAG-лаборатория.

Ключ `GIGACHAT_AUTH_KEY` (и `SCOPE`, при необходимости) берётся из
`examples/.env` или из окружения. Для запуска веб-примера без ключа в
оффлайн-режиме:

```sh
docker compose run --rm --service-ports web -addr 0.0.0.0:8787 -web /app/frontend -mock
```

`rag` собирается с PostgreSQL + pgvector, скачивает Rust Reference, модель
multilingual-e5 и ONNX Runtime при сборке образа. Для локального запуска без
Docker см. [`web/README.md`](web/README.md) и [`rag/README.md`](rag/README.md).
