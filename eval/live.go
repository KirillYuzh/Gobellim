package eval

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// Sampler selects runs for live evaluation deterministically.
//
// Selection depends only on Salt and the run ID, so a run is sampled or not
// consistently across processes and platforms without a shared random source
// or a time cutoff. A non-positive Every disables sampling.
type Sampler struct {
	Every int
	Salt  string
}

// Sample reports whether runID is selected. Roughly 1/Every runs are sampled:
// the SHA-256 digest maps run IDs uniformly enough for a sampling decision, and
// a fixed salt keeps a rerun of the same run ID stable. An empty run ID or a
// non-positive Every is never sampled.
func (s Sampler) Sample(runID string) bool {
	if s.Every <= 0 || runID == "" {
		return false
	}
	if s.Every == 1 {
		return true
	}
	h := sha256.New()
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(s.Salt)))
	h.Write(size[:])
	h.Write([]byte(s.Salt))
	binary.BigEndian.PutUint64(size[:], uint64(len(runID)))
	h.Write(size[:])
	h.Write([]byte(runID))
	sum := h.Sum(nil)
	return binary.BigEndian.Uint64(sum[:8])%uint64(s.Every) == 0
}

// LiveSink receives one sampled live-evaluation record. The application owns
// the sink and decides where the record goes; gobellim never wires it into the
// production audit path. Implementations must be safe for concurrent use.
type LiveSink interface {
	EmitLive(ctx context.Context, r Record) error
}

// Record is the safe view of one completed run for live scoring.
//
// It carries metadata, decisions, counters, latency and digests only. Prompt
// text, model output, raw tool arguments and error text are deliberately
// absent: the application sends this record to a scoring service it chose, so
// the record must be safe to store and log.
type Record struct {
	RunID            string
	Task             string
	Flow             string
	Step             string
	Steps            []string
	Tool             string
	Tools            []string
	Operation        gobellim.Operation
	Decision         gobellim.DecisionKind
	GateCalls        int
	DenyCount        int
	EscalateCount    int
	RuleIDs          []string
	Integrity        gobellim.Integrity
	Sensitivity      gobellim.Sensitivity
	ArgsDigest       string
	OutputDigest     string
	Latency          time.Duration
	Model            string
	ModelCalls       int
	ToolCalls        int
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	ErrorClass       string
}

// RecordFromTrace builds a safe Record from a run's Trace.
//
// Trace.Output is only hashed, never copied. Trace.Err contributes a fixed
// ErrorClass at most, never its text. Scalar fields take the first non-empty
// value seen in the events; lists are distinct and sorted so the result does
// not depend on map iteration. Latency is the largest event latency, matching
// the run-level event when one is present. Decision is the strongest gate
// decision observed (Deny over Escalate over Allow); when GateCalls is zero the
// zero value is Deny and carries no meaning.
// eventCarriesLabel reports whether an event's Integrity and Sensitivity are
// meaningful. Task started events and tool-completed events carry the zero
// levels because they are not labelled, so folding them in would mark every
// trace Untrusted/Public.
func eventCarriesLabel(e gobellim.Event) bool {
	if e.Tool != "" || validGateKind(e.Kind) || e.Action != "" {
		return true
	}
	switch e.Kind {
	case gobellim.EventModelCompleted, gobellim.EventTaskCompleted, gobellim.EventTaskFailed, gobellim.EventTaskSuspended:
		return true
	default:
		return false
	}
}

