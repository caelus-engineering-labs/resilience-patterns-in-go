package orders

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelus-engineering-labs/resilience-patterns-in-go/internal/inventory"
)

// newStack starts a real inventory server and an orders server pointed at it,
// both in-process, and returns the orders URL plus the inventory fault panel.
func newStack(t *testing.T, stock map[string]int) (string, *inventory.Faults) {
	t.Helper()
	faults := inventory.NewFaults(inventory.FaultConfig{})
	inv := httptest.NewServer((&inventory.Server{Store: inventory.NewStore(stock), Faults: faults}).Routes())
	t.Cleanup(inv.Close)

	ord := httptest.NewServer((&Server{Inventory: &InventoryClient{BaseURL: inv.URL, HTTP: inv.Client()}}).Routes())
	t.Cleanup(ord.Close)
	return ord.URL, faults
}

func placeOrder(t *testing.T, url, body string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url+"/orders", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestPlaceOrderEndToEnd(t *testing.T) {
	url, _ := newStack(t, map[string]int{"A": 3})

	code, body := placeOrder(t, url, `{"sku":"A","qty":2}`)
	if code != 201 || body["status"] != "confirmed" || body["reservation_id"] != "res-1" {
		t.Fatalf("first order: %d %v", code, body)
	}
	if code, _ := placeOrder(t, url, `{"sku":"A","qty":2}`); code != 409 {
		t.Errorf("out of stock: got %d, want 409", code)
	}
	if code, _ := placeOrder(t, url, `{"sku":"Z","qty":1}`); code != 404 {
		t.Errorf("unknown sku: got %d, want 404", code)
	}
	if code, _ := placeOrder(t, url, `{"sku":"A","qty":0}`); code != 400 {
		t.Errorf("bad qty: got %d, want 400", code)
	}
}

func TestInventoryFailureBecomes502(t *testing.T) {
	url, faults := newStack(t, map[string]int{"A": 3})
	faults.Set(inventory.FaultConfig{FailRate: 1})

	code, body := placeOrder(t, url, `{"sku":"A","qty":1}`)
	if code != 502 || !strings.Contains(body["error"].(string), "503") {
		t.Fatalf("got %d %v, want 502 mentioning the upstream 503", code, body)
	}
}

func TestInventoryDownBecomes502(t *testing.T) {
	ord := httptest.NewServer((&Server{Inventory: &InventoryClient{BaseURL: "http://127.0.0.1:1", HTTP: &http.Client{}}}).Routes())
	defer ord.Close()
	if code, _ := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`); code != 502 {
		t.Fatalf("got %d, want 502", code)
	}
}

func TestSlowInventoryTimesOutWith504(t *testing.T) {
	store := inventory.NewStore(map[string]int{"A": 3})
	faults := inventory.NewFaults(inventory.FaultConfig{Latency: time.Minute})
	inv := httptest.NewServer((&inventory.Server{Store: store, Faults: faults}).Routes())
	defer inv.Close()
	ord := httptest.NewServer((&Server{Inventory: &InventoryClient{BaseURL: inv.URL, HTTP: inv.Client(), Timeout: 50 * time.Millisecond}}).Routes())
	defer ord.Close()

	start := time.Now()
	code, body := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`)
	if took := time.Since(start); code != 504 || took > time.Second {
		t.Fatalf("got %d %v after %v, want a quick 504", code, body, took)
	}
	if n, _ := store.Stock("A"); n != 3 {
		t.Fatalf("stock %d, want 3: the timed-out call must not have reserved", n)
	}

	faults.Set(inventory.FaultConfig{}) // fast again: the same client succeeds
	if code, body := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`); code != 201 {
		t.Fatalf("got %d %v after recovery, want 201", code, body)
	}
}

// When the caller's own deadline is the one that ran out, that is not our
// timeout, and it must not be reported as ErrTimeout.
func TestCallerDeadlineIsNotOurTimeout(t *testing.T) {
	faults := inventory.NewFaults(inventory.FaultConfig{Latency: time.Minute})
	inv := httptest.NewServer((&inventory.Server{Store: inventory.NewStore(nil), Faults: faults}).Routes())
	defer inv.Close()
	client := &InventoryClient{BaseURL: inv.URL, HTTP: inv.Client(), Timeout: time.Minute}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := client.Reserve(ctx, "A", 1)
	if err == nil || errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want the caller's deadline, not ErrTimeout", err)
	}
}

// flakyInventory starts a real inventory behind a wrapper that answers 503 to
// the first n reservation calls. If lose is set, those calls still reach
// inventory and do the work, and only the response is thrown away.
func flakyInventory(t *testing.T, stock map[string]int, n int32, lose bool) (*httptest.Server, *inventory.Store, *atomic.Int32) {
	t.Helper()
	store := inventory.NewStore(stock)
	real := (&inventory.Server{Store: store, Faults: inventory.NewFaults(inventory.FaultConfig{})}).Routes()
	var calls atomic.Int32
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reservations" && calls.Add(1) <= n {
			if lose {
				real.ServeHTTP(httptest.NewRecorder(), r)
			}
			http.Error(w, `{"error":"flaky"}`, http.StatusServiceUnavailable)
			return
		}
		real.ServeHTTP(w, r)
	}))
	t.Cleanup(inv.Close)
	return inv, store, &calls
}

func ordersFor(t *testing.T, inv *httptest.Server, attempts int, noKeys bool) string {
	t.Helper()
	client := &InventoryClient{
		BaseURL:                inv.URL,
		HTTP:                   inv.Client(),
		Timeout:                100 * time.Millisecond,
		Retry:                  RetryPolicy{MaxAttempts: attempts, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond},
		DisableIdempotencyKeys: noKeys,
	}
	ord := httptest.NewServer((&Server{Inventory: client}).Routes())
	t.Cleanup(ord.Close)
	return ord.URL
}

func TestRetryRidesOutTransientFailures(t *testing.T) {
	inv, _, calls := flakyInventory(t, map[string]int{"A": 10}, 2, false)
	url := ordersFor(t, inv, 4, false)
	if code, body := placeOrder(t, url, `{"sku":"A","qty":1}`); code != 201 {
		t.Fatalf("got %d %v, want 201", code, body)
	}
	if calls.Load() != 3 {
		t.Fatalf("inventory saw %d calls, want 3", calls.Load())
	}
}

func TestRetryGivesUpWith502(t *testing.T) {
	inv, _, calls := flakyInventory(t, map[string]int{"A": 10}, 100, false)
	url := ordersFor(t, inv, 3, false)
	code, body := placeOrder(t, url, `{"sku":"A","qty":1}`)
	if code != 502 || !strings.Contains(body["error"].(string), "after 3 attempts") {
		t.Fatalf("got %d %v", code, body)
	}
	if calls.Load() != 3 {
		t.Fatalf("inventory saw %d calls, want 3", calls.Load())
	}
}

func TestOutOfStockIsNotRetried(t *testing.T) {
	inv, _, calls := flakyInventory(t, map[string]int{"A": 1}, 0, false)
	url := ordersFor(t, inv, 4, false)
	if code, _ := placeOrder(t, url, `{"sku":"A","qty":5}`); code != 409 || calls.Load() != 1 {
		t.Fatalf("got %d after %d calls, want 409 after 1", code, calls.Load())
	}
}

// The reason idempotency keys exist: inventory reserved stock twice but
// orders never heard back. The retry must not reserve a third, fourth...
func TestLostResponsesWithAndWithoutKeys(t *testing.T) {
	for _, tc := range []struct {
		name      string
		noKeys    bool
		wantStock int
	}{
		{"with keys", false, 9},   // reserved once, replayed twice
		{"without keys", true, 7}, // reserved three times for one order
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv, store, _ := flakyInventory(t, map[string]int{"A": 10}, 2, true)
			url := ordersFor(t, inv, 4, tc.noKeys)
			if code, body := placeOrder(t, url, `{"sku":"A","qty":1}`); code != 201 {
				t.Fatalf("got %d %v, want 201", code, body)
			}
			if n, _ := store.Stock("A"); n != tc.wantStock {
				t.Fatalf("stock %d, want %d", n, tc.wantStock)
			}
		})
	}
}

// slowInventory starts a real inventory behind a wrapper that hangs on the
// first n reservation calls until the caller gives up. If afterWork is set,
// the reservation is made first and only the response hangs: the "timed out,
// but it happened anyway" case.
func slowInventory(t *testing.T, stock map[string]int, n int32, afterWork bool) (*httptest.Server, *inventory.Store, *atomic.Int32) {
	t.Helper()
	store := inventory.NewStore(stock)
	real := (&inventory.Server{Store: store, Faults: inventory.NewFaults(inventory.FaultConfig{})}).Routes()
	var calls atomic.Int32
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reservations" && calls.Add(1) <= n {
			if afterWork {
				real.ServeHTTP(httptest.NewRecorder(), r)
			} else {
				io.Copy(io.Discard, r.Body) // see faulty(): lets r.Context() notice the hang-up
			}
			<-r.Context().Done()
			return
		}
		real.ServeHTTP(w, r)
	}))
	t.Cleanup(inv.Close)
	return inv, store, &calls
}

func TestTimedOutAttemptIsRetried(t *testing.T) {
	inv, store, calls := slowInventory(t, map[string]int{"A": 10}, 1, false)
	url := ordersFor(t, inv, 3, false)
	if code, body := placeOrder(t, url, `{"sku":"A","qty":1}`); code != 201 || calls.Load() != 2 {
		t.Fatalf("got %d %v after %d calls, want 201 after 2", code, body, calls.Load())
	}
	if n, _ := store.Stock("A"); n != 9 {
		t.Fatalf("stock %d, want 9", n)
	}
}

func TestTimedOutAfterWorkIsReservedOnce(t *testing.T) {
	inv, store, _ := slowInventory(t, map[string]int{"A": 10}, 2, true)
	url := ordersFor(t, inv, 4, false)
	if code, body := placeOrder(t, url, `{"sku":"A","qty":1}`); code != 201 {
		t.Fatalf("got %d %v, want 201", code, body)
	}
	if n, _ := store.Stock("A"); n != 9 {
		t.Fatalf("stock %d, want 9: two timed-out attempts did the work, the key must stop a repeat", n)
	}
}

func TestEveryAttemptTimesOutGives504(t *testing.T) {
	inv, _, calls := slowInventory(t, map[string]int{"A": 10}, 100, false)
	url := ordersFor(t, inv, 3, false)
	code, body := placeOrder(t, url, `{"sku":"A","qty":1}`)
	if code != 504 || calls.Load() != 3 || !strings.Contains(body["error"].(string), "after 3 attempts") {
		t.Fatalf("got %d %v after %d calls, want 504 after 3", code, body, calls.Load())
	}
}

// With the breaker, a dead inventory stops being called after a few failures,
// and is called again once it has had OpenFor to recover.
func TestBreakerStopsCallingDeadInventory(t *testing.T) {
	inv, _, calls := flakyInventory(t, map[string]int{"A": 10}, 3, false)
	breaker := NewBreaker(BreakerConfig{FailureThreshold: 3, OpenFor: 100 * time.Millisecond}, IsInventoryFailure, nil)
	ord := httptest.NewServer((&Server{Inventory: &InventoryClient{
		BaseURL: inv.URL, HTTP: inv.Client(), Timeout: 100 * time.Millisecond,
		Retry: RetryPolicy{MaxAttempts: 1}, Breaker: breaker,
	}}).Routes())
	defer ord.Close()

	for i := range 3 {
		if code, _ := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`); code != 502 {
			t.Fatalf("order %d: got %d, want 502", i+1, code)
		}
	}
	code, body := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`)
	if code != 503 || !strings.Contains(body["error"].(string), "circuit open") || calls.Load() != 3 {
		t.Fatalf("got %d %v with %d inventory calls; want 503 circuit open, still 3 calls", code, body, calls.Load())
	}

	time.Sleep(150 * time.Millisecond) // inventory has recovered (flaky only for 3 calls)
	if code, body := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`); code != 201 || breaker.State() != Closed {
		t.Fatalf("after OpenFor: got %d %v, state %v; want 201 and closed", code, body, breaker.State())
	}
}

