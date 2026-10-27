package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"
)

// Server exposes the Store over HTTP.
//
//	GET  /healthz          always 200, never faulted
//	GET  /stock/{sku}      units left
//	POST /reservations     {"sku": "...", "qty": n}, optional Idempotency-Key header
//	GET  /admin/faults     current fault config
//	PUT  /admin/faults     replace it, e.g. {"latency": "2s", "fail_rate": 0.5}
type Server struct {
	Store  *Store
	Faults *Faults
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.Handle("GET /stock/{sku}", s.faulty(s.getStock))
	mux.Handle("POST /reservations", s.faulty(s.reserve))
	mux.HandleFunc("GET /admin/faults", s.getFaults)
	mux.HandleFunc("PUT /admin/faults", s.putFaults)
	return logRequests(mux)
}

// faulty runs the fault injector before the real handler. Admin and health
// routes skip it so you can always fix a service you broke.
func (s *Server) faulty(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// net/http only notices a caller hanging up once the request body has
		// been read to EOF, so read it first or r.Context() never cancels.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		release, err := s.Faults.Worker(r.Context()) // queue for a worker, if there is a limit
		if err != nil {
			return // the caller gave up while queued
		}
		defer release()

		if err := s.Faults.Inject(r.Context()); err != nil {
			if errors.Is(err, ErrInjected) {
				writeError(w, http.StatusServiceUnavailable, err)
			}
			return // the caller hung up, nobody is listening
		}
		if s.Faults.LoseResponse() {
			next(discardWriter{http.Header{}}, r)                         // the work happens...
			writeError(w, http.StatusServiceUnavailable, ErrResponseLost) // ...but the caller never hears
			return
		}
		next(w, r)
	})
}

// discardWriter is a ResponseWriter that throws everything away.
type discardWriter struct{ h http.Header }

func (d discardWriter) Header() http.Header         { return d.h }
func (d discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d discardWriter) WriteHeader(int)             {}

func (s *Server) getStock(w http.ResponseWriter, r *http.Request) {
	sku := r.PathValue("sku")
	n, err := s.Store.Stock(sku)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sku": sku, "available": n})
}

func (s *Server) reserve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SKU string `json:"sku"`
		Qty int    `json:"qty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SKU == "" || req.Qty <= 0 {
		writeError(w, http.StatusBadRequest, errors.New(`want {"sku": "...", "qty": n} with n > 0`))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	res, replayed, err := s.Store.Reserve(key, req.SKU, req.Qty)
	switch {
	case errors.Is(err, ErrUnknownSKU):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, ErrInsufficientStock):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, ErrKeyReused):
		writeError(w, http.StatusUnprocessableEntity, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		if replayed {
			log.Printf("replayed %s for idempotency key %.8s…", res.ID, key)
			w.Header().Set("Idempotent-Replayed", "true")
		}
		writeJSON(w, http.StatusCreated, res)
	}
}

func (s *Server) getFaults(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Faults.Get())
}

func (s *Server) putFaults(w http.ResponseWriter, r *http.Request) {
	var cfg FaultConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.Faults.Set(cfg)
	log.Printf("faults now latency=%v jitter=%v fail_rate=%.2f fail_after_rate=%.2f workers=%d slow_rate=%.2f slow_latency=%v",
		cfg.Latency, cfg.Jitter, cfg.FailRate, cfg.FailAfterRate, cfg.Workers, cfg.SlowRate, cfg.SlowLatency)
	writeJSON(w, http.StatusOK, cfg)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// statusRecorder remembers the status code so the access log can print it.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// logRequests prints one line per request. In later patterns this is how you
// see retries and short-circuits from the downstream side.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		took := time.Since(start).Round(time.Millisecond)
		if rec.status == 0 { // handler wrote nothing because the caller went away
			log.Printf("%s %s -> abandoned after %v, caller hung up", r.Method, r.URL.Path, took)
			return
		}
		log.Printf("%s %s -> %d %s (%v)", r.Method, r.URL.Path, rec.status, http.StatusText(rec.status), took)
	})
}
