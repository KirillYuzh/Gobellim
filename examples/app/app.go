package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"

	gobellim "github.com/KirillYuzh/Gobellim"
)

const maxRequestBodyBytes = 16 << 10

var (
	errMissingAuth = errors.New("missing X-Tenant or X-User")
	errUnknownUser = errors.New("unknown user")
	orderIDRE      = regexp.MustCompile(`ORD-[0-9]+`)
)

// userRoles is a deliberately tiny demo identity table. In production the
// Principal comes from the application's real authentication layer.
var userRoles = map[string][]string{
	"agent":   {"agent"},
	"manager": {"manager"},
}

// AssistantInput carries fields trusted by gobellim or addressable by handle.
type AssistantInput struct {
	TenantID string `json:"tenant_id" gobellim:"required,source=principal"`
	OrderID  string `json:"order_id,omitempty" gobellim:"ref"`
	Message  string `json:"message" gobellim:"required,sensitivity=patterns"`
}

// AssistantOutput is the final structured answer of the assistant task.
type AssistantOutput struct {
	Answer string `json:"answer" gobellim:"required"`
}

// TriageInput allows grounding of the order id through a task input handle.
type TriageInput struct {
	TenantID string `json:"tenant_id" gobellim:"required,source=principal"`
	TicketID string `json:"ticket_id" gobellim:"required,source=application"`
	OrderID  string `json:"order_id" gobellim:"required,ref,source=application"`
	Text     string `json:"text" gobellim:"required,sensitivity=patterns"`
}

// TriageOutput is the final structured answer when no action was escalated.
type TriageOutput struct {
	Category string `json:"category" gobellim:"required,oneof=billing|technical|other"`
	Reply    string `json:"reply" gobellim:"required"`
}

type readOrderArgs struct {
	OrderID string `json:"order_id" gobellim:"required,ground=order_id"`
}

type readOrderResult struct {
	ID          string `json:"id"`
	Customer    string `json:"customer"`
	AmountCents int    `json:"amount_cents"`
	Status      string `json:"status"`
}

type listOrdersArgs struct{}

type orderSummary struct {
	ID          string `json:"id"`
	Customer    string `json:"customer"`
	AmountCents int    `json:"amount_cents"`
	Status      string `json:"status"`
}

type listOrdersResult struct {
	Orders []orderSummary `json:"orders"`
}

type refundArgs struct {
	OrderID string `json:"order_id" gobellim:"required,ground=order_id"`
	Cents   int    `json:"cents" gobellim:"min=1,max=50000"`
}

type pendingEntry struct {
	mu        sync.Mutex
	action    *gobellim.PendingAction
	requester gobellim.Principal
	state     string
}

type app struct {
	store     *store
	authz     gobellim.Authorizer
	engine    *gobellim.Engine
	assistant *gobellim.Task[AssistantInput, AssistantOutput]
	triage    *gobellim.Task[TriageInput, TriageOutput]

	mu      sync.Mutex
	pending map[string]*pendingEntry
}

type appAuthorizer struct{}

// newAuthorizer implements a tiny role/permission matrix and checks tenant
// binding on every resource.
func newAuthorizer() gobellim.Authorizer { return appAuthorizer{} }

func (appAuthorizer) Allowed(_ context.Context, p gobellim.Principal, permission string, resource gobellim.Resource) (bool, error) {
	if err := p.Validate(); err != nil {
		return false, nil
	}
	if resource.TenantID == "" || resource.TenantID != p.Tenant {
		return false, nil
	}
	switch permission {
	case "orders:read", "orders:refund":
		return p.HasRole("agent") || p.HasRole("manager"), nil
	case "orders:refund:approve":
		return p.HasRole("manager"), nil
	default:
		return false, nil
	}
}

