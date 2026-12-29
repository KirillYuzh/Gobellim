// Package contract provides the shared conformance checks for gobellim ports.
//
// An adapter is not ready until it passes the matching check: CheckModel for
// gobellim.Model, CheckClaimStore for gobellim.ClaimStore (flow.Store is the
// same interface), CheckSink for gobellim.Sink, and CheckTool for a
// gobellim.Tool declaration. The checks cover only
// behavior observable through the port; provider mapping, secret-free event
// content, delivery and Close semantics stay with the adapter's own tests.
package contract

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// tester is the part of *testing.T the checks use. Keeping it an interface lets
// contract_test verify that broken fixtures fail without a subprocess, since
// *testing.T cannot be implemented outside the testing package.
type tester interface {
	Helper()
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
	Run(name string, fn func(tester)) bool
	stdT() *testing.T
}

type stdTester struct{ t *testing.T }

func (s stdTester) Helper()                           { s.t.Helper() }
func (s stdTester) Errorf(format string, args ...any) { s.t.Errorf(format, args...) }
func (s stdTester) Fatalf(format string, args ...any) { s.t.Fatalf(format, args...) }
func (s stdTester) Run(name string, fn func(tester)) bool {
	return s.t.Run(name, func(t *testing.T) { fn(stdTester{t}) })
}
func (s stdTester) stdT() *testing.T { return s.t }

// CheckModel runs the shared conformance checks against model.
//
// Checked properties:
//   - Chat with an already-canceled context does not panic and returns an error;
//   - Chat with an empty message list does not panic (rejecting it is fine);
//   - Chat with a minimal non-empty request succeeds;
//   - a successful response has Role assistant, a known FinishReason consistent
//     with ToolCalls, and non-negative Usage, with a reported total not below
//     PromptTokens+CompletionTokens. A zero TotalTokens means the adapter did
//     not report one.
//
// Not checked: provider-specific request and response mapping, JSON schema
// translation, timeout and retry policy, and network error shapes. Those belong
// to the adapter's own tests.
func CheckModel(t *testing.T, model gobellim.Model) {
	t.Helper()
	checkModel(stdTester{t}, model)
}

func checkModel(t tester, model gobellim.Model) {
	t.Helper()
	if model == nil {
		t.Fatalf("contract: model is nil")
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp, panicked, err := safeChat(model, ctx, gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "ping"}},
	})
	if panicked != nil {
		t.Errorf("contract: Chat with a canceled context panicked: %v", panicked)
	} else if err == nil {
		t.Errorf("contract: Chat with a canceled context returned no error: %+v", resp)
	}

	resp, panicked, err = safeChat(model, context.Background(), gobellim.Request{})
	if panicked != nil {
		t.Errorf("contract: Chat with empty messages panicked: %v", panicked)
	} else if err == nil {
		checkResponse(t, "empty-message response", resp)
	}

	// A minimal valid request must produce a response: an adapter that rejects
	// every request (or accepts only an empty message list) is not usable. This
	// also covers providers that reject an empty message list.
	resp, panicked, err = safeChat(model, context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "ping"}},
	})
	if panicked != nil {
		t.Errorf("contract: Chat with a minimal request panicked: %v", panicked)
	} else if err != nil {
		t.Errorf("contract: Chat with a minimal request failed: %v", err)
	} else {
		checkResponse(t, "minimal-request response", resp)
	}
}

func safeChat(model gobellim.Model, ctx context.Context, req gobellim.Request) (resp gobellim.Response, panicked any, err error) {
	defer func() {
		if r := recover(); r != nil {
			panicked = r
		}
	}()
	resp, err = model.Chat(ctx, req)
	return resp, nil, err
}

