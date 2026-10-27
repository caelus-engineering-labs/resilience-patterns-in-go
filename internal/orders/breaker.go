package orders

import (
	"context"
	"errors"
	"fmt"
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
	isFailure func(error) bool     // which errors count; the rest count as success
	onChange  func(from, to State) // called with the lock held; must not call back in
	now       func() time.Time     // replaced in tests

	mu       sync.Mutex
	state    State
	failures int       // consecutive, while closed
	openedAt time.Time // while open
	probing  bool      // a trial call is in flight, while half-open
}

func NewBreaker(cfg BreakerConfig, isFailure func(error) bool, onChange func(from, to State)) *Breaker {
	if onChange == nil {
		onChange = func(State, State) {}
	}
	return &Breaker{cfg: cfg, isFailure: isFailure, onChange: onChange, now: time.Now}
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
		b.setState(HalfOpen)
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
		b.trip()
	case trial:
		b.failures = 0
		b.setState(Closed)
	case b.state != Closed:
		// A call that started before the circuit opened. It is not the
		// trial, so it does not decide anything.
	case failed:
		b.failures++
		if b.failures >= b.cfg.FailureThreshold {
			b.trip()
		}
	default:
		b.failures = 0
	}
}

func (b *Breaker) trip() {
	b.failures = 0
	b.openedAt = b.now()
	b.setState(Open)
}

func (b *Breaker) setState(s State) {
	if s != b.state {
		from := b.state
		b.state = s
		b.onChange(from, s)
	}
}
