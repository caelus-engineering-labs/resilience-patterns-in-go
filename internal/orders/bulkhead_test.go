package orders

import (
	"context"
	"errors"
	"testing"
	"time"
)

// occupy fills n slots of b with calls that block until the returned func is called.
func occupy(t *testing.T, b *Bulkhead, n int) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	for range n {
		started := make(chan struct{})
		go b.Do(context.Background(), func() error { close(started); <-gate; return nil })
		<-started
	}
	return func() { close(gate) }
}

func TestBulkheadRefusesWhenFull(t *testing.T) {
	b := NewBulkhead(BulkheadConfig{MaxConcurrent: 2})
	release := occupy(t, b, 2)
	defer release()

	called := false
	err := b.Do(context.Background(), func() error { called = true; return nil })
	if called || !errors.Is(err, ErrBulkheadFull) || b.InFlight() != 2 {
		t.Fatalf("called=%v err=%v in flight=%d; want refused with 2 in flight", called, err, b.InFlight())
	}
}

func TestBulkheadWaitsForASlot(t *testing.T) {
	b := NewBulkhead(BulkheadConfig{MaxConcurrent: 1, MaxWait: time.Second})
	release := occupy(t, b, 1)
	time.AfterFunc(20*time.Millisecond, release)

	called := false
	if err := b.Do(context.Background(), func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("err=%v called=%v; want the call to get the freed slot", err, called)
	}
	if b.InFlight() != 0 {
		t.Fatalf("in flight %d after all calls ended, want 0", b.InFlight())
	}
}

func TestBulkheadGivesUpAfterMaxWait(t *testing.T) {
	b := NewBulkhead(BulkheadConfig{MaxConcurrent: 1, MaxWait: 30 * time.Millisecond})
	release := occupy(t, b, 1)
	defer release()

	start := time.Now()
	err := b.Do(context.Background(), func() error { return nil })
	if took := time.Since(start); !errors.Is(err, ErrBulkheadFull) || took < 30*time.Millisecond || took > time.Second {
		t.Fatalf("err=%v after %v; want ErrBulkheadFull after about 30ms", err, took)
	}
}

func TestBulkheadStopsWaitingWhenCallerLeaves(t *testing.T) {
	b := NewBulkhead(BulkheadConfig{MaxConcurrent: 1, MaxWait: time.Minute})
	release := occupy(t, b, 1)
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := b.Do(ctx, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want the caller's deadline", err)
	}
}

func TestBulkheadSlotFreedWhenOpFails(t *testing.T) {
	b := NewBulkhead(BulkheadConfig{MaxConcurrent: 1})
	b.Do(context.Background(), func() error { return errDown })
	if b.InFlight() != 0 {
		t.Fatalf("in flight %d after a failed call, want 0", b.InFlight())
	}
}

func TestNilBulkheadLetsEverythingThrough(t *testing.T) {
	var b *Bulkhead
	if err := b.Do(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
