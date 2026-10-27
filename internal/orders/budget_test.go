package orders

import (
	"context"
	"errors"
	"testing"
	"time"
)

func testBudget(cfg RetryBudgetConfig) (*RetryBudget, func(time.Duration)) {
	b := NewRetryBudget(cfg, nil)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }
	return b, func(d time.Duration) { now = now.Add(d) }
}

// Everything fails: without a budget each call costs 4 attempts; with a 10%
// budget, the saved-up 5 retries go first and then calls cost 1 attempt each.
func TestBudgetCapsARetryStorm(t *testing.T) {
	b, _ := testBudget(RetryBudgetConfig{Ratio: 0.1, Max: 5})
	p := RetryPolicy{MaxAttempts: 4, BaseDelay: time.Microsecond, MaxDelay: time.Microsecond, Budget: b}

	attempts := 0
	for range 100 {
		err := p.Do(context.Background(), func() error { attempts++; return errFlaky })
		if !errors.Is(err, errFlaky) {
			t.Fatalf("got %v, want the underlying failure kept", err)
		}
	}
	// 100 first attempts, 5 saved retries, and 0.1 per call earns about 10 more.
	if attempts > 100+5+11 || attempts < 100+5+9 {
		t.Fatalf("%d attempts for 100 calls, want about 115 (it would be 400 without a budget)", attempts)
	}
}

// A few failures among many calls: the budget always has room.
func TestBudgetDoesNotGetInTheWayOfOccasionalRetries(t *testing.T) {
	b, _ := testBudget(RetryBudgetConfig{Ratio: 0.1, Max: 5})
	p := RetryPolicy{MaxAttempts: 4, BaseDelay: time.Microsecond, MaxDelay: time.Microsecond, Budget: b}
	for i := range 200 {
		failFirst := i%20 == 0 // 5% of calls fail once
		tries := 0
		err := p.Do(context.Background(), func() error {
			tries++
			if failFirst && tries == 1 {
				return errFlaky
			}
			return nil
		})
		if err != nil {
			t.Fatalf("call %d: %v; the budget should have allowed its one retry", i, err)
		}
	}
}

func TestBudgetRefillsOverTime(t *testing.T) {
	b, advance := testBudget(RetryBudgetConfig{PerSec: 2, Max: 10})
	for range 10 {
		if err := b.withdraw("x", errFlaky); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.withdraw("x", errFlaky); !errors.Is(err, ErrNoRetryBudget) || !errors.Is(err, errFlaky) {
		t.Fatalf("got %v, want ErrNoRetryBudget wrapping the failure", err)
	}
	advance(time.Second) // 2 per second
	for range 2 {
		if err := b.withdraw("x", errFlaky); err != nil {
			t.Fatalf("after 1s: %v", err)
		}
	}
	if err := b.withdraw("x", errFlaky); err == nil {
		t.Fatal("a third retry after 1s at 2/s")
	}
}

func TestBudgetIsCapped(t *testing.T) {
	b, advance := testBudget(RetryBudgetConfig{Ratio: 1, PerSec: 100, Max: 3})
	advance(time.Hour)
	for range 50 {
		b.deposit()
	}
	if got := b.Balance(); got != 3 {
		t.Fatalf("balance %v, want capped at 3", got)
	}
}

func TestNilBudgetAllowsEveryRetry(t *testing.T) {
	var b *RetryBudget
	b.deposit()
	if err := b.withdraw("x", errFlaky); err != nil {
		t.Fatal(err)
	}
}
