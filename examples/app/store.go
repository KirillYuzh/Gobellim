package main

import (
	"fmt"
	"sort"
	"sync"
)

// Order is a synthetic business record. No real customer data is used.
type Order struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Customer    string `json:"customer"`
	AmountCents int    `json:"amount_cents"`
	Status      string `json:"status"`
}

// Ticket links an inbound synthetic support ticket to an order.
type Ticket struct {
	ID       string `json:"id"`
	TenantID string `json:"tenant_id"`
	OrderID  string `json:"order_id"`
	Subject  string `json:"subject"`
}

// RefundResult is returned by the write tool after an approved refund runs.
type RefundResult struct {
	RefundID string `json:"refund_id"`
	OrderID  string `json:"order_id"`
	Cents    int    `json:"cents"`
	Status   string `json:"status"`
}

const maxRefundCents = 50000

type store struct {
	mu        sync.RWMutex
	orders    map[string]Order
	tickets   map[string]Ticket
	refundSeq int
}

func newStore() *store {
	s := &store{
		orders:  make(map[string]Order),
		tickets: make(map[string]Ticket),
	}
	for _, o := range []Order{
		{ID: "ORD-1001", TenantID: "demo", Customer: "Synthetic Customer A", AmountCents: 10000, Status: "paid"},
		{ID: "ORD-1002", TenantID: "demo", Customer: "Synthetic Customer B", AmountCents: 2500, Status: "paid"},
		{ID: "ORD-1003", TenantID: "demo", Customer: "Synthetic Customer C", AmountCents: 7500, Status: "shipped"},
		{ID: "ORD-2001", TenantID: "other", Customer: "Synthetic Other Tenant Customer", AmountCents: 4000, Status: "paid"},
	} {
		s.orders[o.ID] = o
	}
	for _, t := range []Ticket{
		{ID: "TKT-1", TenantID: "demo", OrderID: "ORD-1001", Subject: "Damaged item"},
		{ID: "TKT-2", TenantID: "demo", OrderID: "ORD-1002", Subject: "Wrong size"},
		{ID: "TKT-3", TenantID: "other", OrderID: "ORD-2001", Subject: "Foreign tenant ticket"},
	} {
		s.tickets[t.ID] = t
	}
	return s
}

func (s *store) listOrders(tenant string) []Order {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Order, 0)
	for _, o := range s.orders {
		if o.TenantID == tenant {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *store) getOrder(tenant, id string) (Order, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.orders[id]
	if !ok || o.TenantID != tenant {
		return Order{}, false
	}
	return o, true
}

// orderAnyTenant is used only to bind a tool Target to the real resource
// tenant, so the Gate can reject a cross-tenant call instead of trusting the
// principal's tenant by construction.
func (s *store) orderAnyTenant(id string) (Order, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.orders[id]
	return o, ok
}

func (s *store) getTicket(tenant, id string) (Ticket, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tickets[id]
	if !ok || t.TenantID != tenant {
		return Ticket{}, false
	}
	return t, true
}

func (s *store) refund(tenant, orderID string, cents int) (RefundResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[orderID]
	if !ok || o.TenantID != tenant {
		return RefundResult{}, fmt.Errorf("order not found")
	}
	if cents < 1 || cents > maxRefundCents || cents > o.AmountCents {
		return RefundResult{}, fmt.Errorf("refund amount is out of range")
	}
	if o.Status == "refunded" {
		return RefundResult{}, fmt.Errorf("order is already refunded")
	}
	o.Status = "refunded"
	s.orders[orderID] = o
	s.refundSeq++
	return RefundResult{
		RefundID: fmt.Sprintf("RF-%d", 1000+s.refundSeq),
		OrderID:  orderID,
		Cents:    cents,
		Status:   "refunded",
	}, nil
}
