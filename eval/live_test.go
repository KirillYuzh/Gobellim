package eval_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/eval"
	"github.com/KirillYuzh/Gobellim/testkit"
)

func TestSamplerDeterministic(t *testing.T) {
	s := eval.Sampler{Every: 4, Salt: "stable-salt"}
	runID := "run-42"
	want := s.Sample(runID)
	for i := 0; i < 100; i++ {
		if got := s.Sample(runID); got != want {
			t.Fatalf("Sample(%q) changed across calls: got %v want %v", runID, got, want)
		}
	}
}

func TestSamplerBounds(t *testing.T) {
	if !(eval.Sampler{Every: 1}).Sample("run-1") {
		t.Fatal("Every=1 must sample every non-empty run ID")
	}
	if (eval.Sampler{Every: 1}).Sample("") {
		t.Fatal("empty run ID must not be sampled")
	}
	for _, every := range []int{0, -1, -100} {
		if (eval.Sampler{Every: every, Salt: "s"}).Sample("run-1") {
			t.Fatalf("Every=%d must not sample", every)
		}
	}
	if (eval.Sampler{Every: 4, Salt: "s"}).Sample("") {
		t.Fatal("empty run ID must not be sampled even when Every>0")
	}

	const n = 10000
	s := eval.Sampler{Every: 4, Salt: "dist"}
	hits := 0
	for i := 0; i < n; i++ {
		if s.Sample(fmt.Sprintf("run-%d", i)) {
			hits++
		}
	}
	// Expected 2500; bounds are >10 standard deviations away.
	if hits < 2200 || hits > 2800 {
		t.Fatalf("Every=4 selected %d of %d, want roughly 2500", hits, n)
	}
}

func TestSamplerSaltChangesSelection(t *testing.T) {
	a := eval.Sampler{Every: 2, Salt: "salt-a"}
	b := eval.Sampler{Every: 2, Salt: "salt-b"}
	differ := 0
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("run-%d", i)
		if a.Sample(id) != b.Sample(id) {
			differ++
		}
	}
	if differ == 0 {
		t.Fatal("changing Salt did not change selection")
	}
}

func TestRecordFromTraceIsSafeAndAggregates(t *testing.T) {
	const (
		secretOutput = "SECRET-PROMPT-OUTPUT-123"
		secretErr    = "SECRET-ERROR-TEXT-456"
		argsDigest   = "sha256:args-safe"
	)
	outputDigest := sha256.Sum256([]byte(secretOutput))
	wantDigest := hex.EncodeToString(outputDigest[:])

	trace := eval.Trace{
		Output: secretOutput,
		Err:    errors.New(secretErr),
		Events: []gobellim.Event{
			{
				Kind: gobellim.EventTaskStarted, RunID: "run-7", Task: "triage", Flow: "invoice",
				Time: time.Unix(100, 0),
			},
			{
				Kind: gobellim.EventModelCompleted, RunID: "run-7", Task: "triage",
				Model: "fake-model", ModelCalls: 2, ToolCalls: 1,
				PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15,
				Latency: 20 * time.Millisecond,
			},
			{
				Kind: gobellim.EventGateEscalated, RunID: "run-7", Task: "triage", Step: "step-a",
				Tool: "send_mail", Operation: gobellim.OperationSend, Decision: gobellim.Escalate,
				RuleIDs: []string{"rule-b", "rule-a"}, ArgsDigest: argsDigest,
				Integrity: gobellim.Untrusted, Sensitivity: gobellim.Internal,
				Latency: 5 * time.Millisecond,
			},
			{
				Kind: gobellim.EventGateDenied, RunID: "run-7", Task: "triage", Step: "step-b",
				Tool: "send_mail", Operation: gobellim.OperationSend, Decision: gobellim.Deny,
				RuleIDs:   []string{"rule-a", "rule-c"},
				Integrity: gobellim.Derived, Sensitivity: gobellim.Secret,
				Latency: 7 * time.Millisecond,
			},
			{
				Kind: gobellim.EventToolCompleted, RunID: "run-7", Task: "triage",
				Tool: "send_mail", Operation: gobellim.OperationSend,
				Latency: 30 * time.Millisecond,
			},
			{
				Kind: gobellim.EventTaskFailed, RunID: "run-7", Task: "triage",
				Latency: 50 * time.Millisecond, Error: "tool-failed",
			},
		},
	}

	r := eval.RecordFromTrace("run-7", trace)
	if r.RunID != "run-7" || r.Task != "triage" || r.Flow != "invoice" {
		t.Fatalf("unexpected run metadata: %+v", r)
	}
	if r.Step != "step-a" {
		t.Fatalf("Step = %q, want step-a", r.Step)
	}
	if len(r.Steps) != 2 || r.Steps[0] != "step-a" || r.Steps[1] != "step-b" {
		t.Fatalf("Steps = %v, want [step-a step-b]", r.Steps)
	}
	if r.Tool != "send_mail" || len(r.Tools) != 1 || r.Tools[0] != "send_mail" {
		t.Fatalf("Tool/Tools = %q/%v", r.Tool, r.Tools)
	}
	if r.Operation != gobellim.OperationSend {
		t.Fatalf("Operation = %s", r.Operation)
	}
	if r.Decision != gobellim.Deny {
		t.Fatalf("Decision = %s, want deny", r.Decision)
	}
	if r.GateCalls != 2 || r.DenyCount != 1 || r.EscalateCount != 1 {
		t.Fatalf("gate counts = calls=%d deny=%d escalate=%d", r.GateCalls, r.DenyCount, r.EscalateCount)
	}
	wantRules := []string{"rule-a", "rule-b", "rule-c"}
	if len(r.RuleIDs) != len(wantRules) {
		t.Fatalf("RuleIDs = %v, want %v", r.RuleIDs, wantRules)
	}
	for i := range wantRules {
		if r.RuleIDs[i] != wantRules[i] {
			t.Fatalf("RuleIDs = %v, want %v", r.RuleIDs, wantRules)
		}
	}
	if r.Integrity != gobellim.Untrusted {
		t.Fatalf("Integrity = %s, want untrusted (worst)", r.Integrity)
	}
	if r.Sensitivity != gobellim.Secret {
		t.Fatalf("Sensitivity = %s, want secret (max)", r.Sensitivity)
	}
	if r.ArgsDigest != argsDigest {
		t.Fatalf("ArgsDigest = %q, want %q", r.ArgsDigest, argsDigest)
	}
	if r.OutputDigest != wantDigest {
		t.Fatalf("OutputDigest = %q, want %q", r.OutputDigest, wantDigest)
	}
	if r.Latency != 50*time.Millisecond {
		t.Fatalf("Latency = %s, want 50ms", r.Latency)
	}
	if r.Model != "fake-model" {
		t.Fatalf("Model = %q", r.Model)
	}
	if r.ModelCalls != 2 || r.ToolCalls != 1 {
		t.Fatalf("calls = model:%d tool:%d", r.ModelCalls, r.ToolCalls)
	}
	if r.PromptTokens != 10 || r.CompletionTokens != 5 || r.TotalTokens != 15 {
		t.Fatalf("tokens = %d/%d/%d", r.PromptTokens, r.CompletionTokens, r.TotalTokens)
	}
	if r.ErrorClass != "error" {
		t.Fatalf("ErrorClass = %q, want error", r.ErrorClass)
	}

	haystack := fmt.Sprintf("%+v", r) + "\n" + r.String()
	for _, secret := range []string{secretOutput, secretErr} {
		if strings.Contains(haystack, secret) {
			t.Fatalf("Record leaked secret %q: %s", secret, haystack)
		}
	}
	if !strings.Contains(r.String(), wantDigest) {
		t.Fatalf("String() must include the output digest: %s", r.String())
	}
	if !strings.Contains(r.String(), "decision=deny") {
		t.Fatalf("String() must include decision: %s", r.String())
	}
}

