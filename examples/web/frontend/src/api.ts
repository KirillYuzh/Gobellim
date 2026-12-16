export type ApprovalCard = {
  tool: string;
  operation: string;
  args?: unknown;
  digest?: string;
  reason?: string;
  required_permission?: string;
  four_eyes?: boolean;
};

export type TraceEvent = {
  kind: string;
  title?: string;
  body?: string;
  text?: string;
  session?: string;
  card?: ApprovalCard;
};

export class ApiError extends Error {
  status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

async function responseMessage(response: Response): Promise<string> {
  const text = await response.text();
  try {
    const data = JSON.parse(text) as { error?: unknown };
    if (typeof data.error === "string") return data.error;
  } catch {
    // Not a JSON error body; fall back to the raw text.
  }
  return text || `HTTP ${response.status}`;
}

function parseEvent(payload: string): TraceEvent | null {
  try {
    const value: unknown = JSON.parse(payload);
    if (!value || typeof value !== "object") return null;
    const event = value as { kind?: unknown };
    if (typeof event.kind !== "string") return null;
    return value as TraceEvent;
  } catch {
    return null;
  }
}

export async function runScenario(
  name: string,
  message: string,
  onEvent: (event: TraceEvent) => void,
  signal: AbortSignal,
): Promise<void> {
  const response = await fetch(`/api/scenarios/${encodeURIComponent(name)}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(message ? { message } : {}),
    signal,
  });
  if (!response.ok || !response.body) {
    throw new ApiError(response.status, await responseMessage(response));
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });
    for (;;) {
      const boundary = buffer.indexOf("\n\n");
      if (boundary < 0) break;
      const block = buffer.slice(0, boundary);
      buffer = buffer.slice(boundary + 2);
      for (const line of block.split("\n")) {
        if (!line.startsWith("data: ")) continue;
        const event = parseEvent(line.slice(6));
        if (!event) {
          onEvent({
            kind: "error",
            title: "Некорректное событие SSE",
            body: "malformed event",
          });
          continue;
        }
        onEvent(event);
      }
    }
  }
}

export async function sendDecision(
  session: string,
  decision: "approve" | "reject",
): Promise<void> {
  const response = await fetch(
    `/api/sessions/${encodeURIComponent(session)}/approval`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ decision }),
    },
  );
  if (!response.ok) {
    throw new ApiError(response.status, await responseMessage(response));
  }
}
