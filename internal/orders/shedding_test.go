package orders

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A shed answer is retried, and does not count against the breaker.
func TestShedIsRetriedAndNotABreakerFailure(t *testing.T) {
	var calls atomic.Int32
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.Header().Set(shedHeader, "true")
			http.Error(w, `{"error":"inventory is shedding load: busy"}`, http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"res-1","sku":"A","qty":1}`))
	}))
	defer inv.Close()
	breaker := NewBreaker(BreakerConfig{FailureThreshold: 1, OpenFor: time.Minute}, IsInventoryFailure, nil)
	c := &InventoryClient{BaseURL: inv.URL, HTTP: inv.Client(), Breaker: breaker,
		Retry: RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}}

	if _, err := c.Reserve(context.Background(), "A", 1); err != nil || calls.Load() != 3 {
		t.Fatalf("err=%v after %d calls, want success on the 3rd", err, calls.Load())
	}
	if breaker.State() != Closed {
		t.Fatal("two shed answers opened the breaker")
	}
	if !IsInventoryUnavailable(ErrShed) || IsInventoryFailure(ErrShed) || !Retryable(ErrShed) {
		t.Fatal("ErrShed: want unavailable (fallback), not a failure (breaker), retryable")
	}
}

// Orders passes its caller's X-Priority on; the reconciler always sends low.
func TestPriorityIsPassedOn(t *testing.T) {
	got := make(chan string, 2)
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get(priorityHeader)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer inv.Close()
	srv := &Server{Inventory: &InventoryClient{BaseURL: inv.URL, HTTP: inv.Client(), Retry: RetryPolicy{MaxAttempts: 1}},
		Fallback: FallbackConfig{Enabled: true, MaxPending: 10, GiveUpAfter: time.Minute}}
	ord := httptest.NewServer(srv.Routes())
	defer ord.Close()

	req, _ := http.NewRequest("POST", ord.URL+"/orders", strings.NewReader(`{"sku":"A","qty":1}`))
	req.Header.Set(priorityHeader, "low")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if p := <-got; p != "low" {
		t.Fatalf("customer call sent priority %q, want low as asked", p)
	}

	srv.reconcileOnce(context.Background()) // the order above is pending; retry it
	if p := <-got; p != "low" {
		t.Fatalf("reconciler sent priority %q, want low", p)
	}
}