func checkResponse(t tester, label string, resp gobellim.Response) {
	t.Helper()
	if resp.Message.Role != gobellim.RoleAssistant {
		t.Errorf("contract: %s: Message.Role = %q, want %q", label, resp.Message.Role, gobellim.RoleAssistant)
	}
	switch resp.FinishReason {
	case gobellim.FinishStop, gobellim.FinishToolCalls, gobellim.FinishLength, gobellim.FinishOther:
	default:
		t.Errorf("contract: %s: FinishReason = %q, want one of %q, %q, %q, %q",
			label, resp.FinishReason, gobellim.FinishStop, gobellim.FinishToolCalls, gobellim.FinishLength, gobellim.FinishOther)
	}
	if n := len(resp.Message.ToolCalls); n > 0 && resp.FinishReason != gobellim.FinishToolCalls && resp.FinishReason != gobellim.FinishLength {
		t.Errorf("contract: %s: %d tool calls with FinishReason %q, want %q or %q",
			label, n, resp.FinishReason, gobellim.FinishToolCalls, gobellim.FinishLength)
	}
	if resp.FinishReason == gobellim.FinishToolCalls && len(resp.Message.ToolCalls) == 0 {
		t.Errorf("contract: %s: FinishReason %q without tool calls", label, gobellim.FinishToolCalls)
	}

	u := resp.Usage
	if u.PromptTokens < 0 || u.CompletionTokens < 0 || u.TotalTokens < 0 {
		t.Errorf("contract: %s: negative usage %+v", label, u)
	} else if u.PromptTokens > math.MaxInt-u.CompletionTokens {
		t.Errorf("contract: %s: usage overflows int: %+v", label, u)
	} else if sum := u.PromptTokens + u.CompletionTokens; u.TotalTokens > 0 && u.TotalTokens < sum {
		t.Errorf("contract: %s: TotalTokens = %d is less than PromptTokens+CompletionTokens = %d",
			label, u.TotalTokens, sum)
	}
}

// CheckStreamingModel runs the shared conformance checks against the optional
// gobellim.StreamingModel port.
//
// Checked properties:
//   - Stream with an already-canceled context does not panic and yields an
//     error;
//   - Stream with a minimal non-empty request yields a sequence that ends in
//     StreamDone with a known FinishReason and non-negative Usage;
//   - every started tool call has a matching end, and a FinishToolCalls reply
//     carries at least one tool call.
//
// Not checked: provider-specific chunk formats, incremental merging and
// timeout policy. Those belong to the adapter's own tests.
func CheckStreamingModel(t *testing.T, model gobellim.StreamingModel) {
	t.Helper()
	checkStreamingModel(stdTester{t}, model)
}

func checkStreamingModel(t tester, model gobellim.StreamingModel) {
	t.Helper()
	if model == nil {
		t.Fatalf("contract: streaming model is nil")
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, panicked, err := collectStream(model, ctx, gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "ping"}},
	})
	if panicked != nil {
		t.Errorf("contract: Stream with a canceled context panicked: %v", panicked)
	} else if err == nil {
		t.Errorf("contract: Stream with a canceled context yielded no error")
	}

	updates, panicked, err := collectStream(model, context.Background(), gobellim.Request{
		Messages: []gobellim.Message{{Role: gobellim.RoleUser, Content: "ping"}},
	})
	if panicked != nil {
		t.Errorf("contract: Stream with a minimal request panicked: %v", panicked)
		return
	}
	if err != nil {
		t.Errorf("contract: Stream with a minimal request failed: %v", err)
		return
	}
	checkStreamUpdates(t, updates)
}

func collectStream(model gobellim.StreamingModel, ctx context.Context, req gobellim.Request) (updates []gobellim.StreamUpdate, panicked any, err error) {
	defer func() {
		if r := recover(); r != nil {
			panicked = r
		}
	}()
	seq := model.Stream(ctx, req)
	if seq == nil {
		return nil, nil, fmt.Errorf("nil sequence")
	}
	for u, seqErr := range seq {
		if seqErr != nil {
			return updates, nil, seqErr
		}
		updates = append(updates, u)
	}
	return updates, nil, nil
}

