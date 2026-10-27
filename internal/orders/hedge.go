package orders

import (
	"context"
	"time"
)

// HedgeConfig is everything about hedging that is tuned from outside.
//
// A hedged request does not wait for a slow answer. If the first copy has
// not answered within After, a second copy is sent, and whichever answers
// first wins; the other is cancelled. It trims the slow tail of latency, at
// the price of some extra calls. Set After near the dependency's usual p95,
// so that only the slowest few percent of calls are ever hedged.
type HedgeConfig struct {
	After time.Duration // send another copy if there is no answer by then; 0 turns hedging off
	Max   int           // extra copies at most, on top of the first
}

type hedgeResult struct {
	copy int
	res  Reservation
	err  error
}

// hedged makes one attempt, hedged if configured. Every copy goes through
// attempt, so through the bulkhead, the breaker and the timeout, and every
// copy sends the same idempotency key: if two copies both reach inventory,
// the second gets the first one's reservation back. That is what makes it
// safe to hedge a write.
func (c *InventoryClient) hedged(ctx context.Context, what string, attempt func(context.Context) (Reservation, error)) (Reservation, error) {
	if c.Hedge.After <= 0 || c.Hedge.Max <= 0 {
		return attempt(ctx)
	}

	// Cancelling this context stops the copies that lose. The breaker sees a
	// cancelled copy as "the caller left" and counts it neither way.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	start := time.Now()
	results := make(chan hedgeResult, 1+c.Hedge.Max) // buffered: losers can always deliver and exit
	sent, inFlight := 0, 0
	send := func() {
		sent++
		inFlight++
		n := sent
		go func() {
			res, err := attempt(ctx)
			results <- hedgeResult{n, res, err}
		}()
	}
	send()
	timer := time.NewTimer(c.Hedge.After)
	defer timer.Stop()

	for {
		select {
		case r := <-results:
			inFlight--
			// An answer, good or bad, ends it. So does a failure when no
			// other copy is still running. A failure while another copy is
			// still out is not the end yet: that copy may still answer.
			if r.err == nil || !IsInventoryUnavailable(r.err) || inFlight == 0 {
				if sent > 1 {
					c.logf("hedge: %s copy %d of %d answered first, %v after the first was sent; cancelling the rest",
						what, r.copy, sent, time.Since(start).Round(time.Millisecond))
				}
				return r.res, r.err
			}
			c.logf("hedge: %s copy %d failed (%v); waiting for the other copy", what, r.copy, r.err)

		case <-timer.C:
			if sent < 1+c.Hedge.Max {
				c.logf("hedge: %s no answer after %v, sending copy %d", what, time.Since(start).Round(time.Millisecond), sent+1)
				send()
				timer.Reset(c.Hedge.After)
			}
		}
	}
}

func (c *InventoryClient) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}