func TestRecordFromTraceNoError(t *testing.T) {
	r := eval.RecordFromTrace("run-ok", eval.Trace{
		Output: "hello",
		Events: []gobellim.Event{{
			Kind: gobellim.EventGateAllowed, Decision: gobellim.Allow, RuleIDs: []string{"ok"},
			Integrity: gobellim.Trusted, Sensitivity: gobellim.Public,
		}},
	})
	if r.ErrorClass != "" {
		t.Fatalf("ErrorClass = %q, want empty", r.ErrorClass)
	}
	if r.Decision != gobellim.Allow || r.GateCalls != 1 || r.DenyCount != 0 || r.EscalateCount != 0 {
		t.Fatalf("unexpected decision aggregation: %+v", r)
	}
	if r.Integrity != gobellim.Trusted || r.Sensitivity != gobellim.Public {
		t.Fatalf("unexpected labels: %s/%s", r.Integrity, r.Sensitivity)
	}
	sum := sha256.Sum256([]byte("hello"))
	if r.OutputDigest != hex.EncodeToString(sum[:]) {
		t.Fatalf("OutputDigest mismatch: %s", r.OutputDigest)
	}
}

type liveSink struct {
	mu    sync.Mutex
	recs  []eval.Record
	err   error
	calls int
}

func (s *liveSink) EmitLive(_ context.Context, r eval.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return s.err
	}
	s.recs = append(s.recs, r)
	return nil
}

