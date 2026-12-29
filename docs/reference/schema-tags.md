# Reference: теги schema

Теги `gobellim:"..."` на полях Go-структур задают схему для модели, правила
меток и ограничения декодирования. Поддерживается небольшое подмножество;
неизвестный тег или тег не с той стороны границы это `ErrInvalidConfig` при
`NewTask`, а не молчаливый no-op.

## Теги

| Тег                    | Смысл                                                                                                        | Где применим           |
| ---------------------- | ------------------------------------------------------------------------------------------------------------ | ---------------------- |
| `required`             | Значение не должно быть нулевым. Нельзя на `bool`.                                                           | Любое поле.            |
| `source=principal`     | Строка должна совпасть с полем `Principal`: `Tenant`, `TenantID`, `User` или `UserID`.                       | Вход задачи.           |
| `source=application`   | Значение приходит из состояния приложения и получает `Trusted`.                                              | Вход задачи.           |
| `ref`                  | Выпустить handle для значения, оставив значение публичным для карточки и audit. Несовместим с `sensitivity`. | Вход задачи.           |
| `resolve`              | Handle в строке снова становится значением.                                                                  | Выход задачи.          |
| `sensitivity=public`   | Публичное значение, метка `Public`.                                                                          | Строка или `[]string`. |
| `sensitivity=internal` | Метка `Internal` без маскирования.                                                                           | Строка или `[]string`. |
| `sensitivity=patterns` | Найденные e-mail, телефон, карта и документ заменяются handles.                                              | Строка или `[]string`. |
| `sensitivity=secret`   | Всё значение заменяется одним handle.                                                                        | Строка или `[]string`. |
| `oneof=a\|b`           | Строковый enum, минимум два непустых различных значения.                                                     | Строка.                |
| `min`, `max`           | Числовой диапазон или количество элементов среза.                                                            | Число или срез.        |
| `ground`               | Аргумент обязан быть handle для своего же пути.                                                              | Аргумент инструмента.  |
| `ground=TicketID`      | Аргумент обязан быть handle для поля входа `TicketID`.                                                       | Аргумент инструмента.  |
| `ground=any`           | Аргумент обязан быть handle для любого поля входа; источник не проверяется.                                  | Аргумент инструмента.  |

Правила сторон:

- `source` и `ref` только на входном поле задачи.
- `ground` только на аргументе инструмента.
- `resolve` только на выходном поле задачи.
- `sensitivity` действует на входе и аргументах инструмента для `string` и
  `[]string`; на результате инструмента также для `[]byte` и
  `map[string]string`.
- На поле выхода задачи `sensitivity` допустим, но обычный `Task.Run` не
  маскирует `Output` и не включает тег в `TaskResult.Label`. Тег срабатывает,
  когда `Out` возвращается другой модели как результат субагента; для ответа
  вызывающему проверяйте `TaskConfig.Egress` и `Out` на своей границе.
  Подробнее: [Доверие, метки и handles](../concepts/trust-model.md).
- У поля типа `gobellim.Context` не может быть `gobellim`-тегов.
- `ref` и `sensitivity` взаимоисключающие: `ref` делает значение адресуемым,
  `sensitivity` ограничивает раскрытие.
- `ground=TicketID` проверяется при `NewTask`: поле входа с таким именем должно
  существовать.

## Примеры

```go
type TicketInput struct {
	TenantID string `gobellim:"source=principal,required"`
	TicketID string `gobellim:"source=application,required"`
	Body     string `gobellim:"required,sensitivity=patterns"`
	OrderID  string `gobellim:"sensitivity=secret"`
}

type TriageOutput struct {
	Category string `gobellim:"required,oneof=billing|technical|other"`
	Reply    string `gobellim:"resolve"`
}

type RefundArgs struct {
	OrderID string `gobellim:"required,ground"`
	Cents   int    `gobellim:"min=1,max=5000"`
}
```

Для публичного значения, на которое модели нужно ссылаться, используйте `ref`
вместо `sensitivity`:

```go
type TicketInput struct {
	OrderID string `gobellim:"ref,required"`
}

type RefundArgs struct {
	OrderID string `gobellim:"required,ground"`
}

// Модель видит {"OrderID":"<h1>"} и может передать "<h1>" в orders.refund.
```

## Допустимые типы

Поддерживаются:

- `string`, `bool`, целые и дробные числа;
- срезы и массивы скалярных типов, по умолчанию до 100 элементов;
- вложенные структуры глубиной до двух уровней;
- `gobellim.Context` как поле входа или результат инструмента.

Отклоняются:

- `time.Time` и `[]byte`: используйте `string`;
- `map`, `any` и указатели в данных;
- срезы структур, указателей и срезов;
- встроенные структуры без явного имени в `json`-теге;
- `json:",string"`;
- дублирующиеся JSON-имена;
- `oneof` на нестроковых полях, `min`/`max` на строках и `bool`;
- `required` на `bool`;
- `source`, `ref`, `ground` или `sensitivity` на неподходящем типе.

Ошибки типов и формы возвращаются как `ErrUnsupportedType` или
`ErrInvalidConfig` при `NewTask`.

## Проверка

`NewTask` проверяет теги, стороны и привязки `ground` до первого запуска. Кроме
того, тест `TestDocumentedTagsParse` проверяет, что каждый тег `gobellim:"..."`
в документации принимается парсером.
