package orders

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ConcurrencyLimit is what InventoryClient.Bulkhead accepts: the fixed-size
// Bulkhead, or an AdaptiveBulkhead that finds its own size.
type ConcurrencyLimit interface {
	Do(ctx context.Context, op func() error) error
	InFlight() int
	Capacity() int
}

// AdaptiveConfig is everything about the adaptive limit that is tuned from outside.
type AdaptiveConfig struct {
	Min, Max int           // the limit stays within these; it starts at Max
	Target   time.Duration // a successful call slower than this is a sign of congestion
	MaxWait  time.Duration // how long a call may wait for a free slot, as for Bulkhead
}

// AdaptiveBulkhead is a bulkhead whose size is not configured but found,
// with AIMD, the rule TCP uses for its congestion window:
//
//   - Additive increase: each fast, successful call adds 1/limit, about +1
//     per limit's worth of calls. Only while the limit is actually in use,
//     so it does not creep up while idle.
//   - Multiplicative decrease: each sign of congestion (a timeout, a shed
//     answer, a call slower than Target) multiplies it by 0.9.
//
// So the limit keeps probing upwards and backs off sharply when the
// dependency shows strain. It settles around what the dependency can
// actually serve, and follows it when that changes.
type AdaptiveBulkhead struct {
	cfg  AdaptiveConfig
	logf func(format string, args ...any)

	mu       sync.Mutex
	limit    float64
	inFlight int
	freed    chan struct{} // closed, and replaced, whenever a slot may have come free
}

const adaptiveBackoff = 0.9

func NewAdaptiveBulkhead(cfg AdaptiveConfig, logf func(format string, args ...any)) *AdaptiveBulkhead {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfg.Min = max(cfg.Min, 1)
	cfg.Max = max(cfg.Max, cfg.Min)
	return &AdaptiveBulkhead{cfg: cfg, logf: logf, limit: float64(cfg.Max), freed: make(chan struct{})}
}

func (b *AdaptiveBulkhead) InFlight() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inFlight
}

// Capacity is the current limit.
func (b *AdaptiveBulkhead) Capacity() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return int(b.limit)
}

func (b *AdaptiveBulkhead) Do(ctx context.Context, op func() error) error {
	busy, err := b.acquire(ctx)
	if err != nil {
		return err
	}
	start := time.Now()
	err = op()
	b.release(ctx, err, time.Since(start), busy)
	return err
}

// acquire waits up to MaxWait for the number in flight to drop below the
// limit. It reports how many were in flight when it got in.
func (b *AdaptiveBulkhead) acquire(ctx context.Context) (busy int, err error) {
	var timeout <-chan time.Time
	for {
		b.mu.Lock()
		if b.inFlight < int(b.limit) {
			b.inFlight++
			busy = b.inFlight
			b.mu.Unlock()
			return busy, nil
		}
		limit, freed := int(b.limit), b.freed
		b.mu.Unlock()

		if timeout == nil {
			if b.cfg.MaxWait <= 0 {
				return 0, fmt.Errorf("%w: all %d slots busy (adaptive limit)", ErrBulkheadFull, limit)
			}
			t := time.NewTimer(b.cfg.MaxWait)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-freed: // look again
		case <-timeout:
			return 0, fmt.Errorf("%w: all %d slots still busy after waiting %v (adaptive limit)", ErrBulkheadFull, limit, b.cfg.MaxWait)
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (b *AdaptiveBulkhead) release(ctx context.Context, err error, took time.Duration, busy int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inFlight--
	before := int(b.limit)

	switch {
	case ctx.Err() != nil:
		// The caller left or ran out of time: says nothing about inventory.
	case errors.Is(err, ErrTimeout), errors.Is(err, ErrShed):
		b.limit = max(float64(b.cfg.Min), b.limit*adaptiveBackoff)
		b.logChange(before, fmt.Sprintf("congestion: %v", err))
	case (err == nil || !IsInventoryUnavailable(err)) && took > b.cfg.Target:
		b.limit = max(float64(b.cfg.Min), b.limit*adaptiveBackoff)
		b.logChange(before, fmt.Sprintf("a call took %v, over the %v target", took.Round(time.Millisecond), b.cfg.Target))
	case (err == nil || !IsInventoryUnavailable(err)) && busy*2 >= before:
		// Fast, and the limit was at least half used: probe upwards.
		b.limit = min(float64(b.cfg.Max), b.limit+1/b.limit)
		b.logChange(before, fmt.Sprintf("calls are fast (%v) and the limit is in use", took.Round(time.Millisecond)))
	}

	close(b.freed) // wake anyone waiting: a slot is free, and the limit may have grown
	b.freed = make(chan struct{})
}

func (b *AdaptiveBulkhead) logChange(before int, why string) {
	if after := int(b.limit); after != before {
		b.logf("adaptive limit %d -> %d: %s", before, after, why)
	}
}
