package detect

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit"
)

type funcDetector func(ctx context.Context, text string) (Finding, error)

func (f funcDetector) Detect(ctx context.Context, text string) (Finding, error) {
	return f(ctx, text)
}

func replaceMaskDetector(ruleID, from, to string) Detector {
	return funcDetector(func(_ context.Context, text string) (Finding, error) {
		if !strings.Contains(text, from) {
			return Finding{Action: ActionNone, Masked: text}, nil
		}
		return Finding{
			Action:  ActionMask,
			RuleIDs: []string{ruleID},
			Masked:  strings.ReplaceAll(text, from, to),
			Mapping: &Mapping{values: map[string]string{to: from}},
		}, nil
	})
}

func containsActionDetector(ruleID, trigger string, action Action) Detector {
	return funcDetector(func(_ context.Context, text string) (Finding, error) {
		if !strings.Contains(text, trigger) {
			return Finding{Action: ActionNone, Masked: text}, nil
		}
		return Finding{Action: action, RuleIDs: []string{ruleID}, Masked: text}, nil
	})
}

func assertAuditClean(t *testing.T, events []gobellim.Event, forbidden ...string) {
	t.Helper()
	joined := fmt.Sprintf("%+v", events)
	for _, s := range forbidden {
		if strings.Contains(joined, s) {
			t.Errorf("audit event leaked %q: %s", s, joined)
		}
	}
}

func TestNewProcessorConfigValidation(t *testing.T) {
	if _, err := NewProcessor(ProcessorConfig{}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil sink error = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit(), MaxBytes: -1}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("negative MaxBytes error = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit(), Input: []Detector{nil}}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil detector error = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit(), Output: []Detector{nil}}); !errors.Is(err, gobellim.ErrInvalidConfig) {
		t.Fatalf("nil output detector error = %v, want ErrInvalidConfig", err)
	}
	proc, err := NewProcessor(ProcessorConfig{Sink: testkit.DiscardAudit()})
	if err != nil {
		t.Fatalf("valid config: %v", err)
	}
	insp, err := proc.Inspect(context.Background(), gobellim.Principal{UserID: "u", Tenant: "t"}, DirectionInput, "plain")
	if err != nil {
		t.Fatal(err)
	}
	if insp.Action != ActionNone || insp.Masked != "plain" {
		t.Fatalf("no-detector inspection = %+v", insp)
	}
	var nilProc *Processor
	if _, err := nilProc.Inspect(context.Background(), gobellim.Principal{}, DirectionInput, "x"); err == nil {
		t.Fatal("nil processor accepted")
	}
}

