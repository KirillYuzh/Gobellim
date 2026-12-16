# Knowledge: retrieval и RAG

`knowledge` превращает найденные фрагменты в `gobellim.Context`. Загрузка
документов, нарезка на чанки, эмбеддинги и проверка прав на документы остаются
в приложении. Пакет проверяет ответ ретривера, убирает секретные хиты, ограничивает
объём контекста, пишет audit и отдаёт результат для `Task` или инструмента.

```mermaid
flowchart LR
    A["ваш Retriever<br/>SQL, ACL, tenant"] --> B["Pipeline.Retrieve"]
    B --> C["проверка tenant<br/>и sensitivity"]
    C --> D["Secret: исключить"]
    D --> E["Context для модели<br/>и Citations для приложения"]
    B --> F["audit:<br/>knowledge.retrieved / failed"]
```

## Основные типы

| Тип или функция                                   | Назначение                                                                                                             |
| ------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------- |
| `knowledge.Query`                                 | запрос: `Text`, `Collection`, `TopK`, `Principal`                                                                      |
| `knowledge.Hit`                                   | чанк: `ChunkID`, `DocumentID`, `Version`, `TenantID`, `Text`, `Source`, `Sensitivity`, `Score`, `Metadata`, `ParentID` |
| `knowledge.Retriever`                             | интерфейс `Retrieve(ctx, Query) ([]Hit, error)`                                                                        |
| `knowledge.Reranker`                              | интерфейс `Rerank(ctx, query, hits) ([]Hit, error)`                                                                    |
| `knowledge.NewPipeline(retriever, sink, opts...)` | валидация, фильтрация, бюджет и audit                                                                                  |
| `knowledge.Hybrid(rrfK, retrievers...)`           | объединение нескольких ретриверов через RRF                                                                            |
| `knowledge.NewSearchTool(SearchConfig)`           | `OperationRead` инструмент для модели                                                                                  |
| `knowledge.Result`                                | `{Context gobellim.Context, Citations []Citation}`                                                                     |

Опции `Pipeline`: `WithTopK(n)` (по умолчанию 5, диапазон 1..50),
`WithMaxContextBytes(n)` (по умолчанию 32 KiB) и `WithReranker(r)`. `sink`
обязателен; для теста без audit передайте
`gobellim.SlogSink{Logger: slog.New(slog.DiscardHandler)}`.

## Sensitivity и ошибки

Нулевое значение `Sensitivity` это `Unclassified`. Pipeline его отклоняет и
никогда не считает `Public`.

| Значение                 | Поведение в `Pipeline`                                                |
| ------------------------ | --------------------------------------------------------------------- |
| `knowledge.Unclassified` | ошибка `ErrUnclassified`                                              |
| `knowledge.Public`       | блок попадает в контекст модели                                       |
| `knowledge.Internal`     | блок попадает в контекст с меткой `internal`                          |
| `knowledge.Patterns`     | блок попадает в контекст; `Task` маскирует паттерны при отдаче модели |
| `knowledge.Secret`       | хит исключается из `Context` и `Citations`                            |

Каждый хит проверяется на непустой `ChunkID` и совпадение `TenantID` с
`Query.Principal.Tenant`. Пустой tenant или чужой tenant даёт
`ErrTenantMismatch`. Ошибки это sentinels: `ErrInvalidConfig`,
`ErrInvalidQuery`, `ErrTenantMismatch`, `ErrUnclassified`, `ErrRerank`,
`ErrBudget`. Проверяйте их через `errors.Is`.

Рерранкер получает только несекретные хиты. Pipeline использует порядок и
`ChunkID` из его ответа, а текст, sensitivity и source берёт из исходных хитов.
Дубликат или неизвестный `ChunkID` даёт `ErrRerank`.

Audit пишет `knowledge.retrieved` при успехе и `knowledge.failed` при ошибке.
События несут `Collection`, число `Hits` и `ArgsDigest` (SHA-256 текста
запроса). Сырой текст запроса, найденные чанки и секреты в события не попадают.

## PostgreSQL и pgvector: шаблон ретривера

Ниже шаблон для приложения: один небольшой `knowledge.Retriever` поверх
существующего клиента БД. Загрузка документов, нарезка на чанки и версии
документов остаются вашими: таблица только хранит готовые чанки с эмбеддингами.

Схема подходит для pgvector. Размерность `vector(1536)` замените на размерность
вашей embedding-модели; SQL-запрос ниже приводит параметр к `vector`, поэтому
размерность должна совпадать с колонкой.

