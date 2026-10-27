// Package inventory is the downstream service: it owns stock levels and hands
// out reservations. It also carries a fault injector so demos can make it slow
// or flaky on demand.
package inventory

import (
	"errors"
	"fmt"
	"sync"
)

var (
	ErrUnknownSKU        = errors.New("unknown sku")
	ErrInsufficientStock = errors.New("insufficient stock")
	ErrKeyReused         = errors.New("idempotency key already used for a different request")
)

// Reservation is a confirmed hold on some units of one SKU.
type Reservation struct {
	ID        string `json:"id"`
	SKU       string `json:"sku"`
	Qty       int    `json:"qty"`
	Remaining int    `json:"remaining"`
}

// Store keeps stock in memory. Restarting the process restocks everything.
type Store struct {
	mu     sync.Mutex
	stock  map[string]int
	byKey  map[string]Reservation // idempotency key -> reservation it produced
	nextID int
}

func NewStore(stock map[string]int) *Store {
	s := &Store{stock: make(map[string]int, len(stock)), byKey: map[string]Reservation{}}
	for sku, n := range stock {
		s.stock[sku] = n
	}
	return s
}

// Stock reports how many units of sku are left.
func (s *Store) Stock(sku string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.stock[sku]
	if !ok {
		return 0, ErrUnknownSKU
	}
	return n, nil
}

// Reserve takes qty units of sku out of stock, or takes nothing at all.
//
// If key is not empty and was seen before, Reserve takes nothing and returns
// the original reservation with replayed set. That is what makes it safe for
// a caller to retry: the second try gets the first try's answer. Keys are kept
// forever here. A real service would expire them after a day or so.
func (s *Store) Reserve(key, sku string, qty int) (res Reservation, replayed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.byKey[key]; ok && key != "" {
		if prev.SKU != sku || prev.Qty != qty {
			return Reservation{}, false, ErrKeyReused
		}
		return prev, true, nil
	}
	n, ok := s.stock[sku]
	if !ok {
		return Reservation{}, false, ErrUnknownSKU
	}
	if qty > n {
		return Reservation{}, false, fmt.Errorf("%w: want %d, have %d", ErrInsufficientStock, qty, n)
	}
	s.stock[sku] = n - qty
	s.nextID++
	res = Reservation{ID: fmt.Sprintf("res-%d", s.nextID), SKU: sku, Qty: qty, Remaining: n - qty}
	if key != "" {
		s.byKey[key] = res
	}
	return res, false, nil
}