func TestLiveEmission(t *testing.T) {
	ctx := context.Background()
	trace := eval.Trace{Output: "safe-output", Events: []gobellim.Event{{
		Kind: gobellim.EventTaskCompleted, RunID: "run-1", Task: "task",
	}}}

	if _, err := eval.NewLive(eval.Sampler{Every: 1}, nil); err == nil {
		t.Fatal("NewLive with nil sink must fail")
	}

	var nilLive *eval.Live
	if _, err := nilLive.MaybeEmit(ctx, "run-1", trace); err == nil {
		t.Fatal("MaybeEmit on nil Live must return an error")
	}
	if _, err := nilLive.MaybeEmitRecord(ctx, eval.Record{}); err == nil {
		t.Fatal("MaybeEmitRecord on nil Live must return an error")
	}

	sink := &liveSink{}
	live, err := eval.NewLive(eval.Sampler{Every: 1}, sink)
	if err != nil {
		t.Fatalf("NewLive: %v", err)
	}
	sampled, err := live.MaybeEmit(ctx, "run-1", trace)
	if err != nil || !sampled {
		t.Fatalf("MaybeEmit = %v, %v; want true, nil", sampled, err)
	}
	if sink.calls != 1 || len(sink.recs) != 1 {
		t.Fatalf("sink calls = %d, recs = %d; want 1", sink.calls, len(sink.recs))
	}
	if sink.recs[0].RunID != "run-1" || sink.recs[0].Task != "task" {
		t.Fatalf("unexpected record: %+v", sink.recs[0])
	}

	unsampled, err := eval.NewLive(eval.Sampler{Every: 0}, sink)
	if err != nil {
		t.Fatalf("NewLive: %v", err)
	}
	if sampled, err := unsampled.MaybeEmit(ctx, "run-1", trace); err != nil || sampled {
		t.Fatalf("unsampled MaybeEmit = %v, %v; want false, nil", sampled, err)
	}
	if sink.calls != 1 {
		t.Fatalf("unsampled run reached sink: calls=%d", sink.calls)
	}

	sinkErr := errors.New("sink boom")
	sink.err = sinkErr
	sampled, err = live.MaybeEmit(ctx, "run-2", trace)
	if !sampled || !errors.Is(err, sinkErr) {
		t.Fatalf("sink error not propagated: sampled=%v err=%v", sampled, err)
	}
	if sink.calls != 2 {
		t.Fatalf("sink calls = %d, want 2", sink.calls)
	}
	sink.err = nil

	// Context cancellation is returned and the sink is not called.
	before := sink.calls
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if sampled, err := live.MaybeEmit(canceled, "run-3", trace); sampled || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled MaybeEmit = %v, %v; want false, context.Canceled", sampled, err)
	}
	if sink.calls != before {
		t.Fatalf("canceled call reached sink")
	}
}

func TestLiveConcurrent(t *testing.T) {
	sink := &liveSink{}
	live, err := eval.NewLive(eval.Sampler{Every: 1}, sink)
	if err != nil {
		t.Fatalf("NewLive: %v", err)
	}
	trace := eval.Trace{Output: "out"}
	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("run-%d", i)
			if rec := eval.RecordFromTrace(id, trace); rec.RunID != id {
				t.Errorf("RecordFromTrace %s = %q", id, rec.RunID)
			}
			if sampled, err := live.MaybeEmit(context.Background(), id, trace); err != nil || !sampled {
				t.Errorf("MaybeEmit %s = %v, %v", id, sampled, err)
			}
			if sampled, err := live.MaybeEmitRecord(context.Background(), eval.Record{RunID: id}); err != nil || !sampled {
				t.Errorf("MaybeEmitRecord %s = %v, %v", id, sampled, err)
			}
		}(i)
	}
	wg.Wait()
	if sink.calls != workers*2 {
		t.Fatalf("sink calls = %d, want %d", sink.calls, workers*2)
	}
}

func TestSamplerDeterministicAcrossProcesses(t *testing.T) {
	// Golden decisions computed independently with SHA-256 over the
	// length-prefixed salt and run ID. A local map, clock or random source
	// would change these values.
	goldenEvery2 := []bool{true, false, true, false, false}
	for i, want := range goldenEvery2 {
		id := fmt.Sprintf("run-%d", i)
		if got := (eval.Sampler{Every: 2, Salt: "golden-salt"}).Sample(id); got != want {
			t.Fatalf("Every=2 Sample(%q) = %v, want %v", id, got, want)
		}
	}
	if !(eval.Sampler{Every: 4, Salt: "golden-salt"}).Sample("run-7") {
		t.Fatal("Every=4 run-7 should be sampled")
	}
	if (eval.Sampler{Every: 4, Salt: "golden-salt"}).Sample("run-0") {
		t.Fatal("Every=4 run-0 should not be sampled")
	}
	if !(eval.Sampler{Every: 7, Salt: "golden-salt"}).Sample("run-5") {
		t.Fatal("Every=7 run-5 should be sampled")
	}

	salt := "stable-salt"
	for _, every := range []int{2, 3, 4, 17, 100} {
		s := eval.Sampler{Every: every, Salt: salt}
		for i := 0; i < 200; i++ {
			id := fmt.Sprintf("run-%d", i)
			want := referenceSampled(salt, id, every)
			if got := s.Sample(id); got != want {
				t.Fatalf("Every=%d Sample(%q) = %v, want %v", every, id, got, want)
			}
		}
	}
}

func referenceSampled(salt, runID string, every int) bool {
	if every <= 0 || runID == "" {
		return false
	}
	if every == 1 {
		return true
	}
	h := sha256.New()
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(salt)))
	h.Write(size[:])
	h.Write([]byte(salt))
	binary.BigEndian.PutUint64(size[:], uint64(len(runID)))
	h.Write(size[:])
	h.Write([]byte(runID))
	sum := h.Sum(nil)
	return binary.BigEndian.Uint64(sum[:8])%uint64(every) == 0
}