```sql
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE knowledge_chunks (
    tenant_id    text NOT NULL,
    collection   text NOT NULL,
    chunk_id     text NOT NULL,
    document_id  text NOT NULL,
    version      text NOT NULL,
    text         text NOT NULL,
    source_kind  text NOT NULL DEFAULT '',
    source_id    text NOT NULL DEFAULT '',
    sensitivity  text NOT NULL,
    embedding    vector(1536) NOT NULL,
    PRIMARY KEY (tenant_id, collection, chunk_id)
);

CREATE INDEX knowledge_chunks_embedding_hnsw
    ON knowledge_chunks
    USING hnsw (embedding vector_cosine_ops);
```

tenant всегда берётся из `Query.Principal.Tenant`, а коллекция из конфигурации
или вызова приложения. Модель не выбирает tenant.

Таблица и запрос ниже не содержат ACL-предиката приложения. Добавьте его сами:
например, соединение с таблицей доступов или фильтр по `document_id` и
пользователю. Без этого ретривер вернёт все чанки tenant и коллекции, а
`sensitivity` не заменяет проверку прав на документ.

```go
package pgknowledge

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/knowledge"
)

type Config struct {
	DB    *sql.DB
	Embed func(ctx context.Context, text string) ([]float32, error)
}

type Retriever struct {
	db    *sql.DB
	embed func(ctx context.Context, text string) ([]float32, error)
}

func New(cfg Config) (*Retriever, error) {
	if cfg.DB == nil {
		return nil, fmt.Errorf("pgknowledge: db is required")
	}
	if cfg.Embed == nil {
		return nil, fmt.Errorf("pgknowledge: embed is required")
	}
	return &Retriever{db: cfg.DB, embed: cfg.Embed}, nil
}

func (r *Retriever) Retrieve(ctx context.Context, q knowledge.Query) ([]knowledge.Hit, error) {
	vec, err := r.embed(ctx, q.Text)
	if err != nil {
		return nil, fmt.Errorf("pgknowledge: embed: %w", err)
	}
	limit := q.TopK
	if limit <= 0 {
		limit = 5
	}

	// Добавьте сюда ACL-предикат приложения, например:
	//   AND EXISTS (SELECT 1 FROM document_acl a
	//               WHERE a.tenant_id = k.tenant_id
	//                 AND a.document_id = k.document_id
	//                 AND a.principal_id = $5)
	const query = `
SELECT k.chunk_id, k.document_id, k.version, k.tenant_id,
       k.text, k.source_kind, k.source_id, k.sensitivity,
       1 - (k.embedding <=> $3::vector) AS score
FROM knowledge_chunks k
WHERE k.tenant_id = $1
  AND k.collection = $2
ORDER BY k.embedding <=> $3::vector
LIMIT $4`

	rows, err := r.db.QueryContext(ctx, query,
		q.Principal.Tenant, q.Collection, vectorLiteral(vec), limit)
	if err != nil {
		return nil, fmt.Errorf("pgknowledge: query: %w", err)
	}
	defer rows.Close()

	hits := make([]knowledge.Hit, 0, limit)
	for rows.Next() {
		var (
			h                    knowledge.Hit
			sourceKind, sourceID string
			sens                 string
		)
		if err := rows.Scan(
			&h.ChunkID, &h.DocumentID, &h.Version, &h.TenantID,
			&h.Text, &sourceKind, &sourceID, &sens, &h.Score,
		); err != nil {
			return nil, fmt.Errorf("pgknowledge: scan: %w", err)
		}
		h.Sensitivity, err = sensitivityFrom(sens)
		if err != nil {
			return nil, err
		}
		h.Source = gobellim.SourceRef{Kind: sourceKind, ID: sourceID}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pgknowledge: rows: %w", err)
	}
	return hits, nil
}

func sensitivityFrom(s string) (knowledge.Sensitivity, error) {
	switch s {
	case "public":
		return knowledge.Public, nil
	case "internal":
		return knowledge.Internal, nil
	case "patterns":
		return knowledge.Patterns, nil
	case "secret":
		return knowledge.Secret, nil
	default:
		return knowledge.Unclassified, fmt.Errorf("pgknowledge: unknown sensitivity %q", s)
	}
}

func vectorLiteral(v []float32) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = strconv.FormatFloat(float64(x), 'g', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]"
}
```

