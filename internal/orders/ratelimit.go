package orders

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A Limiter decides, per client, whether a request may go ahead now.
//
// Every strategy is configured the same way: at most Limit requests per
// Window. They differ in what "per Window" means, and so in how they treat
// bursts and the edges between windows. See ratelimit_strategies.go.
type Limiter interface {
	Name() string
	Allow(client string, now time.Time) Decision
}

// Decision is a Limiter's verdict on one request.
type Decision struct {
	Allowed    bool
	Wait       time.Duration // allowed, but only after this long (leaky bucket only)
	RetryAfter time.Duration // refused: the earliest a retry could be allowed
	State      string        // the limiter's state for this client, in words, for the log
}

// RateLimitConfig is everything about rate limiting that is tuned from outside.
type RateLimitConfig struct {
	Strategy string        // one of Strategies
	Limit    int           // requests allowed...
	Window   time.Duration // ...per this long, per client
}

// Strategies lists the names NewLimiter accepts.
var Strategies = []string{"fixed-window", "sliding-log", "sliding-window", "token-bucket", "leaky-bucket"}

func NewLimiter(cfg RateLimitConfig) (Limiter, error) {
	if cfg.Limit <= 0 || cfg.Window <= 0 {
		return nil, fmt.Errorf("rate limit needs a limit and a window above zero")
	}
	switch cfg.Strategy {
	case "fixed-window":
		return newFixedWindow(cfg), nil
	case "sliding-log":
		return newSlidingLog(cfg), nil
	case "sliding-window":
		return newSlidingWindow(cfg), nil
	case "token-bucket":
		return newTokenBucket(cfg), nil
	case "leaky-bucket":
		return newLeakyBucket(cfg), nil
	}
	return nil, fmt.Errorf("unknown rate limit strategy %q, want one of: %s", cfg.Strategy, strings.Join(Strategies, ", "))
}

// RateLimit lets a request through to next only if l allows it for the
// calling client. A refused request gets 429 Too Many Requests with a
// Retry-After header. Every decision is logged through logf, in one line:
//
//	[token-bucket] alice    ALLOWED   4.0 of 5 tokens left
//	[token-bucket] alice    REJECTED  0.2 of 5 tokens left, next token in 160ms -> 429
//	[leaky-bucket] alice    DELAYED   held 400ms: 2 ahead of it, one leaves every 200ms
func RateLimit(l Limiter, logf func(format string, args ...any), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client := clientID(r)
		d := l.Allow(client, time.Now())
		line := func(verdict, detail string) {
			logf("%-16s %-8s %-9s %s", "["+l.Name()+"]", client, verdict, detail)
		}

		switch {
		case !d.Allowed:
			retry := d.RetryAfter.Round(time.Millisecond)
			line("REJECTED", fmt.Sprintf("%s -> 429, retry in %v", d.State, retry))
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(retry.Seconds())))))
			writeError(w, http.StatusTooManyRequests, fmt.Errorf("rate limit exceeded (%s: %s), retry in %v", l.Name(), d.State, retry))
			return

		case d.Wait > 0:
			line("DELAYED", d.State)
			t := time.NewTimer(d.Wait)
			defer t.Stop()
			select {
			case <-t.C:
			case <-r.Context().Done():
				return // the client gave up while queued
			}

		default:
			line("ALLOWED", d.State)
		}
		next.ServeHTTP(w, r)
	})
}

// clientID is who the limit applies to: the X-Client-ID header if present
// (think API key), otherwise the caller's IP address.
func clientID(r *http.Request) string {
	if id := r.Header.Get("X-Client-ID"); id != "" {
		return id
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