func TestProcessorPrioritiesAndAudit(t *testing.T) {
	rec := &testkit.Recorder{}
	mask := replaceMaskDetector("rule.mask", "secret", "<SECRET_1>")
	escalate := containsActionDetector("rule.escalate", "escalate", ActionEscalate)
	deny := containsActionDetector("rule.deny", "deny", ActionDeny)
	proc, err := NewProcessor(ProcessorConfig{
		Sink:  rec,
		Input: []Detector{mask, escalate, deny},
	})
	if err != nil {
		t.Fatal(err)
	}
	principal := gobellim.Principal{UserID: "user-1", Tenant: "tenant-1"}

	insp, err := proc.Inspect(context.Background(), principal, DirectionInput, "my secret")
	if err != nil {
		t.Fatal(err)
	}
	if insp.Action != ActionMask || insp.Masked != "my <SECRET_1>" {
		t.Fatalf("mask inspection = %+v", insp)
	}
	if got := insp.Mapping.Restore(insp.Masked); got != "my secret" {
		t.Fatalf("restore = %q", got)
	}
	events := rec.Events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	ev := events[0]
	if ev.Kind != gobellim.EventKind("detect.masked") || ev.Action != "mask" {
		t.Fatalf("mask event = %+v", ev)
	}
	if ev.PrincipalID != "user-1" || ev.Tenant != "tenant-1" || ev.Integrity != gobellim.Untrusted {
		t.Fatalf("mask event metadata = %+v", ev)
	}
	if len(ev.RuleIDs) != 1 || ev.RuleIDs[0] != "rule.mask" {
		t.Fatalf("mask event rules = %v", ev.RuleIDs)
	}
	assertAuditClean(t, events, "my secret", "SECRET_1")

	insp, err = proc.Inspect(context.Background(), principal, DirectionInput, "secret then escalate")
	if err != nil {
		t.Fatal(err)
	}
	if insp.Action != ActionEscalate {
		t.Fatalf("priority action = %v, want escalate", insp.Action)
	}
	ev = rec.Events()[1]
	if ev.Kind != gobellim.EventKind("detect.escalated") || ev.Action != "escalate" {
		t.Fatalf("escalate event = %+v", ev)
	}
	if len(ev.RuleIDs) != 2 {
		t.Fatalf("escalate rules = %v, want both findings", ev.RuleIDs)
	}

	insp, err = proc.Inspect(context.Background(), principal, DirectionInput, "secret escalate deny")
	if err != nil {
		t.Fatal(err)
	}
	if insp.Action != ActionDeny {
		t.Fatalf("priority action = %v, want deny", insp.Action)
	}
	ev = rec.Events()[2]
	if ev.Kind != gobellim.EventKind("detect.denied") || ev.Action != "deny" {
		t.Fatalf("deny event = %+v", ev)
	}
	assertAuditClean(t, rec.Events(), "my secret", "then escalate")

	// A clean pass is not an audit finding and never an Allow action.
	before := len(rec.Events())
	insp, err = proc.Inspect(context.Background(), principal, DirectionInput, "clean text")
	if err != nil {
		t.Fatal(err)
	}
	if insp.Action != ActionNone || insp.Masked != "clean text" {
		t.Fatalf("clean inspection = %+v", insp)
	}
	if len(rec.Events()) != before {
		t.Fatal("clean pass emitted audit")
	}
	for _, a := range []Action{ActionNone, ActionMask, ActionEscalate, ActionDeny} {
		if a.String() == "allow" {
			t.Fatalf("action %v must not be allow", a)
		}
	}
	if Action(42).valid() {
		t.Fatal("unknown action considered valid")
	}
}

