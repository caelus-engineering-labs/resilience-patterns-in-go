package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Server exposes the Store over HTTP.
//
//	GET  /healthz          always 200, never faulted
//	GET  /stock/{sku}      units left
//	POST /reservations     {"sku": "...", "qty": n}, optional Idempotency-Key header
//	GET  /admin/faults     current fault config
//	PUT  /admin/faults     replace it, e.g. {"latency": "2s", "fail_rate": 0.5}
//	GET  /admin/shedding   current load shedding config
//	PUT  /admin/shedding   replace it, e.g. {"max_queue": 4, "max_queue_low": 1}
type Server struct {
	Store  *Store
	Faults *Faults

	// Shedder refuses requests when too many are already waiting for a
	// worker. nil means off; PUT /admin/shedding can turn it on.
	Shedder  *Shedder
	shedOnce sync.Once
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
	mux.HandleFunc("GET /admin/shedding", s.getShedding)
	mux.HandleFunc("PUT /admin/shedding", s.putShedding)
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

		// The caller's deadline, if it sent one: refuse work that cannot
		// finish in time, and bound the rest by it.
		if budget, ok := callerBudget(r); ok {
			typical := s.Faults.Get().Latency
			if budget <= 0 || budget < typical {
				why := fmt.Sprintf("the work takes about %v, the caller allows only %v", typical, budget)
				if budget <= 0 {
					why = "the caller's deadline has already passed"
				}
				log.Printf("%s %s refused up front: %s", r.Method, r.URL.Path, why)
				refuseForDeadline(w, why)
				return
			}
			ctx, cancel := context.WithTimeoutCause(r.Context(), budget, errCallerDeadline)
			defer cancel()
			r = r.WithContext(ctx)
		}
		stopped := func() bool { // did the caller's deadline end this, rather than a hang-up?
			if !errors.Is(context.Cause(r.Context()), errCallerDeadline) {
				return false
			}
			log.Printf("%s %s stopped: the caller's deadline passed, nobody is waiting for this any more", r.Method, r.URL.Path)
			refuseForDeadline(w, "the caller's deadline passed before the work was done")
			return true
		}

		// Load shedding: refuse now, cheaply, rather than join a queue that is
		// already too long. Checked before queueing, so a shed request costs
		// no worker time at all.
		priority := r.Header.Get(priorityHeader)
		if ok, why := s.shedder().Admit(priority, s.Faults.Waiting(), s.Faults.AllBusy()); !ok {
			log.Printf("%s %s SHED (%s priority): %s", r.Method, r.URL.Path, priorityName(priority), why)
			shed(w, why)
			return
		}

		release, err := s.Faults.Worker(r.Context()) // queue for a worker, if there is a limit
		if err != nil {
			stopped()
			return // the caller gave up while queued
		}
		defer release()

		if err := s.Faults.Inject(r.Context()); err != nil {
			if errors.Is(err, ErrInjected) {
				writeError(w, http.StatusServiceUnavailable, err)
				return
			}
			stopped()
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

// Deadline propagation. A caller sends the time it is still willing to wait
// as a number of milliseconds. Relative, not an absolute time, so the two
// machines' clocks do not have to agree. gRPC does the same.
const (
	timeoutHeader         = "X-Request-Timeout-Ms"
	deadlineRefusedHeader = "X-Deadline-Exceeded" // on a 504, tells the caller it was the deadline
)

var errCallerDeadline = errors.New("caller's deadline passed")

func callerBudget(r *http.Request) (time.Duration, bool) {
	ms, err := strconv.ParseInt(r.Header.Get(timeoutHeader), 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

func refuseForDeadline(w http.ResponseWriter, why string) {
	w.Header().Set(deadlineRefusedHeader, "true")
	writeError(w, http.StatusGatewayTimeout, errors.New(why))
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
		budget := ""
		if b, ok := callerBudget(r); ok {
			budget = fmt.Sprintf(", caller allowed %v", b)
		}
		if rec.status == 0 { // handler wrote nothing because the caller went away
			log.Printf("%s %s -> abandoned after %v, caller hung up%s", r.Method, r.URL.Path, took, budget)
			return
		}
		log.Printf("%s %s -> %d %s (%v%s)", r.Method, r.URL.Path, rec.status, http.StatusText(rec.status), took, budget)
	})
}
