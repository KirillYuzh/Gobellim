export type Recipe = {
  name: string;
  description: string;
};

export type Chunk = {
  rank: number;
  score: number;
  text: string;
};

async function responseError(response: Response): Promise<string> {
  const text = await response.text();
  try {
    const data = JSON.parse(text) as { error?: unknown };
    if (typeof data.error === "string") return data.error;
  } catch {
    // Not JSON.
  }
  return text || `HTTP ${response.status}`;
}

export async function listRecipes(signal?: AbortSignal): Promise<Recipe[]> {
  const response = await fetch("/api/recipes", { signal });
  if (!response.ok) throw new Error(await responseError(response));
  return (await response.json()) as Recipe[];
}

export async function searchChunks(
  recipe: string,
  question: string,
  topK: number,
  signal?: AbortSignal,
): Promise<Chunk[]> {
  const response = await fetch("/api/search", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ recipe, question, top_k: topK }),
    signal,
  });
  if (!response.ok) throw new Error(await responseError(response));
  return (await response.json()) as Chunk[];
}
