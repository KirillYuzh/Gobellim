import { useCallback, useRef, useState } from "react";
import {
  Badge,
  Button,
  Chat,
  Icon,
  Markdown,
  Spinner,
  Stack,
  StackTrace,
  Task,
  Text,
  Trace,
  TraceCollapsible,
  TraceCollapsibleContent,
  TraceCollapsibleTrigger,
  TraceIcon,
  TraceLine,
  TraceTitle,
} from "juce-ui";
import type { ChatMessage, IconName } from "juce-ui";
import {
  ApiError,
  runScenario,
  sendDecision,
  type ApprovalCard,
  type TraceEvent,
} from "./api";
import type { ScenarioMeta } from "./scenarios";

type Step = { kind: string; title: string; body?: string };

type ApprovalState = {
  session: string;
  card: ApprovalCard;
  decision: "pending" | "approve" | "reject";
  submitting: boolean;
  closed?: boolean;
  error?: string;
};

type UiMessage = {
  id: string;
  role: "user" | "assistant";
  text: string;
  reasoning: string;
  steps: Step[];
  errors: Step[];
  approval?: ApprovalState;
  streaming: boolean;
  error?: string;
};

function blankMessage(id: string, role: UiMessage["role"]): UiMessage {
  return {
    id,
    role,
    text: "",
    reasoning: "",
    steps: [],
    errors: [],
    streaming: role === "assistant",
  };
}

function iconFor(kind: string): IconName {
  switch (kind) {
    case "gate-allow":
    case "ok":
      return "checkCircle";
    case "gate-deny":
    case "error":
    case "warn":
      return "alertCircle";
    case "gate-escalate":
    case "approval":
      return "shield";
    case "tool":
      return "code";
    case "flow":
      return "branch";
    default:
      return "info";
  }
}

function isErrorStep(step: Step): boolean {
  return (
    step.kind === "error" ||
    step.kind === "gate-deny" ||
    step.title.toLowerCase().includes("ошибка")
  );
}

function ErrorList({ steps, error }: { steps: Step[]; error?: string }) {
  const stacks = [
    ...(error ? [error] : []),
    ...steps.map((step) => [step.title, step.body].filter(Boolean).join("\n")),
  ];
  if (stacks.length === 0) return null;
  return (
    <Stack gap="1">
      {stacks.map((stack, index) => (
        <StackTrace key={index} stack={stack} defaultOpen />
      ))}
    </Stack>
  );
}

function StepLine({ step }: { step: Step }) {
  const line = (
    <TraceLine status={step.kind === "warn" ? "error" : undefined}>
      <TraceIcon>
        <Icon name={iconFor(step.kind)} size={15} />
      </TraceIcon>
      <TraceTitle>{step.title}</TraceTitle>
    </TraceLine>
  );
  if (!step.body) return line;
  return (
    <TraceCollapsible defaultOpen>
      <TraceCollapsibleTrigger>{line}</TraceCollapsibleTrigger>
      <TraceCollapsibleContent>
        <pre className="json">{step.body}</pre>
      </TraceCollapsibleContent>
    </TraceCollapsible>
  );
}

function Steps({ message }: { message: UiMessage }) {
  const hasError = message.errors.length > 0 || Boolean(message.error);
  if (message.steps.length === 0 && !hasError) return null;
  const status = message.streaming ? "running" : hasError ? "error" : "done";
  return (
    <Stack gap="2">
      {message.steps.length > 0 ? (
        <Task title="Шаги" status={status} defaultOpen>
          <Trace>
            {message.steps.map((step, index) => (
              <StepLine key={index} step={step} />
            ))}
          </Trace>
        </Task>
      ) : null}
      <ErrorList steps={message.errors} error={message.error} />
    </Stack>
  );
}

function ApprovalView({
  approval,
  onDecision,
}: {
  approval: ApprovalState;
  onDecision: (session: string, decision: "approve" | "reject") => void;
}) {
  const { card, decision, session, submitting, closed, error } = approval;
  return (
    <Stack gap="2" className="approval">
      <Stack direction="row" align="center" justify="between" gap="2">
        <Text weight="medium">{card.tool}</Text>
        {closed ? (
          <Badge tone="neutral">already decided</Badge>
        ) : decision !== "pending" ? (
          <Badge tone={decision === "approve" ? "success" : "neutral"}>
            {decision === "approve" ? "approved" : "rejected"}
          </Badge>
        ) : null}
      </Stack>
      {card.args !== undefined ? (
        <pre className="json">{JSON.stringify(card.args, null, 2)}</pre>
      ) : null}
      {decision === "pending" && !closed ? (
        <Stack direction="row" gap="2">
          <Button
            size="s"
            variant="primary"
            disabled={submitting}
            loading={submitting}
            onClick={() => onDecision(session, "approve")}
          >
            Одобрить
          </Button>
          <Button
            size="s"
            variant="ghost"
            disabled={submitting}
            onClick={() => onDecision(session, "reject")}
          >
            Отклонить
          </Button>
        </Stack>
      ) : null}
      {error ? <Text>{error}</Text> : null}
    </Stack>
  );
}