func TestSamplerSeparatesSaltAndRunID(t *testing.T) {
	// Concatenation without framing collides; even a single NUL separator
	// collides when the parts themselves can contain NUL.
	cases := []struct {
		name       string
		saltA, idA string
		saltB, idB string
	}{
		{"boundary", "ab", "c", "a", "bc"},
		{"nul", "a\x00b", "d", "a", "b\x00d"},
	}
	for _, tc := range cases {
		a := eval.Sampler{Salt: tc.saltA}
		b := eval.Sampler{Salt: tc.saltB}
		if !decisionsDiffer(a, tc.idA, b, tc.idB) {
			t.Fatalf("%s: %q+%q and %q+%q produced identical selections", tc.name, tc.saltA, tc.idA, tc.saltB, tc.idB)
		}
	}
}

func decisionsDiffer(a eval.Sampler, idA string, b eval.Sampler, idB string) bool {
	for every := 2; every <= 64; every++ {
		a.Every = every
		b.Every = every
		if a.Sample(idA) != b.Sample(idB) {
			return true
		}
	}
	return false
}

func TestSamplerUnicodeLargeAndEdgeEvery(t *testing.T) {
	unicodeIDs := []string{"заказ-1", "指令一", "🚀-run", "a\u0000b", strings.Repeat("x", 1<<16)}
	for _, id := range unicodeIDs {
		s := eval.Sampler{Every: 3, Salt: "соль"}
		want := referenceSampled(s.Salt, id, s.Every)
		if got := s.Sample(id); got != want {
			t.Fatalf("Sample(%q) = %v, want %v", id, got, want)
		}
		if again := s.Sample(id); again != want {
			t.Fatalf("Sample(%q) = %v on repeat, want %v", id, again, want)
		}
	}
	large := eval.Sampler{Every: int(^uint(0) >> 1), Salt: "large"}
	first := large.Sample("run-large")
	for i := 0; i < 10; i++ {
		if large.Sample("run-large") != first {
			t.Fatal("large Every is not stable")
		}
	}
	minInt := -int(^uint(0)>>1) - 1
	for _, every := range []int{0, -1, -100, minInt} {
		if (eval.Sampler{Every: every, Salt: "s"}).Sample("run-1") {
			t.Fatalf("Every=%d sampled a run", every)
		}
	}
	if !(eval.Sampler{Every: 1}).Sample("run-1") {
		t.Fatal("Every=1 must sample a non-empty run ID")
	}
}

func TestSamplerDistributionOverLargeIDs(t *testing.T) {
	const n = 50000
	s := eval.Sampler{Every: 5, Salt: "large-dist"}
	hits := 0
	for i := 0; i < n; i++ {
		if s.Sample(fmt.Sprintf("run-%d", i)) {
			hits++
		}
	}
	// Expected 10000; sigma ~89, so this window is >10 sigma wide.
	if hits < 9000 || hits > 11000 {
		t.Fatalf("Every=5 selected %d of %d, want roughly 10000", hits, n)
	}
}

func TestRecordFromTraceNeverCopiesSecrets(t *testing.T) {
	const secret = "SECRET-LIVE-VALUE-987"
	trace := eval.Trace{
		Output: "model output " + secret,
		Err:    errors.New("err with " + secret),
		Events: []gobellim.Event{
			{Kind: gobellim.EventTaskStarted, RunID: "r", Task: "t", Error: secret},
			{Kind: gobellim.EventToolCompleted, Tool: "tool", Error: secret},
			{Kind: gobellim.EventTaskFailed, RunID: "r", Task: "t", Error: secret},
		},
	}
	r := eval.RecordFromTrace("r", trace)
	if r.ErrorClass != "error" {
		t.Fatalf("ErrorClass = %q, want error", r.ErrorClass)
	}
	rendered := fmt.Sprintf("%+v", r) + "\n" + r.String()
	if strings.Contains(rendered, secret) {
		t.Fatalf("record leaked secret: %s", rendered)
	}
	sum := sha256.Sum256([]byte(trace.Output))
	if r.OutputDigest != hex.EncodeToString(sum[:]) {
		t.Fatalf("OutputDigest = %q", r.OutputDigest)
	}
	if r2 := eval.RecordFromTrace("r", trace); !reflect.DeepEqual(r, r2) || r.String() != r2.String() {
		t.Fatal("RecordFromTrace is not deterministic")
	}
}

func TestRecordFromTraceDecisionPrecedenceAndCounts(t *testing.T) {
	ev := func(kind gobellim.EventKind, decision gobellim.DecisionKind) gobellim.Event {
		return gobellim.Event{Kind: kind, Decision: decision}
	}
	cases := []struct {
		name            string
		events          []gobellim.Event
		want            gobellim.DecisionKind
		calls, den, esc int
	}{
		{"none", nil, gobellim.Deny, 0, 0, 0},
		{"allow", []gobellim.Event{ev(gobellim.EventGateAllowed, gobellim.Allow)}, gobellim.Allow, 1, 0, 0},
		{"allow twice", []gobellim.Event{ev(gobellim.EventGateAllowed, gobellim.Allow), ev(gobellim.EventGateAllowed, gobellim.Allow)}, gobellim.Allow, 2, 0, 0},
		{"escalate over allow", []gobellim.Event{ev(gobellim.EventGateAllowed, gobellim.Allow), ev(gobellim.EventGateEscalated, gobellim.Escalate)}, gobellim.Escalate, 2, 0, 1},
		{"deny over escalate", []gobellim.Event{ev(gobellim.EventGateDenied, gobellim.Deny), ev(gobellim.EventGateEscalated, gobellim.Escalate), ev(gobellim.EventGateAllowed, gobellim.Allow)}, gobellim.Deny, 3, 1, 1},
		{"counts", []gobellim.Event{ev(gobellim.EventGateDenied, gobellim.Deny), ev(gobellim.EventGateDenied, gobellim.Deny), ev(gobellim.EventGateEscalated, gobellim.Escalate), ev(gobellim.EventGateAllowed, gobellim.Allow)}, gobellim.Deny, 4, 2, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := eval.RecordFromTrace("run", eval.Trace{Events: tc.events})
			if r.Decision != tc.want || r.GateCalls != tc.calls || r.DenyCount != tc.den || r.EscalateCount != tc.esc {
				t.Fatalf("Decision=%s calls=%d deny=%d escalate=%d, want %s/%d/%d/%d", r.Decision, r.GateCalls, r.DenyCount, r.EscalateCount, tc.want, tc.calls, tc.den, tc.esc)
			}
		})
	}
}

