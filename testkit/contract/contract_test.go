package contract

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type fatalStop struct{}

// recordingT implements tester so the package can prove broken fixtures fail
// without spawning a subprocess: *testing.T cannot be implemented externally.
type recordingT struct {
	mu     sync.Mutex
	failed []string
}

func (r *recordingT) Helper() {}

func (r *recordingT) Errorf(format string, args ...any) {
	r.mu.Lock()
	r.failed = append(r.failed, fmt.Sprintf(format, args...))
	r.mu.Unlock()
}

func (r *recordingT) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	panic(fatalStop{})
}

func (r *recordingT) Run(_ string, fn func(tester)) bool {
	before := r.failureCount()
	func() {
		defer func() {
			if v := recover(); v != nil {
				if _, ok := v.(fatalStop); !ok {
					panic(v)
				}
			}
		}()
		fn(r)
	}()
	return r.failureCount() == before
}

func (r *recordingT) stdT() *testing.T { return nil }

func (r *recordingT) failureCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.failed)
}

func (r *recordingT) failures() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.failed...)
}

func runCheck(fn func(tester)) (rec *recordingT) {
	rec = &recordingT{}
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(fatalStop); !ok {
				panic(v)
			}
		}
	}()
	fn(rec)
	return rec
}

func requirePassed(t *testing.T, rec *recordingT, what string) {
	t.Helper()
	if fs := rec.failures(); len(fs) > 0 {
		t.Fatalf("%s: conformant fixture failed checks:\n%s", what, strings.Join(fs, "\n"))
	}
}

func requireFailed(t *testing.T, rec *recordingT, what, contains string) {
	t.Helper()
	fs := rec.failures()
	if len(fs) == 0 {
		t.Fatalf("%s: broken fixture passed the checks, want failure", what)
	}
	if contains != "" && !strings.Contains(strings.Join(fs, "\n"), contains) {
		t.Fatalf("%s: broken fixture failed for the wrong reason:\n%s\nwant substring %q", what, strings.Join(fs, "\n"), contains)
	}
}

type modelFunc func(context.Context, gobellim.Request) (gobellim.Response, error)

func (f modelFunc) Chat(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
	return f(ctx, req)
}

func validResponse() gobellim.Response {
	return gobellim.Response{
		Message:      gobellim.Message{Role: gobellim.RoleAssistant, Content: `{"ok":true}`},
		Usage:        gobellim.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		Model:        "contract-test",
		FinishReason: gobellim.FinishStop,
	}
}

func TestCheckModelAcceptsConformantFixtures(t *testing.T) {
	// A model that rejects an empty message list.
	CheckModel(t, modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
		if err := ctx.Err(); err != nil {
			return gobellim.Response{}, err
		}
		if len(req.Messages) == 0 {
			return gobellim.Response{}, errors.New("no messages")
		}
		return validResponse(), nil
	}))

	// A model that answers an empty list and a tool-call response.
	CheckModel(t, modelFunc(func(ctx context.Context, _ gobellim.Request) (gobellim.Response, error) {
		if err := ctx.Err(); err != nil {
			return gobellim.Response{}, err
		}
		return gobellim.Response{
			Message: gobellim.Message{
				Role:      gobellim.RoleAssistant,
				ToolCalls: []gobellim.ToolCall{{ID: "c1", Name: "lookup", Args: `{}`}},
			},
			Usage:        gobellim.Usage{PromptTokens: 4, CompletionTokens: 4, TotalTokens: 8},
			FinishReason: gobellim.FinishToolCalls,
		}, nil
	}))
}

