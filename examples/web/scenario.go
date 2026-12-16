package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// traceEvent is one Server-Sent Event sent to the browser.
type traceEvent struct {
	Kind    string                 `json:"kind"`
	Title   string                 `json:"title,omitempty"`
	Body    string                 `json:"body,omitempty"`
	Text    string                 `json:"text,omitempty"`
	Session string                 `json:"session,omitempty"`
	Card    *gobellim.ApprovalCard `json:"card,omitempty"`
}

type runRequest struct {
	Message string `json:"message,omitempty"`
}

type scenarioFunc func(ctx context.Context, s *runSession, env *envConfig, req runRequest) error

func scenarios() map[string]scenarioFunc {
	return map[string]scenarioFunc{
		"stream":    runStreamChat,
		"assistant": runAssistant,
		"approval":  runRefundApproval,
		"flow":      runRefundFlow,
		"lab":       runGateLab,
	}
}

// runSession emits trace events and waits for an approval decision.
type runSession struct {
	id         string
	writeEvent func(traceEvent) error
	approvals  chan string
}

func (s *runSession) Step(kind, title, body string) {
	_ = s.writeEvent(traceEvent{Kind: kind, Title: title, Body: body})
}

func (s *runSession) streamDelta(text string) {
	if text == "" {
		return
	}
	_ = s.writeEvent(traceEvent{Kind: "delta", Text: text})
}

func (s *runSession) Answer(text string) {
	_ = s.writeEvent(traceEvent{Kind: "answer", Text: text})
}