func checkStreamUpdates(t tester, updates []gobellim.StreamUpdate) {
	t.Helper()
	if len(updates) == 0 {
		t.Errorf("contract: stream yielded no updates")
		return
	}
	seenDone := false
	started := make(map[int]bool)
	ended := make(map[int]bool)
	for i, u := range updates {
		if seenDone {
			t.Errorf("contract: stream yielded %q after StreamDone", u.Kind)
		}
		switch u.Kind {
		case gobellim.StreamTextDelta, gobellim.StreamUsage:
		case gobellim.StreamToolCallStart:
			if u.ToolCallIndex < 0 || u.ToolCallID == "" || u.ToolName == "" {
				t.Errorf("contract: stream update %d: invalid tool call start %+v", i, u)
				continue
			}
			if started[u.ToolCallIndex] {
				t.Errorf("contract: stream update %d: duplicate tool call start %d", i, u.ToolCallIndex)
			}
			started[u.ToolCallIndex] = true
		case gobellim.StreamToolCallArgs:
			if !started[u.ToolCallIndex] || ended[u.ToolCallIndex] {
				t.Errorf("contract: stream update %d: arguments outside tool call %d", i, u.ToolCallIndex)
			}
		case gobellim.StreamToolCallEnd:
			if !started[u.ToolCallIndex] {
				t.Errorf("contract: stream update %d: end for unstarted tool call %d", i, u.ToolCallIndex)
			}
			ended[u.ToolCallIndex] = true
		case gobellim.StreamDone:
			seenDone = true
			switch u.FinishReason {
			case gobellim.FinishStop, gobellim.FinishToolCalls, gobellim.FinishLength, gobellim.FinishOther:
			default:
				t.Errorf("contract: StreamDone FinishReason = %q", u.FinishReason)
			}
			if u.FinishReason == gobellim.FinishToolCalls && len(started) == 0 {
				t.Errorf("contract: StreamDone has FinishToolCalls without tool calls")
			}
			usage := u.Usage
			if usage.PromptTokens < 0 || usage.CompletionTokens < 0 || usage.TotalTokens < 0 {
				t.Errorf("contract: StreamDone usage is negative: %+v", usage)
			}
		default:
			t.Errorf("contract: stream update %d has unknown kind %q", i, u.Kind)
		}
	}
	if !seenDone {
		t.Errorf("contract: stream ended without StreamDone")
	}
	for idx := range started {
		if !ended[idx] {
			t.Errorf("contract: stream tool call %d has no matching end", idx)
		}
	}
}

// CheckClaimStore runs the shared conformance checks against stores from
// newStore. newStore is called once per subtest and must return a fresh store,
// so state cannot leak between subtests.
//
// Checked properties:
//   - first Claim of a unique live nonce returns (true, nil);
//   - a second Claim of the same live nonce does not return (true, nil), and a
//     non-nil error is never paired with ok == true;
//   - 16 concurrent Claim calls for one nonce produce exactly one (true, nil);
//   - a canceled context does not panic and does not claim a new nonce (false or
//     an error are acceptable): a later Claim of the same nonce succeeds;
//   - distinct nonces can be claimed independently.
//
// Not checked: expiry, pruning, capacity limits or cross-node replication.
// Those belong to the store's own tests.
func CheckClaimStore(t *testing.T, newStore func(t *testing.T) gobellim.ClaimStore) {
	t.Helper()
	checkClaimStore(stdTester{t}, newStore)
}

const (
	concurrentClaims = 16
	// claimProbe is reused by every subtest so a newStore factory that shares
	// state between subtests fails the first Claim instead of leaking silently.
	claimProbe = "contract-nonce"
)

type claimResult struct {
	ok       bool
	err      error
	panicked any
}

func safeClaim(store gobellim.ClaimStore, ctx context.Context, nonce string, expiresAt time.Time) (res claimResult) {
	defer func() {
		if r := recover(); r != nil {
			res.panicked = r
		}
	}()
	res.ok, res.err = store.Claim(ctx, nonce, expiresAt)
	return res
}