export function ScenarioChat({ meta }: { meta: ScenarioMeta }) {
  const [messages, setMessages] = useState<UiMessage[]>([]);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);
  const abortRef = useRef<AbortController | null>(null);
  const seq = useRef(0);
  const nextId = () => `m${++seq.current}`;

  const run = useCallback(
    async (message?: string) => {
      const text = message?.trim() ?? "";
      if (busyRef.current || !text) return;
      busyRef.current = true;
      setBusy(true);

      const userId = nextId();
      const assistantId = nextId();
      setMessages((prev) => [
        ...prev,
        { ...blankMessage(userId, "user"), text },
        blankMessage(assistantId, "assistant"),
      ]);

      const patch = (fn: (m: UiMessage) => UiMessage) =>
        setMessages((prev) =>
          prev.map((m) => (m.id === assistantId ? fn(m) : m)),
        );

      const controller = new AbortController();
      abortRef.current = controller;

      const apply = (ev: TraceEvent) => {
        switch (ev.kind) {
          case "delta":
            patch((m) => ({ ...m, text: m.text + (ev.text ?? "") }));
            return;
          case "answer":
            patch((m) => ({ ...m, text: ev.text ?? "" }));
            return;
          case "approval":
            if (ev.session && ev.card) {
              const session = ev.session;
              const card = ev.card;
              patch((m) => ({
                ...m,
                approval: {
                  session,
                  card,
                  decision: "pending",
                  submitting: false,
                },
              }));
            }
            return;
          case "done":
            patch((m) => ({ ...m, streaming: false }));
            return;
        }
        if (!ev.title && !ev.body) return;
        if (ev.kind === "model") {
          const line = [ev.title, ev.body].filter(Boolean).join(" · ");
          patch((m) => ({
            ...m,
            reasoning: m.reasoning ? `${m.reasoning}\n${line}` : line,
          }));
          return;
        }
        const step: Step = {
          kind: ev.kind,
          title: ev.title ?? "",
          body: ev.body,
        };
        patch((m) =>
          isErrorStep(step)
            ? { ...m, errors: [...m.errors, step] }
            : { ...m, steps: [...m.steps, step] },
        );
      };

      try {
        await runScenario(meta.id, text, apply, controller.signal);
      } catch (err) {
        if (!controller.signal.aborted) {
          patch((m) => ({
            ...m,
            streaming: false,
            error: err instanceof Error ? err.message : String(err),
          }));
        }
      } finally {
        patch((m) => (m.streaming ? { ...m, streaming: false } : m));
        busyRef.current = false;
        setBusy(false);
        if (abortRef.current === controller) abortRef.current = null;
      }
    },
    [meta.id],
  );

  const decide = async (session: string, decision: "approve" | "reject") => {
    setMessages((prev) =>
      prev.map((m) =>
        m.approval?.session === session
          ? {
              ...m,
              approval: { ...m.approval, submitting: true, error: undefined },
            }
          : m,
      ),
    );
    try {
      await sendDecision(session, decision);
      setMessages((prev) =>
        prev.map((m) =>
          m.approval?.session === session
            ? {
                ...m,
                approval: {
                  ...m.approval,
                  decision,
                  submitting: false,
                  error: undefined,
                },
              }
            : m,
        ),
      );
    } catch (err) {
      const status = err instanceof ApiError ? err.status : undefined;
      const message = err instanceof Error ? err.message : String(err);
      setMessages((prev) =>
        prev.map((m) =>
          m.approval?.session === session
            ? {
                ...m,
                approval: {
                  ...m.approval,
                  submitting: false,
                  closed: status === 409 ? true : m.approval.closed,
                  error: status === 409 ? "already decided" : message,
                },
              }
            : m,
        ),
      );
    }
  };

  const chatMessages: ChatMessage[] = messages.map((m) => {
    const reasoning =
      m.reasoning ||
      (m.streaming
        ? meta.id === "stream"
          ? "Поток токенов"
          : "Ожидание модели"
        : "");
    return {
      id: m.id,
      role: m.role,
      content: m.role === "user" ? m.text : undefined,
      extra:
        m.role === "assistant" ? (
          <Stack gap="2">
            <Steps message={m} />
            {m.approval ? (
              <ApprovalView approval={m.approval} onDecision={decide} />
            ) : null}
            {m.text ? (
              <Markdown streaming={m.streaming}>{m.text}</Markdown>
            ) : m.streaming && !m.approval ? (
              <Spinner size={16} />
            ) : null}
          </Stack>
        ) : undefined,
      reasoning: m.role === "assistant" && reasoning ? reasoning : undefined,
      reasoningStreaming: m.role === "assistant" && m.streaming && !m.approval,
      streaming: m.streaming,
    };
  });

  return (
    <Chat
      messages={chatMessages}
      onSend={(payload) => {
        void run(payload.text);
      }}
      onStop={() => abortRef.current?.abort()}
      status={busy ? "streaming" : "ready"}
      suggestions={meta.suggestions}
      title={meta.title}
      titleLevel={3}
      placeholder="Сообщение"
      framed={false}
      showReasoning
      messageActions={() => null}
      conversationKey={meta.id}
    />
  );
}