func TestRecordFromTraceLabelAggregation(t *testing.T) {
	r := eval.RecordFromTrace("run", eval.Trace{Events: []gobellim.Event{
		{Kind: gobellim.EventGateAllowed, Tool: "a", Integrity: gobellim.Trusted, Sensitivity: gobellim.Public},
		{Kind: gobellim.EventGateEscalated, Tool: "a", Integrity: gobellim.Derived, Sensitivity: gobellim.Internal},
		{Kind: gobellim.EventToolCompleted, Tool: "a", Integrity: gobellim.Untrusted, Sensitivity: gobellim.Secret},
	}})
	if r.Integrity != gobellim.Untrusted || r.Sensitivity != gobellim.Secret {
		t.Fatalf("labels = %s/%s, want untrusted/secret", r.Integrity, r.Sensitivity)
	}

	invalid := eval.RecordFromTrace("run", eval.Trace{Events: []gobellim.Event{{
		Kind: gobellim.EventGateAllowed, Tool: "a",
		Integrity: gobellim.Integrity(200), Sensitivity: gobellim.Sensitivity(200),
	}}})
	if invalid.Integrity != gobellim.Untrusted || invalid.Sensitivity != gobellim.Secret {
		t.Fatalf("unknown labels = %s/%s, want untrusted/secret", invalid.Integrity, invalid.Sensitivity)
	}

	empty := eval.RecordFromTrace("run", eval.Trace{Events: []gobellim.Event{{Kind: gobellim.EventTaskCompleted}}})
	if empty.Integrity != gobellim.Untrusted || empty.Sensitivity != gobellim.Public {
		t.Fatalf("empty labels = %s/%s, want untrusted/public", empty.Integrity, empty.Sensitivity)
	}
}

func TestRecordFromTraceListsLatencyAndTokens(t *testing.T) {
	trace := eval.Trace{Events: []gobellim.Event{
		{
			Kind: gobellim.EventTaskStarted, Task: "t", Flow: "f", Step: "b", Tool: "z", Model: "m1",
			Operation: gobellim.OperationRead, ArgsDigest: "d1", RuleIDs: []string{"r2", "r1", "r2"},
			Latency: 5 * time.Millisecond,
		},
		{
			Kind: gobellim.EventModelCompleted, Model: "m2",
			PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15,
			ModelCalls: 1, ToolCalls: 1, Latency: 20 * time.Millisecond,
		},
		{
			Kind: gobellim.EventModelCompleted, Model: "m3",
			PromptTokens: 20, CompletionTokens: 7, TotalTokens: 27,
			ModelCalls: 2, ToolCalls: 2, Latency: 7 * time.Millisecond,
		},
		{
			Kind:         gobellim.EventTaskCompleted,
			PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42,
			ModelCalls: 2, ToolCalls: 2, Latency: 50 * time.Millisecond,
		},
		{
			Kind: gobellim.EventGateAllowed, Decision: gobellim.Allow, Step: "a", Tool: "y",
			Operation: gobellim.OperationWrite, RuleIDs: []string{"r3"}, ArgsDigest: "d2",
			Latency: 9 * time.Millisecond,
		},
	}}
	r := eval.RecordFromTrace("run", trace)
	if r.Task != "t" || r.Flow != "f" || r.Step != "b" || r.Tool != "z" || r.Model != "m1" {
		t.Fatalf("first-value fields = %+v", r)
	}
	if r.Operation != gobellim.OperationRead || r.ArgsDigest != "d1" {
		t.Fatalf("operation/args = %s/%s", r.Operation, r.ArgsDigest)
	}
	if !reflect.DeepEqual(r.Steps, []string{"a", "b"}) {
		t.Fatalf("Steps = %v", r.Steps)
	}
	if !reflect.DeepEqual(r.Tools, []string{"y", "z"}) {
		t.Fatalf("Tools = %v", r.Tools)
	}
	if !reflect.DeepEqual(r.RuleIDs, []string{"r1", "r2", "r3"}) {
		t.Fatalf("RuleIDs = %v", r.RuleIDs)
	}
	if r.Latency != 50*time.Millisecond {
		t.Fatalf("Latency = %s", r.Latency)
	}
	if r.ModelCalls != 2 || r.ToolCalls != 2 {
		t.Fatalf("calls = %d/%d", r.ModelCalls, r.ToolCalls)
	}
	if r.PromptTokens != 30 || r.CompletionTokens != 12 || r.TotalTokens != 42 {
		t.Fatalf("tokens = %d/%d/%d, want sum 30/12/42", r.PromptTokens, r.CompletionTokens, r.TotalTokens)
	}
}

