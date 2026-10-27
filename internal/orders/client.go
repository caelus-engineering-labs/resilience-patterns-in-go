// Package orders is the upstream service. Placing an order means reserving
// stock in the inventory service over REST.
package orders

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Business answers from inventory. These are not failures of the call itself,
// so no resilience pattern should ever retry them.
var (
	ErrUnknownSKU = errors.New("unknown sku")
	ErrOutOfStock = errors.New("out of stock")
)

// ErrTimeout means inventory did not answer within InventoryClient.Timeout.
// The outcome is unknown: the work may or may not have happened.
var ErrTimeout = errors.New("inventory timed out")

// Deadline errors. ErrDeadline: the order's whole time budget is used up.
// ErrNoTimeLeft: what is left is too little to be worth another try, either
// because inventory said so or because the next retry would start too late.
// Neither means inventory is unwell, so neither counts against the breaker,
// and neither is retried: the next try would have even less time.
var (
	ErrDeadline   = errors.New("order deadline passed")
	ErrNoTimeLeft = errors.New("not enough time left before the deadline")
)

// ErrShed means inventory refused the call to protect itself: too many
// requests were already waiting for it. It is healthy, just full. So this is
// retried (after a backoff, by which time the queue may have drained), it
// does not count against the breaker, and it does trigger the fallback.
var ErrShed = errors.New("inventory is shedding load")

// Headers shared with inventory.
const (
	timeoutHeader         = "X-Request-Timeout-Ms" // ms the caller will still wait
	deadlineRefusedHeader = "X-Deadline-Exceeded"  // set on a 504 that was about the deadline
	priorityHeader        = "X-Priority"           // "low" for work that can wait
	shedHeader            = "X-Load-Shed"          // set on a 503 that was load shedding
)

type priorityKey struct{}

// WithLowPriority marks every inventory call made with ctx as low priority,
// so that an overloaded inventory sheds it before customer-facing work.
func WithLowPriority(ctx context.Context) context.Context {
	return context.WithValue(ctx, priorityKey{}, "low")
}

func priorityOf(ctx context.Context) string {
	p, _ := ctx.Value(priorityKey{}).(string)
	return p
}

// UpstreamError means inventory answered, but not with anything useful.
type UpstreamError struct {
	Status int
	Body   string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("inventory returned %d: %s", e.Status, e.Body)
}

// Reservation mirrors the inventory service's response.
type Reservation struct {
	ID        string `json:"id"`
	SKU       string `json:"sku"`
	Qty       int    `json:"qty"`
	Remaining int    `json:"remaining"`
}

// InventoryClient is the one place orders talks to inventory. Every
// resilience pattern in this repo will be added here, around Reserve.
//
// Patterns so far, from the inside out, for every copy of an attempt: a
// timeout, a circuit breaker and a bulkhead; for every attempt, hedging (a
// second copy if the first is slow); around all attempts, retries with
// backoff. Idempotency keys make the retries and the hedges safe. The
// order's deadline bounds all of it, and every call tells inventory how much
// of it is left. When all of that still ends without an answer, the fallback in fallback.go
// takes over from the caller's side.
type InventoryClient struct {
	BaseURL string
	HTTP    *http.Client

	// Timeout bounds one attempt end to end: connecting, sending, waiting
	// for the answer and reading the body. 0 means wait forever.
	Timeout time.Duration

	Retry RetryPolicy

	// Breaker guards each attempt. nil means no breaker.
	Breaker *Breaker

	// Bulkhead caps attempts in flight at once: a fixed *Bulkhead or an
	// *AdaptiveBulkhead. nil means no cap.
	Bulkhead ConcurrencyLimit

	// Hedge sends another copy of a slow attempt. The zero value is off.
	Hedge HedgeConfig

	// Logf, if set, narrates hedging. nil is silent.
	Logf func(format string, args ...any)

	// PropagateDeadline sends inventory the time left on every call, in
	// X-Request-Timeout-Ms, so it can refuse work that cannot finish in time
	// and stop work nobody is waiting for any more.
	PropagateDeadline bool

	// DisableIdempotencyKeys stops sending the Idempotency-Key header. A
	// retry can then reserve the same stock twice. It exists only so the
	// demo can show that happening.
	DisableIdempotencyKeys bool
}

// NewKey returns a fresh idempotency key for one order, or "" when keys
// are disabled.
func (c *InventoryClient) NewKey() string {
	if c.DisableIdempotencyKeys {
		return ""
	}
	return newIdempotencyKey()
}

// Reserve holds qty units of sku, under a fresh idempotency key.
func (c *InventoryClient) Reserve(ctx context.Context, sku string, qty int) (Reservation, error) {
	return c.ReserveWithKey(ctx, c.NewKey(), sku, qty)
}