// newApp wires the store, authorizer, tasks and an audit sink. Tests can
// provide their own sink; main provides gobellim.SlogSink.
func newApp(model gobellim.Model, audit gobellim.Sink) (*app, error) {
	s := newStore()
	authz := newAuthorizer()
	engine, err := gobellim.New(
		gobellim.WithModel(model),
		gobellim.WithAuthorizer(authz),
		gobellim.WithAudit(audit),
		gobellim.WithPolicyVersion("app-demo-v1"),
	)
	if err != nil {
		return nil, fmt.Errorf("create engine: %w", err)
	}

	readTool := gobellim.Tool[readOrderArgs, readOrderResult]{
		Name:        "orders.read",
		Description: "Read one order by its task input handle.",
		Operation:   gobellim.Read,
		Permission:  "orders:read",
		Target: func(_ gobellim.Principal, a readOrderArgs) gobellim.Resource {
			if o, ok := s.orderAnyTenant(a.OrderID); ok {
				return gobellim.Resource{Type: "order", ID: o.ID, TenantID: o.TenantID}
			}
			return gobellim.Resource{Type: "order", ID: a.OrderID}
		},
		Run: func(_ context.Context, p gobellim.Principal, a readOrderArgs) (readOrderResult, error) {
			o, ok := s.getOrder(p.Tenant, a.OrderID)
			if !ok {
				return readOrderResult{}, fmt.Errorf("order not found")
			}
			return readOrderResult{
				ID:          o.ID,
				Customer:    o.Customer,
				AmountCents: o.AmountCents,
				Status:      o.Status,
			}, nil
		},
	}

	listTool := gobellim.Tool[listOrdersArgs, listOrdersResult]{
		Name:        "orders.list",
		Description: "List orders of the current tenant.",
		Operation:   gobellim.Read,
		Permission:  "orders:read",
		Target: func(p gobellim.Principal, _ listOrdersArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order-list", ID: p.Tenant, TenantID: p.Tenant}
		},
		Run: func(_ context.Context, p gobellim.Principal, _ listOrdersArgs) (listOrdersResult, error) {
			orders := s.listOrders(p.Tenant)
			out := listOrdersResult{Orders: make([]orderSummary, 0, len(orders))}
			for _, o := range orders {
				out.Orders = append(out.Orders, orderSummary{
					ID:          o.ID,
					Customer:    o.Customer,
					AmountCents: o.AmountCents,
					Status:      o.Status,
				})
			}
			return out, nil
		},
	}

	refundTool := gobellim.Tool[refundArgs, RefundResult]{
		Name:        "orders.refund",
		Description: "Propose a refund for an order. Requires human approval and grounded order handle.",
		Operation:   gobellim.Write,
		Permission:  "orders:refund",
		Target: func(_ gobellim.Principal, a refundArgs) gobellim.Resource {
			if o, ok := s.orderAnyTenant(a.OrderID); ok {
				return gobellim.Resource{Type: "order", ID: o.ID, TenantID: o.TenantID}
			}
			return gobellim.Resource{Type: "order", ID: a.OrderID}
		},
		Validate: func(_ context.Context, p gobellim.Principal, a refundArgs) error {
			if a.Cents < 1 || a.Cents > maxRefundCents {
				return fmt.Errorf("refund amount is out of range")
			}
			o, ok := s.getOrder(p.Tenant, a.OrderID)
			if !ok {
				return fmt.Errorf("order not found")
			}
			if o.Status == "refunded" {
				return fmt.Errorf("order is already refunded")
			}
			if a.Cents > o.AmountCents {
				return fmt.Errorf("refund exceeds order amount")
			}
			return nil
		},
		Run: func(_ context.Context, p gobellim.Principal, a refundArgs) (RefundResult, error) {
			return s.refund(p.Tenant, a.OrderID, a.Cents)
		},
	}

	assistantTask, err := gobellim.NewTask[AssistantInput, AssistantOutput](engine, gobellim.TaskConfig{
		Name: "assistant.orders",
		Instruction: "You are a support assistant. Use the orders.list or orders.read tool to inspect orders. " +
			"Return only a JSON object matching the schema with a short one-line answer. " +
			"Do not put raw JSON or line breaks inside the answer string.",
		Tools: []gobellim.ToolDef{readTool, listTool},
	})
	if err != nil {
		return nil, fmt.Errorf("build assistant task: %w", err)
	}

	triageTask, err := gobellim.NewTask[TriageInput, TriageOutput](engine, gobellim.TaskConfig{
		Name: "ticket.triage",
		Instruction: "Classify the ticket. First call orders.read using the provided order handle. " +
			"If a refund is justified, call orders.refund with the grounded order handle and the requested cents; " +
			"otherwise return a JSON object matching the schema with a short one-line reply. " +
			"Return only a JSON object matching the schema when no action is proposed. Do not put line breaks inside strings.",
		Tools: []gobellim.ToolDef{readTool, refundTool},
	})
	if err != nil {
		return nil, fmt.Errorf("build triage task: %w", err)
	}

	return &app{
		store:     s,
		authz:     authz,
		engine:    engine,
		assistant: assistantTask,
		triage:    triageTask,
		pending:   make(map[string]*pendingEntry),
	}, nil
}

