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
// Patterns so far, from the inside out, for every attempt: a timeout, a
// circuit breaker and a bulkhead; around all attempts, retries with backoff
// made safe by idempotency keys.
// Still missing: a fallback answer when inventory cannot be reached.
type InventoryClient struct {
	BaseURL string
	HTTP    *http.Client

	// Timeout bounds one attempt end to end: connecting, sending, waiting
	// for the answer and reading the body. 0 means wait forever.
	Timeout time.Duration

	Retry RetryPolicy

	// Breaker guards each attempt. nil means no breaker.
	Breaker *Breaker

	// Bulkhead caps attempts in flight at once. nil means no cap.
	Bulkhead *Bulkhead

	// DisableIdempotencyKeys stops sending the Idempotency-Key header. A
	// retry can then reserve the same stock twice. It exists only so the
	// demo can show that happening.
	DisableIdempotencyKeys bool
}

// Reserve holds qty units of sku. Each attempt first needs a Bulkhead slot,
// then goes through the Breaker, and gets its own Timeout. Transient
// failures, timeouts included, are retried. A full bulkhead or an open
// circuit is not: retrying would only add to the problem.
//
// The bulkhead sits outside the breaker so that a call it refuses never
// reaches the breaker. A refusal says nothing about inventory's health, so
// it must neither reset the failure count nor decide a trial call. Every attempt sends the
// same idempotency key, so inventory reserves at most once per call however
// many attempts it takes, even when an attempt that timed out did the work.
func (c *InventoryClient) Reserve(ctx context.Context, sku string, qty int) (Reservation, error) {
	var key string
	if !c.DisableIdempotencyKeys {
		key = newIdempotencyKey()
	}
	var res Reservation
	err := c.Retry.Do(ctx, func() error {
		return c.Bulkhead.Do(ctx, func() error {
			return c.Breaker.Do(ctx, func() error {
				var err error
				res, err = c.reserveOnce(ctx, key, sku, qty)
				return err
			})
		})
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
		return Reservation{}, &UpstreamError{Status: resp.StatusCode, Body: e.Error}
	}
}

// IsInventoryFailure reports whether err says inventory itself is unwell:
// 5xx, 429, a timeout or a transport error. These count against the circuit
// breaker. Business answers (404, 409) mean inventory is working fine, and
// other 4xx mean our request was wrong, so neither counts.
func IsInventoryFailure(err error) bool {
	if errors.Is(err, ErrUnknownSKU) || errors.Is(err, ErrOutOfStock) ||
		errors.Is(err, ErrCircuitOpen) || errors.Is(err, ErrBulkheadFull) {
		return false
	}
	var up *UpstreamError
	if errors.As(err, &up) {
		return up.Status >= 500 || up.Status == http.StatusTooManyRequests
	}
	return true
}

func newIdempotencyKey() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
