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
)

// Business answers from inventory. These are not failures of the call itself,
// so no resilience pattern should ever retry them.
var (
	ErrUnknownSKU = errors.New("unknown sku")
	ErrOutOfStock = errors.New("out of stock")
)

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
// This baseline is deliberately naive: one attempt, no timeout of its own,
// no protection from a downstream that is slow or down.
type InventoryClient struct {
	BaseURL string
	HTTP    *http.Client
}

func (c *InventoryClient) Reserve(ctx context.Context, sku string, qty int) (Reservation, error) {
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