func checkClaimStore(t tester, newStore func(*testing.T) gobellim.ClaimStore) {
	t.Helper()
	if newStore == nil {
		t.Fatalf("contract: newStore is nil")
		return
	}

	t.Run("first-claim", func(t tester) {
		store := newStore(t.stdT())
		res := safeClaim(store, context.Background(), claimProbe, time.Now().Add(time.Hour))
		if res.panicked != nil {
			t.Errorf("contract: first Claim panicked: %v", res.panicked)
			return
		}
		if res.err != nil || !res.ok {
			t.Errorf("contract: first Claim of a fresh nonce = (%v, %v), want (true, nil)", res.ok, res.err)
		}
	})

	t.Run("second-claim", func(t tester) {
		store := newStore(t.stdT())
		expiresAt := time.Now().Add(time.Hour)
		first := safeClaim(store, context.Background(), claimProbe, expiresAt)
		if first.panicked != nil {
			t.Errorf("contract: first Claim before duplicate check panicked: %v", first.panicked)
			return
		}
		if first.err != nil || !first.ok {
			t.Errorf("contract: first Claim before duplicate check = (%v, %v), want (true, nil)", first.ok, first.err)
			return
		}
		second := safeClaim(store, context.Background(), claimProbe, expiresAt)
		if second.panicked != nil {
			t.Errorf("contract: second Claim panicked: %v", second.panicked)
			return
		}
		if second.ok {
			t.Errorf("contract: second Claim of a live nonce returned ok=true (err=%v), want false", second.err)
		}
	})

	t.Run("concurrent-claim", func(t tester) {
		store := newStore(t.stdT())
		expiresAt := time.Now().Add(time.Hour)
		start := make(chan struct{})
		results := make(chan claimResult, concurrentClaims)
		var wg sync.WaitGroup
		for i := 0; i < concurrentClaims; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results <- safeClaim(store, context.Background(), claimProbe, expiresAt)
			}()
		}
		close(start)
		wg.Wait()
		close(results)

		wins := 0
		for res := range results {
			if res.panicked != nil {
				t.Errorf("contract: concurrent Claim panicked: %v", res.panicked)
				continue
			}
			if res.ok && res.err != nil {
				t.Errorf("contract: concurrent Claim returned ok=true with error %v", res.err)
				continue
			}
			if res.ok {
				wins++
			}
		}
		if wins != 1 {
			t.Errorf("contract: %d of %d concurrent Claim calls returned (true, nil), want exactly 1", wins, concurrentClaims)
		}
	})

	t.Run("canceled-context", func(t tester) {
		store := newStore(t.stdT())
		expiresAt := time.Now().Add(time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res := safeClaim(store, ctx, claimProbe, expiresAt)
		if res.panicked != nil {
			t.Errorf("contract: Claim with a canceled context panicked: %v", res.panicked)
			return
		}
		if res.ok {
			t.Errorf("contract: Claim with a canceled context returned ok=true (err=%v), want false or an error", res.err)
			return
		}
		after := safeClaim(store, context.Background(), claimProbe, expiresAt)
		if after.panicked != nil {
			t.Errorf("contract: Claim after a canceled Claim panicked: %v", after.panicked)
			return
		}
		if after.err != nil || !after.ok {
			t.Errorf("contract: Claim with a canceled context consumed nonce %q: later Claim = (%v, %v), want (true, nil)",
				claimProbe, after.ok, after.err)
		}
	})

	t.Run("distinct-nonces", func(t tester) {
		store := newStore(t.stdT())
		expiresAt := time.Now().Add(time.Hour)
		for _, nonce := range []string{"contract-a", "contract-b"} {
			res := safeClaim(store, context.Background(), nonce, expiresAt)
			if res.panicked != nil {
				t.Errorf("contract: Claim(%q) panicked: %v", nonce, res.panicked)
				continue
			}
			if res.err != nil || !res.ok {
				t.Errorf("contract: first Claim(%q) on a fresh store = (%v, %v), want (true, nil)", nonce, res.ok, res.err)
			}
		}
	})
}

const (
	sinkGoroutines        = 16
	sinkEmitsPerGoroutine = 8
	checkSinkTimeout      = 5 * time.Second
)