// ReserveWithKey holds qty units of sku. Each attempt may be hedged: if it
// is slow, another copy is sent and the first answer wins. Each copy first
// needs a Bulkhead slot, then goes through the Breaker, and gets its own
// Timeout. Transient failures, timeouts included, are retried. A full
// bulkhead or an open circuit is not: retrying would only add to the problem.
//
// The bulkhead sits outside the breaker so that a call it refuses never
// reaches the breaker. A refusal says nothing about inventory's health, so
// it must neither reset the failure count nor decide a trial call.
//
// Every attempt sends key. Calling again later with the same key, as the
// fallback reconciler does, is just another retry: inventory reserves at most
// once per key, even if an earlier attempt that seemed to fail did the work.
func (c *InventoryClient) ReserveWithKey(ctx context.Context, key, sku string, qty int) (Reservation, error) {
	attempt := func(ctx context.Context) (Reservation, error) {
		var res Reservation
		call := func() error {
			return c.Breaker.Do(ctx, func() error {
				var err error
				res, err = c.reserveOnce(ctx, key, sku, qty)
				return err
			})
		}
		if c.Bulkhead == nil {
			return res, call()
		}
		return res, c.Bulkhead.Do(ctx, call)
	}
	what := fmt.Sprintf("%s x%d", sku, qty)
	var res Reservation
	err := c.Retry.DoNamed(ctx, what, func() error {
		var err error
		res, err = c.hedged(ctx, what, attempt)
		return err
	})
	return res, err
}

// reserveOnce makes one attempt under its own deadline. WithTimeoutCause tags
// that deadline with ErrTimeout, so when the context ends we can tell our own
// timeout apart from the caller hanging up or the caller's own deadline.
func (c *InventoryClient) reserveOnce(ctx context.Context, key, sku string, qty int) (Reservation, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, c.Timeout, ErrTimeout)
		defer cancel()
	}
	res, err := c.call(ctx, key, sku, qty)
	if err != nil && errors.Is(context.Cause(ctx), ErrTimeout) {
		return Reservation{}, fmt.Errorf("%w: no answer within %v", ErrTimeout, c.Timeout)
	}
	return res, err
}

func (c *InventoryClient) call(ctx context.Context, key, sku string, qty int) (Reservation, error) {
	body, _ := json.Marshal(map[string]any{"sku": sku, "qty": qty})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/reservations", bytes.NewReader(body))
	if err != nil {
		return Reservation{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if p := priorityOf(ctx); p != "" {
		req.Header.Set(priorityHeader, p)
	}
	if deadline, ok := ctx.Deadline(); ok && c.PropagateDeadline {
		// The sooner of this attempt's timeout and the order's own deadline.
		req.Header.Set(timeoutHeader, strconv.FormatInt(max(0, time.Until(deadline).Milliseconds()), 10))
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Reservation{}, fmt.Errorf("calling inventory: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
		var res Reservation
		if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
			return Reservation{}, fmt.Errorf("decoding reservation: %w", err)
		}
		return res, nil
	case http.StatusNotFound:
		return Reservation{}, ErrUnknownSKU
	case http.StatusConflict:
		return Reservation{}, ErrOutOfStock
	default:
		var e struct {
			Error string `json:"error"`
		}
		json.NewDecoder(resp.Body).Decode(&e)
		if resp.StatusCode == http.StatusGatewayTimeout && resp.Header.Get(deadlineRefusedHeader) != "" {
			return Reservation{}, fmt.Errorf("%w: inventory refused: %s", ErrNoTimeLeft, e.Error)
		}
		if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(shedHeader) != "" {
			return Reservation{}, fmt.Errorf("%w (%s)", ErrShed, strings.TrimPrefix(e.Error, "inventory is shedding load: "))
		}
		return Reservation{}, &UpstreamError{Status: resp.StatusCode, Body: e.Error}
	}
}

// IsInventoryFailure reports whether err says inventory itself is unwell:
// 5xx, 429, a timeout or a transport error. These count against the circuit
// breaker. Business answers (404, 409) mean inventory is working fine, and
// other 4xx mean our request was wrong, so neither counts.
func IsInventoryFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUnknownSKU) || errors.Is(err, ErrOutOfStock) ||
		errors.Is(err, ErrCircuitOpen) || errors.Is(err, ErrBulkheadFull) ||
		errors.Is(err, ErrNoTimeLeft) || errors.Is(err, ErrDeadline) || errors.Is(err, ErrShed) {
		return false
	}
	var up *UpstreamError
	if errors.As(err, &up) {
		return up.Status >= 500 || up.Status == http.StatusTooManyRequests
	}
	return true
}

// IsInventoryUnavailable reports whether err means inventory could not give
// an answer at all: it is failing, too slow, or we chose not to call it (open
// circuit, full bulkhead). This is when the fallback applies. A business
// answer (unknown SKU, out of stock) is an answer, and has no fallback.
func IsInventoryUnavailable(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrCircuitOpen) || errors.Is(err, ErrBulkheadFull) ||
		errors.Is(err, ErrNoTimeLeft) || errors.Is(err, ErrDeadline) || errors.Is(err, ErrShed) || IsInventoryFailure(err)
}

func newIdempotencyKey() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
