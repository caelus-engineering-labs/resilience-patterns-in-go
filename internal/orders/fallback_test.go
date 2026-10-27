package orders

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelus-engineering-labs/resilience-patterns-in-go/internal/inventory"
)

type fallbackStack struct {
	srv    *Server
	url    string
	faults *inventory.Faults
	store  *inventory.Store
	calls  *atomic.Int32
}

// newFallbackStack: a real inventory (faults adjustable) and an orders server
// with the fallback on and one attempt per call, so tests stay quick.
func newFallbackStack(t *testing.T, cfg FallbackConfig) *fallbackStack {
	t.Helper()
	st := &fallbackStack{faults: inventory.NewFaults(inventory.FaultConfig{}), calls: &atomic.Int32{}}
	st.store = inventory.NewStore(map[string]int{"A": 3})
	real := (&inventory.Server{Store: st.store, Faults: st.faults}).Routes()
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reservations" {
			st.calls.Add(1)
		}
		real.ServeHTTP(w, r)
	}))
	t.Cleanup(inv.Close)

	cfg.Enabled = true
	if cfg.MaxPending == 0 {
		cfg.MaxPending = 10
	}
	if cfg.GiveUpAfter == 0 {
		cfg.GiveUpAfter = time.Minute
	}
	st.srv = &Server{
		Inventory: &InventoryClient{BaseURL: inv.URL, HTTP: inv.Client(), Timeout: 100 * time.Millisecond,
			Retry: RetryPolicy{MaxAttempts: 1}},
		Fallback: cfg,
	}
	ord := httptest.NewServer(st.srv.Routes())
	t.Cleanup(ord.Close)
	st.url = ord.URL
	return st
}

func (st *fallbackStack) order(t *testing.T, body string) (int, Order) {
	t.Helper()
	resp, err := http.Post(st.url+"/orders", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var o Order
	json.NewDecoder(resp.Body).Decode(&o)
	return resp.StatusCode, o
}

func (st *fallbackStack) status(t *testing.T, id string) Order {
	t.Helper()
	resp, err := http.Get(st.url + "/orders/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var o Order
	json.NewDecoder(resp.Body).Decode(&o)
	return o
}

// The fallback is for when inventory cannot answer, and only then.
func TestHealthyOrderIsNotPending(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{})
	if code, o := st.order(t, `{"sku":"A","qty":1}`); code != 201 || o.Status != StatusConfirmed {
		t.Fatalf("got %d %+v, want 201 confirmed", code, o)
	}
	if IsInventoryUnavailable(nil) || IsInventoryFailure(nil) {
		t.Fatal("no error is not a failure")
	}
}

func TestFallbackAcceptsThenConfirms(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{})
	st.faults.Set(inventory.FaultConfig{FailRate: 1}) // inventory down

	code, o := st.order(t, `{"sku":"A","qty":1}`)
	if code != 202 || o.Status != StatusPending || !strings.Contains(o.Reason, "inventory unavailable") {
		t.Fatalf("got %d %+v, want 202 pending", code, o)
	}
	st.srv.reconcileOnce(context.Background()) // still down: stays pending
	if got := st.status(t, o.ID); got.Status != StatusPending {
		t.Fatalf("while down: %+v, want pending", got)
	}

	st.faults.Set(inventory.FaultConfig{}) // back
	st.srv.reconcileOnce(context.Background())
	got := st.status(t, o.ID)
	if got.Status != StatusConfirmed || got.ReservationID == "" || got.Reason != "" {
		t.Fatalf("after recovery: %+v, want confirmed with a reservation", got)
	}
	if n, _ := st.store.Stock("A"); n != 2 {
		t.Fatalf("stock %d, want 2", n)
	}
}

// Out of stock is an answer, not an outage: no fallback.
func TestNoFallbackForBusinessAnswers(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{})
	if code, _ := st.order(t, `{"sku":"A","qty":9}`); code != 409 {
		t.Fatalf("got %d, want 409", code)
	}
	if code, _ := st.order(t, `{"sku":"Z","qty":1}`); code != 404 {
		t.Fatalf("got %d, want 404", code)
	}
	if st.srv.book.pendingCount() != 0 {
		t.Fatal("a business answer was queued as pending")
	}
}

func TestPendingOrderCanBeRejectedLater(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{})
	st.faults.Set(inventory.FaultConfig{FailRate: 1})
	_, o := st.order(t, `{"sku":"A","qty":5}`) // only 3 in stock, but nobody can tell yet
	st.faults.Set(inventory.FaultConfig{})
	st.srv.reconcileOnce(context.Background())
	if got := st.status(t, o.ID); got.Status != StatusRejected || !strings.Contains(got.Reason, "out of stock") {
		t.Fatalf("got %+v, want rejected: out of stock", got)
	}
}

func TestPendingOrderFailsAfterGiveUp(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{GiveUpAfter: 30 * time.Millisecond})
	st.faults.Set(inventory.FaultConfig{FailRate: 1})
	_, o := st.order(t, `{"sku":"A","qty":1}`)
	time.Sleep(50 * time.Millisecond)
	st.srv.reconcileOnce(context.Background())
	if got := st.status(t, o.ID); got.Status != StatusFailed || !strings.Contains(got.Reason, "did not come back") {
		t.Fatalf("got %+v, want failed", got)
	}
	if st.srv.book.pendingCount() != 0 {
		t.Fatal("a failed order is still pending")
	}
}

func TestPendingQueueIsBounded(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{MaxPending: 1})
	st.faults.Set(inventory.FaultConfig{FailRate: 1})
	if code, _ := st.order(t, `{"sku":"A","qty":1}`); code != 202 {
		t.Fatalf("first: %d, want 202", code)
	}
	if code, _ := st.order(t, `{"sku":"A","qty":1}`); code != 503 {
		t.Fatalf("second: %d, want 503 once the pending queue is full", code)
	}
}

// While inventory is down, one reconcile round costs one call, not one per order.
func TestReconcilerStopsAtFirstUnavailable(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{})
	st.faults.Set(inventory.FaultConfig{FailRate: 1})
	for range 3 {
		st.order(t, `{"sku":"A","qty":1}`)
	}
	before := st.calls.Load()
	st.srv.reconcileOnce(context.Background())
	if extra := st.calls.Load() - before; extra != 1 {
		t.Fatalf("reconcile made %d inventory calls with inventory down, want 1", extra)
	}
}

// The attempt that "failed" had in fact reserved the stock. The reconciler
// retries with the order's own key and gets that reservation back.
func TestReconcilerReusesTheOrdersKey(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{})
	st.faults.Set(inventory.FaultConfig{FailAfterRate: 1}) // does the work, then answers 503
	_, o := st.order(t, `{"sku":"A","qty":1}`)
	st.faults.Set(inventory.FaultConfig{})
	st.srv.reconcileOnce(context.Background())
	if got := st.status(t, o.ID); got.Status != StatusConfirmed {
		t.Fatalf("got %+v, want confirmed", got)
	}
	if n, _ := st.store.Stock("A"); n != 2 {
		t.Fatalf("stock %d, want 2: reserved once, not twice", n)
	}
}

func TestUnknownOrderIs404(t *testing.T) {
	st := newFallbackStack(t, FallbackConfig{})
	resp, err := http.Get(st.url + "/orders/ord-999")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("got %d, want 404", resp.StatusCode)
	}
}
