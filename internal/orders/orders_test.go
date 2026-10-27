package orders

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
