package main

import (
	"context"
	"errors"
	"strings"
	"sync"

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

const maxSessionEvents = 256

var (
	errNoPendingApproval = errors.New("no pending approval")
	errAlreadyDecided    = errors.New("approval already decided")
)

type pendingApproval struct {
	decision string
	decided  bool
	consumed bool
	done     chan struct{}
}

// runSession emits trace events through a bounded background writer and holds
// the single server-side approval state for the session.
type runSession struct {
	id         string
	writeEvent func(traceEvent) error

	initOnce   sync.Once
	events     chan traceEvent
	writerDone chan struct{}
	closeMu    sync.RWMutex
	closed     bool

	approvalMu      sync.Mutex
	pendingApproval *pendingApproval
}

func newRunSession(id string, writeEvent func(traceEvent) error) *runSession {
	return &runSession{id: id, writeEvent: writeEvent}
}

func (s *runSession) ensureWriter() {
	s.initOnce.Do(func() {
		s.events = make(chan traceEvent, maxSessionEvents)
		s.writerDone = make(chan struct{})
		go s.drain()
	})
}

func (s *runSession) drain() {
	defer close(s.writerDone)
	for ev := range s.events {
		if s.writeEvent == nil {
			continue
		}
		if err := s.writeEvent(ev); err != nil {
			return
		}
	}
}

func (s *runSession) emit(ev traceEvent) {
	if s == nil {
		return
	}
	s.ensureWriter()
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return
	}
	select {
	case s.events <- ev:
	default:
	}
}

func (s *runSession) close() {
	if s == nil {
		return
	}
	s.ensureWriter()
	s.closeMu.Lock()
	if !s.closed {
		s.closed = true
		close(s.events)
	}
	s.closeMu.Unlock()
	<-s.writerDone
}

func (s *runSession) Step(kind, title, body string) {
	s.emit(traceEvent{Kind: kind, Title: title, Body: body})
}

func (s *runSession) streamDelta(text string) {
	if text == "" {
		return
	}
	s.emit(traceEvent{Kind: "delta", Text: text})
}

func (s *runSession) Answer(text string) {
	s.emit(traceEvent{Kind: "answer", Text: text})
}

func (s *runSession) AskApproval(ctx context.Context, card gobellim.ApprovalCard) (bool, error) {
	p := &pendingApproval{done: make(chan struct{})}
	s.approvalMu.Lock()
	if s.pendingApproval != nil {
		s.approvalMu.Unlock()
		return false, errAlreadyDecided
	}
	s.pendingApproval = p
	s.approvalMu.Unlock()
	clear := func() {
		s.approvalMu.Lock()
		if s.pendingApproval == p {
			s.pendingApproval = nil
		}
		s.approvalMu.Unlock()
	}

	s.emit(traceEvent{Kind: "approval", Title: card.Tool, Session: s.id, Card: &card})
	select {
	case <-p.done:
		s.approvalMu.Lock()
		p.consumed = true
		if s.pendingApproval == p {
			s.pendingApproval = nil
		}
		decision := p.decision
		s.approvalMu.Unlock()
		return decision == "approve", nil
	case <-ctx.Done():
		clear()
		return false, ctx.Err()
	}
}

func (s *runSession) decide(decision string) error {
	s.approvalMu.Lock()
	defer s.approvalMu.Unlock()
	p := s.pendingApproval
	if p == nil {
		return errNoPendingApproval
	}
	if p.decided || p.consumed {
		return errAlreadyDecided
	}
	p.decision = decision
	p.decided = true
	close(p.done)
	return nil
}

func (s *runSession) clearPendingApproval() {
	s.approvalMu.Lock()
	s.pendingApproval = nil
	s.approvalMu.Unlock()
}

// sessionSink turns audit events into compact trace lines. Emit only enqueues
// into the bounded session queue, so it never blocks on I/O.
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
		s.Step("warn", "workflow failed", joinNonEmpty(" · ", e.Flow, e.Step))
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

// runTask streams the task and reports each completed tool call by name only:
// argument deltas and raw results can contain sensitive data and never go to SSE.
func runTask[In, Out any](
	ctx context.Context,
	task *gobellim.Task[In, Out],
	p gobellim.Principal,
	in In,
	s *runSession,
) (gobellim.TaskResult[Out], error) {
	calls := make(map[int]string)
	return task.RunStream(ctx, p, in, func(u gobellim.StreamUpdate) error {
		switch u.Kind {
		case gobellim.StreamToolCallStart:
			calls[u.ToolCallIndex] = u.ToolName
		case gobellim.StreamToolCallArgs:
			// Deliberately ignored: model tool arguments can contain secrets.
		case gobellim.StreamToolCallEnd:
			name := u.ToolName
			if name == "" {
				name = calls[u.ToolCallIndex]
			}
			delete(calls, u.ToolCallIndex)
			s.Step("model", "tool call · "+name, "args hidden")
		}
		return nil
	})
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