// CheckSink runs the shared concurrency checks against sink.
//
// Emit is called concurrently from many goroutines. The calls must not panic
// and must return within 5 seconds. Event content cannot be checked through the
// interface: absence of prompt text, raw arguments and secrets in emitted
// events, delivery, batching and Close/flush behavior are verified by the
// specific sink's own tests. A sink that buffers must be closed by the adapter
// test after CheckSink returns. If Emit blocks past the timeout, the check
// reports it and returns; Go cannot kill those goroutines, so they may outlive
// the check.
func CheckSink(t *testing.T, sink gobellim.Sink) {
	t.Helper()
	checkSink(stdTester{t}, sink, checkSinkTimeout)
}

// CheckTool runs the shared conformance checks against tool.
//
// Checked properties: Name, Operation, Permission, Target for non-Compute and
// Run are explicitly declared, and gobellim.NewTask accepts the tool.
func CheckTool[Args, Result any](t *testing.T, tool gobellim.Tool[Args, Result]) {
	t.Helper()
	checkTool(stdTester{t}, tool)
}

func checkTool[Args, Result any](t tester, tool gobellim.Tool[Args, Result]) {
	t.Helper()
	if tool.Name == "" {
		t.Errorf("contract: tool name is required")
	}
	if tool.Operation == gobellim.OperationUnknown || tool.Operation > gobellim.OperationCompute {
		t.Errorf("contract: tool %s must declare a valid operation", tool.Name)
	}
	if tool.Permission == "" {
		t.Errorf("contract: tool %s must declare an explicit permission", tool.Name)
	}
	if tool.Operation != gobellim.OperationCompute && tool.Target == nil {
		t.Errorf("contract: tool %s requires a Target for a %s operation", tool.Name, tool.Operation)
	}
	if tool.Run == nil {
		t.Errorf("contract: tool %s requires a Run handler", tool.Name)
	}
	engine, err := gobellim.New(
		gobellim.WithModel(toolContractModel{}),
		gobellim.WithAuthorizer(gobellim.AuthorizerFunc(func(context.Context, gobellim.Principal, string, gobellim.Resource) (bool, error) {
			return true, nil
		})),
		gobellim.WithAudit(toolContractSink{}),
	)
	if err != nil {
		t.Fatalf("contract: engine: %v", err)
		return
	}
	if _, err := gobellim.NewTask[struct{}, struct{}](engine, gobellim.TaskConfig{
		Name:        "contract",
		Instruction: "contract",
		Tools:       []gobellim.ToolDef{tool},
	}); err != nil {
		t.Errorf("contract: NewTask rejects tool %s: %v", tool.Name, err)
	}
}

type toolContractModel struct{}

func (toolContractModel) Chat(context.Context, gobellim.Request) (gobellim.Response, error) {
	return gobellim.Response{
		Message:      gobellim.Message{Role: gobellim.RoleAssistant},
		FinishReason: gobellim.FinishStop,
	}, nil
}

type toolContractSink struct{}

func (toolContractSink) Emit(context.Context, gobellim.Event) {}

func checkSink(t tester, sink gobellim.Sink, timeout time.Duration) {
	t.Helper()
	if sink == nil {
		t.Fatalf("contract: sink is nil")
		return
	}

	var mu sync.Mutex
	var panics []any
	var wg sync.WaitGroup
	done := make(chan struct{})

	for g := 0; g < sinkGoroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < sinkEmitsPerGoroutine; i++ {
				func() {
					defer func() {
						if r := recover(); r != nil {
							mu.Lock()
							panics = append(panics, r)
							mu.Unlock()
						}
					}()
					sink.Emit(context.Background(), gobellim.Event{
						Kind:  gobellim.EventTaskStarted,
						RunID: fmt.Sprintf("contract-%d-%d", g, i),
						Task:  "contract",
					})
				}()
			}
		}(g)
	}
	go func() {
		wg.Wait()
		close(done)
	}()

	timedOut := false
	select {
	case <-done:
	case <-time.After(timeout):
		timedOut = true
	}
	if timedOut {
		t.Errorf("contract: concurrent Emit did not finish within %s", timeout)
	}

	mu.Lock()
	recorded := append([]any(nil), panics...)
	mu.Unlock()
	if len(recorded) > 0 {
		t.Errorf("contract: Emit panicked %d time(s), first: %v", len(recorded), recorded[0])
	}
}
