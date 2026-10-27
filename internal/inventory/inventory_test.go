package inventory

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReserveNeverOversells(t *testing.T) {
	s := NewStore(map[string]int{"A": 10})
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Reserve("A", 1); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if n, _ := s.Stock("A"); ok != 10 || n != 0 {
		t.Fatalf("got %d reservations and %d left, want 10 and 0", ok, n)
	}
}

func TestReserveErrors(t *testing.T) {
	s := NewStore(map[string]int{"A": 1})
	if _, err := s.Reserve("NOPE", 1); !errors.Is(err, ErrUnknownSKU) {
		t.Errorf("unknown sku: got %v", err)
	}
	if _, err := s.Reserve("A", 2); !errors.Is(err, ErrInsufficientStock) {
		t.Errorf("too many: got %v", err)
	}
}

func TestInjectStopsWhenCallerGivesUp(t *testing.T) {
	f := NewFaults(FaultConfig{Latency: time.Hour})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := f.Inject(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
}

func TestHTTPStatusesAndFaultToggle(t *testing.T) {
	srv := &Server{Store: NewStore(map[string]int{"A": 1}), Faults: NewFaults(FaultConfig{})}
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	do := func(method, path, body string) int {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	steps := []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/reservations", `{"sku":"A","qty":1}`, 201},
		{"POST", "/reservations", `{"sku":"A","qty":1}`, 409},
		{"POST", "/reservations", `{"sku":"B","qty":1}`, 404},
		{"POST", "/reservations", `{"sku":"A"}`, 400},
		{"PUT", "/admin/faults", `{"fail_rate":1}`, 200},
		{"GET", "/stock/A", "", 503},
		{"GET", "/healthz", "", 200}, // health is never faulted
		{"PUT", "/admin/faults", `{}`, 200},
		{"GET", "/stock/A", "", 200},
		{"PUT", "/admin/faults", `{"latency":"soon"}`, 400},
	}
	for _, s := range steps {
		if got := do(s.method, s.path, s.body); got != s.want {
			t.Errorf("%s %s %s: got %d, want %d", s.method, s.path, s.body, got, s.want)
		}
	}
}

// A POST whose caller hangs up must stop the handler, not sleep out the full
// injected latency. httptest.Server.Close waits for in-flight handlers, so a
// regression shows up as a slow Close.
func TestAbandonedPostStopsServerSide(t *testing.T) {
	srv := &Server{Store: NewStore(map[string]int{"A": 1}), Faults: NewFaults(FaultConfig{Latency: time.Minute})}
	ts := httptest.NewServer(srv.Routes())

	client := &http.Client{Timeout: 50 * time.Millisecond}
	if _, err := client.Post(ts.URL+"/reservations", "application/json", strings.NewReader(`{"sku":"A","qty":1}`)); err == nil {
		t.Fatal("expected client timeout")
	}
	start := time.Now()
	ts.Close()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("handler kept running for %v after the caller left", took)
	}
}
