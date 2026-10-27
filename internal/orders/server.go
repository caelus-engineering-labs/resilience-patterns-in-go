package orders

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
	"time"
)

// Order is what the caller gets back once stock is reserved.
type Order struct {
	ID            string `json:"id"`
	SKU           string `json:"sku"`
	Qty           int    `json:"qty"`
	ReservationID string `json:"reservation_id"`
	Status        string `json:"status"`
}

// Server exposes order placement over HTTP.
//
//	GET  /healthz   always 200, does not touch inventory; shows the circuit
//	                state and how many bulkhead slots are in use
//	POST /orders    {"sku": "...", "qty": n}; rate limited per X-Client-ID
type Server struct {
	Inventory *InventoryClient

	// Limiter guards POST /orders, per client. nil means no limit.
	Limiter Limiter

	nextID atomic.Int64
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
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "inventory_circuit": circuit, "inventory_in_flight": inFlight})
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

	start := time.Now()
	res, err := s.Inventory.Reserve(r.Context(), req.SKU, req.Qty)
	took := time.Since(start).Round(time.Millisecond)

	// One log line per order: what was asked, what we answered, how long it took.
	what := fmt.Sprintf("%s x%d", req.SKU, req.Qty)
	switch {
	case errors.Is(err, ErrUnknownSKU):
		log.Printf("%s -> 404 unknown sku (%v)", what, took)
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, ErrOutOfStock):
		log.Printf("%s -> 409 out of stock (%v)", what, took)
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, ErrBulkheadFull):
		log.Printf("%s -> 503 refused by the bulkhead, inventory not called: %v (%v)", what, err, took)
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("orders is at capacity for inventory calls: %w", err))
	case errors.Is(err, ErrCircuitOpen):
		log.Printf("%s -> 503 refused by the breaker, inventory not called: %v (%v)", what, err, took)
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("inventory unavailable: %w", err))
	case r.Context().Err() != nil:
		log.Printf("%s -> caller hung up after %v, nobody to answer", what, took)
	case errors.Is(err, ErrTimeout):
		log.Printf("%s -> 504 gave up after %v: %v", what, took, err)
		writeError(w, http.StatusGatewayTimeout, err)
	case err != nil:
		log.Printf("%s -> 502 failed after %v: %v", what, took, err)
		writeError(w, http.StatusBadGateway, fmt.Errorf("inventory unavailable: %w", err))
	default:
		o := Order{
			ID:            fmt.Sprintf("ord-%d", s.nextID.Add(1)),
			SKU:           res.SKU,
			Qty:           res.Qty,
			ReservationID: res.ID,
			Status:        "confirmed",
		}
		log.Printf("%s -> 201 %s confirmed in %v", what, o.ID, took)
		writeJSON(w, http.StatusCreated, o)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
