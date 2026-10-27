package orders

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// Order statuses. Only pending ever changes, and only once.
const (
	StatusConfirmed = "confirmed" // stock reserved
	StatusPending   = "pending"   // accepted while inventory was unavailable; not reserved yet
	StatusRejected  = "rejected"  // was pending; inventory then said no (out of stock, unknown sku)
	StatusFailed    = "failed"    // was pending; could not be reserved within GiveUpAfter
)

// FallbackConfig is everything about the fallback that is tuned from outside.
//
// With the fallback on, an order that cannot reach inventory is not turned
// away. It is accepted as pending (202), and a reconciler keeps trying to
// reserve it in the background until it is confirmed, rejected, or given up on.
type FallbackConfig struct {
	Enabled     bool
	MaxPending  int           // pending orders held at once; beyond this, orders get 503 again
	RetryEvery  time.Duration // how often the reconciler retries pending orders
	GiveUpAfter time.Duration // a pending order not reserved by then fails
}

// orderBook keeps every order in memory, and the pending ones in arrival order.
type orderBook struct {
	mu      sync.Mutex
	byID    map[string]*Order
	pending []string // IDs, oldest first
}

func (b *orderBook) add(o *Order) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addLocked(o)
}

func (b *orderBook) addLocked(o *Order) {
	if b.byID == nil {
		b.byID = map[string]*Order{}
	}
	b.byID[o.ID] = o
}

// addPending stores o as pending, unless max are pending already.
func (b *orderBook) addPending(o *Order, max int) (pending int, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) >= max {
		return len(b.pending), false
	}
	b.addLocked(o)
	b.pending = append(b.pending, o.ID)
	return len(b.pending), true
}

func (b *orderBook) get(id string) (Order, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.byID[id]
	if !ok {
		return Order{}, false
	}
	return *o, true
}

// pendingOrders returns copies of the pending orders, oldest first.
func (b *orderBook) pendingOrders() []Order {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Order, 0, len(b.pending))
	for _, id := range b.pending {
		out = append(out, *b.byID[id])
	}
	return out
}

func (b *orderBook) pendingCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

// settle moves a pending order to its final status.
func (b *orderBook) settle(id, status, reservationID, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o := b.byID[id]
	o.Status, o.ReservationID, o.Reason = status, reservationID, reason
	for i, p := range b.pending {
		if p == id {
			b.pending = append(b.pending[:i], b.pending[i+1:]...)
			break
		}
	}
}

// Reconcile retries pending orders every RetryEvery until ctx ends.
func (s *Server) Reconcile(ctx context.Context) {
	t := time.NewTicker(s.Fallback.RetryEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.reconcileOnce(ctx)
		}
	}
}

// reconcileOnce gives up on pending orders that are too old, then tries to
// reserve the rest, oldest first. It stops at the first one that finds
// inventory still unavailable: the rest would only find the same, and
// hammering a dependency that is down is what the breaker is there to stop.
func (s *Server) reconcileOnce(ctx context.Context) {
	pending := s.book.pendingOrders()
	if len(pending) == 0 {
		return
	}

	var still []Order
	for _, o := range pending {
		if age := time.Since(o.acceptedAt); age > s.Fallback.GiveUpAfter {
			reason := fmt.Sprintf("inventory did not come back within %v", s.Fallback.GiveUpAfter)
			s.book.settle(o.ID, StatusFailed, "", reason)
			log.Printf("order %s PENDING -> FAILED: %s", o.ID, reason)
			continue
		}
		still = append(still, o)
	}

	for i, o := range still {
		// Low priority: nobody is waiting on the line for a pending order, so
		// an overloaded inventory should shed this before customer orders.
		res, err := s.Inventory.ReserveWithKey(WithLowPriority(ctx), o.key, o.SKU, o.Qty)
		waited := time.Since(o.acceptedAt).Round(time.Millisecond)
		switch {
		case err == nil:
			s.book.settle(o.ID, StatusConfirmed, res.ID, "")
			log.Printf("order %s PENDING -> CONFIRMED: reserved %s, %v after it was accepted", o.ID, res.ID, waited)
		case errors.Is(err, ErrOutOfStock), errors.Is(err, ErrUnknownSKU):
			s.book.settle(o.ID, StatusRejected, "", err.Error())
			log.Printf("order %s PENDING -> REJECTED: %v (inventory answered %v after it was accepted)", o.ID, err, waited)
		case IsInventoryUnavailable(err):
			log.Printf("reconciler: inventory still unavailable (%v). %d order(s) stay PENDING, next try in %v",
				err, len(still)-i, s.Fallback.RetryEvery)
			return
		default: // our request was refused for good, e.g. 422
			s.book.settle(o.ID, StatusFailed, "", err.Error())
			log.Printf("order %s PENDING -> FAILED: %v", o.ID, err)
		}
	}
}
