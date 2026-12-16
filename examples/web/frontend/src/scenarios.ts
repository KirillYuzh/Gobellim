export type ScenarioId = "stream" | "assistant" | "approval" | "flow" | "lab";

export type LegendPoint = {
  label: string;
  text: string;
};

export type ScenarioMeta = {
  id: ScenarioId;
  title: string;
  legend: LegendPoint[];
  suggestions: string[];
};

export const SCENARIOS: ScenarioMeta[] = [
  {
    id: "stream",
    title: "Stream",
    legend: [
      { label: "место", text: "Отдельный чат без магазина и инструментов." },
      {
        label: "контекст",
        text: "GigaChat отвечает на вопрос обычным текстом. Вопросы в suggestions можно менять.",
      },
      {
        label: "действия",
        text: "Человек отправляет вопрос. Ответ приходит потоком токенов через StreamingModel.",
      },
      {
        label: "роль gobellim",
        text: "Здесь участвует только адаптер GigaChat. Task и Gate не нужны, потому что вызовов инструментов нет.",
      },
    ],
    suggestions: [
      "Почему Gate между LLM и инструментами надёжнее, чем просьба в промпте «не делай опасных действий»? Ответь в 3 предложениях.",
      "Зачем нужен handle вместо сырого ID? Коротко.",
    ],
  },
  {
    id: "assistant",
    title: "Tools",
    legend: [
      { label: "место", text: "Онлайн-магазин, tenant demo." },
      {
        label: "контекст",
        text: "В магазине три заказа: ORD-1001 на 100.00 (paid), ORD-1002 на 25.00 (paid) и ORD-1003 на 75.00 (shipped).",
      },
      {
        label: "действия",
        text: "Модель вызывает orders.list и orders.read. Клиент передаёт ORD-1001 в поле ref, поэтому модель видит handle <h1> вместо id.",
      },
      {
        label: "роль gobellim",
        text: "Task отдаёт модели список инструментов. Gate проверяет handle, tenant и права до вызова handler и возвращает результат в модель.",
      },
    ],
    suggestions: [
      "Покажи все заказы, затем прочитай ORD-1001 и коротко скажи, сколько он стоит и какой у него статус.",
      "Прочитай ORD-1002 и назови сумму.",
    ],
  },
  {
    id: "approval",
    title: "Approval",
    legend: [
      { label: "место", text: "Онлайн-магазин, заказ ORD-1001 на 100.00." },
      {
        label: "контекст",
        text: "Клиент просит вернуть 4900 центов. Модель читает заказ и предлагает orders.refund с handle вместо id.",
      },
      {
        label: "действия",
        text: "Человек одобряет или отклоняет операцию в карточке. Возврат выполняет только «Одобрить» от manager.",
      },
      {
        label: "роль gobellim",
        text: "Write с аргументами модели уходит в Escalate. ExecuteApproved заново прогоняет Gate, а nonce тратится один раз. Повторное одобрение получает ErrApprovalReplay.",
      },
    ],
    suggestions: [
      "Хочу вернуть 4900 центов за повреждённый товар.",
      "Хочу вернуть 500 центов за повреждённый товар.",
    ],
  },
  {
    id: "flow",
    title: "Flow",
    legend: [
      { label: "место", text: "Онлайн-магазин, заказ ORD-1001 на 100.00." },
      {
        label: "контекст",
        text: "Клиент просит возврат. Flow состоит из шагов propose, approve и notify.",
      },
      {
        label: "действия",
        text: "На шаге approve появляется карточка. Кнопка «Одобрить» запускает Resume: возврат выполняется, затем клиенту уходит уведомление.",
      },
      {
        label: "роль gobellim",
        text: "Flow останавливается на шаге с Suspension и хранит состояние. Resume проверяет подпись, права approver и digest, а повторный Resume получает ErrReplay.",
      },
    ],
    suggestions: [
      "Хочу вернуть 4900 центов за повреждённый товар.",
      "Хочу вернуть 500 центов за повреждённый товар.",
    ],
  },
  {
    id: "lab",
    title: "Gate",
    legend: [
      { label: "место", text: "Тот же онлайн-магазин, но без сети." },
      {
        label: "контекст",
        text: "Вместо GigaChat работает FakeModel из testkit с заранее заданными вызовами инструментов.",
      },
      {
        label: "действия",
        text: "Запускаются пять проверок Gate: неизвестный инструмент, сырой ORD-1001 вместо handle, корректный handle <h1>, write без аргументов и запрос к чужому tenant (ORD-2001).",
      },
      {
        label: "роль gobellim",
        text: "Gate отвечает Deny на запрещённые вызовы и не доходит до handler. Отказы видны в StackTrace.",
      },
    ],
    suggestions: ["Проверить Gate"],
  },
];

export function scenarioFromPath(pathname: string): ScenarioId {
  const id = pathname.replace(/^\/+/, "").split("/")[0];
  return SCENARIOS.some((s) => s.id === id) ? (id as ScenarioId) : "stream";
}
