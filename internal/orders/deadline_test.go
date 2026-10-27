package orders

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caelus-engineering-labs/resilience-patterns-in-go/internal/inventory"
)

// Without a budget, 10 attempts of 100ms would take over a second. With a
// 250ms budget the order answers in about 250ms, as 504 out of time.
func TestOrderDeadlineCapsAllAttempts(t *testing.T) {
	inv, _, _ := slowInventory(t, map[string]int{"A": 10}, 1000, false)
	srv := &Server{Deadline: 250 * time.Millisecond, Inventory: &InventoryClient{
		BaseURL: inv.URL, HTTP: inv.Client(), Timeout: 100 * time.Millisecond,
		Retry: RetryPolicy{MaxAttempts: 10, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
	}}
	ord := httptest.NewServer(srv.Routes())
	defer ord.Close()

	start := time.Now()
	code, body := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`)
	if took := time.Since(start); code != 504 || took > 400*time.Millisecond || !strings.Contains(body["error"].(string), "deadline") {
		t.Fatalf("got %d %v after %v, want 504 about the deadline at about 250ms", code, body, took)
	}
}

func TestNoRetryThatCannotStartBeforeTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	op, calls := failing(100, errFlaky)
	p := RetryPolicy{MaxAttempts: 10, BaseDelay: time.Hour, MaxDelay: time.Hour}
	err := p.Do(ctx, op)
	if *calls != 1 || !errors.Is(err, ErrNoTimeLeft) || !errors.Is(err, errFlaky) {
		t.Fatalf("got %v after %d calls, want ErrNoTimeLeft (wrapping the failure) after 1", err, *calls)
	}
}

// Each call tells inventory how long is left: never more than the attempt
// timeout, and less once the order's own deadline is closer.
func TestDeadlineIsPropagated(t *testing.T) {
	var got []int
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ms, _ := strconv.Atoi(r.Header.Get(timeoutHeader))
		got = append(got, ms)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer inv.Close()
	c := &InventoryClient{BaseURL: inv.URL, HTTP: inv.Client(), Timeout: 300 * time.Millisecond, PropagateDeadline: true,
		Retry: RetryPolicy{MaxAttempts: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	c.Reserve(ctx, "A", 1)
	if len(got) != 2 || got[0] < 150 || got[0] > 200 || got[1] > got[0] {
		t.Fatalf("budgets sent %v, want two, each at most 200ms and not growing", got)
	}

	got = nil
	c.PropagateDeadline = false
	c.Reserve(context.Background(), "A", 1)
	if got[0] != 0 {
		t.Fatalf("sent %dms with propagation off", got[0])
	}
}

// Inventory's work takes 400ms; the attempt allows 300ms. Inventory refuses at
// once, nothing is reserved, nothing is retried, and the breaker stays closed.
func TestInventoryRefusesWorkItCannotFinish(t *testing.T) {
	store := inventory.NewStore(map[string]int{"A": 10})
	faults := inventory.NewFaults(inventory.FaultConfig{Latency: 400 * time.Millisecond})
	calls := 0
	real := (&inventory.Server{Store: store, Faults: faults}).Routes()
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; real.ServeHTTP(w, r) }))
	defer inv.Close()

	breaker := NewBreaker(BreakerConfig{FailureThreshold: 1, OpenFor: time.Minute}, IsInventoryFailure, nil)
	c := &InventoryClient{BaseURL: inv.URL, HTTP: inv.Client(), Timeout: 300 * time.Millisecond, PropagateDeadline: true,
		Breaker: breaker, Retry: RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}}

	start := time.Now()
	_, err := c.Reserve(context.Background(), "A", 1)
	if took := time.Since(start); !errors.Is(err, ErrNoTimeLeft) || took > 100*time.Millisecond {
		t.Fatalf("got %v after %v, want a quick ErrNoTimeLeft", err, took)
	}
	if n, _ := store.Stock("A"); n != 10 || calls != 1 || breaker.State() != Closed {
		t.Fatalf("stock %d, %d calls, breaker %v; want nothing reserved, 1 call, closed", n, calls, breaker.State())
	}
}

// Out of time is "inventory could not answer", so the fallback takes over.
func TestDeadlineFallsBackToPending(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{})
	st.srv.Deadline = 50 * time.Millisecond
	st.faults.Set(inventory.FaultConfig{Latency: time.Second})
	if code, o := st.order(t, `{"sku":"A","qty":1}`); code != 202 || o.Status != StatusPending {
		t.Fatalf("got %d %+v, want 202 pending", code, o)
	}
}
