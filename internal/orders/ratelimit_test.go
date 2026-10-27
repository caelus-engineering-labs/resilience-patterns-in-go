package orders

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) // the start of a window

func limiter(t *testing.T, strategy string) Limiter {
	t.Helper()
	l, err := NewLimiter(RateLimitConfig{Strategy: strategy, Limit: 5, Window: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// burst asks n times at the same instant and counts how many were allowed.
func burst(l Limiter, client string, at time.Time, n int) (allowed int, last Decision) {
	for range n {
		if last = l.Allow(client, at); last.Allowed {
			allowed++
		}
	}
	return allowed, last
}

// What every strategy must do, whatever its shape.
func TestEveryStrategy(t *testing.T) {
	for _, s := range Strategies {
		t.Run(s, func(t *testing.T) {
			l := limiter(t, s)

			allowed, last := burst(l, "alice", t0, 8)
			if allowed != 5 {
				t.Fatalf("burst of 8: %d allowed, want 5", allowed)
			}
			if last.Allowed || last.RetryAfter <= 0 || last.State == "" {
				t.Fatalf("refusal should explain itself and say when to retry: %+v", last)
			}
			if n, _ := burst(l, "bob", t0, 5); n != 5 {
				t.Fatalf("bob got %d of 5: one client's use must not count against another", n)
			}
			// After the suggested wait, a retry is allowed.
			if d := l.Allow("alice", t0.Add(last.RetryAfter)); !d.Allowed {
				t.Fatalf("retry after RetryAfter=%v refused: %+v", last.RetryAfter, d)
			}
			// After a quiet stretch of two windows, a full burst is allowed again.
			if n, _ := burst(l, "alice", t0.Add(3*time.Second), 5); n != 5 {
				t.Fatalf("after a quiet period: %d of 5 allowed", n)
			}
		})
	}
}

// The test that tells the strategies apart: 5 requests just before a window
// edge and 5 just after, 200ms apart. Only fixed-window lets all 10 through.
func TestWindowEdgeBurst(t *testing.T) {
	want := map[string]int{
		"fixed-window":   10, // the count resets at the edge: double the limit in 200ms
		"sliding-log":    5,  // all 5 earlier ones are still in the last second
		"sliding-window": 5,  // estimate 5 x 90% + 0 = 4.5, so no room for a whole request
		"token-bucket":   6,  // 200ms refills 1 token
		"leaky-bucket":   6,  // 200ms lets 1 leave, making room for 1 more
	}
	for _, s := range Strategies {
		t.Run(s, func(t *testing.T) {
			l := limiter(t, s)
			before, _ := burst(l, "alice", t0.Add(900*time.Millisecond), 5)
			after, _ := burst(l, "alice", t0.Add(1100*time.Millisecond), 5)
			if before+after != want[s] {
				t.Fatalf("%d + %d allowed across the edge, want %d in total", before, after, want[s])
			}
		})
	}
}

func TestTokenBucketRefillsAtTheRate(t *testing.T) {
	l := limiter(t, "token-bucket")
	burst(l, "alice", t0, 5)
	if d := l.Allow("alice", t0.Add(100*time.Millisecond)); d.Allowed {
		t.Fatal("allowed after 100ms; a token takes 200ms at 5 per second")
	}
	if d := l.Allow("alice", t0.Add(200*time.Millisecond)); !d.Allowed {
		t.Fatalf("refused after 200ms: %+v", d)
	}
}

func TestLeakyBucketSpacesRequestsOut(t *testing.T) {
	l := limiter(t, "leaky-bucket")
	var waits []time.Duration
	for range 5 {
		waits = append(waits, l.Allow("alice", t0).Wait)
	}
	for i, w := range waits {
		if want := time.Duration(i) * 200 * time.Millisecond; w != want {
			t.Fatalf("request %d waits %v, want %v (one every 200ms)", i+1, w, want)
		}
	}
}

func TestUnknownStrategy(t *testing.T) {
	if _, err := NewLimiter(RateLimitConfig{Strategy: "magic", Limit: 1, Window: time.Second}); err == nil ||
		!strings.Contains(err.Error(), "token-bucket") {
		t.Fatalf("got %v, want an error listing the strategies", err)
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	l, _ := NewLimiter(RateLimitConfig{Strategy: "fixed-window", Limit: 1, Window: time.Hour})
	var logged []string
	h := RateLimit(l, func(f string, a ...any) { logged = append(logged, f) }, http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusCreated) }))

	do := func(client string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/orders", nil)
		req.Header.Set("X-Client-ID", client)
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("alice"); rec.Code != 201 {
		t.Fatalf("first: %d", rec.Code)
	}
	rec := do("alice")
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "fixed-window") {
		t.Fatalf("second: %d, Retry-After %q, body %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	if rec := do("bob"); rec.Code != 201 {
		t.Fatalf("bob: %d, want his own limit", rec.Code)
	}
	if len(logged) != 3 {
		t.Fatalf("logged %d lines, want one per decision", len(logged))
	}
}

func TestLeakyBucketMiddlewareHoldsRequests(t *testing.T) {
	l, _ := NewLimiter(RateLimitConfig{Strategy: "leaky-bucket", Limit: 5, Window: 250 * time.Millisecond}) // one per 50ms
	h := RateLimit(l, func(string, ...any) {}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	start := time.Now()
	for range 3 {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/orders", nil))
	}
	if took := time.Since(start); took < 100*time.Millisecond {
		t.Fatalf("3 requests took %v, want about 100ms: the 2nd and 3rd are held", took)
	}
}