func TestCheckModelRejectsBrokenFixtures(t *testing.T) {
	mustReject := modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
		if err := ctx.Err(); err != nil {
			return gobellim.Response{}, err
		}
		if len(req.Messages) == 0 {
			return gobellim.Response{}, errors.New("no messages")
		}
		return validResponse(), nil
	})
	maxInt := int(^uint(0) >> 1)

	cases := []struct {
		name     string
		model    gobellim.Model
		contains string
	}{
		{
			name: "ignores canceled context",
			model: modelFunc(func(context.Context, gobellim.Request) (gobellim.Response, error) {
				return validResponse(), nil
			}),
			contains: "canceled context",
		},
		{
			name: "panics on empty messages",
			model: modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
				if err := ctx.Err(); err != nil {
					return gobellim.Response{}, err
				}
				if len(req.Messages) == 0 {
					panic("empty boom")
				}
				return validResponse(), nil
			}),
			contains: "empty messages panicked",
		},
		{
			name: "negative token usage",
			model: modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
				if err := ctx.Err(); err != nil {
					return gobellim.Response{}, err
				}
				if len(req.Messages) == 0 {
					return gobellim.Response{}, errors.New("no messages")
				}
				resp := validResponse()
				resp.Usage.CompletionTokens = -1
				return resp, nil
			}),
			contains: "negative usage",
		},
		{
			name: "total below prompt plus completion",
			model: modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
				if err := ctx.Err(); err != nil {
					return gobellim.Response{}, err
				}
				if len(req.Messages) == 0 {
					return gobellim.Response{}, errors.New("no messages")
				}
				resp := validResponse()
				resp.Usage.TotalTokens = 3
				return resp, nil
			}),
			contains: "TotalTokens",
		},
		{
			name: "tool calls with stop finish reason",
			model: modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
				if err := ctx.Err(); err != nil {
					return gobellim.Response{}, err
				}
				if len(req.Messages) == 0 {
					return gobellim.Response{}, errors.New("no messages")
				}
				return gobellim.Response{
					Message: gobellim.Message{
						Role:      gobellim.RoleAssistant,
						ToolCalls: []gobellim.ToolCall{{ID: "c1", Name: "lookup", Args: `{}`}},
					},
					FinishReason: gobellim.FinishStop,
				}, nil
			}),
			contains: "FinishReason",
		},
		{
			name: "wrong response role",
			model: modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
				if err := ctx.Err(); err != nil {
					return gobellim.Response{}, err
				}
				if len(req.Messages) == 0 {
					return gobellim.Response{}, errors.New("no messages")
				}
				resp := validResponse()
				resp.Message.Role = gobellim.RoleUser
				return resp, nil
			}),
			contains: "Message.Role",
		},
		{
			name: "always fails",
			model: modelFunc(func(context.Context, gobellim.Request) (gobellim.Response, error) {
				return gobellim.Response{}, errors.New("provider down")
			}),
			contains: "minimal request",
		},
		{
			name: "empty finish reason",
			model: modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
				if err := ctx.Err(); err != nil {
					return gobellim.Response{}, err
				}
				if len(req.Messages) == 0 {
					return gobellim.Response{}, errors.New("no messages")
				}
				resp := validResponse()
				resp.FinishReason = ""
				return resp, nil
			}),
			contains: "FinishReason",
		},
		{
			name: "unknown finish reason",
			model: modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
				if err := ctx.Err(); err != nil {
					return gobellim.Response{}, err
				}
				if len(req.Messages) == 0 {
					return gobellim.Response{}, errors.New("no messages")
				}
				resp := validResponse()
				resp.FinishReason = "banana"
				return resp, nil
			}),
			contains: "FinishReason",
		},
		{
			name: "usage overflows int",
			model: modelFunc(func(ctx context.Context, req gobellim.Request) (gobellim.Response, error) {
				if err := ctx.Err(); err != nil {
					return gobellim.Response{}, err
				}
				if len(req.Messages) == 0 {
					return gobellim.Response{}, errors.New("no messages")
				}
				resp := validResponse()
				resp.Usage = gobellim.Usage{PromptTokens: maxInt, CompletionTokens: maxInt, TotalTokens: 1}
				return resp, nil
			}),
			contains: "overflows",
		},
	}

	// Sanity: the base fixture itself passes, so each case below isolates one
	// broken property.
	if rec := runCheck(func(tt tester) { checkModel(tt, mustReject) }); len(rec.failures()) > 0 {
		t.Fatalf("base fixture failed checks: %v", rec.failures())
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := runCheck(func(tt tester) { checkModel(tt, tc.model) })
			requireFailed(t, rec, tc.name, tc.contains)
		})
	}
}

func TestCheckModelRejectsNilModel(t *testing.T) {
	rec := runCheck(func(tt tester) { checkModel(tt, nil) })
	requireFailed(t, rec, "nil model", "model is nil")
}

type testClaimStore struct {
	mu      sync.Mutex
	claimed map[string]time.Time
}

func newTestClaimStore() *testClaimStore {
	return &testClaimStore{claimed: make(map[string]time.Time)}
}

func (s *testClaimStore) Claim(ctx context.Context, nonce string, expiresAt time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.claimed[nonce]; ok {
		return false, nil
	}
	s.claimed[nonce] = expiresAt
	return true, nil
}

func TestCheckClaimStoreAcceptsConformantStore(t *testing.T) {
	CheckClaimStore(t, func(*testing.T) gobellim.ClaimStore {
		return newTestClaimStore()
	})
	t.Run("MemClaims", func(t *testing.T) {
		CheckClaimStore(t, func(*testing.T) gobellim.ClaimStore {
			return gobellim.NewMemClaims()
		})
	})
}

type doubleClaimStore struct{}

func (doubleClaimStore) Claim(context.Context, string, time.Time) (bool, error) {
	return true, nil
}

type panicClaimStore struct{}

func (panicClaimStore) Claim(context.Context, string, time.Time) (bool, error) {
	panic("claim boom")
}

type errorClaimStore struct{}

func (errorClaimStore) Claim(context.Context, string, time.Time) (bool, error) {
	return false, errors.New("store down")
}

type ignoreCancelClaimStore struct{ *testClaimStore }