func newHandler(a *app) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.handleHealth)
	mux.HandleFunc("GET /api/orders", a.handleListOrders)
	mux.HandleFunc("GET /api/orders/{id}", a.handleGetOrder)
	mux.HandleFunc("POST /api/assistant", a.handleAssistant)
	mux.HandleFunc("POST /api/tickets/triage", a.handleTriage)
	mux.HandleFunc("POST /api/approvals/{pending_id}", a.handleApproval)
	return mux
}

func principalFromRequest(r *http.Request) (gobellim.Principal, error) {
	tenant := strings.TrimSpace(r.Header.Get("X-Tenant"))
	user := strings.TrimSpace(r.Header.Get("X-User"))
	if tenant == "" || user == "" {
		return gobellim.Principal{}, errMissingAuth
	}
	roles, ok := userRoles[user]
	if !ok {
		return gobellim.Principal{}, errUnknownUser
	}
	return gobellim.Principal{
		UserID: user,
		Tenant: tenant,
		Roles:  append([]string(nil), roles...),
	}, nil
}

func requirePrincipal(w http.ResponseWriter, r *http.Request) (gobellim.Principal, bool) {
	p, err := principalFromRequest(r)
	switch {
	case err == nil:
		return p, true
	case errors.Is(err, errMissingAuth):
		writeError(w, http.StatusUnauthorized, "X-Tenant and X-User headers are required")
	default:
		writeError(w, http.StatusForbidden, "unknown user")
	}
	return gobellim.Principal{}, false
}

func (a *app) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *app) handleListOrders(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	allowed, err := a.authz.Allowed(r.Context(), p, "orders:read", gobellim.Resource{
		Type: "order-list", ID: p.Tenant, TenantID: p.Tenant,
	})
	if err != nil || !allowed {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	orders := a.store.listOrders(p.Tenant)
	writeJSON(w, http.StatusOK, map[string]any{"orders": orders})
}

func (a *app) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "order id is required")
		return
	}
	allowed, err := a.authz.Allowed(r.Context(), p, "orders:read", gobellim.Resource{
		Type: "order", ID: id, TenantID: p.Tenant,
	})
	if err != nil || !allowed {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	o, ok := a.store.getOrder(p.Tenant, id)
	if !ok {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	writeJSON(w, http.StatusOK, o)
}

type assistantRequest struct {
	Message string `json:"message"`
	OrderID string `json:"order_id,omitempty"`
}

func (a *app) handleAssistant(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	var req assistantRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		writeError(w, http.StatusBadRequest, "message is required")
		return
	}
	orderID := strings.TrimSpace(req.OrderID)
	if orderID == "" {
		orderID = orderIDRE.FindString(req.Message)
	}
	res, err := a.assistant.Run(r.Context(), p, AssistantInput{
		TenantID: p.Tenant,
		OrderID:  orderID,
		Message:  req.Message,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "assistant run failed")
		return
	}
	if res.Status != gobellim.TaskCompleted {
		writeError(w, http.StatusInternalServerError, "assistant did not complete")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "completed",
		"run_id":     res.RunID,
		"answer":     res.Output.Answer,
		"tool_calls": toolCallViews(res.ToolCalls),
	})
}

type triageRequest struct {
	TicketID string `json:"ticket_id"`
	Text     string `json:"text"`
}