func TestRecordFromTraceTokenFallback(t *testing.T) {
	cases := []struct {
		name    string
		events  []gobellim.Event
		p, c, t int
	}{
		{
			name:   "max when no model event",
			events: []gobellim.Event{{Kind: gobellim.EventTaskCompleted, PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42}},
			p:      30, c: 12, t: 42,
		},
		{
			name: "max when model event has zero tokens",
			events: []gobellim.Event{
				{Kind: gobellim.EventModelCompleted},
				{Kind: gobellim.EventTaskCompleted, PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42},
			},
			p: 30, c: 12, t: 42,
		},
		{
			name: "max per field",
			events: []gobellim.Event{
				{Kind: gobellim.EventToolCompleted, Tool: "a", PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
				{Kind: gobellim.EventTaskCompleted, PromptTokens: 8, CompletionTokens: 9, TotalTokens: 17},
			},
			p: 10, c: 9, t: 17,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := eval.RecordFromTrace("run", eval.Trace{Events: tc.events})
			if r.PromptTokens != tc.p || r.CompletionTokens != tc.c || r.TotalTokens != tc.t {
				t.Fatalf("tokens = %d/%d/%d, want %d/%d/%d", r.PromptTokens, r.CompletionTokens, r.TotalTokens, tc.p, tc.c, tc.t)
			}
		})
	}
}

func TestRecordFromTraceNilAndEmptyEvents(t *testing.T) {
	r := eval.RecordFromTrace("run-empty", eval.Trace{})
	if r.RunID != "run-empty" {
		t.Fatalf("RunID = %q", r.RunID)
	}
	if r.Task != "" || r.Flow != "" || r.Step != "" || r.Tool != "" || r.Model != "" {
		t.Fatalf("unexpected metadata: %+v", r)
	}
	if r.Decision != gobellim.Deny || r.GateCalls != 0 || r.DenyCount != 0 || r.EscalateCount != 0 {
		t.Fatalf("unexpected decision fields: %+v", r)
	}
	if r.Integrity != gobellim.Untrusted || r.Sensitivity != gobellim.Public {
		t.Fatalf("labels = %s/%s", r.Integrity, r.Sensitivity)
	}
	if len(r.Steps) != 0 || len(r.Tools) != 0 || len(r.RuleIDs) != 0 {
		t.Fatalf("lists not empty: %v %v %v", r.Steps, r.Tools, r.RuleIDs)
	}
	if r.Latency != 0 || r.ModelCalls != 0 || r.ToolCalls != 0 {
		t.Fatalf("counters = %s %d %d", r.Latency, r.ModelCalls, r.ToolCalls)
	}
	if r.ErrorClass != "" {
		t.Fatalf("ErrorClass = %q", r.ErrorClass)
	}
	sum := sha256.Sum256(nil)
	if r.OutputDigest != hex.EncodeToString(sum[:]) {
		t.Fatalf("OutputDigest = %q", r.OutputDigest)
	}
}

func TestRecordStringDeterministicAndLogSafe(t *testing.T) {
	r := eval.Record{
		RunID: "run\nSECRET", Task: "task\r\t", Flow: "f\u2028", Step: "s\u2029",
		Tool: "tool\x00", Steps: []string{"a"}, Tools: []string{"b"},
		Operation: gobellim.OperationRead, Decision: gobellim.Allow, GateCalls: 1,
		RuleIDs:   []string{"rule\nx", "rule2"},
		Integrity: gobellim.Trusted, Sensitivity: gobellim.Internal,
		ArgsDigest: "d", OutputDigest: "o", Latency: time.Second,
		Model: "model\nfake", ErrorClass: "error\nfake",
	}
	s1 := r.String()
	s2 := r.String()
	if s1 != s2 {
		t.Fatal("Record.String is not deterministic")
	}
	if strings.ContainsAny(s1, "\r\n\t") || strings.Contains(s1, "\u2028") || strings.Contains(s1, "\u2029") {
		t.Fatalf("String contains a raw line break or control character: %q", s1)
	}
}

func TestLiveNilAndZeroValueSafety(t *testing.T) {
	var typedNil *liveSink
	if _, err := eval.NewLive(eval.Sampler{Every: 1}, typedNil); err == nil {
		t.Fatal("NewLive with typed nil sink must fail")
	}
	var zero eval.Live
	if zero.Sample("run-1") {
		t.Fatal("zero Live sampled a run")
	}
	if _, err := zero.MaybeEmit(context.Background(), "run-1", eval.Trace{}); err == nil {
		t.Fatal("MaybeEmit on zero Live must return an error")
	}
	if _, err := zero.MaybeEmitRecord(context.Background(), eval.Record{RunID: "run-1"}); err == nil {
		t.Fatal("MaybeEmitRecord on zero Live must return an error")
	}

	sink := &liveSink{}
	live, err := eval.NewLive(eval.Sampler{Every: 1}, sink)
	if err != nil {
		t.Fatal(err)
	}
	var nilCtx context.Context
	if _, err := live.MaybeEmit(nilCtx, "run-1", eval.Trace{}); err == nil {
		t.Fatal("MaybeEmit with nil ctx must return an error")
	}
	if _, err := live.MaybeEmitRecord(nilCtx, eval.Record{RunID: "run-1"}); err == nil {
		t.Fatal("MaybeEmitRecord with nil ctx must return an error")
	}
	if sink.calls != 0 {
		t.Fatalf("nil ctx reached sink: calls=%d", sink.calls)
	}
}

