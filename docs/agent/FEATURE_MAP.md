# Карта возможностей

| Возможность                                                                                                        | Каталог/вход                 | Статус   |
| ------------------------------------------------------------------------------------------------------------------ | ---------------------------- | -------- |
| Core: Engine, Task, Gate, labels, handles, schema, audit                                                           | `engine.go`                  | есть     |
| Workflow, approval card, Suspension, Store                                                                         | `flow/`                      | есть     |
| Ветвления, ограниченные циклы и параллельные ветви flow                                                            | `flow/`                      | есть     |
| Durable flow: RunStore с lease/fencing и Continue                                                                  | `flow/`                      | есть     |
| Вложенный Task как инструмент (субагент)                                                                           | `subagent.go`                | есть     |
| SQL-адаптеры: одноразовые nonce и durable RunStore с lease/fencing                                                 | `store/sql/`                 | есть     |
| Тестовые двойники: модель, authorizer, audit                                                                       | `testkit/`                   | есть     |
| GigaChat model adapter                                                                                             | `plugins/model/gigachat/`    | есть     |
| Langfuse audit sink                                                                                                | `plugins/audit/langfuse/`    | есть     |
| Детерминированные eval-скоринги, live-сэмплер и сравнение прогонов                                                 | `eval/`                      | есть     |
| Запись и воспроизведение ответов модели                                                                            | `plugins/model/replay/`      | есть     |
| Conformance-наборы портов и Tool                                                                                   | `testkit/contract/`          | есть     |
| Генератор скелета плагина                                                                                          | `tools/newplugin/`           | есть     |
| Веб-плейграунд: stream, tools, approval, flow, Gate, SSE                                                           | `examples/web/`              | локально |
| RAG-лаборатория: 31 техника на Rust Reference, веб-интерфейс                                                       | `examples/rag/`              | локально |
| Проверки направления импортов и документов                                                                         | `internal/importrules/`      | есть     |
| Проверка документации на устаревшие имена API                                                                      | `internal/docscheck/`        | есть     |
| StreamingModel и поток обновлений Task                                                                             | `stream.go`                  | есть     |
| OTel audit sink: spans и метрики                                                                                   | `plugins/audit/otel/`        | есть     |
| OpenAI-compatible model adapter                                                                                    | `plugins/model/openai/`      | есть     |
| Anthropic Messages model adapter                                                                                   | `plugins/model/anthropic/`   | есть     |
| RAG-retrieval: Pipeline, Hybrid RRF, SearchTool, citations, audit                                                  | `knowledge/`                 | есть     |
| Продвинутые RAG-рецепты: Rewrite, HyDE, Decompose, ParentChild                                                     | `knowledge/recipes.go`       | есть     |
| Расширенные RAG-рецепты: MultiQuery, SelfQuery, Route, Compress, AutoMerge, Iterative, Corrective, Graph, Hopfield | `knowledge/query_recipes.go` | есть     |
| Память: история/working/semantic, scope isolation, recall tool                                                     | `memory/`                    | есть     |
| Детекторы PII/секретов/инъекций, masking/restore, Processor/WrapModel                                              | `detect/`                    | есть     |
| HTTP-обработчики одобрения/отказа flow над серверным Store                                                         | `httpapproval/`              | есть     |
| MCP-клиент Streamable HTTP и обёртка инструментов в Tool                                                           | `plugins/mcp/client/`        | есть     |

Строки со статусом «есть» проверяет `TestFeatureMapPathsExist`: путь должен
существовать относительно корня репозитория. Статус «локально» — компонент
лежит в gitignored-каталоге `examples/` и в CI отсутствует. Здесь перечислены
только принятые компоненты; незавершённые пункты из `DESIGN.md` §14 в таблицу
не входят.
