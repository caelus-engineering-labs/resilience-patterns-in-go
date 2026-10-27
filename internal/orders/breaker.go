package orders

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ErrCircuitOpen means the breaker refused the call without making it.
var ErrCircuitOpen = errors.New("circuit open")

// State is where a Breaker is in its cycle.
//
//	closed --(FailureThreshold failures in a row)--> open
//	open   --(OpenFor has passed)------------------> half-open
//	half-open --(trial call succeeds)--------------> closed
//	half-open --(trial call fails)-----------------> open
type State int

const (
	Closed   State = iota // calls go through, consecutive failures are counted
	Open                  // calls are refused at once, nothing reaches the dependency
	HalfOpen              // one trial call goes through to see if the dependency is back
)

func (s State) String() string {
	return [...]string{"closed", "open", "half-open"}[s]
}

// label is the state as it appears in log lines, in capitals so it stands out.
func (s State) label() string { return strings.ToUpper(s.String()) }

// BreakerConfig is everything about a Breaker that is tuned from outside.
type BreakerConfig struct {
	FailureThreshold int           // consecutive failures that open the circuit
	OpenFor          time.Duration // how long to refuse calls before trying one
}

// Breaker is a circuit breaker: once a dependency has failed enough times in
// a row, stop calling it for a while. Callers get an answer at once instead
// of waiting for yet another failure, and the dependency gets room to recover.
//
// A nil *Breaker lets every call through, so "no breaker" needs no special case.
type Breaker struct {
	cfg       BreakerConfig
	isFailure func(error) bool                 // which errors count; the rest count as success
	logf      func(format string, args ...any) // narrates what the breaker does and why
	now       func() time.Time                 // replaced in tests

	mu       sync.Mutex
	state    State
	failures int       // consecutive, while closed
	openedAt time.Time // while open
	probing  bool      // a trial call is in flight, while half-open
}

// NewBreaker makes a closed breaker. logf, typically log.Printf, receives one
// line for every state change and for every failure or reset that moves the
// count, each saying why. nil means silent.
func NewBreaker(cfg BreakerConfig, isFailure func(error) bool, logf func(format string, args ...any)) *Breaker {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Breaker{cfg: cfg, isFailure: isFailure, logf: logf, now: time.Now}
}

func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Do runs op if the circuit allows it, and records how it went. ctx is the
// caller's context: if the caller gave up, the outcome says nothing about
// the dependency and is not counted either way.
func (b *Breaker) Do(ctx context.Context, op func() error) error {
	if b == nil {
		return op()
	}
	trial, err := b.before()
	if err != nil {
		return err
	}
	err = op()
	b.after(ctx, trial, err)
	return err
}

func (b *Breaker) before() (trial bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		if wait := b.cfg.OpenFor - b.now().Sub(b.openedAt); wait > 0 {
			return false, fmt.Errorf("%w, next trial call in %v", ErrCircuitOpen, wait.Round(time.Millisecond))
		}
		b.moveTo(HalfOpen, fmt.Sprintf("%v is up, letting one trial call through to see if inventory is back", b.cfg.OpenFor))
		fallthrough
	case HalfOpen:
		if b.probing {
			return false, fmt.Errorf("%w, trial call in progress", ErrCircuitOpen)
		}
		b.probing = true
		return true, nil
	}
	return false, nil
}

func (b *Breaker) after(ctx context.Context, trial bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if trial {
		b.probing = false
	}
	if ctx.Err() != nil {
		return // the caller left; a half-open circuit lets the next caller try
	}
	failed := err != nil && b.isFailure(err)

	switch {
	case trial && failed:
		b.trip(fmt.Sprintf("trial call failed (%v). Refusing calls for another %v", err, b.cfg.OpenFor))
	case trial:
		b.failures = 0
		b.moveTo(Closed, "trial call succeeded, inventory is back. Calls flow normally again")
	case b.state != Closed:
		// A call that started before the circuit opened. It is not the
		// trial, so it does not decide anything.
	case failed:
		b.failures++
		if b.failures >= b.cfg.FailureThreshold {
			b.trip(fmt.Sprintf("%d inventory failures in a row. Refusing calls for %v", b.failures, b.cfg.OpenFor))
			return
		}
		b.logf("inventory failure %d of %d in a row, circuit stays %s", b.failures, b.cfg.FailureThreshold, b.state.label())
	case b.failures > 0:
		b.logf("inventory answered, failure count reset (was %d of %d), circuit stays %s", b.failures, b.cfg.FailureThreshold, b.state.label())
		b.failures = 0
	}
}

func (b *Breaker) trip(why string) {
	b.failures = 0
	b.openedAt = b.now()
	b.moveTo(Open, why)
}

func (b *Breaker) moveTo(s State, why string) {
	b.logf("circuit %s -> %s: %s", b.state.label(), s.label(), why)
	b.state = s
}
