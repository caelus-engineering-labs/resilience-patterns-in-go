package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
	"time"
)

// Order is what the caller gets back, from POST /orders and GET /orders/{id}.
type Order struct {
	ID            string `json:"id"`
	SKU           string `json:"sku"`
	Qty           int    `json:"qty"`
	Status        string `json:"status"` // one of the Status constants
	ReservationID string `json:"reservation_id,omitempty"`
	Reason        string `json:"reason,omitempty"` // why it is pending, rejected or failed

	key        string    // idempotency key, the same for every attempt to reserve this order
	acceptedAt time.Time // when it was accepted as pending
}

// Server exposes order placement over HTTP.
//
//	GET  /healthz       always 200, does not touch inventory; shows the circuit
//	                    state, bulkhead slots in use and pending orders
//	POST /orders        {"sku": "...", "qty": n}; rate limited per X-Client-ID;
//	                    X-Priority: low is passed on to inventory
//	GET  /orders/{id}   the order and its status
type Server struct {
	Inventory *InventoryClient

	// Limiter guards POST /orders, per client. nil means no limit.
	Limiter Limiter

	// Fallback, when enabled, accepts orders as pending while inventory is
	// unavailable. Run Reconcile in the background to settle them.
	Fallback FallbackConfig

	// Deadline is the most time one order may take, across every attempt,
	// hedge and backoff wait. 0 means no limit beyond the per-attempt timeout.
	Deadline time.Duration

	nextID atomic.Int64
	book   orderBook
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		circuit := "disabled"
		if b := s.Inventory.Breaker; b != nil {
			circuit = b.State().String()
		}
		inFlight := "no limit"
		if b := s.Inventory.Bulkhead; b != nil {
			inFlight = fmt.Sprintf("%d of %d", b.InFlight(), b.cfg.MaxConcurrent)
		}
		budget := "no budget"
		if b := s.Inventory.Retry.Budget; b != nil {
			budget = fmt.Sprintf("%.1f of %.0f", b.Balance(), b.cfg.Max)
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "inventory_circuit": circuit,
			"inventory_in_flight": inFlight, "pending_orders": s.book.pendingCount(), "retry_budget": budget})
	})
	mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		o, ok := s.book.get(r.PathValue("id"))
		if !ok {
			writeError(w, http.StatusNotFound, errors.New("no such order"))
			return
		}
		writeJSON(w, http.StatusOK, o)
	})
	var orders http.Handler = http.HandlerFunc(s.placeOrder)
	if s.Limiter != nil {
		orders = RateLimit(s.Limiter, log.Printf, orders)
	}
	mux.Handle("POST /orders", orders)
	return mux
}

func (s *Server) placeOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SKU string `json:"sku"`
		Qty int    `json:"qty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SKU == "" || req.Qty <= 0 {
		writeError(w, http.StatusBadRequest, errors.New(`want {"sku": "...", "qty": n} with n > 0`))
		return
	}

	ctx := r.Context()
	if r.Header.Get(priorityHeader) == "low" { // passed on, like the deadline
		ctx = WithLowPriority(ctx)
	}
	if s.Deadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, s.Deadline, ErrDeadline)
		defer cancel()
	}

	start := time.Now()
	key := s.Inventory.NewKey()
	res, err := s.Inventory.ReserveWithKey(ctx, key, req.SKU, req.Qty)
	took := time.Since(start).Round(time.Millisecond)
	if err != nil && r.Context().Err() == nil && errors.Is(context.Cause(ctx), ErrDeadline) {
		// Our own budget ran out. Whatever the last attempt said ("context
		// deadline exceeded" somewhere inside a transport error) is just noise.
		err = fmt.Errorf("%w: all %v used up", ErrDeadline, s.Deadline)
	}

	// One log line per order: what was asked, what we answered, how long it took.
	what := fmt.Sprintf("%s x%d", req.SKU, req.Qty)
	switch {
	case errors.Is(err, ErrUnknownSKU):
		log.Printf("%s -> 404 unknown sku (%v)", what, took)
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, ErrOutOfStock):
		log.Printf("%s -> 409 out of stock (%v)", what, took)
		writeError(w, http.StatusConflict, err)
	case r.Context().Err() != nil:
		log.Printf("%s -> caller hung up after %v, nobody to answer", what, took)
	case s.Fallback.Enabled && IsInventoryUnavailable(err):
		s.acceptAsPending(w, what, key, req.SKU, req.Qty, err, took)
	case errors.Is(err, ErrDeadline), errors.Is(err, ErrNoTimeLeft):
		log.Printf("%s -> 504 out of time after %v: %v", what, took, err)
		writeError(w, http.StatusGatewayTimeout, err)
	case errors.Is(err, ErrShed):
		log.Printf("%s -> 503 inventory is shedding load after %v: %v", what, took, err)
		writeError(w, http.StatusServiceUnavailable, err)
	case errors.Is(err, ErrBulkheadFull):
		log.Printf("%s -> 503 refused by the bulkhead, inventory not called: %v (%v)", what, err, took)
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("orders is at capacity for inventory calls: %w", err))
	case errors.Is(err, ErrCircuitOpen):
		log.Printf("%s -> 503 refused by the breaker, inventory not called: %v (%v)", what, err, took)
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("inventory unavailable: %w", err))
	case errors.Is(err, ErrTimeout):
		log.Printf("%s -> 504 gave up after %v: %v", what, took, err)
		writeError(w, http.StatusGatewayTimeout, err)
	case err != nil:
		log.Printf("%s -> 502 failed after %v: %v", what, took, err)
		writeError(w, http.StatusBadGateway, fmt.Errorf("inventory unavailable: %w", err))
	default:
		o := &Order{
			ID:            s.newOrderID(),
			SKU:           res.SKU,
			Qty:           res.Qty,
			ReservationID: res.ID,
			Status:        StatusConfirmed,
			key:           key,
		}
		s.book.add(o)
		log.Printf("%s -> 201 %s confirmed in %v", what, o.ID, took)
		writeJSON(w, http.StatusCreated, o)
	}
}

// acceptAsPending is the fallback: inventory could not answer, so instead of
// an error the caller gets 202 Accepted and an order to check on later. The
// order keeps its idempotency key, so if one of the failed attempts did in
// fact reserve the stock, the reconciler gets that reservation back rather
// than making a second one.
func (s *Server) acceptAsPending(w http.ResponseWriter, what, key, sku string, qty int, cause error, took time.Duration) {
	o := &Order{
		ID:         s.newOrderID(),
		SKU:        sku,
		Qty:        qty,
		Status:     StatusPending,
		Reason:     fmt.Sprintf("inventory unavailable (%v); will reserve when it is back", cause),
		key:        key,
		acceptedAt: time.Now(),
	}
	n, ok := s.book.addPending(o, s.Fallback.MaxPending)
	if !ok {
		log.Printf("%s -> 503 no fallback: already %d orders PENDING, the most allowed (%v)", what, n, took)
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("inventory unavailable and too many orders already pending: %w", cause))
		return
	}
	log.Printf("%s -> 202 %s PENDING: inventory unavailable (%v). %d order(s) pending (%v)", what, o.ID, cause, n, took)
	w.Header().Set("Location", "/orders/"+o.ID)
	writeJSON(w, http.StatusAccepted, o)
}

func (s *Server) newOrderID() string { return fmt.Sprintf("ord-%d", s.nextID.Add(1)) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
