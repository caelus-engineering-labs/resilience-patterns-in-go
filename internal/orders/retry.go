package orders

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"
)

// RetryPolicy runs an operation again when it fails for a reason that might
// go away by itself, waiting longer before each new try.
//
// The wait is "full jitter" exponential backoff: a random duration between 0
// and BaseDelay*2^(attempt-1), capped at MaxDelay. The doubling gives a
// struggling downstream room to recover. The randomness stops many callers
// that failed at the same moment from all retrying at the same moment.
type RetryPolicy struct {
	MaxAttempts int           // total tries including the first; 0 or 1 means no retries
	BaseDelay   time.Duration // upper bound of the first wait, doubled for each one after
	MaxDelay    time.Duration // upper bound of any single wait

	// OnRetry, if set, is called before each wait. Handy for logs and tests.
	OnRetry func(attempt int, err error, wait time.Duration)

	// Budget, if set, caps retries across all calls, not just per call.
	Budget *RetryBudget
}

// Do calls op until it succeeds, fails with an error that is not worth
// retrying, runs out of attempts, or ctx is done.
func (p RetryPolicy) Do(ctx context.Context, op func() error) error {
	return p.DoNamed(ctx, "a call", op)
}

// DoNamed is Do, with a name for the call to use in log lines.
func (p RetryPolicy) DoNamed(ctx context.Context, what string, op func() error) error {
	attempts := max(p.MaxAttempts, 1)
	p.Budget.deposit()
	for attempt := 1; ; attempt++ {
		err := op()
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return err // the caller has gone or its deadline passed: stop
		case !Retryable(err):
			return err
		case attempt == attempts:
			if attempts == 1 {
				return err
			}
			return fmt.Errorf("giving up after %d attempts: %w", attempts, err)
		}

		wait := p.backoff(attempt)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
			// The deadline would pass before the next try even starts.
			return fmt.Errorf("%w to retry after attempt %d (%v left, next try in %v): %w", ErrNoTimeLeft,
				attempt, time.Until(deadline).Round(time.Millisecond), wait.Round(time.Millisecond), err)
		}
		if err := p.Budget.withdraw(what, err); err != nil {
			return err // worth retrying, but the budget is spent
		}
		if p.OnRetry != nil {
			p.OnRetry(attempt, err, wait)
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("stopped retrying (%v): %w", ctx.Err(), err)
		}
	}
}

func (p RetryPolicy) backoff(attempt int) time.Duration {
	ceiling := p.BaseDelay << (attempt - 1)
	if ceiling <= 0 || ceiling > p.MaxDelay { // <= 0 catches shift overflow
		ceiling = p.MaxDelay
	}
	if ceiling <= 0 {
		return 0
	}
	return rand.N(ceiling)
}

// Retryable reports whether trying again could give a different answer.
//
//   - Business answers (unknown SKU, out of stock) never change on retry.
//   - An open circuit or a full bulkhead means "don't call inventory now",
//     so neither is retried.
//   - Running out of time is not retried either: the next try would have
//     even less of it.
//   - 429, 502, 503 and 504 mean "not right now", so they are retried.
//   - Any other status, such as 400, 422 or 500, is treated as a bug and is
//     not retried. Repeating a broken request only adds load.
//   - Transport errors (connection refused or reset, a broken body) are retried.
//   - Load shedding (ErrShed) is retried: inventory is healthy, only full,
//     and the jittered backoff spreads the retries out.
func Retryable(err error) bool {
	if errors.Is(err, ErrUnknownSKU) || errors.Is(err, ErrOutOfStock) ||
		errors.Is(err, ErrCircuitOpen) || errors.Is(err, ErrBulkheadFull) ||
		errors.Is(err, ErrNoTimeLeft) || errors.Is(err, ErrDeadline) {
		return false
	}
	var up *UpstreamError
	if errors.As(err, &up) {
		switch up.Status {
		case http.StatusTooManyRequests, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	return true
}
