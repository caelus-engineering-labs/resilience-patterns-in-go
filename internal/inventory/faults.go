package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"sync"
	"time"
)

// ErrInjected is the failure the fault injector produces on purpose.
var ErrInjected = errors.New("injected failure")

// FaultConfig describes how badly the service should behave.
type FaultConfig struct {
	Latency  time.Duration // added to every request
	Jitter   time.Duration // random extra latency, up to this much
	FailRate float64       // probability (0..1) of answering 503
}

// faultJSON is the wire form: durations as Go strings such as "250ms".
type faultJSON struct {
	Latency  string  `json:"latency"`
	Jitter   string  `json:"jitter"`
	FailRate float64 `json:"fail_rate"`
}

func (c FaultConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(faultJSON{c.Latency.String(), c.Jitter.String(), c.FailRate})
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
	if j.FailRate < 0 || j.FailRate > 1 {
		return errors.New("fail_rate must be between 0 and 1")
	}
	out.FailRate = j.FailRate
	*c = out
	return nil
}

// Faults holds the current FaultConfig. It can be changed while the server is
// running, which is what lets a demo break the service and then heal it.
type Faults struct {
	mu  sync.RWMutex
	cfg FaultConfig
}

func NewFaults(cfg FaultConfig) *Faults { return &Faults{cfg: cfg} }

func (f *Faults) Get() FaultConfig {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.cfg
}

func (f *Faults) Set(cfg FaultConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg = cfg
}

// Inject sleeps for the configured latency, then maybe fails. If the caller
// gives up first, it returns ctx.Err() straight away.
func (f *Faults) Inject(ctx context.Context) error {
	cfg := f.Get()
	delay := cfg.Latency
	if cfg.Jitter > 0 {
		delay += rand.N(cfg.Jitter)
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
