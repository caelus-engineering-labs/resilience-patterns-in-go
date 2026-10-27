package orders

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

func hedgedClient(inv *httptest.Server, hedge HedgeConfig, breaker *Breaker) *InventoryClient {
	return &InventoryClient{
		BaseURL: inv.URL, HTTP: inv.Client(), Timeout: 300 * time.Millisecond,
		Retry: RetryPolicy{MaxAttempts: 1}, Hedge: hedge, Breaker: breaker,
	}
}

// The first copy hangs; the hedge answers. The order is quick, inventory saw
// two calls, and the stock was reserved once.
func TestHedgeBeatsASlowFirstCopy(t *testing.T) {
	inv, store, calls := slowInventory(t, map[string]int{"A": 10}, 1, false)
	breaker := NewBreaker(BreakerConfig{FailureThreshold: 1, OpenFor: time.Minute}, IsInventoryFailure, nil)
	c := hedgedClient(inv, HedgeConfig{After: 50 * time.Millisecond, Max: 1}, breaker)

	start := time.Now()
	if _, err := c.Reserve(context.Background(), "A", 1); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Fatalf("took %v; the hedge should have answered soon after 50ms", took)
	}
	if calls.Load() != 2 {
		t.Fatalf("inventory saw %d calls, want 2", calls.Load())
	}
	if n, _ := store.Stock("A"); n != 9 {
		t.Fatalf("stock %d, want 9", n)
	}
	if breaker.State() != Closed {
		t.Fatalf("breaker %v: a cancelled losing copy must not count as a failure", breaker.State())
	}
}

// The slow first copy had already reserved the stock before it hung. The
// hedge carries the same key, so it gets that reservation back.
func TestHedgeOfAWriteReservesOnce(t *testing.T) {
	inv, store, _ := slowInventory(t, map[string]int{"A": 10}, 1, true)
	c := hedgedClient(inv, HedgeConfig{After: 50 * time.Millisecond, Max: 1}, nil)
	if _, err := c.Reserve(context.Background(), "A", 1); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.Stock("A"); n != 9 {
		t.Fatalf("stock %d, want 9: two copies, one reservation", n)
	}
}

func TestNoHedgeWhenTheAnswerIsQuick(t *testing.T) {
	inv, _, calls := slowInventory(t, map[string]int{"A": 10}, 0, false)
	c := hedgedClient(inv, HedgeConfig{After: 200 * time.Millisecond, Max: 1}, nil)
	if _, err := c.Reserve(context.Background(), "A", 1); err != nil || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d, want one quick call", err, calls.Load())
	}
}

func TestHedgesAreCapped(t *testing.T) {
	inv, _, calls := slowInventory(t, map[string]int{"A": 10}, 100, false)
	c := hedgedClient(inv, HedgeConfig{After: 30 * time.Millisecond, Max: 2}, nil)
	_, err := c.Reserve(context.Background(), "A", 1)
	if !errors.Is(err, ErrTimeout) || calls.Load() != 3 {
		t.Fatalf("err=%v calls=%d, want a timeout after 3 copies", err, calls.Load())
	}
}

// A quick failure is not slowness: it goes back to the retry loop at once
// instead of waiting to be hedged.
func TestQuickFailureIsNotHedged(t *testing.T) {
	inv, _, calls := flakyInventory(t, map[string]int{"A": 10}, 1, false)
	c := hedgedClient(inv, HedgeConfig{After: time.Second, Max: 1}, nil)
	start := time.Now()
	if _, err := c.Reserve(context.Background(), "A", 1); err == nil || calls.Load() != 1 || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("err=%v calls=%d after %v, want a quick single failure", err, calls.Load(), time.Since(start))
	}
}
