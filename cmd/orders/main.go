// Command orders runs the upstream service that calls inventory.
package main

import (
	"flag"
	"log"
	"net/http"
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
	var breaker orders.BreakerConfig
	flag.IntVar(&breaker.FailureThreshold, "breaker-failures", 5, "consecutive inventory failures that open the circuit (0 = no breaker)")
	flag.DurationVar(&breaker.OpenFor, "breaker-open-for", 5*time.Second, "how long an open circuit refuses calls before letting a trial call through")
	noKeys := flag.Bool("no-idempotency-keys", false, "stop sending Idempotency-Key (unsafe, for the demo)")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds) // fine enough to order lines across services

	retry.OnRetry = func(attempt int, err error, wait time.Duration) {
		log.Printf("attempt %d/%d failed: %v; retrying in %v", attempt, retry.MaxAttempts, err, wait.Round(time.Millisecond))
	}
	var cb *orders.Breaker
	if breaker.FailureThreshold > 0 {
		cb = orders.NewBreaker(breaker, orders.IsInventoryFailure, log.Printf)
	}
	srv := &orders.Server{
		Inventory: &orders.InventoryClient{
			BaseURL:                *inventoryURL,
			HTTP:                   &http.Client{}, // no Client.Timeout: the per-attempt context deadline does the job
			Timeout:                *timeout,
			Retry:                  retry,
			Breaker:                cb,
			DisableIdempotencyKeys: *noKeys,
		},
	}
	log.Printf("orders on %s, inventory at %s, timeout %v per attempt, %d attempts, backoff %v..%v, idempotency keys %v",
		*addr, *inventoryURL, *timeout, retry.MaxAttempts, retry.BaseDelay, retry.MaxDelay, !*noKeys)
	if cb != nil {
		log.Printf("circuit breaker: opens after %d failures in a row, stays open %v", breaker.FailureThreshold, breaker.OpenFor)
	}
	log.Fatal(http.ListenAndServe(*addr, srv.Routes()))
}