func (s ignoreCancelClaimStore) Claim(_ context.Context, nonce string, expiresAt time.Time) (bool, error) {
	return s.testClaimStore.Claim(context.Background(), nonce, expiresAt)
}

type okWithErrorClaimStore struct{}

func (okWithErrorClaimStore) Claim(context.Context, string, time.Time) (bool, error) {
	return true, errors.New("uncertain")
}

// consumingCanceledClaimStore records the nonce even when the claim is refused
// because the context is canceled.
type consumingCanceledClaimStore struct {
	mu      sync.Mutex
	claimed map[string]time.Time
}

func newConsumingCanceledClaimStore() *consumingCanceledClaimStore {
	return &consumingCanceledClaimStore{claimed: make(map[string]time.Time)}
}

func (s *consumingCanceledClaimStore) Claim(ctx context.Context, nonce string, expiresAt time.Time) (bool, error) {
	s.mu.Lock()
	_, exists := s.claimed[nonce]
	if !exists {
		s.claimed[nonce] = expiresAt
	}
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return !exists, nil
}

func sharedClaimStoreFactory() func(*testing.T) gobellim.ClaimStore {
	store := newTestClaimStore()
	return func(*testing.T) gobellim.ClaimStore { return store }
}

func TestCheckClaimStoreRejectsBrokenFixtures(t *testing.T) {
	cases := []struct {
		name     string
		newStore func(*testing.T) gobellim.ClaimStore
		contains string
	}{
		{
			name: "double claim",
			newStore: func(*testing.T) gobellim.ClaimStore {
				return doubleClaimStore{}
			},
			contains: "second Claim",
		},
		{
			name: "panics",
			newStore: func(*testing.T) gobellim.ClaimStore {
				return panicClaimStore{}
			},
			contains: "panicked",
		},
		{
			name: "ignores canceled context",
			newStore: func(*testing.T) gobellim.ClaimStore {
				return ignoreCancelClaimStore{testClaimStore: newTestClaimStore()}
			},
			contains: "canceled context",
		},
		{
			name: "fails first claim",
			newStore: func(*testing.T) gobellim.ClaimStore {
				return errorClaimStore{}
			},
			contains: "first Claim",
		},
		{
			name: "ok with error",
			newStore: func(*testing.T) gobellim.ClaimStore {
				return okWithErrorClaimStore{}
			},
			contains: "first Claim",
		},
		{
			name: "consumes canceled nonce",
			newStore: func(*testing.T) gobellim.ClaimStore {
				return newConsumingCanceledClaimStore()
			},
			contains: "consumed nonce",
		},
		{
			name:     "shares state between subtests",
			newStore: sharedClaimStoreFactory(),
			contains: "Claim",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := runCheck(func(tt tester) { checkClaimStore(tt, tc.newStore) })
			requireFailed(t, rec, tc.name, tc.contains)
		})
	}

	// The conformant fixture passes through the same recorder.
	rec := runCheck(func(tt tester) {
		checkClaimStore(tt, func(*testing.T) gobellim.ClaimStore {
			return newTestClaimStore()
		})
	})
	requirePassed(t, rec, "conformant claim store")

	t.Run("nil newStore", func(t *testing.T) {
		rec := runCheck(func(tt tester) { checkClaimStore(tt, nil) })
		requireFailed(t, rec, "nil newStore", "newStore is nil")
	})
}

type safeSink struct {
	mu sync.Mutex
	n  int
}

func (s *safeSink) Emit(context.Context, gobellim.Event) {
	s.mu.Lock()
	s.n++
	s.mu.Unlock()
}

func (s *safeSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

type panicSink struct{}

func (panicSink) Emit(context.Context, gobellim.Event) {
	panic("emit boom")
}

type blockingSink struct{ delay time.Duration }

func (s blockingSink) Emit(context.Context, gobellim.Event) {
	time.Sleep(s.delay)
}

func TestCheckSinkAcceptsConformantSink(t *testing.T) {
	sink := &safeSink{}
	CheckSink(t, sink)
	if got, want := sink.count(), sinkGoroutines*sinkEmitsPerGoroutine; got != want {
		t.Fatalf("sink saw %d emits, want %d", got, want)
	}
}

func TestCheckSinkRejectsBrokenFixtures(t *testing.T) {
	t.Run("panics", func(t *testing.T) {
		rec := runCheck(func(tt tester) { checkSink(tt, panicSink{}, checkSinkTimeout) })
		requireFailed(t, rec, "panic sink", "panicked")
	})

	t.Run("blocks", func(t *testing.T) {
		rec := runCheck(func(tt tester) {
			checkSink(tt, blockingSink{delay: 50 * time.Millisecond}, 10*time.Millisecond)
		})
		requireFailed(t, rec, "blocking sink", "did not finish")
	})

	t.Run("nil sink", func(t *testing.T) {
		rec := runCheck(func(tt tester) { checkSink(tt, nil, checkSinkTimeout) })
		requireFailed(t, rec, "nil sink", "sink is nil")
	})
}
