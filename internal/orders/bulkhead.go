package orders

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrBulkheadFull means every slot was busy, so the call was not made.
var ErrBulkheadFull = errors.New("bulkhead full")

// BulkheadConfig is everything about a Bulkhead that is tuned from outside.
type BulkheadConfig struct {
	MaxConcurrent int           // calls allowed in flight at once
	MaxWait       time.Duration // how long a call may wait for a free slot; 0 = refuse at once
}

// Bulkhead caps how many calls to one dependency can be in flight at once.
// Like the watertight compartments it is named after, it keeps trouble in
// one place: a slow dependency can tie up at most MaxConcurrent of our
// goroutines and connections, and can be sent at most MaxConcurrent
// requests at a time, however many orders arrive.
//
// It is a buffered channel used as a semaphore: one token per call in flight.
// A nil *Bulkhead lets every call through.
type Bulkhead struct {
	cfg   BulkheadConfig
	slots chan struct{}
}

func NewBulkhead(cfg BulkheadConfig) *Bulkhead {
	return &Bulkhead{cfg: cfg, slots: make(chan struct{}, cfg.MaxConcurrent)}
}

// InFlight reports how many slots are taken right now.
func (b *Bulkhead) InFlight() int { return len(b.slots) }

// Capacity is the number of slots, which never changes.
func (b *Bulkhead) Capacity() int { return cap(b.slots) }

// Do runs op once it has a slot. If none frees up within MaxWait it returns
// ErrBulkheadFull without running op. If the caller leaves while waiting, it
// returns ctx.Err().
func (b *Bulkhead) Do(ctx context.Context, op func() error) error {
	if b == nil {
		return op()
	}
	select {
	case b.slots <- struct{}{}: // a slot was free
	default:
		if b.cfg.MaxWait <= 0 {
			return fmt.Errorf("%w: all %d slots busy", ErrBulkheadFull, b.cfg.MaxConcurrent)
		}
		t := time.NewTimer(b.cfg.MaxWait)
		defer t.Stop()
		select {
		case b.slots <- struct{}{}: // one freed up in time
		case <-t.C:
			return fmt.Errorf("%w: all %d slots still busy after waiting %v", ErrBulkheadFull, b.cfg.MaxConcurrent, b.cfg.MaxWait)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() { <-b.slots }()
	return op()
}