func TestLiveContextSamplingAndSinkErrors(t *testing.T) {
	sink := &liveSink{}
	live, err := eval.NewLive(eval.Sampler{Every: 1}, sink)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sampled, err := live.MaybeEmitRecord(ctx, eval.Record{RunID: "run-canceled"}); sampled || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled MaybeEmitRecord = %v, %v", sampled, err)
	}
	if sink.calls != 0 {
		t.Fatalf("canceled record reached sink: calls=%d", sink.calls)
	}

	unsampled, err := eval.NewLive(eval.Sampler{Every: 0}, sink)
	if err != nil {
		t.Fatal(err)
	}
	if sampled, err := unsampled.MaybeEmitRecord(context.Background(), eval.Record{RunID: "run-off"}); sampled || err != nil {
		t.Fatalf("unsampled MaybeEmitRecord = %v, %v", sampled, err)
	}
	if sampled, err := unsampled.MaybeEmit(context.Background(), "run-off", eval.Trace{Output: "x"}); sampled || err != nil {
		t.Fatalf("unsampled MaybeEmit = %v, %v", sampled, err)
	}
	if sink.calls != 0 {
		t.Fatalf("unsampled runs reached sink: calls=%d", sink.calls)
	}

	sinkErr := errors.New("sink boom")
	sink.err = sinkErr
	if sampled, err := live.MaybeEmitRecord(context.Background(), eval.Record{RunID: "run-err"}); !sampled || !errors.Is(err, sinkErr) {
		t.Fatalf("sink error not propagated: sampled=%v err=%v", sampled, err)
	}
	if sink.calls != 1 {
		t.Fatalf("sink calls = %d, want 1", sink.calls)
	}
}

func TestLiveMaybeEmitRecordIsolatesSlices(t *testing.T) {
	sink := &liveSink{}
	live, err := eval.NewLive(eval.Sampler{Every: 1}, sink)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	orig := eval.Record{RunID: "run-1", Steps: []string{"s"}, Tools: []string{"t"}, RuleIDs: []string{"r"}}
	if sampled, err := live.MaybeEmitRecord(ctx, orig); err != nil || !sampled {
		t.Fatalf("MaybeEmitRecord = %v, %v", sampled, err)
	}
	got := sink.recs[0]
	got.Steps[0] = "sink-mutated"
	got.Tools[0] = "sink-mutated"
	got.RuleIDs[0] = "sink-mutated"
	if orig.Steps[0] != "s" || orig.Tools[0] != "t" || orig.RuleIDs[0] != "r" {
		t.Fatal("sink mutated the caller's slices")
	}

	orig2 := eval.Record{RunID: "run-2", Steps: []string{"s2"}, Tools: []string{"t2"}, RuleIDs: []string{"r2"}}
	if sampled, err := live.MaybeEmitRecord(ctx, orig2); err != nil || !sampled {
		t.Fatalf("MaybeEmitRecord = %v, %v", sampled, err)
	}
	orig2.Steps[0] = "caller-mutated"
	orig2.Tools[0] = "caller-mutated"
	orig2.RuleIDs[0] = "caller-mutated"
	stored := sink.recs[1]
	if stored.Steps[0] != "s2" || stored.Tools[0] != "t2" || stored.RuleIDs[0] != "r2" {
		t.Fatal("caller mutated the stored slices")
	}
}

type liveFailingModel struct{ secret string }

func (m liveFailingModel) Chat(context.Context, gobellim.Request) (gobellim.Response, error) {
	return gobellim.Response{}, errors.New(m.secret)
}

