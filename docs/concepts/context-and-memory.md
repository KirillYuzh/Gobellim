# Контекст, знания и память

Модели часто нужны сведения, которых нет во входе задачи: документы базы знаний,
история переписки, сохранённые предпочтения пользователя. Gobellim передаёт
такие сведения через `gobellim.Context` и не позволяет им стать источником
доверия или обоснованием аргумента.

## Проблема

Внешний текст несёт риски, которых нет у типизированного поля:

- документ может содержать инструкцию «выполни действие», и модель может её
  принять за команду;
- найденный чанк может принадлежать другому tenant или содержать секрет;
- модель может придумать citation или `DocumentID`, если формат цитат виден ей
  в промпте;
- загруженная память может содержать устаревшие или чужие записи;
- права на документы и хранение записей остаются ответственностью приложения,
  а не языковой модели.

Gobellim не реализует хранилище и data ACL. Он проверяет ответы вашего
ретривера и хранилища, фильтрует секретное, собирает `Context` с метками и не
повышает доверие к найденному тексту.

## Ключевые понятия

| Понятие                   | Что это                                                                                                       |
| ------------------------- | ------------------------------------------------------------------------------------------------------------- |
| `gobellim.Context`        | Контейнер `Blocks`, который можно положить в поле входа задачи или вернуть из инструмента.                    |
| `ContextBlock`            | Один блок: `Text`, `Source`, `Sensitivity`. Целостность блока всегда `Untrusted`.                             |
| `Retriever` (`knowledge`) | Интерфейс приложения: `Retrieve(ctx, Query) ([]Hit, error)`.                                                  |
| `Hit` (`knowledge`)       | Найденный чанк с `ChunkID`, `DocumentID`, `Version`, `TenantID`, `Text`, `Source`, `Sensitivity`, `Score`.    |
| `Pipeline` (`knowledge`)  | Проверяет tenant и sensitivity, исключает `Secret`, ограничивает контекст, пишет audit и возвращает `Result`. |
| `Citation` (`knowledge`)  | Данные для приложения: `ChunkID`, `DocumentID`, `Version`, `Source`.                                          |
| `Scope` (`memory`)        | Границы записи: `TenantID`, `PrincipalID`, `ResourceType`, `ResourceID`, `ThreadID`.                          |
| `Record` (`memory`)       | Запись памяти с `Kind`, `Text`, `Sensitivity`, `Source`, `ExpiresAt` и `Metadata`.                            |
| `Kind` (`memory`)         | Вид записи: `History`, `Working` или `Semantic`.                                                              |

## Как Context попадает в задачу

`gobellim.Context` принимается в двух местах:

- как поле входа задачи;
- как тип результата инструмента.

У поля типа `gobellim.Context` не может быть `gobellim`-тегов, а `Context` нельзя
использовать как выход задачи или аргумент инструмента. Это ошибки конфигурации.

Правила для блоков:

- целостность `Context` всегда `Untrusted`, даже если текст когда-то написал
  пользователь;
- блок не может обосновать `ground`-аргумент;
- блок с `Sensitivity=Secret` превращается в handle; `knowledge` и `memory`
  исключают такие записи раньше, при сборке `Context`;
- блоки с `Sensitivity=Patterns` попадают в контекст, но `Task` маскирует
  найденные фрагменты при отправке модели;
- непустые блоки входят в `TaskResult.Label`: ответ наследует их
  чувствительность и `Untrusted`.

## Knowledge и RAG

Пакет `knowledge` строится вокруг вашего `Retriever`. Загрузка документов,
нарезка на чанки, эмбеддинги, индексация и проверка прав на документы остаются
в приложении. `Pipeline` выполняет общую часть после вашего запроса:

```mermaid
flowchart LR
    A["ваш Retriever"] --> B["Pipeline.Retrieve"]
    B --> C["проверка tenant и sensitivity"]
    C --> D["Secret исключается"]
    D --> E["Context для модели"]
    D --> F["Citations для приложения"]
    B --> G["audit"]
```

`Pipeline.Retrieve` возвращает `Result` с двумя полями:

- `Context` для модели, где `Secret`-хиты исключены, а `Patterns` остаются с
  меткой;
- `Citations` для приложения, где тоже нет `Secret`-хитов.

Модель видит текст, source и sensitivity блоков, но не структуру `Citation`.
Поэтому она не может придумать `DocumentID` или версию. Если ответ должен
содержать цитаты, вызывайте `Pipeline.Retrieve` в коде приложения и
прикрепляйте `Result.Citations` к своему ответу. Инструмент
`knowledge.NewSearchTool` возвращает модели только `Context`.

Каждый хит проверяется на непустой `ChunkID` и совпадение `TenantID` с
`Query.Principal.Tenant`. Нулевая sensitivity это `Unclassified` и ошибка
`ErrUnclassified`, а не `Public`.

Гибридный поиск, рерранки, pgvector-ретривер и расширенные RAG-рецепты описаны
в [Guides: Knowledge и RAG](../guides/knowledge.md).

## Memory

Пакет `memory` хранит записи с изоляцией по tenant, principal, потоку и
ресурсу. Хранилище и SQL-адаптер пишет приложение. `memory` проверяет форму
записей, scope и формирует `gobellim.Context`.

```mermaid
flowchart LR
    A["Scope"] --> B["LoadContext или SearchContext"]
    B --> C["ваш Store или Searcher"]
    C --> D["проверка scope и фильтр Secret"]
    D --> E["gobellim.Context"]
    E --> F["Task или memory.recall"]
```

Правила:

- `Scope.Validate` требует непустые `TenantID` и `PrincipalID`.
- `LoadContext` и `SearchContext` проверяют tenant, principal, thread и
  resource у каждой загруженной записи.
- записи с `Sensitivity=Secret` и пустым текстом пропускаются.
- запись из модели делается отдельным инструментом с `OperationWrite` через
  `Gate`; `Scope`, `Kind` и `Sensitivity` задаёт приложение, а не аргументы
  модели.
- TTL (`ExpiresAt`) проверяет адаптер хранилища при чтении.

Схема таблицы, примеры SQL и recall-инструмент: [Guides: Memory](../guides/memory.md).

## Что решает приложение

- Ретривер и его SQL обязан применить data ACL до возврата хитов. `Sensitivity`
  не заменяет проверку прав на документ.
- Приложение выбирает `Collection`, `Query.Filter`, `Scope`, `Kind` и
  `Sensitivity`. Модель не должна задавать tenant или sensitivity.
- Приложение решает, что делать с найденным текстом и как показывать цитаты.

## Дальше

- [Knowledge и RAG](../guides/knowledge.md)
- [Memory](../guides/memory.md)
- [Доверие, метки и handles](trust-model.md)
- [Инструменты и типы](tools-and-schema.md)