Подключение драйвера остаётся в приложении, например
`db, err := sql.Open("pgx", dsn)`. Зависимость `pgx` добавляет модуль
приложения, а не корневой модуль Gobellim. Отдельная библиотека pgvector-go не
нужна: `vectorLiteral` передаёт вектор строкой в `$3::vector`.

Шаблон не проверялся против живой PostgreSQL в этом репозитории. Перед
использованием проверьте ACL-предикат, размерность `vector(N)` и план запроса с
вашим индексом.

## Рецепты

### Обычный pipeline в коде приложения

```go
ret, err := pgknowledge.New(pgknowledge.Config{DB: db, Embed: embed})
if err != nil {
	return err
}
pipe, err := knowledge.NewPipeline(ret, auditSink,
	knowledge.WithTopK(5),
	knowledge.WithMaxContextBytes(16<<10),
)
if err != nil {
	return err
}

res, err := pipe.Retrieve(ctx, knowledge.Query{
	Text:       "условия возврата",
	Collection: "kb",
	Principal:  p,
})
if err != nil {
	return err
}
```

`res.Context` можно положить во входные данные задачи. У поля типа
`gobellim.Context` не может быть тегов `gobellim`:

```go
type AnswerInput struct {
	TicketID string `gobellim:"source=application,required"`
	Context  gobellim.Context
}
```

### Гибридный поиск

`Hybrid` объединяет несколько ретриверов через reciprocal rank fusion. Сырые
оценки backend игнорируются, считаются только позиции в списках. `rrfK = 0`
берёт значение 60; отрицательное значение даёт `ErrInvalidConfig`.

```go
fused, err := knowledge.Hybrid(60, pgRetriever, keywordRetriever)
if err != nil {
	return err
}
pipe, err := knowledge.NewPipeline(fused, auditSink, knowledge.WithTopK(5))
if err != nil {
	return err
}
```

### Продвинутые рецепты

`Rewrite`, `HyDE`, `Decompose` и `ParentChild` собирают существующий
`Retriever` в более длинный шаг. Рецепт не вызывает модель и не делает скрытых
запросов: переписывание, гипотетический документ и декомпозиция задаются узкими
портами, которые приложение реализует отдельным ограниченным `Task`.

| Порт                              | Метод                                            | Назначение                         |
| --------------------------------- | ------------------------------------------------ | ---------------------------------- |
| `knowledge.QueryRewriter`         | `Rewrite(ctx, query) (string, error)`            | переписать запрос                  |
| `knowledge.HypotheticalGenerator` | `Hypothesize(ctx, query) (string, error)`        | построить гипотетический документ  |
| `knowledge.QueryDecomposer`       | `Decompose(ctx, query) ([]string, error)`        | разбить запрос на подзапросы       |
| `knowledge.ParentFetcher`         | `FetchParents(ctx, q, parentIDs) ([]Hit, error)` | получить родительские чанки батчем |

| Рецепт                       | Конфиг              | Параметры                                                                             |
| ---------------------------- | ------------------- | ------------------------------------------------------------------------------------- |
| `knowledge.Rewrite(cfg)`     | `RewriteConfig`     | `Retriever`, `Rewriter`, `RRFK`, `MaxQueries`, `MaxQueryBytes`, `KeepOriginal`        |
| `knowledge.HyDE(cfg)`        | `HyDEConfig`        | `Retriever`, `Generator`, `RRFK`, `MaxQueryBytes`, `MaxDocumentBytes`, `KeepOriginal` |
| `knowledge.Decompose(cfg)`   | `DecomposeConfig`   | `Retriever`, `Decomposer`, `RRFK`, `MaxSubqueries`, `MaxQueryBytes`, `KeepOriginal`   |
| `knowledge.ParentChild(cfg)` | `ParentChildConfig` | `Retriever`, `Fetcher`, `MaxParents`, `MaxParentBytes`                                |

`RRFK=0` берёт 60. Нулевые лимиты берут значения по умолчанию:
`MaxQueries=2`, `MaxQueryBytes=2048`, `MaxSubqueries=8`, `MaxDocumentBytes=16 KiB`,
`MaxParents=8`, `MaxParentBytes=32 KiB`; отрицательное значение это
`ErrInvalidConfig`. Пустой результат порта это `ErrInvalidQuery`, превышение
лимита это `ErrBudget`, ошибка порта или ретривера возвращается обёрнутой, без
тихого fallback. Каждый хит проверяется как обычно, а RRF сохраняет худшую
sensitivity дубликата.

