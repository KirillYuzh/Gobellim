package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"

	gobellim "github.com/KirillYuzh/Gobellim"
)

type order struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Customer    string `json:"customer"`
	AmountCents int    `json:"amount_cents"`
	Status      string `json:"status"`
}

type orderSummary struct {
	ID          string `json:"id"`
	Customer    string `json:"customer"`
	AmountCents int    `json:"amount_cents"`
	Status      string `json:"status"`
}

type readOrderResult struct {
	ID          string `json:"id"`
	Customer    string `json:"customer"`
	AmountCents int    `json:"amount_cents"`
	Status      string `json:"status"`
}

type listOrdersResult struct {
	Orders []orderSummary `json:"orders"`
}

type refundResult struct {
	RefundID string `json:"refund_id"`
	OrderID  string `json:"order_id"`
	Cents    int    `json:"cents"`
	Status   string `json:"status"`
}

const maxRefundCents = 50000

var orderIDRE = regexp.MustCompile(`ORD-[0-9]+`)

type demoStore struct {
	mu        sync.RWMutex
	orders    map[string]order
	refundSeq int
}

func newDemoStore() *demoStore {
	s := &demoStore{orders: make(map[string]order)}
	for _, o := range []order{
		{ID: "ORD-1001", TenantID: "demo", Customer: "Synthetic Customer A", AmountCents: 10000, Status: "paid"},
		{ID: "ORD-1002", TenantID: "demo", Customer: "Synthetic Customer B", AmountCents: 2500, Status: "paid"},
		{ID: "ORD-1003", TenantID: "demo", Customer: "Synthetic Customer C", AmountCents: 7500, Status: "shipped"},
		{ID: "ORD-2001", TenantID: "other", Customer: "Synthetic Other Tenant Customer", AmountCents: 4000, Status: "paid"},
	} {
		s.orders[o.ID] = o
	}
	return s
}

func (s *demoStore) listOrders(tenant string) []order {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]order, 0)
	for _, o := range s.orders {
		if o.TenantID == tenant {
			out = append(out, o)
		}
	}
	return out
}

func (s *demoStore) getOrder(tenant, id string) (order, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.orders[id]
	if !ok || o.TenantID != tenant {
		return order{}, false
	}
	return o, true
}

// orderAnyTenant lets a tool Target expose the real tenant of the resource, so
// the Gate can reject a cross-tenant call instead of copying the caller tenant.
func (s *demoStore) orderAnyTenant(id string) (order, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.orders[id]
	return o, ok
}

func (s *demoStore) refund(tenant, id string, cents int) (refundResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[id]
	if !ok || o.TenantID != tenant {
		return refundResult{}, errors.New("order not found")
	}
	if cents < 1 || cents > maxRefundCents || cents > o.AmountCents {
		return refundResult{}, errors.New("refund amount is out of range")
	}
	if o.Status == "refunded" {
		return refundResult{}, errors.New("order is already refunded")
	}
	o.Status = "refunded"
	s.orders[id] = o
	s.refundSeq++
	return refundResult{
		RefundID: fmt.Sprintf("RF-%d", 1000+s.refundSeq),
		OrderID:  id,
		Cents:    cents,
		Status:   "refunded",
	}, nil
}

// demoAuthorizer is a tiny RBAC matrix that also binds every resource to the
// caller's tenant. A real service plugs in its existing ACL here.
type demoAuthorizer struct{}

