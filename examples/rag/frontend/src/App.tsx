import { useCallback, useEffect, useState } from "react";
import { Markdown } from "juce-ui";
import {
  listRecipes,
  searchChunks,
  type Chunk,
  type Recipe,
} from "./api";
import { Suggestions } from "./Suggestions";

function errorText(err: unknown): string {
  return err instanceof Error ? err.message : "Неизвестная ошибка";
}

export function App() {
  const [recipes, setRecipes] = useState<Recipe[]>([]);
  const [recipe, setRecipe] = useState("");
  const [question, setQuestion] = useState("");
  const [topK, setTopK] = useState(5);
  const [chunks, setChunks] = useState<Chunk[] | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    const controller = new AbortController();
    listRecipes(controller.signal)
      .then((list) => {
        setRecipes(list);
        setRecipe((current) => current || list[0]?.name || "");
      })
      .catch((err: unknown) => {
        if (!controller.signal.aborted) setError(errorText(err));
      });
    return () => controller.abort();
  }, []);

  const selected = recipes.find((item) => item.name === recipe);

  const selectRecipe = (name: string) => {
    setRecipe(name);
    setChunks(null);
    setError("");
  };

  const runSearch = useCallback(
    async (text: string) => {
      const trimmed = text.trim();
      if (!recipe || !trimmed) {
        setError("Введите вопрос");
        return;
      }
      setLoading(true);
      setError("");
      setChunks(null);
      try {
        const result = await searchChunks(recipe, trimmed, topK);
        setChunks(result);
      } catch (err: unknown) {
        setError(errorText(err));
      } finally {
        setLoading(false);
      }
    },
    [recipe, topK],
  );

  const submit = (event: React.FormEvent) => {
    event.preventDefault();
    void runSearch(question);
  };

  return (
    <div className="shell">
      <nav className="recipes">
        {recipes.map((item) => (
          <button
            key={item.name}
            type="button"
            className={item.name === recipe ? "recipe active" : "recipe"}
            onClick={() => selectRecipe(item.name)}
          >
            {item.name}
          </button>
        ))}
      </nav>

      <main className="main">
        <header>
          <h1>{selected?.name ?? "Алгоритм"}</h1>
          {selected ? (
            <ul className="description">
              {selected.description.split("\n").map((line) => (
                <li key={line}>{line}</li>
              ))}
            </ul>
          ) : null}
        </header>

        <form className="search" onSubmit={submit}>
          <textarea
            value={question}
            onChange={(event) => setQuestion(event.target.value)}
            rows={2}
            placeholder="Введите вопрос"
            aria-label="Вопрос"
          />
          <div className="row">
            <input
              type="number"
              min={1}
              max={50}
              value={topK}
              onChange={(event) => setTopK(Number(event.target.value) || 5)}
              aria-label="Топ-K"
            />
            <button type="submit" disabled={loading || !recipe}>
              {loading ? "Ищу…" : "Найти"}
            </button>
          </div>
        </form>

        {chunks === null && !loading ? (
          <Suggestions
            onSelect={(text) => {
              setQuestion(text);
              void runSearch(text);
            }}
          />
        ) : null}

        {error ? <p className="error">{error}</p> : null}

        {chunks ? (
          <section className="results">
            {chunks.length === 0 ? (
              <p className="muted">Ничего не найдено.</p>
            ) : (
              chunks.map((chunk) => (
                <article className="chunk" key={chunk.rank}>
                  <div className="chunk-head">
                    <span>#{chunk.rank}</span>
                    <span>{chunk.score.toFixed(4)}</span>
                  </div>
                  <Markdown>{chunk.text}</Markdown>
                </article>
              ))
            )}
          </section>
        ) : null}
      </main>
    </div>
  );
}
