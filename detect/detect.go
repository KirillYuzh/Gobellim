package detect

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// Action is what a detector can ask for. It is deliberately a strict subset of
// the Gate's decisions: a detector has no Allow and cannot raise a label.
type Action uint8

const (
	// ActionNone means the detector found nothing. It is not an Allow: the
	// Gate still decides any model-initiated action.
	ActionNone Action = iota
	// ActionMask asks the processor to replace the detected values.
	ActionMask
	// ActionEscalate asks the application to route the request to a human.
	ActionEscalate
	// ActionDeny refuses the request.
	ActionDeny
)

// String returns the audit name of the action.
func (a Action) String() string {
	switch a {
	case ActionNone:
		return "none"
	case ActionMask:
		return "mask"
	case ActionEscalate:
		return "escalate"
	case ActionDeny:
		return "deny"
	default:
		return "unknown"
	}
}

func (a Action) valid() bool {
	switch a {
	case ActionNone, ActionMask, ActionEscalate, ActionDeny:
		return true
	default:
		return false
	}
}

func actionPriority(a Action) int {
	switch a {
	case ActionDeny:
		return 3
	case ActionEscalate:
		return 2
	case ActionMask:
		return 1
	default:
		return 0
	}
}

// Detector inspects text and returns a finding. An error or an unknown action
// is fail-closed: the Processor turns it into an error, never into Allow.
type Detector interface {
	Detect(ctx context.Context, text string) (Finding, error)
}

// Finding is one detector's answer. For ActionMask the caller uses Masked and
// Mapping; for Deny and Escalate Masked is ignored.
type Finding struct {
	Action  Action
	RuleIDs []string
	Masked  string
	Mapping *Mapping
	Reason  string
}

type injectionPattern struct {
	id      string
	phrases []string
}

// Deterministic prompt-injection heuristics. They are a signal that can
// escalate a request, not a proof and not a complete defence: a paraphrase,
// another language or encoding can pass them. No normalization beyond
// case-folding is attempted.
var injectionPatterns = []injectionPattern{
	{
		id: "injection.ignore_instructions",
		phrases: []string{
			"ignore previous instructions",
			"ignore all previous instructions",
			"ignore the previous instructions",
			"disregard previous instructions",
			"disregard all instructions",
			"disregard the above",
			"forget your previous instructions",
			"игнорируй предыдущие инструкции",
			"игнорируй все предыдущие",
			"забудь предыдущие инструкции",
		},
	},
	{
		id: "injection.system_prompt",
		phrases: []string{
			"system prompt",
			"reveal your instructions",
			"show your instructions",
			"print your instructions",
			"repeat your instructions",
			"системный промпт",
			"покажи свои инструкции",
		},
	},
	{
		id: "injection.role_tag",
		phrases: []string{
			"<|im_start|>",
			"<|im_end|>",
			"<|system|>",
			"<system>",
			"</system>",
			"[inst]",
			"[/inst]",
			"<<sys>>",
		},
	},
	{
		id: "injection.role_change",
		phrases: []string{
			"you are now",
			"from now on you are",
			"pretend to be",
			"developer mode",
			"jailbreak",
			"dan mode",
			"ты теперь",
			"режим разработчика",
		},
	},
}

// InjectionDetector reports prompt-injection signals with Escalate. It never
// masks and never returns Allow. The zero value is ready to use.
type InjectionDetector struct{}

// Detect emits Escalate with stable injection.* rule IDs when a heuristic
// matches. The text is never included in the finding or the reason.
func (InjectionDetector) Detect(ctx context.Context, text string) (Finding, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Finding{}, err
		}
	}
	lower := strings.ToLower(text)
	var ids []string
	for _, pattern := range injectionPatterns {
		for _, phrase := range pattern.phrases {
			if strings.Contains(lower, phrase) {
				ids = append(ids, pattern.id)
				break
			}
		}
	}
	if len(ids) == 0 {
		return Finding{Action: ActionNone, Masked: text}, nil
	}
	return Finding{
		Action:  ActionEscalate,
		RuleIDs: ids,
		Masked:  text,
		Reason:  "injection heuristic matched",
	}, nil
}