func (demoAuthorizer) Allowed(_ context.Context, p gobellim.Principal, permission string, r gobellim.Resource) (bool, error) {
	if err := p.Validate(); err != nil {
		return false, nil
	}
	if r.TenantID == "" || r.TenantID != p.Tenant {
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

type readArgs struct {
	OrderID string `json:"order_id" gobellim:"required,ground=order_id"`
}

type listArgs struct{}

type refundArgs struct {
	OrderID string `json:"order_id" gobellim:"required,ground=order_id"`
	Cents   int    `json:"cents" gobellim:"min=1,max=50000"`
}

func (d *demoStore) readTool(s *runSession) gobellim.Tool[readArgs, readOrderResult] {
	return gobellim.Tool[readArgs, readOrderResult]{
		Name:        "orders.read",
		Description: "Read one order by order_id. Pass the handle from the task input, e.g. <h1>.",
		Operation:   gobellim.Read,
		Permission:  "orders:read",
		Target: func(_ gobellim.Principal, a readArgs) gobellim.Resource {
			if o, ok := d.orderAnyTenant(a.OrderID); ok {
				return gobellim.Resource{Type: "order", ID: o.ID, TenantID: o.TenantID}
			}
			return gobellim.Resource{Type: "order", ID: a.OrderID}
		},
		Run: func(_ context.Context, p gobellim.Principal, a readArgs) (readOrderResult, error) {
			o, ok := d.getOrder(p.Tenant, a.OrderID)
			if !ok {
				err := errors.New("order not found")
				reportToolResult(s, "orders.read", readOrderResult{}, err)
				return readOrderResult{}, err
			}
			out := readOrderResult{ID: o.ID, Customer: o.Customer, AmountCents: o.AmountCents, Status: o.Status}
			reportToolResult(s, "orders.read", out, nil)
			return out, nil
		},
	}
}

func (d *demoStore) listTool(s *runSession) gobellim.Tool[listArgs, listOrdersResult] {
	return gobellim.Tool[listArgs, listOrdersResult]{
		Name:        "orders.list",
		Description: "List orders of the current tenant.",
		Operation:   gobellim.Read,
		Permission:  "orders:read",
		Target: func(p gobellim.Principal, _ listArgs) gobellim.Resource {
			return gobellim.Resource{Type: "order-list", ID: p.Tenant, TenantID: p.Tenant}
		},
		Run: func(_ context.Context, p gobellim.Principal, _ listArgs) (listOrdersResult, error) {
			orders := d.listOrders(p.Tenant)
			out := listOrdersResult{Orders: make([]orderSummary, 0, len(orders))}
			for _, o := range orders {
				out.Orders = append(out.Orders, orderSummary{
					ID:          o.ID,
					Customer:    o.Customer,
					AmountCents: o.AmountCents,
					Status:      o.Status,
				})
			}
			reportToolResult(s, "orders.list", out, nil)
			return out, nil
		},
	}
}

func (d *demoStore) refundTool(s *runSession) gobellim.Tool[refundArgs, refundResult] {
	return gobellim.Tool[refundArgs, refundResult]{
		Name:        "orders.refund",
		Description: "Refund an order. Requires human approval. Pass order_id handle from the task input and cents.",
		Operation:   gobellim.Write,
		Permission:  "orders:refund",
		Target: func(_ gobellim.Principal, a refundArgs) gobellim.Resource {
			if o, ok := d.orderAnyTenant(a.OrderID); ok {
				return gobellim.Resource{Type: "order", ID: o.ID, TenantID: o.TenantID}
			}
			return gobellim.Resource{Type: "order", ID: a.OrderID}
		},
		// Validate checks immutable constraints. The refunded state is guarded in
		// Run so a repeated approval reaches the nonce claim and returns Replay.
		Validate: func(_ context.Context, p gobellim.Principal, a refundArgs) error {
			if a.Cents < 1 || a.Cents > maxRefundCents {
				return errors.New("refund amount is out of range")
			}
			o, ok := d.getOrder(p.Tenant, a.OrderID)
			if !ok {
				return errors.New("order not found")
			}
			if a.Cents > o.AmountCents {
				return errors.New("refund exceeds order amount")
			}
			return nil
		},
		Run: func(_ context.Context, p gobellim.Principal, a refundArgs) (refundResult, error) {
			out, err := d.refund(p.Tenant, a.OrderID, a.Cents)
			reportToolResult(s, "orders.refund", out, err)
			return out, err
		},
	}
}

func newTaskEngine(mdl gobellim.Model, s *runSession) (*gobellim.Engine, error) {
	return gobellim.New(
		gobellim.WithModel(mdl),
		gobellim.WithAuthorizer(demoAuthorizer{}),
		gobellim.WithAudit(sessionSink{s: s}),
		gobellim.WithPolicyVersion("web-demo"),
	)
}

func reportToolResult[T any](s *runSession, name string, out T, err error) {
	if s == nil {
		return
	}
	if err != nil {
		s.Step("tool", name+" · ошибка", err.Error())
		return
	}
	s.Step("tool", name+" · результат", formatJSON(out))
}
