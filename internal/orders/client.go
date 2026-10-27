// Package orders is the upstream service. Placing an order means reserving
// stock in the inventory service over REST.
package orders

import (
	"bytes"
	"context"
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
// Patterns so far: a timeout on every call.
// Still missing: retries. One transient failure still fails the order.
type InventoryClient struct {
	BaseURL string
	HTTP    *http.Client

	// Timeout bounds one call to inventory end to end: connecting, sending,
	// waiting for the answer and reading the body. 0 means wait forever.
	Timeout time.Duration
}

// Reserve holds qty units of sku, or gives up after c.Timeout.
func (c *InventoryClient) Reserve(ctx context.Context, sku string, qty int) (Reservation, error) {
	return c.reserveOnce(ctx, sku, qty)
}

// reserveOnce makes one call under its own deadline. WithTimeoutCause tags
// that deadline with ErrTimeout, so when the context ends we can tell our
// own timeout apart from the caller hanging up or the caller's own deadline.
func (c *InventoryClient) reserveOnce(ctx context.Context, sku string, qty int) (Reservation, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, c.Timeout, ErrTimeout)
		defer cancel()
	}
	res, err := c.call(ctx, sku, qty)
	if err != nil && errors.Is(context.Cause(ctx), ErrTimeout) {
		return Reservation{}, fmt.Errorf("%w: no answer within %v", ErrTimeout, c.Timeout)
	}
	return res, err
}

func (c *InventoryClient) call(ctx context.Context, sku string, qty int) (Reservation, error) {
	body, _ := json.Marshal(map[string]any{"sku": sku, "qty": qty})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/reservations", bytes.NewReader(body))
	if err != nil {
		return Reservation{}, err
	}
	req.Header.Set("Content-Type", "application/json")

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
