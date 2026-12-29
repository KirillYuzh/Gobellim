// Package httpapproval serves approval decisions for a flow over net/http.
//
// The suspension, the workflow state and the approval card are loaded from a
// server-side Store by id. The request body must be empty: a client cannot
// supply a PendingAction, arguments, a nonce, a card or the verdict. Approve
// decides VerdictApprove and Reject decides VerdictReject.
package httpapproval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/flow"
)

const (
	defaultTimeout    = 30 * time.Second
	defaultMaxIDBytes = 128
)

// Store loads the approval a request refers to. The id comes from the request
// path; the store returns the suspension and state this application saved for
// it. found=false is a 404; an error is a generic 500.
type Store[S any] interface {
	Load(ctx context.Context, id string) (flow.Suspension, S, bool, error)
}

// Saver is the optional store capability used when approving one boundary
// leads directly to another. Without it a second suspension cannot be stored,
// and the handler refuses with 409 instead of returning the stale card.
type Saver[S any] interface {
	Save(ctx context.Context, id string, susp flow.Suspension, state S) error
}

// Config configures a Handler.
type Config[S any] struct {
	// Flow resumes the stored suspension. It brings the flow's authorizer and
	// claim store; the handler does not build a second authorizer.
	Flow *flow.Flow[S]
	// Store loads the suspension and state by id.
	Store Store[S]
	// Authenticate resolves the approver from the application's own session or
	// token. An error or an invalid principal is a 401.
	Authenticate func(*http.Request) (gobellim.Principal, error)
	// ID extracts the approval id. Optional: the default is r.PathValue("id").
	ID func(*http.Request) (string, error)
	// Timeout bounds one Store.Load and Flow.Resume call. Optional: default 30s.
	Timeout time.Duration
	// MaxIDBytes bounds the id length. Optional: default 128.
	MaxIDBytes int
}

// Handler serves approval decisions for one flow.
type Handler[S any] struct {
	wf           *flow.Flow[S]
	store        Store[S]
	authenticate func(*http.Request) (gobellim.Principal, error)
	id           func(*http.Request) (string, error)
	timeout      time.Duration
	maxIDBytes   int
}

// New validates cfg and returns a Handler.
func New[S any](cfg Config[S]) (*Handler[S], error) {
	switch {
	case cfg.Flow == nil:
		return nil, fmt.Errorf("%w: flow is required", gobellim.ErrInvalidConfig)
	case cfg.Store == nil:
		return nil, fmt.Errorf("%w: store is required", gobellim.ErrInvalidConfig)
	case cfg.Authenticate == nil:
		return nil, fmt.Errorf("%w: Authenticate is required", gobellim.ErrInvalidConfig)
	case cfg.Timeout < 0:
		return nil, fmt.Errorf("%w: Timeout must not be negative", gobellim.ErrInvalidConfig)
	case cfg.MaxIDBytes < 0:
		return nil, fmt.Errorf("%w: MaxIDBytes must not be negative", gobellim.ErrInvalidConfig)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	maxID := cfg.MaxIDBytes
	if maxID == 0 {
		maxID = defaultMaxIDBytes
	}
	id := cfg.ID
	if id == nil {
		id = func(r *http.Request) (string, error) {
			return r.PathValue("id"), nil
		}
	}
	return &Handler[S]{
		wf:           cfg.Flow,
		store:        cfg.Store,
		authenticate: cfg.Authenticate,
		id:           id,
		timeout:      timeout,
		maxIDBytes:   maxID,
	}, nil
}

// Approve records VerdictApprove for the stored approval id.
func (h *Handler[S]) Approve(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, flow.VerdictApprove)
}

// Reject records VerdictReject for the stored approval id.
func (h *Handler[S]) Reject(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, flow.VerdictReject)
}

type resultResponse struct {
	Status string                `json:"status"`
	RunID  string                `json:"run_id"`
	Card   gobellim.ApprovalCard `json:"card"`
}

type errorResponse struct {
	Error string `json:"error"`
}

func (h *Handler[S]) decide(w http.ResponseWriter, r *http.Request, v flow.Verdict) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed)
		return
	}

	p, err := h.authenticate(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized)
		return
	}
	if err := p.Validate(); err != nil {
		writeError(w, http.StatusUnauthorized)
		return
	}

	id, err := h.id(r)
	if err != nil || !validID(id, h.maxIDBytes) {
		writeError(w, http.StatusBadRequest)
		return
	}
	if !emptyBody(w, r) {
		writeError(w, http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	susp, state, found, err := h.store.Load(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound)
		return
	}

	res, err := h.wf.Resume(ctx, p, susp, state, v)
	if err != nil {
		writeError(w, statusFor(err))
		return
	}
	if res.Status == flow.Suspended && res.Suspension != nil {
		saver, ok := h.store.(Saver[S])
		if !ok {
			writeError(w, http.StatusConflict)
			return
		}
		if err := saver.Save(ctx, id, *res.Suspension, res.State); err != nil {
			writeError(w, http.StatusInternalServerError)
			return
		}
		susp = *res.Suspension
	}

	body, err := json.Marshal(resultResponse{
		Status: res.Status.String(),
		RunID:  res.RunID,
		Card:   susp.Card,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int) {
	body, _ := json.Marshal(errorResponse{Error: messageFor(status)})
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func messageFor(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not found"
	case http.StatusMethodNotAllowed:
		return "method not allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusGone:
		return "gone"
	default:
		return "internal error"
	}
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, flow.ErrExpired):
		return http.StatusGone
	case errors.Is(err, flow.ErrReplay),
		errors.Is(err, flow.ErrFlowDrift),
		errors.Is(err, flow.ErrRunBusy):
		return http.StatusConflict
	case errors.Is(err, flow.ErrUnauthorized),
		errors.Is(err, gobellim.ErrUnauthorized):
		return http.StatusForbidden
	case errors.Is(err, flow.ErrRunNotFound):
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}

// validID keeps the id to a bounded, log- and header-safe token. The id is
// never echoed in a response, but a store or a log downstream may still see it.
func validID(id string, max int) bool {
	if id == "" || len(id) > max || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

// emptyBody accepts no bytes. A Content-Length of 0 and an empty chunked body
// both read as EOF; any byte is rejected without buffering the rest.
func emptyBody(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength > 0 {
		return false
	}
	if r.Body == nil {
		return true
	}
	body := http.MaxBytesReader(w, r.Body, 1)
	defer func() { _ = body.Close() }()
	var b [1]byte
	n, err := io.ReadFull(body, b[:])
	if n > 0 {
		return false
	}
	return errors.Is(err, io.EOF)
}