`Rewrite`, `HyDE` и `Decompose` опрашивают ретривер для сгенерированных
запросов и, при `KeepOriginal`, для исходного запроса; одинаковые строки
дедуплицируются до вызовов, результаты объединяются RRF. `MaxQueries` считает
вызовы `Rewrite` (исходный запрос плюс переписанный), `MaxSubqueries` считает
подзапросы от порта.

`ParentChild` оставляет хит с пустым `ParentID` как есть. Для остальных он один
раз вызывает `FetchParents` с уникальными ID и заменяет ребёнка родителем;
несколько детей с одним родителем дают один хит. Родители проверяются на tenant
и sensitivity; sensitivity родителя поднимается до худшей sensitivity его
детей и никогда не понижается. Отсутствующий, неизвестный или повторный родитель
это `ErrInvalidQuery`; превышение `MaxParents` (до вызова) или суммарного
размера текста родителей `MaxParentBytes` это `ErrBudget`.

Пример порта поверх отдельного `Task`:

```go
type rewriteInput struct {
	Query string `gobellim:"required"`
}
type rewriteOutput struct {
	Query string
}

type queryRewriter struct {
	task *gobellim.Task[rewriteInput, rewriteOutput]
	p    gobellim.Principal
}

func (w queryRewriter) Rewrite(ctx context.Context, query string) (string, error) {
	res, err := w.task.Run(ctx, w.p, rewriteInput{Query: query})
	if err != nil {
		return "", err
	}
	if res.Status != gobellim.TaskCompleted {
		return "", fmt.Errorf("knowledge rewrite: status %d", res.Status)
	}
	return res.Output.Query, nil
}
```

Задача создаётся отдельно со своими `Instruction`, `Limits` и audit; рецепт
только передаёт ей строку и проверяет ответ по `MaxQueryBytes`. Порт привязан к
аутентифицированному `Principal`; если он меняется между запросами, создавайте
порт на запрос. `HypotheticalGenerator` и `QueryDecomposer` реализуются так же.
`ParentFetcher` обычно идёт в базу приложения, а не в модель.

### Инструмент для модели

```go
searchTool, err := knowledge.NewSearchTool(knowledge.SearchConfig{
	Name:        "kb.search",
	Description: "Search the internal knowledge base.",
	Permission:  "knowledge:search",
	Collection:  "kb",
	Pipeline:    pipe,
	TopK:        5,
})
if err != nil {
	return err
}

task, err := gobellim.NewTask[AnswerInput, AnswerOutput](engine, gobellim.TaskConfig{
	Name:        "ticket.answer",
	Instruction: "Answer using the knowledge base when needed.",
	Tools:       []gobellim.ToolDef{searchTool},
})
```

По умолчанию инструмент называется `knowledge.search` и требует право
`knowledge:search`. Он объявлен как `OperationRead`, его `Target` это
`Resource{Type: "knowledge_collection", ID: Collection, TenantID: p.Tenant}`,
так что `Authorizer` проверяет коллекцию и tenant. `Validate` отклоняет пустой
запрос и запрос длиннее `MaxQueryBytes` (по умолчанию 2048 байт). Запрос модели
проходит обычный Gate, включая привязку к tenant.

## Цитаты

`Pipeline.Retrieve` возвращает `Result` с двумя полями: `Context` для модели и
`Citations` для приложения. `Citation` содержит `ChunkID`, `DocumentID`,
`Version` и `Source`.

```go
res, err := pipe.Retrieve(ctx, q)
if err != nil {
	return err
}
answer, err := task.Run(ctx, p, AnswerInput{TicketID: id, Context: res.Context})
if err != nil {
	return err
}
response := Response{
	Answer:    answer.Output.Reply,
	Citations: res.Citations, // приложение само прикрепляет цитаты к ответу
}
```

Модель видит блоки `Context` (текст, source, sensitivity), но не структуру
`Citation`. Поэтому она не может придумать `DocumentID`, версию или источник:
приложение прикрепляет цитаты из `Result.Citations` к своему ответу.

Хиты с `sensitivity=secret` не попадают ни в `Context`, ни в `Citations`.
Блоки с `patterns` остаются в `Context` и маскируются при отправке модели.
Audit хранит только коллекцию, число хитов и digest запроса, без текста чанков
и без сырого запроса.

`knowledge.NewSearchTool` возвращает модели только `gobellim.Context` и не
отдаёт `Citations`. Если ответ должен содержать цитаты, вызывайте
`Pipeline.Retrieve` в коде приложения, как в примере выше, а не только через
инструмент.
