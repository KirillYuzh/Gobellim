# Knowledge и RAG

Пакет `knowledge` превращает найденные фрагменты в `gobellim.Context`. Загрузка
документов, нарезка на чанки, эмбеддинги и проверка прав на документы остаются в
приложении. Пакет проверяет ответ вашего ретривера, убирает секретные хиты,
ограничивает объём контекста, пишет audit и отдаёт результат для `Task` или
инструмента модели.

## Проблема

RAG-пайплайн легко собрать так, что он будет протекать данными:

- ретривер возвращает чанк другого tenant или документ, который пользователю не
  положен;
- в контекст модели попадает чанк с `Secret`;
- модель видит структуру цитат и придумывает `DocumentID` и версию;
- найденные фрагменты раздувают промпт сверх бюджета;
- сырой текст запроса и чанков попадает в логи.

`knowledge` не заменяет вашу базу, ACL и индексацию. Он задаёт контракт:
приложение отдаёт хиты с tenant и sensitivity, а пакет проверяет их,
фильтрует, ограничивает и возвращает два представления: `Context` для модели и
`Citations` для приложения.

```mermaid
flowchart LR
    A["ваш Retriever: SQL, ACL, tenant"] --> B["Pipeline.Retrieve"]
    B --> C["проверка tenant и sensitivity"]
    C --> D["Secret исключается"]
    D --> E["Context для модели"]
    D --> F["Citations для приложения"]
    B --> G["audit: knowledge.retrieved или failed"]
```

## Ключевые понятия

| Тип или функция                                   | Назначение                                                                                                              |
| ------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------- |
| `knowledge.Query`                                 | Запрос: `Text`, `Collection`, `TopK`, `Principal`, `Filter`.                                                            |
| `knowledge.Hit`                                   | Чанк: `ChunkID`, `DocumentID`, `Version`, `TenantID`, `Text`, `Source`, `Sensitivity`, `Score`, `Metadata`, `ParentID`. |
| `knowledge.Retriever`                             | Интерфейс `Retrieve(ctx, Query) ([]Hit, error)`.                                                                        |
| `knowledge.Reranker`                              | Интерфейс `Rerank(ctx, query, hits) ([]Hit, error)`.                                                                    |
| `knowledge.NewPipeline(retriever, sink, opts...)` | Валидация, фильтрация, бюджет и audit.                                                                                  |
| `knowledge.Hybrid(rrfK, retrievers...)`           | Объединение нескольких ретриверов через RRF.                                                                            |
| `knowledge.NewSearchTool(SearchConfig)`           | `OperationRead` инструмент для модели.                                                                                  |
| `knowledge.Result`                                | `{Context gobellim.Context, Citations []Citation}`.                                                                     |

Опции `Pipeline`:

- `WithTopK(n)`: по умолчанию 5, диапазон 1..50;
- `WithMaxContextBytes(n)`: по умолчанию 32 KiB;
- `WithReranker(r)`.

`sink` обязателен. Для теста без audit передайте
`gobellim.SlogSink{Logger: slog.New(slog.DiscardHandler)}`.

## Sensitivity и ошибки

Нулевое значение `Sensitivity` это `Unclassified`. Pipeline его отклоняет и
никогда не считает `Public`.

| Значение                 | Поведение в `Pipeline`                                                 |
| ------------------------ | ---------------------------------------------------------------------- |
| `knowledge.Unclassified` | Ошибка `ErrUnclassified`.                                              |
| `knowledge.Public`       | Блок попадает в контекст модели.                                       |
| `knowledge.Internal`     | Блок попадает в контекст с меткой `internal`.                          |
| `knowledge.Patterns`     | Блок попадает в контекст; `Task` маскирует паттерны при отдаче модели. |
| `knowledge.Secret`       | Хит исключается из `Context` и `Citations`.                            |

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

## Обычный pipeline в коде приложения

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

`Query.Filter` это точное совпадение по metadata, его задаёт приложение.
`Pipeline` проверяет не более 16 записей, ключ до 128 байт и значение до
1024 байт, затем передаёт фильтр ретриверу без изменений. Рецепты переносят
`Filter` во все внутренние запросы вместе с `Collection` и `Principal`. Это не
ACL: изоляция tenant по-прежнему проверяется по `Principal` и `Hit.TenantID`.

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

## Гибридный поиск

`Hybrid` объединяет несколько ретриверов через reciprocal rank fusion. Сырые
оценки backend игнорируются, считаются только позиции в списках. Дубликат
`ChunkID` внутри одного списка занимает одну позицию и учитывается один раз,
худшая sensitivity дубликата сохраняется. `rrfK = 0` берёт значение 60;
отрицательное значение даёт `ErrInvalidConfig`.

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

## Продвинутые рецепты

