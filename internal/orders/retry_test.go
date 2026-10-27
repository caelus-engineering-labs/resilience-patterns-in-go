package orders

import (
	"context"
	"errors"
	"testing"
	"time"
)

var errFlaky = &UpstreamError{Status: 503, Body: "busy"}

// failing returns an op that fails with err for the first n calls, then succeeds.
func failing(n int, err error) (op func() error, calls *int) {
	calls = new(int)
	return func() error {
		*calls++
		if *calls <= n {
			return err
		}
		return nil
	}, calls
}

func TestRetryUntilSuccess(t *testing.T) {
	op, calls := failing(2, errFlaky)
	p := RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}
	if err := p.Do(context.Background(), op); err != nil || *calls != 3 {
		t.Fatalf("got %v after %d calls, want success on call 3", err, *calls)
	}
}

func TestRetryGivesUp(t *testing.T) {
	op, calls := failing(100, errFlaky)
	p := RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}
	err := p.Do(context.Background(), op)
	if *calls != 4 || !errors.Is(err, errFlaky) {
		t.Fatalf("got %v after %d calls, want errFlaky after 4", err, *calls)
	}
}

func TestNoRetryForPermanentErrors(t *testing.T) {
	for _, err := range []error{ErrOutOfStock, ErrUnknownSKU, &UpstreamError{Status: 400}, &UpstreamError{Status: 500}} {
		op, calls := failing(100, err)
		p := RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}
		if got := p.Do(context.Background(), op); *calls != 1 || !errors.Is(got, err) {
			t.Errorf("%v: %d calls, got %v; want exactly one call", err, *calls, got)
		}
	}
}

func TestRetryStopsWhenContextEnds(t *testing.T) {
	op, calls := failing(100, errFlaky)
	p := RetryPolicy{MaxAttempts: 100, BaseDelay: time.Hour, MaxDelay: time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := p.Do(ctx, op)
	if time.Since(start) > time.Second || !errors.Is(err, errFlaky) {
		t.Fatalf("got %v after %v and %d calls; want a prompt stop", err, time.Since(start), *calls)
	}
}

func TestBackoffStaysUnderCeiling(t *testing.T) {
	p := RetryPolicy{BaseDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond}
	for attempt := 1; attempt <= 70; attempt++ { // high attempts overflow the shift
		ceiling := min(p.BaseDelay<<(attempt-1), p.MaxDelay)
		if ceiling <= 0 {
			ceiling = p.MaxDelay
		}
		for range 100 {
			if d := p.backoff(attempt); d < 0 || d >= ceiling {
				t.Fatalf("attempt %d: wait %v outside [0, %v)", attempt, d, ceiling)
			}
		}
	}
}