func (s *runSession) AskApproval(ctx context.Context, card gobellim.ApprovalCard) (bool, error) {
	if err := s.writeEvent(traceEvent{Kind: "approval", Title: card.Tool, Session: s.id, Card: &card}); err != nil {
		return false, err
	}
	select {
	case decision := <-s.approvals:
		return decision == "approve", nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// sessionSink turns audit events into compact trace lines. It follows the Sink
// contract: no I/O and no blocking on the caller's goroutine.
type sessionSink struct{ s *runSession }

func (sink sessionSink) Emit(_ context.Context, e gobellim.Event) {
	s := sink.s
	if s == nil {
		return
	}
	switch e.Kind {
	case gobellim.EventGateAllowed, gobellim.EventGateDenied, gobellim.EventGateEscalated:
		s.addGate(e)
	case gobellim.EventModelRetried:
		s.Step("warn", "model retry", "ответ не прошёл JSON/schema — модель переспрошена")
	case gobellim.EventApprovalRequested:
		s.Step("approval", "запрос одобрения", joinNonEmpty(" · ", e.Tool, e.Step))
	case gobellim.EventApprovalGranted:
		s.Step("ok", "approval granted", joinNonEmpty(" · ", e.Tool, e.Operation.String(), e.Step))
	case gobellim.EventApprovalDenied:
		s.Step("approval", "approval denied", joinNonEmpty(" · ", e.Tool, e.Step))
	case gobellim.EventWorkflowSuspended:
		s.Step("flow", "workflow suspended", joinNonEmpty(" · ", e.Flow, e.Step))
	case gobellim.EventWorkflowResumed:
		s.Step("flow", "workflow resumed", joinNonEmpty(" · ", e.Flow, e.Step))
	case gobellim.EventWorkflowFailed:
		s.Step("warn", "workflow failed", joinNonEmpty(" · ", e.Flow, e.Step, e.Error))
	case gobellim.EventWorkflowExpired:
		s.Step("warn", "workflow expired", joinNonEmpty(" · ", e.Flow, e.Step))
	}
}

func (s *runSession) addGate(e gobellim.Event) {
	kind := "gate-deny"
	switch e.Decision {
	case gobellim.Allow:
		kind = "gate-allow"
	case gobellim.Escalate:
		kind = "gate-escalate"
	}
	title := e.Decision.String()
	if e.Tool != "" {
		title += " · " + e.Tool
	}
	parts := make([]string, 0, 4)
	if e.Tool != "" && e.Operation != gobellim.OperationUnknown {
		parts = append(parts, e.Operation.String())
	}
	if len(e.RuleIDs) > 0 {
		parts = append(parts, strings.Join(e.RuleIDs, ","))
	}
	if desc := describeRules(e.RuleIDs); desc != "" {
		parts = append(parts, desc)
	}
	if e.ArgsDigest != "" {
		parts = append(parts, "digest "+shortDigest(e.ArgsDigest))
	}
	s.Step(kind, title, strings.Join(parts, " · "))
}

var ruleDescription = map[string]string{
	gobellim.RuleTenantMismatch:   "ресурс принадлежит другому tenant",
	gobellim.RuleTargetUnbound:    "target не привязан к tenant",
	gobellim.RuleUngrounded:       "нужен handle из входа, а не строка",
	gobellim.RuleAuthzError:       "authorizer вернул ошибку",
	gobellim.RuleRBACACL:          "ACL запретил действие",
	gobellim.RuleBusinessValidate: "Tool.Validate отклонил",
	gobellim.RuleCompute:          "compute разрешён",
	gobellim.RuleRead:             "read разрешён",
	gobellim.RuleWrite:            "write с Trusted-аргументами",
	gobellim.RuleWriteUntrusted:   "write с model-derived аргументами → нужно одобрение",
	gobellim.RuleApproved:         "одобрено человеком, Gate прогнан заново",
	gobellim.RuleUnknownOperation: "неизвестная операция",
	gobellim.RuleUnknownTool:      "инструмента нет в задаче",
	gobellim.RuleInvalidArgs:      "аргументы не прошли схему",
	gobellim.RuleBatchSuspended:   "вызов не выполнялся: запуск остановлен раньше",
}

func describeRules(rules []string) string {
	out := make([]string, 0, len(rules))
	seen := make(map[string]bool)
	for _, r := range rules {
		if desc, ok := ruleDescription[r]; ok && !seen[desc] {
			seen[desc] = true
			out = append(out, desc)
		}
	}
	return strings.Join(out, "; ")
}

func joinNonEmpty(sep string, parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" && p != "unknown" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

type streamCall struct {
	name string
	args *strings.Builder
}

// runTask streams the task and reports each completed tool call. The Gate
// decision and tool result arrive separately through the audit sink and tools.
func runTask[In, Out any](
	ctx context.Context,
	task *gobellim.Task[In, Out],
	p gobellim.Principal,
	in In,
	s *runSession,
) (gobellim.TaskResult[Out], error) {
	calls := make(map[int]*streamCall)
	return task.RunStream(ctx, p, in, func(u gobellim.StreamUpdate) error {
		switch u.Kind {
		case gobellim.StreamToolCallStart:
			calls[u.ToolCallIndex] = &streamCall{name: u.ToolName, args: &strings.Builder{}}
		case gobellim.StreamToolCallArgs:
			if c := calls[u.ToolCallIndex]; c != nil {
				c.args.WriteString(u.ArgsDelta)
			}
		case gobellim.StreamToolCallEnd:
			c := calls[u.ToolCallIndex]
			name, argText := u.ToolName, ""
			if c != nil {
				if name == "" {
					name = c.name
				}
				argText = c.args.String()
			}
			s.Step("model", "tool call · "+name, compactJSONText(argText))
			delete(calls, u.ToolCallIndex)
		}
		return nil
	})
}

func formatJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSpace(buf.String())
}

func compactJSONText(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(raw)); err != nil {
		return raw
	}
	return buf.String()
}

func shortDigest(digest string) string {
	if len(digest) > 8 {
		return digest[:8]
	}
	return digest
}

func taskStatusString(st gobellim.TaskStatus) string {
	switch st {
	case gobellim.TaskCompleted:
		return "completed"
	case gobellim.TaskApprovalRequired:
		return "approval-required"
	case gobellim.TaskFailed:
		return "failed"
	default:
		return "running"
	}
}
