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
	nextID int
}

func NewStore(stock map[string]int) *Store {
	s := &Store{stock: make(map[string]int, len(stock))}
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
func (s *Store) Reserve(sku string, qty int) (Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.stock[sku]
	if !ok {
		return Reservation{}, ErrUnknownSKU
	}
	if qty > n {
		return Reservation{}, fmt.Errorf("%w: want %d, have %d", ErrInsufficientStock, qty, n)
	}
	s.stock[sku] = n - qty
	s.nextID++
	return Reservation{ID: fmt.Sprintf("res-%d", s.nextID), SKU: sku, Qty: qty, Remaining: n - qty}, nil
}