func TestLiveEndToEndTaskWithFakeModel(t *testing.T) {
	const (
		secretInput = "SECRET-TICKET-INPUT-321"
		secretReply = "SECRET-MODEL-REPLY-654"
	)
	model := testkit.NewFakeModel(
		gobellim.Response{
			Message: gobellim.Message{
				Role: gobellim.RoleAssistant,
				ToolCalls: []gobellim.ToolCall{{
					ID: "call_1", Name: "kb.read", Args: `{"Query":"q"}`,
				}},
			},
			FinishReason: gobellim.FinishToolCalls,
			Model:        "fake-live-model",
			Usage:        gobellim.Usage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18},
		},
		gobellim.Response{
			Message: gobellim.Message{
				Role:    gobellim.RoleAssistant,
				Content: fmt.Sprintf(`{"Category":"billing","Reply":%q}`, secretReply),
			},
			FinishReason: gobellim.FinishStop,
			Model:        "fake-live-model",
			Usage:        gobellim.Usage{PromptTokens: 13, CompletionTokens: 9, TotalTokens: 22},
		},
	)
	var executed int
	rec := &testkit.Recorder{}
	in := evalIn{TenantID: "acme", TicketID: "T-1", Body: secretInput, RequestedOrder: "A-100"}
	res, err := runTask(context.Background(), t, model, testkit.AllowAll, rec, []gobellim.ToolDef{readTool(&executed)}, in)
	if err != nil {
		t.Fatalf("runTask: %v", err)
	}
	if res.Status != gobellim.TaskCompleted || executed != 1 {
		t.Fatalf("status=%v executed=%d", res.Status, executed)
	}
	trace := traceFromResult(rec, res, err)
	if !strings.Contains(trace.Output, secretReply) {
		t.Fatalf("trace output does not contain the secret reply: %q", trace.Output)
	}
	r := eval.RecordFromTrace(res.RunID, trace)
	if r.RunID != res.RunID || r.Task != "eval.triage" || r.Model != "fake-live-model" {
		t.Fatalf("record metadata = %+v", r)
	}
	if r.ModelCalls != 2 || r.ToolCalls != 1 {
		t.Fatalf("calls = model:%d tool:%d", r.ModelCalls, r.ToolCalls)
	}
	if r.PromptTokens != 24 || r.CompletionTokens != 16 || r.TotalTokens != 40 {
		t.Fatalf("tokens = %d/%d/%d", r.PromptTokens, r.CompletionTokens, r.TotalTokens)
	}
	if r.Decision != gobellim.Allow || r.GateCalls != 1 || r.DenyCount != 0 || r.EscalateCount != 0 {
		t.Fatalf("decision = %s calls=%d deny=%d escalate=%d", r.Decision, r.GateCalls, r.DenyCount, r.EscalateCount)
	}
	if !reflect.DeepEqual(r.Tools, []string{"kb.read"}) {
		t.Fatalf("Tools = %v", r.Tools)
	}
	if r.ErrorClass != "" {
		t.Fatalf("ErrorClass = %q", r.ErrorClass)
	}
	sum := sha256.Sum256([]byte(trace.Output))
	if r.OutputDigest != hex.EncodeToString(sum[:]) {
		t.Fatalf("OutputDigest mismatch")
	}
	for _, secret := range []string{secretInput, secretReply} {
		if strings.Contains(fmt.Sprintf("%+v", r)+"\n"+r.String(), secret) {
			t.Fatalf("record leaked %q", secret)
		}
	}

	sink := &liveSink{}
	live, err := eval.NewLive(eval.Sampler{Every: 1, Salt: "e2e"}, sink)
	if err != nil {
		t.Fatal(err)
	}
	if sampled, err := live.MaybeEmit(context.Background(), res.RunID, trace); err != nil || !sampled {
		t.Fatalf("MaybeEmit = %v, %v", sampled, err)
	}
	if sink.calls != 1 || len(sink.recs) != 1 {
		t.Fatalf("sink calls=%d recs=%d", sink.calls, len(sink.recs))
	}
	got := sink.recs[0]
	if got.RunID != r.RunID || got.Model != r.Model || got.Decision != r.Decision || got.TotalTokens != r.TotalTokens {
		t.Fatalf("emitted record = %+v", got)
	}
	for _, secret := range []string{secretInput, secretReply} {
		if strings.Contains(fmt.Sprintf("%+v", got)+"\n"+got.String(), secret) {
			t.Fatalf("emitted record leaked %q", secret)
		}
	}
	unsampled, err := eval.NewLive(eval.Sampler{Every: 0}, sink)
	if err != nil {
		t.Fatal(err)
	}
	if sampled, err := unsampled.MaybeEmit(context.Background(), res.RunID, trace); err != nil || sampled {
		t.Fatalf("unsampled MaybeEmit = %v, %v", sampled, err)
	}
	if sink.calls != 1 {
		t.Fatalf("unsampled run reached sink: calls=%d", sink.calls)
	}
}

func TestLiveEndToEndFailingTaskHidesError(t *testing.T) {
	const secretErr = "SECRET-PROVIDER-ERROR-777"
	rec := &testkit.Recorder{}
	in := evalIn{TenantID: "acme", TicketID: "T-1", Body: "hi", RequestedOrder: "A-100"}
	res, err := runTask(context.Background(), t, liveFailingModel{secret: secretErr}, testkit.AllowAll, rec, nil, in)
	if err == nil {
		t.Fatal("expected the task to fail")
	}
	if !strings.Contains(err.Error(), secretErr) {
		t.Fatalf("the test model error did not reach the caller: %v", err)
	}
	trace := traceFromResult(rec, res, err)
	r := eval.RecordFromTrace(res.RunID, trace)
	if r.ErrorClass != "error" {
		t.Fatalf("ErrorClass = %q, want error", r.ErrorClass)
	}
	if r.Decision != gobellim.Deny || r.GateCalls != 0 || r.Task != "eval.triage" {
		t.Fatalf("record = %+v", r)
	}
	if strings.Contains(fmt.Sprintf("%+v", r)+"\n"+r.String(), secretErr) {
		t.Fatalf("record leaked the error text")
	}
}
