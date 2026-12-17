const SUGGESTIONS = [
  "Что такое operator precedence?",
  "Как устроены lifetimes и borrowing?",
  "Чем trait отличается от интерфейса?",
  "Как работают макросы в Rust?",
  "Когда нужен unsafe и какие у него правила?",
  "Как устроены модули и видимость?",
];

type Props = {
  onSelect: (question: string) => void;
};

export function Suggestions({ onSelect }: Props) {
  return (
    <section className="suggestions" aria-label="Примеры вопросов">
      <p className="muted">Примеры вопросов:</p>
      <ul>
        {SUGGESTIONS.map((question) => (
          <li key={question}>
            <button type="button" onClick={() => onSelect(question)}>
              {question}
            </button>
          </li>
        ))}
      </ul>
    </section>
  );
}
