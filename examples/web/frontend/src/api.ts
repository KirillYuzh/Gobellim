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

export async function runScenario(
  name: string,
  message: string,
  onEvent: (event: TraceEvent) => void,
  signal: AbortSignal,
): Promise<void> {
  const response = await fetch(`/api/scenarios/${name}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(message ? { message } : {}),
    signal,
  });
  if (!response.ok || !response.body) {
    throw new Error((await response.text()) || `HTTP ${response.status}`);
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
        try {
          onEvent(JSON.parse(line.slice(6)) as TraceEvent);
        } catch {
          // A malformed frame is ignored; the stream keeps going.
        }
      }
    }
  }
}

export async function sendDecision(
  session: string,
  decision: "approve" | "reject",
): Promise<void> {
  const response = await fetch(`/api/sessions/${session}/approval`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ decision }),
  });
  if (!response.ok) {
    throw new Error((await response.text()) || `HTTP ${response.status}`);
  }
}
