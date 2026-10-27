package orders

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
