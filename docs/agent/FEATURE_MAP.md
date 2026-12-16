# Карта возможностей

| Возможность                                                        | Каталог/вход               | Статус |
| ------------------------------------------------------------------ | -------------------------- | ------ |
| Core: Engine, Task, Gate, labels, handles, schema, audit           | `engine.go`                | есть   |
| Workflow, approval card, Suspension, Store                         | `flow/`                    | есть   |
| SQL-адаптер одноразовых nonce                                      | `store/sql/`               | есть   |
| Тестовые двойники: модель, authorizer, audit                       | `testkit/`                 | есть   |
| GigaChat model adapter                                             | `plugins/model/gigachat/`  | есть   |
| Langfuse audit sink                                                | `plugins/audit/langfuse/`  | есть   |
| Детерминированные eval-скоринги, live-сэмплер и сравнение прогонов | `eval/`                    | есть   |
| Запись и воспроизведение ответов модели                            | `plugins/model/replay/`    | есть   |
| Conformance-наборы портов                                          | `testkit/contract/`        | есть   |
| Генератор скелета плагина                                          | `tools/newplugin/`         | есть   |
| HTTP-пример приложения с mock-данными и GigaChat                   | `examples/app/`            | есть   |
| Запускаемые ноутбуки-сценарии                                      | `examples/notebooks/`      | есть   |
| Проверки направления импортов и документов                         | `internal/importrules/`    | есть   |
| Проверка документации на устаревшие имена API                      | `internal/docscheck/`      | есть   |
| StreamingModel и поток обновлений Task                             | `stream.go`                | есть   |
| OTel audit sink: spans и метрики                                   | `plugins/audit/otel/`      | есть   |
| OpenAI-compatible model adapter                                    | `plugins/model/openai/`    | есть   |
| Anthropic Messages model adapter                                   | `plugins/model/anthropic/` | есть   |

Строки со статусом «есть» проверяет `TestFeatureMapPathsExist`: путь должен
существовать относительно корня репозитория. Здесь перечислены только
принятые компоненты; будущие возможности из `ROADMAP.md` в таблицу не входят.