func (a *app) handleTriage(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	var req triageRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	req.TicketID = strings.TrimSpace(req.TicketID)
	req.Text = strings.TrimSpace(req.Text)
	if req.TicketID == "" || req.Text == "" {
		writeError(w, http.StatusBadRequest, "ticket_id and text are required")
		return
	}
	ticket, ok := a.store.getTicket(p.Tenant, req.TicketID)
	if !ok {
		writeError(w, http.StatusNotFound, "ticket not found")
		return
	}
	res, err := a.triage.Run(r.Context(), p, TriageInput{
		TenantID: p.Tenant,
		TicketID: ticket.ID,
		OrderID:  ticket.OrderID,
		Text:     req.Text,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "triage run failed")
		return
	}
	switch res.Status {
	case gobellim.TaskApprovalRequired:
		if res.Pending == nil {
			writeError(w, http.StatusInternalServerError, "approval required without pending action")
			return
		}
		pendingID, err := newPendingID()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not create pending id")
			return
		}
		a.mu.Lock()
		a.pending[pendingID] = &pendingEntry{
			action:    res.Pending,
			requester: p,
			state:     "pending",
		}
		a.mu.Unlock()
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":     "approval_required",
			"run_id":     res.RunID,
			"pending_id": pendingID,
			"card":       res.Pending.Card,
			"tool_calls": toolCallViews(res.ToolCalls),
		})
	case gobellim.TaskCompleted:
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "completed",
			"run_id":     res.RunID,
			"output":     res.Output,
			"tool_calls": toolCallViews(res.ToolCalls),
		})
	default:
		writeError(w, http.StatusInternalServerError, "triage did not complete")
	}
}

type approvalRequest struct {
	Decision string `json:"decision"`
}

func (a *app) handleApproval(w http.ResponseWriter, r *http.Request) {
	approver, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	var req approvalRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	req.Decision = strings.TrimSpace(req.Decision)
	if req.Decision != "approve" && req.Decision != "reject" {
		writeError(w, http.StatusBadRequest, "decision must be approve or reject")
		return
	}
	pendingID := r.PathValue("pending_id")
	if pendingID == "" {
		writeError(w, http.StatusNotFound, "pending action not found")
		return
	}
	a.mu.Lock()
	entry := a.pending[pendingID]
	a.mu.Unlock()
	if entry == nil {
		writeError(w, http.StatusNotFound, "pending action not found")
		return
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()

	if approver.Tenant != entry.action.Tenant {
		writeError(w, http.StatusForbidden, "approver tenant mismatch")
		return
	}
	allowed, err := a.authz.Allowed(r.Context(), approver, "orders:refund:approve", gobellim.Resource{
		Type: "approval", ID: entry.action.RunID, TenantID: entry.action.Tenant,
	})
	if err != nil || !allowed {
		writeError(w, http.StatusForbidden, "approver is not allowed")
		return
	}
	if entry.state != "pending" {
		writeError(w, http.StatusConflict, "approval already decided")
		return
	}

	if req.Decision == "reject" {
		entry.state = "rejected"
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "rejected",
			"pending_id": pendingID,
		})
		return
	}

	out, rec, err := a.triage.ExecuteApproved(r.Context(), entry.requester, approver, entry.action)
	if err != nil {
		switch {
		case errors.Is(err, gobellim.ErrApprovalReplay):
			writeError(w, http.StatusConflict, "approval already used")
		case errors.Is(err, gobellim.ErrApprovalExpired):
			writeError(w, http.StatusConflict, "approval expired")
		case errors.Is(err, gobellim.ErrApprovalInvalid):
			writeError(w, http.StatusForbidden, "approval rejected")
		default:
			writeError(w, http.StatusInternalServerError, "approval failed")
		}
		return
	}
	entry.state = "approved"
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "approved",
		"pending_id": pendingID,
		"run_id":     entry.action.RunID,
		"result":     out,
		"tool_call":  toolCallViewOf(rec),
	})
}

type toolCallView struct {
	Name      string   `json:"name"`
	Operation string   `json:"operation"`
	Decision  string   `json:"decision"`
	Rules     []string `json:"rules,omitempty"`
	Executed  bool     `json:"executed"`
}

func toolCallViews(records []gobellim.ToolCallRecord) []toolCallView {
	out := make([]toolCallView, 0, len(records))
	for _, r := range records {
		out = append(out, toolCallViewOf(r))
	}
	return out
}

func toolCallViewOf(r gobellim.ToolCallRecord) toolCallView {
	return toolCallView{
		Name:      r.Name,
		Operation: r.Operation.String(),
		Decision:  r.Decision.Kind.String(),
		Rules:     append([]string(nil), r.Decision.RuleIDs...),
		Executed:  r.Executed,
	}
}

func newPendingID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON body")
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeError(w, http.StatusBadRequest, "invalid JSON body")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
