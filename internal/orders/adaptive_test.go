package orders

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func adaptive(min, max int) *AdaptiveBulkhead {
	return NewAdaptiveBulkhead(AdaptiveConfig{Min: min, Max: max, Target: 50 * time.Millisecond}, nil)
}

func TestAdaptiveBacksOffOnCongestion(t *testing.T) {
	b := adaptive(2, 20)
	for range 10 {
		b.Do(context.Background(), func() error { return ErrTimeout })
	}
	// 20 x 0.9^10 = 6.97
	if got := b.Capacity(); got != 6 {
		t.Fatalf("limit %d after 10 timeouts, want 6", got)
	}
	for range 100 {
		b.Do(context.Background(), func() error { return ErrShed })
	}
	if got := b.Capacity(); got != 2 {
		t.Fatalf("limit %d, want it to stop at the minimum, 2", got)
	}
}

func TestAdaptiveTreatsSlowAsCongestion(t *testing.T) {
	b := adaptive(1, 10)
	b.Do(context.Background(), func() error { time.Sleep(60 * time.Millisecond); return nil })
	if got := b.Capacity(); got != 9 {
		t.Fatalf("limit %d after one slow success, want 9", got)
	}
}

// Fast calls raise the limit, but only while it is actually being used.
func TestAdaptiveGrowsOnlyWhenUsed(t *testing.T) {
	b := NewAdaptiveBulkhead(AdaptiveConfig{Min: 1, Max: 100, Target: 50 * time.Millisecond, MaxWait: 5 * time.Second}, nil)
	for range 20 {
		b.Do(context.Background(), func() error { return ErrTimeout })
	}
	low := b.Capacity() // 100 x 0.9^20 = 12

	for range 100 { // one at a time: 1 in flight against a limit of 12
		b.Do(context.Background(), func() error { return nil })
	}
	if got := b.Capacity(); got != low {
		t.Fatalf("limit went from %d to %d while barely used", low, got)
	}

	// Now keep it full: the limit climbs.
	var wg sync.WaitGroup
	for range 400 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.Do(context.Background(), func() error { time.Sleep(2 * time.Millisecond); return nil })
		}()
	}
	wg.Wait()
	// Each fast call at full use adds 1/limit: from 12, 400 calls add about 20.
	if got := b.Capacity(); got < low+10 {
		t.Fatalf("limit %d after 400 fast calls at full use, want well above %d", got, low)
	}
}

func TestAdaptiveRefusesBeyondTheLimit(t *testing.T) {
	b := adaptive(1, 2)
	gate := make(chan struct{})
	for range 2 {
		started := make(chan struct{})
		go b.Do(context.Background(), func() error { close(started); <-gate; return nil })
		<-started
	}
	called := false
	err := b.Do(context.Background(), func() error { called = true; return nil })
	close(gate)
	if called || !errors.Is(err, ErrBulkheadFull) {
		t.Fatalf("called=%v err=%v, want refused", called, err)
	}
}

func TestAdaptiveWaiterGetsAFreedSlot(t *testing.T) {
	b := NewAdaptiveBulkhead(AdaptiveConfig{Min: 1, Max: 1, Target: time.Second, MaxWait: time.Second}, nil)
	gate := make(chan struct{})
	started := make(chan struct{})
	go b.Do(context.Background(), func() error { close(started); <-gate; return nil })
	<-started
	time.AfterFunc(20*time.Millisecond, func() { close(gate) })
	if err := b.Do(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("waiter: %v, want the slot freed after 20ms", err)
	}
}

// A business answer is a fast, healthy response; a caller leaving says nothing.
func TestAdaptiveSignals(t *testing.T) {
	b := adaptive(1, 10)
	b.Do(context.Background(), func() error { return ErrTimeout }) // 9
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.Do(ctx, func() error { return ErrTimeout })
	if got := b.Capacity(); got != 9 {
		t.Fatalf("limit %d after a call whose caller left, want unchanged 9", got)
	}
	if !errors.Is(b.Do(context.Background(), func() error { return ErrOutOfStock }), ErrOutOfStock) {
		t.Fatal("the business answer must come back unchanged")
	}
}

// The interface hides which kind of bulkhead the client has.
var (
	_ ConcurrencyLimit = (*Bulkhead)(nil)
	_ ConcurrencyLimit = (*AdaptiveBulkhead)(nil)
)
