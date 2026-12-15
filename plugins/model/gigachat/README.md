# plugins/model/gigachat

Отдельный Go-модуль: адаптер `gobellim.Model` для GigaChat API.

- Реализует `gobellim.Model` через `New(Config) (*Model, error)`.
- Поддерживает freemium OAuth и передачу инструментов в legacy-формате
  `functions`/`function_call`, включая ответы с `arguments` как JSON-объектом.
- Не логирует ключи и тела ошибок провайдера.
- Проходит контракт порта через `testkit/contract` (`TestModelContract`).

Использование: импортируйте
`github.com/KirillYuzh/Gobellim/plugins/model/gigachat` и передайте модель в
`gobellim.WithModel`, либо подключите модуль через `require`/`replace` из
собственного модуля. Живой smoke-тест приложения — в `examples/app`.