`Rewrite`, `HyDE`, `Decompose` и `ParentChild` собирают существующий
`Retriever` в более длинный шаг. Рецепт не вызывает модель и не делает скрытых
запросов: переписывание, гипотетический документ и декомпозиция задаются
узкими портами, которые приложение реализует отдельным ограниченным `Task`.

| Порт                              | Метод                                            | Назначение                          |
| --------------------------------- | ------------------------------------------------ | ----------------------------------- |
| `knowledge.QueryRewriter`         | `Rewrite(ctx, query) (string, error)`            | Переписать запрос.                  |
| `knowledge.HypotheticalGenerator` | `Hypothesize(ctx, query) (string, error)`        | Построить гипотетический документ.  |
| `knowledge.QueryDecomposer`       | `Decompose(ctx, query) ([]string, error)`        | Разбить запрос на подзапросы.       |
| `knowledge.ParentFetcher`         | `FetchParents(ctx, q, parentIDs) ([]Hit, error)` | Получить родительские чанки батчем. |

| Рецепт                       | Конфиг              | Параметры                                                                              |
| ---------------------------- | ------------------- | -------------------------------------------------------------------------------------- |
| `knowledge.Rewrite(cfg)`     | `RewriteConfig`     | `Retriever`, `Rewriter`, `RRFK`, `MaxQueries`, `MaxQueryBytes`, `KeepOriginal`.        |
| `knowledge.HyDE(cfg)`        | `HyDEConfig`        | `Retriever`, `Generator`, `RRFK`, `MaxQueryBytes`, `MaxDocumentBytes`, `KeepOriginal`. |
| `knowledge.Decompose(cfg)`   | `DecomposeConfig`   | `Retriever`, `Decomposer`, `RRFK`, `MaxSubqueries`, `MaxQueryBytes`, `KeepOriginal`.   |
| `knowledge.ParentChild(cfg)` | `ParentChildConfig` | `Retriever`, `Fetcher`, `MaxParents`, `MaxParentBytes`.                                |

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
это `ErrInvalidQuery`; превышение `MaxParents` до вызова или суммарного размера
текста родителей `MaxParentBytes` это `ErrBudget`.

## Расширенные рецепты

`MultiQuery`, `SelfQuery`, `Route`, `Compress`, `AutoMerge`, `Iterative`,
`Corrective`, `Graph` и `Hopfield` собираются поверх того же `Retriever`.
Порты реализует приложение через отдельный ограниченный `Task` или хранилище;
рецепт не вызывает модель сам и не делает скрытых запросов.

| Порт                        | Метод                                                     | Назначение                                       |
| --------------------------- | --------------------------------------------------------- | ------------------------------------------------ |
| `knowledge.QueryExpander`   | `Expand(ctx, query) ([]string, error)`                    | Расширить запрос вариантами.                     |
| `knowledge.QueryPlanner`    | `Plan(ctx, query) (QueryPlan, error)`                     | Уточнить текст и metadata-фильтр.                |
| `knowledge.QueryRouter`     | `Route(ctx, query) (string, error)`                       | Выбрать маршрут поиска.                          |
| `knowledge.Compressor`      | `Compress(ctx, query, hits) ([]Hit, error)`               | Сжать или отфильтровать текст хитов.             |
| `knowledge.FollowupPlanner` | `NextQuery(ctx, query, hits) (string, bool, error)`       | Решить, нужен ли следующий раунд, и дать запрос. |
| `knowledge.HitGrader`       | `Grade(ctx, query, hits) ([]string, error)`               | Выбрать ID релевантных хитов.                    |
| `knowledge.GraphExpander`   | `Expand(ctx, query, seeds) ([]Hit, error)`                | Достать связанные хиты по seed-хитам.            |
| `knowledge.VectorEmbedder`  | `Embed(ctx, text) ([]float32, error)`                     | Получить вектор текста.                          |
| `knowledge.ResidualQueryer` | `QueryFromResidual(ctx, query, residual) (string, error)` | Построить запрос по невязке сети Хопфилда.       |