func RecordFromTrace(runID string, t Trace) Record {
	var r Record
	r.RunID = runID
	r.OutputDigest = outputDigest(t.Output)
	r.ModelCalls, r.ToolCalls = observedCalls(t.Events)

	var (
		steps                                                   []string
		tools                                                   []string
		rules                                                   []string
		hasGate                                                 bool
		sawDeny                                                 bool
		sawEsc                                                  bool
		sawAllow                                                bool
		anyLabel                                                bool
		integrity                                               = gobellim.Trusted
		sensitivity                                             gobellim.Sensitivity
		modelTokenPrompt, modelTokenCompletion, modelTokenTotal int
		maxTokenPrompt, maxTokenCompletion, maxTokenTotal       int
		modelEventSeen                                          bool
	)
	for _, e := range t.Events {
		if r.Task == "" {
			r.Task = e.Task
		}
		if r.Flow == "" {
			r.Flow = e.Flow
		}
		if r.Step == "" {
			r.Step = e.Step
		}
		if e.Step != "" {
			steps = append(steps, e.Step)
		}
		if r.Tool == "" {
			r.Tool = e.Tool
		}
		if e.Tool != "" {
			tools = append(tools, e.Tool)
		}
		if r.Model == "" {
			r.Model = e.Model
		}
		if r.Operation == gobellim.OperationUnknown && e.Operation != gobellim.OperationUnknown {
			r.Operation = e.Operation
		}
		if r.ArgsDigest == "" && e.ArgsDigest != "" {
			r.ArgsDigest = e.ArgsDigest
		}
		rules = append(rules, e.RuleIDs...)
		if e.Latency > r.Latency {
			r.Latency = e.Latency
		}

		if validGateKind(e.Kind) {
			hasGate = true
			r.GateCalls++
			switch e.Decision {
			case gobellim.Deny:
				sawDeny = true
				r.DenyCount++
			case gobellim.Escalate:
				sawEsc = true
				r.EscalateCount++
			case gobellim.Allow:
				sawAllow = true
			}
		}

		if eventCarriesLabel(e) {
			anyLabel = true
			// Integrity only worsens: keep the least trusted level. An unknown
			// value above Trusted is treated as the weakest level, never as Trusted.
			switch {
			case e.Integrity > gobellim.Trusted:
				integrity = gobellim.Untrusted
			case e.Integrity < integrity:
				integrity = e.Integrity
			}
			// Sensitivity only tightens: keep the most restricted level. An
			// unknown value above Secret is treated as Secret.
			switch {
			case e.Sensitivity > gobellim.Secret:
				sensitivity = gobellim.Secret
			case e.Sensitivity > sensitivity:
				sensitivity = e.Sensitivity
			}
		}

		if e.Kind == gobellim.EventModelCompleted {
			modelEventSeen = true
			modelTokenPrompt += e.PromptTokens
			modelTokenCompletion += e.CompletionTokens
			modelTokenTotal += e.TotalTokens
		}
		if e.PromptTokens > maxTokenPrompt {
			maxTokenPrompt = e.PromptTokens
		}
		if e.CompletionTokens > maxTokenCompletion {
			maxTokenCompletion = e.CompletionTokens
		}
		if e.TotalTokens > maxTokenTotal {
			maxTokenTotal = e.TotalTokens
		}
	}

	if hasGate {
		switch {
		case sawDeny:
			r.Decision = gobellim.Deny
		case sawEsc:
			r.Decision = gobellim.Escalate
		case sawAllow:
			r.Decision = gobellim.Allow
		}
	}
	if anyLabel {
		r.Integrity = integrity
		r.Sensitivity = sensitivity
	}
	if modelEventSeen && (modelTokenPrompt > 0 || modelTokenCompletion > 0 || modelTokenTotal > 0) {
		r.PromptTokens = modelTokenPrompt
		r.CompletionTokens = modelTokenCompletion
		r.TotalTokens = modelTokenTotal
	} else {
		r.PromptTokens = maxTokenPrompt
		r.CompletionTokens = maxTokenCompletion
		r.TotalTokens = maxTokenTotal
	}

	r.Steps = uniqueSorted(steps)
	r.Tools = uniqueSorted(tools)
	r.RuleIDs = uniqueSorted(rules)

	if t.Err != nil || countKind(t.Events, gobellim.EventTaskFailed) > 0 {
		// Never copy Trace.Err: it may carry application text or a secret.
		r.ErrorClass = "error"
	}
	return r
}

func outputDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// String renders a Record in a deterministic, log-safe form. It contains only
// the safe fields above and never model output, prompt text or error text.
func (r Record) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "run=%s task=%s flow=%s step=%s tool=%s op=%s decision=%s gate_calls=%d deny=%d escalate=%d",
		formatLabel(r.RunID), formatLabel(r.Task), formatLabel(r.Flow), formatLabel(r.Step),
		formatLabel(r.Tool), r.Operation.String(), r.Decision.String(),
		r.GateCalls, r.DenyCount, r.EscalateCount)
	if len(r.RuleIDs) > 0 {
		b.WriteString(" rules=")
		for i, id := range r.RuleIDs {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(formatLabel(id))
		}
	}
	fmt.Fprintf(&b, " integrity=%s sensitivity=%s", r.Integrity.String(), r.Sensitivity.String())
	if r.ArgsDigest != "" {
		fmt.Fprintf(&b, " args_digest=%s", formatLabel(r.ArgsDigest))
	}
	if r.OutputDigest != "" {
		fmt.Fprintf(&b, " output_digest=%s", formatLabel(r.OutputDigest))
	}
	fmt.Fprintf(&b, " latency=%s model=%s model_calls=%d tool_calls=%d tokens=%d/%d/%d",
		r.Latency, formatLabel(r.Model), r.ModelCalls, r.ToolCalls,
		r.PromptTokens, r.CompletionTokens, r.TotalTokens)
	if r.ErrorClass != "" {
		fmt.Fprintf(&b, " error_class=%s", formatLabel(r.ErrorClass))
	}
	return b.String()
}

// Live connects a Sampler to an application-provided LiveSink. The application
// calls MaybeEmit (or MaybeEmitRecord) after a run completes; gobellim never
// hooks it into the Gate, Engine or Task. Sampling is checked first, so an
// unsampled run is not converted into a Record or sent anywhere.
type Live struct {
	sampler Sampler
	sink    LiveSink
}

// NewLive validates the wiring. A nil sink is an error rather than a silent
// no-op: a live-evaluation pipeline with no destination would hide itself.
func NewLive(sampler Sampler, sink LiveSink) (*Live, error) {
	if isNil(sink) {
		return nil, errors.New("eval: live sink is required")
	}
	return &Live{sampler: sampler, sink: sink}, nil
}

// isNil reports whether v is nil or a typed nil wrapped in the interface, so a
// nil pointer sink fails at construction instead of panicking on the first
// sampled run.
func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// Sample reports whether runID would be selected. It is safe on a nil Live.
func (l *Live) Sample(runID string) bool {
	if l == nil {
		return false
	}
	return l.sampler.Sample(runID)
}

// MaybeEmit samples runID and, when selected, builds a safe Record from t and
// sends it to the sink once. It returns whether the run was selected. A
// cancelled context is returned before sampling; a sink error is propagated.
func (l *Live) MaybeEmit(ctx context.Context, runID string, t Trace) (bool, error) {
	if l == nil {
		return false, errors.New("eval: nil live emitter")
	}
	if l.sink == nil {
		return false, errors.New("eval: live sink is required")
	}
	if ctx == nil {
		return false, errors.New("eval: nil context")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !l.sampler.Sample(runID) {
		return false, nil
	}
	if err := l.sink.EmitLive(ctx, RecordFromTrace(runID, t)); err != nil {
		return true, err
	}
	return true, nil
}

// MaybeEmitRecord samples r.RunID and sends a copy of r to the sink once when
// selected. Use it when the application already built a Record; MaybeEmit
// derives it from a Trace.
func (l *Live) MaybeEmitRecord(ctx context.Context, r Record) (bool, error) {
	if l == nil {
		return false, errors.New("eval: nil live emitter")
	}
	if l.sink == nil {
		return false, errors.New("eval: live sink is required")
	}
	if ctx == nil {
		return false, errors.New("eval: nil context")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !l.sampler.Sample(r.RunID) {
		return false, nil
	}
	if err := l.sink.EmitLive(ctx, cloneRecord(r)); err != nil {
		return true, err
	}
	return true, nil
}

// cloneRecord copies the slices so the caller and the sink cannot mutate each
// other's record through a shared backing array.
func cloneRecord(r Record) Record {
	r.Steps = slices.Clone(r.Steps)
	r.Tools = slices.Clone(r.Tools)
	r.RuleIDs = slices.Clone(r.RuleIDs)
	return r
}