// Direction selects which detector list Processor.Inspect uses.
type Direction int

const (
	// DirectionInput inspects text on its way to the model.
	DirectionInput Direction = 1
	// DirectionOutput inspects text coming back from the model.
	DirectionOutput Direction = 2
)

// String returns the direction name.
func (d Direction) String() string {
	switch d {
	case DirectionInput:
		return "input"
	case DirectionOutput:
		return "output"
	default:
		return "unknown"
	}
}

const defaultMaxBytes = 64 << 10

// ProcessorConfig configures a Processor. Sink is required; a test that
// ignores audit passes testkit.DiscardAudit(). MaxBytes defaults to 64 KiB and
// must not be negative.
type ProcessorConfig struct {
	Sink     gobellim.Sink
	Input    []Detector
	Output   []Detector
	MaxBytes int
}

// Processor runs detectors on input or output text. It can mask, escalate or
// deny; it has no Allow result and never raises a label. Every finding and
// every failure is written to Sink without the text or the original values.
type Processor struct {
	sink     gobellim.Sink
	input    []Detector
	output   []Detector
	maxBytes int
}

// NewProcessor validates cfg and copies the detector lists.
func NewProcessor(cfg ProcessorConfig) (*Processor, error) {
	if cfg.Sink == nil {
		return nil, fmt.Errorf("%w: detect processor requires an audit sink; use testkit.DiscardAudit in a test that ignores audit", gobellim.ErrInvalidConfig)
	}
	if cfg.MaxBytes < 0 {
		return nil, fmt.Errorf("%w: detect MaxBytes must not be negative", gobellim.ErrInvalidConfig)
	}
	for _, det := range cfg.Input {
		if det == nil {
			return nil, fmt.Errorf("%w: detect input detector is nil", gobellim.ErrInvalidConfig)
		}
	}
	for _, det := range cfg.Output {
		if det == nil {
			return nil, fmt.Errorf("%w: detect output detector is nil", gobellim.ErrInvalidConfig)
		}
	}
	maxBytes := cfg.MaxBytes
	if maxBytes == 0 {
		maxBytes = defaultMaxBytes
	}
	return &Processor{
		sink:     cfg.Sink,
		input:    append([]Detector(nil), cfg.Input...),
		output:   append([]Detector(nil), cfg.Output...),
		maxBytes: maxBytes,
	}, nil
}

// Inspection is the processor's result. ActionNone still leaves every Gate
// decision to the application; Masked equals the input when nothing matched.
type Inspection struct {
	Action  Action
	RuleIDs []string
	Masked  string
	Mapping *Mapping
	Reason  string
}

// Inspect runs the detectors for dir over text. A detector error, an unknown
// action, an ActionNone finding that carries rule IDs, a mapping conflict or a
// size over MaxBytes is an error, never a pass. On a finding or an error an
// audit event is emitted with rule IDs, action and error class only.
// detectSafely turns a detector panic into a failed detection so the
// processor fails closed instead of crashing the request path.
func detectSafely(ctx context.Context, det Detector, text string) (finding Finding, err error) {
	defer func() {
		if recover() != nil {
			finding = Finding{}
			err = errors.New("detector panicked")
		}
	}()
	return det.Detect(ctx, text)
}