| Рецепт                      | Конфиг             | Параметры и значения по умолчанию                                                                                                                                                     |
| --------------------------- | ------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `knowledge.MultiQuery(cfg)` | `MultiQueryConfig` | `Retriever`, `Expander`, `RRFK=60`, `MaxQueries=4`, `MaxQueryBytes=2048`, `KeepOriginal`. `MaxQueries` считает уникальные запросы к `Retriever`, включая исходный при `KeepOriginal`. |
| `knowledge.SelfQuery(cfg)`  | `SelfQueryConfig`  | `Retriever`, `Planner`, `AllowedFilters`, `MaxQueryBytes=2048`, `MaxFilterEntries=8`, `MaxFilterValueBytes=1024`.                                                                     |
| `knowledge.Route(cfg)`      | `RouteConfig`      | `Routes`, `Router`, `Default`, `MaxQueryBytes=2048`.                                                                                                                                  |
| `knowledge.Compress(cfg)`   | `CompressConfig`   | `Retriever`, `Compressor`, `MaxHits=50`, `MaxContextBytes=32 KiB`.                                                                                                                    |
| `knowledge.AutoMerge(cfg)`  | `AutoMergeConfig`  | `Retriever`, `Fetcher`, `MinChildren=2`, `MaxParents=8`, `MaxParentBytes=32 KiB`.                                                                                                     |
| `knowledge.Iterative(cfg)`  | `IterativeConfig`  | `Retriever`, `Planner`, `MaxHops=3`, `RRFK=60`, `MaxQueryBytes=2048`.                                                                                                                 |
| `knowledge.Corrective(cfg)` | `CorrectiveConfig` | `Retriever`, `Grader`, `Rewriter`, `Fallback`, `MinRelevant=1`, `MaxRetries=1`, `MaxQueryBytes=2048`.                                                                                 |
| `knowledge.Graph(cfg)`      | `GraphConfig`      | `Retriever`, `Expander`, `RRFK=60`, `MaxExpanded=32`, `MaxQueryBytes=2048`.                                                                                                           |
| `knowledge.Hopfield(cfg)`   | `HopfieldConfig`   | `Retriever`, `Embedder`, `ResidualQueryer`, `MaxHops=2`, `RRFK=60`, `ResidualThreshold=0.25`, `Beta=8.0`, `MaxQueryBytes=2048`.                                                       |

`MultiQuery` дедуплицирует сгенерированные строки до вызовов, но до проверки
лимита принимает не более 1024 сгенерированных строк. `SelfQuery` разрешает
planner только добавить фильтр из `AllowedFilters`: изменить или удалить фильтр
приложения нельзя, коллизия ключа это `ErrInvalidQuery`. `Route` ищет имя
маршрута только точным сравнением; неизвестный маршрут без `Default` это
`ErrInvalidQuery`. `Compress` отбрасывает `Secret` до вызова порта и принимает
из ответа только `ChunkID` и `Text`: остальные поля берутся из исходного хита.
`AutoMerge` подставляет родителя, когда набралось `MinChildren` детей с одним
`ParentID`, и поднимает sensitivity родителя до худшей sensitivity детей.

`Iterative` это цикл multi-hop retrieval (он же FLARE-style: planner получает
накопленный контекст и решает, нужен ли добор), `Corrective` это CRAG/Self-RAG
цикл: grader возвращает ID релевантных хитов, при нехватке `Rewriter`
переписывает запрос, после лимита используется `Fallback` или последние
принятые хиты. Повтор уже выданного запроса или неизвестный ID от grader это
`ErrInvalidQuery`.

`Graph` получает seed-хиты, передаёт их `GraphExpander` и объединяет seed и
расширение через RRF. `Hopfield` считает по top-k ассоциативный вектор
`softmax(Beta * dot(query, hit))`, затем относительную невязку
`||query - assoc|| / ||query||`; если она выше `ResidualThreshold`,
`ResidualQueryer` строит следующий запрос по невязке, и так до `MaxHops`
доборов, после чего списки объединяются RRF. Векторы запроса и хитов должны
быть непустыми, конечными и одной размерности.

Порты получают копии `Metadata` (`Compressor`, `Planner`, `Grader`, `Expander`
и `Reranker` не могут менять исходные хиты). В `Graph`, `Hopfield`, `Iterative`
и `Corrective` ID чанка, хоть раз пришедший с `Sensitivity=Secret`, запоминается
на весь вызов и никогда не возвращается, даже если на следующем шаге тот же ID
пришёл как `Public`. `Secret` хиты не передаются в порты и в `VectorEmbedder`.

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

## Инструмент для модели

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
проходит обычный `Gate`, включая привязку к tenant.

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

Хиты с `Sensitivity=Secret` не попадают ни в `Context`, ни в `Citations`.
Блоки с `Sensitivity=Patterns` остаются в `Context` и маскируются при отправке
модели. Audit хранит только коллекцию, число хитов и digest запроса, без текста
чанков и без сырого запроса.

`knowledge.NewSearchTool` возвращает модели только `gobellim.Context` и не
отдаёт `Citations`. Если ответ должен содержать цитаты, вызывайте
`Pipeline.Retrieve` в коде приложения, как в примере выше, а не только через
инструмент.

## Дальше

- [Контекст, знания и память: концепция](../concepts/context-and-memory.md)
- [Memory](memory.md)
- [Доверие, метки и handles](../concepts/trust-model.md)
- [Reference: ограничения](../reference/limitations.md)
