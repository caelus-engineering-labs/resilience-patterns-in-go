package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// Failures the fault injector produces on purpose.
var (
	ErrInjected     = errors.New("injected failure")
	ErrResponseLost = errors.New("injected failure after the work was done")
)

// FaultConfig describes how badly the service should behave.
type FaultConfig struct {
	Latency  time.Duration // added to every request
	Jitter   time.Duration // random extra latency, up to this much
	FailRate float64       // probability (0..1) of answering 503 without doing the work

	// FailAfterRate is the probability (0..1) of doing the work and then
	// answering 503 anyway. To the caller it looks like any other failure,
	// which is the trap: retrying it repeats work that already happened.
	FailAfterRate float64

	// Workers is how many requests inventory works on at once; the rest
	// queue until a worker is free. 0 means no limit. With a limit, latency
	// grows with load, the way a real service with a fixed pool behaves.
	Workers int

	// SlowRate is the probability (0..1) that a request is one of the slow
	// ones and takes SlowLatency more. Real services look like this: most
	// requests are quick, a few are far slower (a GC pause, a cold cache, a
	// noisy neighbour). That long tail is what hedged requests are for.
	SlowRate    float64
	SlowLatency time.Duration
}

// faultJSON is the wire form: durations as Go strings such as "250ms".
type faultJSON struct {
	Latency       string  `json:"latency"`
	Jitter        string  `json:"jitter"`
	FailRate      float64 `json:"fail_rate"`
	FailAfterRate float64 `json:"fail_after_rate"`
	Workers       int     `json:"workers"`
	SlowRate      float64 `json:"slow_rate"`
	SlowLatency   string  `json:"slow_latency"`
}

func (c FaultConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(faultJSON{c.Latency.String(), c.Jitter.String(), c.FailRate, c.FailAfterRate, c.Workers,
		c.SlowRate, c.SlowLatency.String()})
}

func (c *FaultConfig) UnmarshalJSON(b []byte) error {
	var j faultJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	var out FaultConfig
	var err error
	if j.Latency != "" {
		if out.Latency, err = time.ParseDuration(j.Latency); err != nil {
			return err
		}
	}
	if j.Jitter != "" {
		if out.Jitter, err = time.ParseDuration(j.Jitter); err != nil {
			return err
		}
	}
	if j.FailRate < 0 || j.FailRate > 1 || j.FailAfterRate < 0 || j.FailAfterRate > 1 {
		return errors.New("fail_rate and fail_after_rate must be between 0 and 1")
	}
	if j.SlowLatency != "" {
		if out.SlowLatency, err = time.ParseDuration(j.SlowLatency); err != nil {
			return err
		}
	}
	if j.Workers < 0 {
		return errors.New("workers must be 0 (no limit) or more")
	}
	if j.SlowRate < 0 || j.SlowRate > 1 {
		return errors.New("slow_rate must be between 0 and 1")
	}
	out.FailRate, out.FailAfterRate, out.Workers, out.SlowRate = j.FailRate, j.FailAfterRate, j.Workers, j.SlowRate
	*c = out
	return nil
}

// Faults holds the current FaultConfig. It can be changed while the server is
// running, which is what lets a demo break the service and then heal it.
type Faults struct {
	mu      sync.RWMutex
	cfg     FaultConfig
	workers chan struct{} // one token per busy worker; nil when unlimited
	waiting atomic.Int64  // requests queued for a worker right now
}

func NewFaults(cfg FaultConfig) *Faults {
	f := &Faults{}
	f.Set(cfg)
	return f
}

func (f *Faults) Get() FaultConfig {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.cfg
}

func (f *Faults) Set(cfg FaultConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.workers == nil || cfg.Workers != f.cfg.Workers {
		// A new pool. Requests already holding a worker from the old one
		// give it back there, so a resize never blocks or leaks.
		f.workers = nil
		if cfg.Workers > 0 {
			f.workers = make(chan struct{}, cfg.Workers)
		}
	}
	f.cfg = cfg
}

// Worker waits for a free worker and returns a func that frees it again.
// It gives up with ctx.Err() if the caller leaves while still queued.
func (f *Faults) Worker(ctx context.Context) (release func(), err error) {
	f.mu.RLock()
	pool := f.workers
	f.mu.RUnlock()
	if pool == nil {
		return func() {}, nil
	}
	select {
	case pool <- struct{}{}: // a worker was free
		return func() { <-pool }, nil
	default:
	}
	f.waiting.Add(1)
	defer f.waiting.Add(-1)
	select {
	case pool <- struct{}{}:
		return func() { <-pool }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Waiting reports how many requests are queued for a worker right now.
func (f *Faults) Waiting() int { return int(f.waiting.Load()) }

// AllBusy reports whether every worker is taken, so a new request would wait.
// Always false when there is no worker limit.
func (f *Faults) AllBusy() bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.workers != nil && len(f.workers) == cap(f.workers)
}

// Inject sleeps for the configured latency, then maybe fails. If the caller
// gives up first, it returns ctx.Err() straight away.
func (f *Faults) Inject(ctx context.Context) error {
	cfg := f.Get()
	delay := cfg.Latency
	if cfg.Jitter > 0 {
		delay += rand.N(cfg.Jitter)
	}
	if cfg.SlowRate > 0 && rand.Float64() < cfg.SlowRate {
		delay += cfg.SlowLatency
	}
	if delay > 0 {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if cfg.FailRate > 0 && rand.Float64() < cfg.FailRate {
		return ErrInjected
	}
	return nil
}

// LoseResponse reports whether this request's response should be thrown away
// and replaced with a 503 after the handler has done its work.
func (f *Faults) LoseResponse() bool {
	rate := f.Get().FailAfterRate
	return rate > 0 && rand.Float64() < rate
}
