// Command orders runs the upstream service that calls inventory.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/caelus-engineering-labs/resilience-patterns-in-go/internal/orders"
)

func main() {
	addr := flag.String("addr", ":8090", "listen address")
	inventoryURL := flag.String("inventory", "http://localhost:9001", "inventory service base URL")
	timeout := flag.Duration("timeout", 500*time.Millisecond, "give up on one attempt after this long (0 = never)")
	var retry orders.RetryPolicy
	flag.IntVar(&retry.MaxAttempts, "attempts", 4, "tries per reservation, including the first (1 = no retries)")
	flag.DurationVar(&retry.BaseDelay, "backoff", 50*time.Millisecond, "upper bound of the first retry wait, doubled each time")
	flag.DurationVar(&retry.MaxDelay, "max-backoff", time.Second, "upper bound of any retry wait")
	var budget orders.RetryBudgetConfig
	flag.Float64Var(&budget.Ratio, "retry-budget-ratio", 0.1, "retries earned per call, shared by all calls: 0.1 = about 10% extra load at most (0 = no budget)")
	flag.Float64Var(&budget.PerSec, "retry-budget-min", 2, "retries earned per second regardless of traffic")
	flag.Float64Var(&budget.Max, "retry-budget-max", 10, "most retries that can be saved up")
	var breaker orders.BreakerConfig
	flag.IntVar(&breaker.FailureThreshold, "breaker-failures", 5, "consecutive inventory failures that open the circuit (0 = no breaker)")
	flag.DurationVar(&breaker.OpenFor, "breaker-open-for", 5*time.Second, "how long an open circuit refuses calls before letting a trial call through")
	var bulkhead orders.BulkheadConfig
	flag.IntVar(&bulkhead.MaxConcurrent, "bulkhead-max", 10, "inventory calls allowed in flight at once (0 = no limit)")
	flag.DurationVar(&bulkhead.MaxWait, "bulkhead-wait", 100*time.Millisecond, "how long a call waits for a free slot before it is refused (0 = refuse at once)")
	adaptive := flag.Bool("bulkhead-adaptive", false, "let the bulkhead find its own size between -bulkhead-min and -bulkhead-max (AIMD)")
	adaptiveMin := flag.Int("bulkhead-min", 1, "adaptive bulkhead: smallest limit")
	adaptiveTarget := flag.Duration("bulkhead-target", 200*time.Millisecond, "adaptive bulkhead: a call slower than this counts as congestion")
	var rate orders.RateLimitConfig
	flag.StringVar(&rate.Strategy, "rate-strategy", "token-bucket", "per-client rate limit on POST /orders: "+strings.Join(orders.Strategies, ", ")+", or none")
	flag.IntVar(&rate.Limit, "rate-limit", 10, "requests allowed per client...")
	flag.DurationVar(&rate.Window, "rate-window", time.Second, "...per this long")
	var hedge orders.HedgeConfig
	flag.DurationVar(&hedge.After, "hedge-after", 0, "send another copy of an inventory call with no answer after this long (0 = no hedging)")
	flag.IntVar(&hedge.Max, "hedge-max", 1, "extra copies of a call at most")
	deadline := flag.Duration("deadline", 2*time.Second, "most time one order may take, across all attempts (0 = no limit)")
	propagate := flag.Bool("propagate-deadline", true, "tell inventory how long we will wait, in X-Request-Timeout-Ms")
	var fallback orders.FallbackConfig
	flag.BoolVar(&fallback.Enabled, "fallback", true, "accept orders as pending while inventory is unavailable, and reserve them later")
	flag.IntVar(&fallback.MaxPending, "pending-max", 100, "pending orders held at once; beyond this, 503")
	flag.DurationVar(&fallback.RetryEvery, "reconcile-every", 2*time.Second, "how often to retry pending orders")
	flag.DurationVar(&fallback.GiveUpAfter, "pending-give-up", time.Minute, "a pending order not reserved by then fails")
	noKeys := flag.Bool("no-idempotency-keys", false, "stop sending Idempotency-Key (unsafe, for the demo)")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds) // fine enough to order lines across services

	if budget.Ratio > 0 {
		retry.Budget = orders.NewRetryBudget(budget, log.Printf)
		log.Printf("retry budget: %.0f%% of calls + %.0f/s, at most %.0f saved up", budget.Ratio*100, budget.PerSec, budget.Max)
	}
	retry.OnRetry = func(attempt int, err error, wait time.Duration) {
		log.Printf("attempt %d/%d failed: %v; retrying in %v", attempt, retry.MaxAttempts, err, wait.Round(time.Millisecond))
	}
	var cb *orders.Breaker
	if breaker.FailureThreshold > 0 {
		cb = orders.NewBreaker(breaker, orders.IsInventoryFailure, log.Printf)
	}
	var bh orders.ConcurrencyLimit // stays a nil interface when off
	switch {
	case bulkhead.MaxConcurrent > 0 && *adaptive:
		bh = orders.NewAdaptiveBulkhead(orders.AdaptiveConfig{Min: *adaptiveMin, Max: bulkhead.MaxConcurrent,
			Target: *adaptiveTarget, MaxWait: bulkhead.MaxWait}, log.Printf)
	case bulkhead.MaxConcurrent > 0:
		bh = orders.NewBulkhead(bulkhead)
	}
	var limiter orders.Limiter
	if rate.Strategy != "none" {
		var err error
		if limiter, err = orders.NewLimiter(rate); err != nil {
			log.Fatal(err)
		}
	}
	srv := &orders.Server{
		Limiter:  limiter,
		Fallback: fallback,
		Deadline: *deadline,
		Inventory: &orders.InventoryClient{
			BaseURL:                *inventoryURL,
			HTTP:                   &http.Client{}, // no Client.Timeout: the per-attempt context deadline does the job
			Timeout:                *timeout,
			Retry:                  retry,
			Breaker:                cb,
			Bulkhead:               bh,
			Hedge:                  hedge,
			Logf:                   log.Printf,
			PropagateDeadline:      *propagate,
			DisableIdempotencyKeys: *noKeys,
		},
	}
	log.Printf("orders on %s, inventory at %s, timeout %v per attempt, %d attempts, backoff %v..%v, idempotency keys %v",
		*addr, *inventoryURL, *timeout, retry.MaxAttempts, retry.BaseDelay, retry.MaxDelay, !*noKeys)
	if cb != nil {
		log.Printf("circuit breaker: opens after %d failures in a row, stays open %v", breaker.FailureThreshold, breaker.OpenFor)
	}
	log.Printf("deadline: %v per order (0 = none), propagated to inventory: %v", *deadline, *propagate)
	if hedge.After > 0 {
		log.Printf("hedging: another copy after %v without an answer, at most %d extra", hedge.After, hedge.Max)
	}
	if fallback.Enabled {
		go srv.Reconcile(context.Background())
		log.Printf("fallback: orders accepted as pending while inventory is unavailable (at most %d), retried every %v, failed after %v",
			fallback.MaxPending, fallback.RetryEvery, fallback.GiveUpAfter)
	}
	if limiter != nil {
		log.Printf("rate limit: %s, %d requests per %v per client", rate.Strategy, rate.Limit, rate.Window)
	}
	switch {
	case bh != nil && *adaptive:
		log.Printf("bulkhead: adaptive, %d to %d inventory calls in flight, starting at %d; a call over %v counts as congestion",
			*adaptiveMin, bulkhead.MaxConcurrent, bulkhead.MaxConcurrent, *adaptiveTarget)
	case bh != nil:
		log.Printf("bulkhead: at most %d inventory calls in flight, waiting up to %v for a slot", bulkhead.MaxConcurrent, bulkhead.MaxWait)
	}
	log.Fatal(http.ListenAndServe(*addr, srv.Routes()))
}
