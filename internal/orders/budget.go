package orders

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrNoRetryBudget means a retry was worth making but the budget was spent.
// It wraps the failure that would have been retried.
var ErrNoRetryBudget = errors.New("retry budget spent")

// RetryBudgetConfig is everything about the retry budget that is tuned from outside.
type RetryBudgetConfig struct {
	Ratio  float64 // retries earned per first attempt: 0.1 allows about 10% extra calls
	PerSec float64 // retries earned per second regardless, so a quiet client can still retry
	Max    float64 // most retries that can be saved up
}

// RetryBudget caps retries across every call made through it, as a share of
// the calls themselves. Each first attempt deposits Ratio of a retry, time
// deposits PerSec more every second, and each retry withdraws one whole one.
//
// A retry policy on its own works call by call: "up to 4 attempts" means up
// to 4 times the load once everything is failing, which is exactly when the
// dependency can least take it. The budget works across calls. When a few
// calls fail, there is plenty in it and nothing changes. When everything
// fails, it runs dry after a few retries, and the load stays close to 1x.
//
// A nil *RetryBudget allows every retry.
type RetryBudget struct {
	cfg  RetryBudgetConfig
	logf func(format string, args ...any)
	now  func() time.Time // replaced in tests

	mu      sync.Mutex
	balance float64
	last    time.Time
}

func NewRetryBudget(cfg RetryBudgetConfig, logf func(format string, args ...any)) *RetryBudget {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &RetryBudget{cfg: cfg, logf: logf, now: time.Now, balance: cfg.Max}
}

// deposit credits one first attempt.
func (b *RetryBudget) deposit() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	b.balance = min(b.cfg.Max, b.balance+b.cfg.Ratio)
}

// withdraw takes one retry from the budget, if there is one.
func (b *RetryBudget) withdraw(what string, cause error) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	if b.balance >= 1 {
		b.balance--
		return nil
	}
	b.logf("retry budget: no retry for %s, %.1f of %.0f left (earning %.0f%% of calls + %.0f/s)",
		what, b.balance, b.cfg.Max, b.cfg.Ratio*100, b.cfg.PerSec)
	return fmt.Errorf("%w (%.1f left, earning %.0f%% of calls + %.0f/s): %w",
		ErrNoRetryBudget, b.balance, b.cfg.Ratio*100, b.cfg.PerSec, cause)
}

// Balance reports how many retries are available right now.
func (b *RetryBudget) Balance() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	return b.balance
}

func (b *RetryBudget) refill() {
	now := b.now()
	if !b.last.IsZero() {
		b.balance = min(b.cfg.Max, b.balance+now.Sub(b.last).Seconds()*b.cfg.PerSec)
	}
	b.last = now
}
