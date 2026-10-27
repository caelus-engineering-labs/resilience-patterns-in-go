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
//	GET  /healthz   always 200, does not touch inventory
//	POST /orders    {"sku": "...", "qty": n}
type Server struct {
	Inventory *InventoryClient
	nextID    atomic.Int64
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /orders", s.placeOrder)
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

	switch {
	case errors.Is(err, ErrUnknownSKU):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, ErrOutOfStock):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, ErrTimeout):
		log.Printf("order %s x%d timed out after %v: %v", req.SKU, req.Qty, took, err)
		writeError(w, http.StatusGatewayTimeout, err)
	case err != nil:
		log.Printf("order %s x%d failed after %v: %v", req.SKU, req.Qty, took, err)
		writeError(w, http.StatusBadGateway, fmt.Errorf("inventory unavailable: %w", err))
	default:
		o := Order{
			ID:            fmt.Sprintf("ord-%d", s.nextID.Add(1)),
			SKU:           res.SKU,
			Qty:           res.Qty,
			ReservationID: res.ID,
			Status:        "confirmed",
		}
		log.Printf("order %s confirmed: %s x%d in %v", o.ID, o.SKU, o.Qty, took)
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
