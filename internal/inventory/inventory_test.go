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
			if _, _, err := s.Reserve("", "A", 1); err == nil {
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
	if _, _, err := s.Reserve("", "NOPE", 1); !errors.Is(err, ErrUnknownSKU) {
		t.Errorf("unknown sku: got %v", err)
	}
	if _, _, err := s.Reserve("", "A", 2); !errors.Is(err, ErrInsufficientStock) {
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

func TestReserveIsIdempotentPerKey(t *testing.T) {
	s := NewStore(map[string]int{"A": 10})
	first, replayed, err := s.Reserve("k1", "A", 3)
	if err != nil || replayed {
		t.Fatalf("first: %v %v", err, replayed)
	}
	again, replayed, err := s.Reserve("k1", "A", 3)
	if err != nil || !replayed || again != first {
		t.Fatalf("replay: got %+v %v %v, want %+v replayed", again, replayed, err, first)
	}
	if n, _ := s.Stock("A"); n != 7 {
		t.Fatalf("stock %d, want 7: a replay must not take stock", n)
	}
	if _, _, err := s.Reserve("k1", "A", 4); !errors.Is(err, ErrKeyReused) {
		t.Fatalf("same key, different request: got %v", err)
	}
}

// fail_after_rate does the reservation and still answers 503. Without a key
// every retry reserves again; with one, the retry gets the original back.
func TestFailAfterDoesTheWork(t *testing.T) {
	store := NewStore(map[string]int{"A": 10})
	srv := &Server{Store: store, Faults: NewFaults(FaultConfig{FailAfterRate: 1})}
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	post := func(key string) int {
		req, _ := http.NewRequest("POST", ts.URL+"/reservations", strings.NewReader(`{"sku":"A","qty":1}`))
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	for _, key := range []string{"", "", "k", "k", "k"} {
		if code := post(key); code != 503 {
			t.Fatalf("got %d, want 503", code)
		}
	}
	// two keyless calls took 2, three calls with the same key took 1
	if n, _ := store.Stock("A"); n != 7 {
		t.Fatalf("stock %d, want 7", n)
	}
}

// With 1 worker and 50ms per request, 3 requests at once take about 150ms:
// they queue instead of running side by side.
func TestWorkersQueueRequests(t *testing.T) {
	srv := &Server{Store: NewStore(map[string]int{"A": 10}), Faults: NewFaults(FaultConfig{Latency: 50 * time.Millisecond, Workers: 1})}
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	start := time.Now()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(ts.URL + "/stock/A")
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	if took := time.Since(start); took < 140*time.Millisecond {
		t.Fatalf("3 requests took %v with 1 worker, want about 150ms", took)
	}
}

// A request that leaves while queued must give its place up, not hold a worker.
func TestQueuedCallerLeavingFreesNothing(t *testing.T) {
	f := NewFaults(FaultConfig{Workers: 1})
	release, _ := f.Worker(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := f.Worker(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded while queued", err)
	}
	release()
	if r, err := f.Worker(context.Background()); err != nil {
		t.Fatalf("worker not free after release: %v", err)
	} else {
		r()
	}
}

func TestCallerDeadline(t *testing.T) {
	store := NewStore(map[string]int{"A": 10})
	faults := NewFaults(FaultConfig{})
	ts := httptest.NewServer((&Server{Store: store, Faults: faults}).Routes())
	defer ts.Close()
	post := func(budget string) (*http.Response, time.Duration) {
		req, _ := http.NewRequest("POST", ts.URL+"/reservations", strings.NewReader(`{"sku":"A","qty":1}`))
		req.Header.Set(timeoutHeader, budget)
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp, time.Since(start)
	}

	// Typical work takes 200ms, the caller allows 50ms: refused at once.
	faults.Set(FaultConfig{Latency: 200 * time.Millisecond})
	if resp, took := post("50"); resp.StatusCode != 504 || resp.Header.Get(deadlineRefusedHeader) == "" || took > 100*time.Millisecond {
		t.Fatalf("too-short budget: %d after %v, want a quick 504 marked as a deadline", resp.StatusCode, took)
	}
	if resp, _ := post("0"); resp.StatusCode != 504 {
		t.Fatalf("budget already spent: %d, want 504", resp.StatusCode)
	}

	// Usually quick, but this one is slow: stopped when the 100ms budget runs out.
	faults.Set(FaultConfig{SlowRate: 1, SlowLatency: time.Second})
	if resp, took := post("100"); resp.StatusCode != 504 || took < 90*time.Millisecond || took > 500*time.Millisecond {
		t.Fatalf("slow work: %d after %v, want 504 at about 100ms", resp.StatusCode, took)
	}

	// Enough time: it just works.
	faults.Set(FaultConfig{})
	if resp, _ := post("1000"); resp.StatusCode != 201 {
		t.Fatalf("enough time: %d, want 201", resp.StatusCode)
	}
	if n, _ := store.Stock("A"); n != 9 {
		t.Fatalf("stock %d, want 9: only the last request did any work", n)
	}
}

func TestShedderAdmit(t *testing.T) {
	s := NewShedder(ShedConfig{MaxQueue: 2, MaxQueueLow: 0})
	cases := []struct {
		priority string
		waiting  int
		allBusy  bool
		want     bool
	}{
		{"", 5, false, true},    // a worker is free: never shed
		{"low", 0, false, true}, // same for low priority
		{"", 1, true, true},     // may wait: 1 < 2
		{"", 2, true, false},    // queue full
		{"low", 0, true, false}, // low priority never waits
	}
	for _, c := range cases {
		if ok, why := s.Admit(c.priority, c.waiting, c.allBusy); ok != c.want {
			t.Errorf("%+v: got %v (%s)", c, ok, why)
		}
	}
	if ok, _ := NewShedder(ShedConfig{}).Admit("low", 100, true); !ok {
		t.Error("shedding off must admit everything")
	}
}

// 1 worker, 1 place in the queue. Of 3 requests at once, one is worked on,
// one waits, and one is shed at once, marked as such, at no cost.
func TestLoadSheddingEndToEnd(t *testing.T) {
	store := NewStore(map[string]int{"A": 10})
	srv := &Server{Store: store, Faults: NewFaults(FaultConfig{Latency: 150 * time.Millisecond, Workers: 1}),
		Shedder: NewShedder(ShedConfig{MaxQueue: 1})}
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	type result struct {
		code int
		shed string
		took time.Duration
	}
	results := make(chan result, 3)
	for i := range 3 {
		go func() {
			time.Sleep(time.Duration(i) * 20 * time.Millisecond) // arrive in order
			start := time.Now()
			resp, err := http.Post(ts.URL+"/reservations", "application/json", strings.NewReader(`{"sku":"A","qty":1}`))
			if err != nil {
				t.Error(err)
				results <- result{}
				return
			}
			resp.Body.Close()
			results <- result{resp.StatusCode, resp.Header.Get(shedHeader), time.Since(start)}
		}()
	}
	var created, shedFast int
	for range 3 {
		r := <-results
		switch {
		case r.code == 201:
			created++
		case r.code == 503 && r.shed == "true" && r.took < 50*time.Millisecond:
			shedFast++
		}
	}
	if created != 2 || shedFast != 1 {
		t.Fatalf("%d created, %d shed quickly; want 2 and 1", created, shedFast)
	}
	if n, _ := store.Stock("A"); n != 8 {
		t.Fatalf("stock %d, want 8", n)
	}
}

func TestSheddingAdmin(t *testing.T) {
	srv := &Server{Store: NewStore(nil), Faults: NewFaults(FaultConfig{})}
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()
	req, _ := http.NewRequest("PUT", ts.URL+"/admin/shedding", strings.NewReader(`{"max_queue":4,"max_queue_low":1}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := srv.Shedder.Get(); resp.StatusCode != 200 || got.MaxQueue != 4 || got.MaxQueueLow != 1 {
		t.Fatalf("%d, config %+v", resp.StatusCode, got)
	}
}