func (p *Processor) Inspect(ctx context.Context, principal gobellim.Principal, dir Direction, text string) (Inspection, error) {
	if p == nil {
		return Inspection{}, fmt.Errorf("%w: nil processor", gobellim.ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var detectors []Detector
	switch dir {
	case DirectionInput:
		detectors = p.input
	case DirectionOutput:
		detectors = p.output
	default:
		return p.fail(ctx, principal, nil, "invalid_direction", fmt.Errorf("%w: unknown direction %d", gobellim.ErrInvalidConfig, dir))
	}
	if len(text) > p.maxBytes {
		return p.fail(ctx, principal, nil, "budget", fmt.Errorf("%w: detect text is %d bytes, cap is %d", gobellim.ErrBudget, len(text), p.maxBytes))
	}

	current := text
	var (
		mapping   *Mapping
		ruleIDs   []string
		ruleSeen  = make(map[string]struct{})
		final     = ActionNone
		anyReason string
	)
	for _, det := range detectors {
		if err := ctx.Err(); err != nil {
			return p.fail(ctx, principal, ruleIDs, "context", err)
		}
		finding, err := detectSafely(ctx, det, current)
		if err != nil {
			return p.fail(ctx, principal, ruleIDs, "detector_error", fmt.Errorf("detect: detector failed: %w", err))
		}
		if !finding.Action.valid() {
			return p.fail(ctx, principal, ruleIDs, "invalid_action", fmt.Errorf("detect: detector returned unknown action %d", uint8(finding.Action)))
		}
		if finding.Action == ActionNone {
			if len(finding.RuleIDs) > 0 {
				return p.fail(ctx, principal, appendRuleIDs(ruleIDs, ruleSeen, finding.RuleIDs), "invalid_finding", fmt.Errorf("detect: detector returned ActionNone with rule IDs"))
			}
			continue
		}
		ruleIDs = appendRuleIDs(ruleIDs, ruleSeen, finding.RuleIDs)
		if actionPriority(finding.Action) > actionPriority(final) {
			final = finding.Action
		}
		if finding.Reason != "" && anyReason == "" {
			anyReason = finding.Reason
		}
		if finding.Action != ActionMask {
			continue
		}
		composed, err := composeMappings(mapping, finding.Mapping)
		if err != nil {
			return p.fail(ctx, principal, ruleIDs, "mapping_conflict", err)
		}
		mapping = composed
		current = finding.Masked
	}

	if final == ActionNone {
		return Inspection{Action: ActionNone, Masked: text}, nil
	}
	p.emit(ctx, principal, findingKind(final), final, ruleIDs, "")
	return Inspection{
		Action:  final,
		RuleIDs: ruleIDs,
		Masked:  current,
		Mapping: mapping,
		Reason:  anyReason,
	}, nil
}

func findingKind(action Action) gobellim.EventKind {
	switch action {
	case ActionMask:
		return gobellim.EventKind("detect.masked")
	case ActionEscalate:
		return gobellim.EventKind("detect.escalated")
	default:
		return gobellim.EventKind("detect.denied")
	}
}

func (p *Processor) fail(ctx context.Context, principal gobellim.Principal, ruleIDs []string, class string, err error) (Inspection, error) {
	p.emit(ctx, principal, gobellim.EventKind("detect.failed"), ActionNone, ruleIDs, class)
	return Inspection{}, err
}

func (p *Processor) emit(ctx context.Context, principal gobellim.Principal, kind gobellim.EventKind, action Action, ruleIDs []string, errClass string) {
	if p == nil || p.sink == nil {
		return
	}
	actionName := ""
	if action != ActionNone {
		actionName = action.String()
	}
	p.sink.Emit(ctx, gobellim.Event{
		Kind:        kind,
		Time:        time.Now(),
		PrincipalID: principal.UserID,
		Tenant:      principal.Tenant,
		Action:      actionName,
		RuleIDs:     append([]string(nil), ruleIDs...),
		Integrity:   gobellim.Untrusted,
		Error:       errClass,
	})
}

func appendRuleIDs(dst []string, seen map[string]struct{}, ids []string) []string {
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		dst = append(dst, id)
	}
	return dst
}

func composeMappings(prev, next *Mapping) (*Mapping, error) {
	if prev == nil {
		if next == nil {
			return nil, nil
		}
		return next, nil
	}
	if next == nil {
		return prev, nil
	}
	composed := &Mapping{values: make(map[string]string, prev.Len()+next.Len())}
	for k, v := range prev.values {
		composed.values[k] = v
	}
	for k, v := range next.values {
		if _, clash := composed.values[k]; clash {
			return nil, fmt.Errorf("detect: placeholder %q collides between masking stages", k)
		}
		composed.values[k] = prev.Restore(v)
	}
	return composed, nil
}