// Retries stop as soon as the circuit opens, instead of using up their attempts.
func TestOpenCircuitStopsRetries(t *testing.T) {
	inv, _, calls := flakyInventory(t, map[string]int{"A": 10}, 100, false)
	breaker := NewBreaker(BreakerConfig{FailureThreshold: 2, OpenFor: time.Minute}, IsInventoryFailure, nil)
	ord := httptest.NewServer((&Server{Inventory: &InventoryClient{
		BaseURL: inv.URL, HTTP: inv.Client(), Timeout: 100 * time.Millisecond,
		Retry: RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}, Breaker: breaker,
	}}).Routes())
	defer ord.Close()

	if code, _ := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`); code != 503 || calls.Load() != 2 {
		t.Fatalf("got %d after %d inventory calls; want 503 after 2 (the third attempt hits the open circuit)", code, calls.Load())
	}
}

// A burst bigger than the bulkhead: the excess is refused at once without
// calling inventory, is not retried, and does not count against the breaker.
func TestBulkheadShedsABurst(t *testing.T) {
	faults := inventory.NewFaults(inventory.FaultConfig{Latency: 200 * time.Millisecond})
	var calls atomic.Int32
	real := (&inventory.Server{Store: inventory.NewStore(map[string]int{"A": 100}), Faults: faults}).Routes()
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reservations" {
			calls.Add(1)
		}
		real.ServeHTTP(w, r)
	}))
	defer inv.Close()

	breaker := NewBreaker(BreakerConfig{FailureThreshold: 1, OpenFor: time.Minute}, IsInventoryFailure, nil)
	ord := httptest.NewServer((&Server{Inventory: &InventoryClient{
		BaseURL: inv.URL, HTTP: inv.Client(), Timeout: time.Second,
		Retry:    RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
		Breaker:  breaker,
		Bulkhead: NewBulkhead(BulkheadConfig{MaxConcurrent: 2}),
	}}).Routes())
	defer ord.Close()

	codes := make(chan int, 6)
	for range 6 {
		go func() { code, _ := placeOrder(t, ord.URL, `{"sku":"A","qty":1}`); codes <- code }()
	}
	got := map[int]int{}
	for range 6 {
		got[<-codes]++
	}
	if got[201] != 2 || got[503] != 4 || calls.Load() != 2 {
		t.Fatalf("statuses %v with %d inventory calls; want 2x201, 4x503 and 2 calls", got, calls.Load())
	}
	if breaker.State() != Closed {
		t.Fatalf("breaker %v, want closed: bulkhead refusals are not inventory failures", breaker.State())
	}
}