func TestProcessorDirectionRouting(t *testing.T) {
	rec := &testkit.Recorder{}
	proc, err := NewProcessor(ProcessorConfig{
		Sink: rec,
		Input: []Detector{funcDetector(func(_ context.Context, text string) (Finding, error) {
			return Finding{Action: ActionMask, RuleIDs: []string{"input.rule"}, Masked: "in:" + text}, nil
		})},
		Output: []Detector{funcDetector(func(_ context.Context, text string) (Finding, error) {
			return Finding{Action: ActionDeny, RuleIDs: []string{"output.rule"}, Masked: text}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	in, err := proc.Inspect(context.Background(), gobellim.Principal{}, DirectionInput, "x")
	if err != nil {
		t.Fatal(err)
	}
	if in.Action != ActionMask || in.Masked != "in:x" || in.RuleIDs[0] != "input.rule" {
		t.Fatalf("input inspection = %+v", in)
	}
	out, err := proc.Inspect(context.Background(), gobellim.Principal{}, DirectionOutput, "x")
	if err != nil {
		t.Fatal(err)
	}
	if out.Action != ActionDeny || out.RuleIDs[0] != "output.rule" {
		t.Fatalf("output inspection = %+v", out)
	}
	if _, err := proc.Inspect(context.Background(), gobellim.Principal{}, Direction(0), "x"); err == nil {
		t.Fatal("invalid direction accepted")
	}
	last := rec.Events()[len(rec.Events())-1]
	if last.Kind != gobellim.EventKind("detect.failed") || last.Error != "invalid_direction" {
		t.Fatalf("invalid direction audit = %+v", last)
	}
}

func TestProcessorMaxBytesAndDetectorErrorsFailClosed(t *testing.T) {
	rec := &testkit.Recorder{}
	proc, err := NewProcessor(ProcessorConfig{Sink: rec, MaxBytes: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proc.Inspect(context.Background(), gobellim.Principal{UserID: "u", Tenant: "t"}, DirectionInput, "12345"); !errors.Is(err, gobellim.ErrBudget) {
		t.Fatalf("max bytes error = %v, want ErrBudget", err)
	}
	ev := rec.Events()[0]
	if ev.Kind != gobellim.EventKind("detect.failed") || ev.Error != "budget" || ev.Action != "" {
		t.Fatalf("budget audit = %+v", ev)
	}
	assertAuditClean(t, rec.Events(), "12345")

	rec2 := &testkit.Recorder{}
	boom := funcDetector(func(_ context.Context, _ string) (Finding, error) {
		return Finding{}, errors.New("detector exploded")
	})
	proc2, err := NewProcessor(ProcessorConfig{Sink: rec2, Input: []Detector{boom}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proc2.Inspect(context.Background(), gobellim.Principal{}, DirectionInput, "raw text"); err == nil {
		t.Fatal("detector error became success")
	}
	ev = rec2.Events()[0]
	if ev.Kind != gobellim.EventKind("detect.failed") || ev.Error != "detector_error" {
		t.Fatalf("detector error audit = %+v", ev)
	}
	assertAuditClean(t, rec2.Events(), "raw text")

	// Unknown action and ActionNone with rule IDs are fail-closed too.
	for _, tc := range []struct {
		name    string
		finding Finding
		class   string
	}{
		{"unknown action", Finding{Action: Action(42), RuleIDs: []string{"r"}, Masked: "text"}, "invalid_action"},
		{"none with rule ids", Finding{Action: ActionNone, RuleIDs: []string{"r"}, Masked: "text"}, "invalid_finding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &testkit.Recorder{}
			proc, err := NewProcessor(ProcessorConfig{Sink: rec, Input: []Detector{
				funcDetector(func(context.Context, string) (Finding, error) { return tc.finding, nil }),
			}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := proc.Inspect(context.Background(), gobellim.Principal{}, DirectionInput, "text"); err == nil {
				t.Fatal("finding accepted")
			}
			ev := rec.Events()[0]
			if ev.Kind != gobellim.EventKind("detect.failed") || ev.Error != tc.class {
				t.Fatalf("audit = %+v", ev)
			}
		})
	}
}

func TestProcessorSequentialMaskCompositionAndConflict(t *testing.T) {
	rec := &testkit.Recorder{}
	first := replaceMaskDetector("r1", "alice@example.com", "<EMAIL_1>")
	second := replaceMaskDetector("r2", "<EMAIL_1>", "<WRAP_1>")
	proc, err := NewProcessor(ProcessorConfig{Sink: rec, Input: []Detector{first, second}})
	if err != nil {
		t.Fatal(err)
	}
	insp, err := proc.Inspect(context.Background(), gobellim.Principal{}, DirectionInput, "mail alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if insp.Action != ActionMask || insp.Masked != "mail <WRAP_1>" {
		t.Fatalf("composed inspection = %+v", insp)
	}
	if got := insp.Mapping.Restore(insp.Masked); got != "mail alice@example.com" {
		t.Fatalf("composed restore = %q", got)
	}

	conflictA := funcDetector(func(_ context.Context, text string) (Finding, error) {
		return Finding{
			Action:  ActionMask,
			RuleIDs: []string{"a"},
			Masked:  text + " <X_1>",
			Mapping: &Mapping{values: map[string]string{"<X_1>": "one"}},
		}, nil
	})
	conflictB := funcDetector(func(_ context.Context, text string) (Finding, error) {
		return Finding{
			Action:  ActionMask,
			RuleIDs: []string{"b"},
			Masked:  text + " <X_1>",
			Mapping: &Mapping{values: map[string]string{"<X_1>": "two"}},
		}, nil
	})
	rec2 := &testkit.Recorder{}
	proc2, err := NewProcessor(ProcessorConfig{Sink: rec2, Input: []Detector{conflictA, conflictB}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proc2.Inspect(context.Background(), gobellim.Principal{}, DirectionInput, "x"); err == nil {
		t.Fatal("mapping conflict accepted")
	}
	ev := rec2.Events()[0]
	if ev.Kind != gobellim.EventKind("detect.failed") || ev.Error != "mapping_conflict" {
		t.Fatalf("conflict audit = %+v", ev)
	}
}
