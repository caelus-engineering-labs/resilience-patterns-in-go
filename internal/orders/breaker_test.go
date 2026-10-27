package orders

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var errDown = errors.New("down")

// newTestBreaker returns a breaker on a fake clock, plus a way to move it.
func newTestBreaker(threshold int, openFor time.Duration) (*Breaker, func(time.Duration)) {
	b := NewBreaker(BreakerConfig{FailureThreshold: threshold, OpenFor: openFor}, IsInventoryFailure, nil)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }
	return b, func(d time.Duration) { now = now.Add(d) }
}

func run(b *Breaker, err error) (called bool, got error) {
	got = b.Do(context.Background(), func() error { called = true; return err })
	return called, got
}

func TestBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	b, _ := newTestBreaker(3, time.Second)
	for i := range 3 {
		if called, _ := run(b, errDown); !called {
			t.Fatalf("call %d was refused while closed", i+1)
		}
	}
	if b.State() != Open {
		t.Fatalf("state %v after 3 failures, want open", b.State())
	}
	if called, err := run(b, nil); called || !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("open circuit: called=%v err=%v, want refused without calling", called, err)
	}
}

func TestBreakerOnlyCountsFailuresInARow(t *testing.T) {
	b, _ := newTestBreaker(3, time.Second)
	for _, err := range []error{errDown, errDown, nil, errDown, errDown, ErrOutOfStock, errDown, errDown} {
		run(b, err)
	}
	if b.State() != Closed {
		t.Fatalf("state %v, want closed: a success or business answer resets the count", b.State())
	}
}

func TestBreakerIgnoresBusinessAnswersAndBadRequests(t *testing.T) {
	b, _ := newTestBreaker(2, time.Second)
	for range 5 {
		run(b, ErrOutOfStock)
		run(b, ErrUnknownSKU)
		run(b, &UpstreamError{Status: 422})
	}
	if b.State() != Closed {
		t.Fatalf("state %v, want closed", b.State())
	}
	run(b, &UpstreamError{Status: 503})
	run(b, ErrTimeout)
	if b.State() != Open {
		t.Fatalf("state %v, want open after a 503 and a timeout", b.State())
	}
}

func TestBreakerTrialCallClosesOrReopens(t *testing.T) {
	b, advance := newTestBreaker(1, time.Second)
	run(b, errDown)

	advance(999 * time.Millisecond)
	if called, _ := run(b, nil); called {
		t.Fatal("called before OpenFor passed")
	}

	advance(time.Millisecond) // trial fails: open again, timer restarts
	if called, _ := run(b, errDown); !called || b.State() != Open {
		t.Fatalf("failed trial: called=%v state=%v, want called and open", called, b.State())
	}
	advance(500 * time.Millisecond)
	if called, _ := run(b, nil); called {
		t.Fatal("called before the restarted OpenFor passed")
	}

	advance(500 * time.Millisecond) // trial succeeds: closed
	if called, err := run(b, nil); !called || err != nil || b.State() != Closed {
		t.Fatalf("good trial: called=%v err=%v state=%v, want closed", called, err, b.State())
	}
}

func TestBreakerAllowsOneTrialAtATime(t *testing.T) {
	b, advance := newTestBreaker(1, time.Second)
	run(b, errDown)
	advance(time.Second)

	inTrial, release := make(chan struct{}), make(chan struct{})
	done := make(chan error)
	go func() {
		done <- b.Do(context.Background(), func() error { close(inTrial); <-release; return nil })
	}()
	<-inTrial
	if called, err := run(b, nil); called || !errors.Is(err, ErrCircuitOpen) || b.State() != HalfOpen {
		t.Fatalf("second caller during trial: called=%v err=%v state=%v", called, err, b.State())
	}
	close(release)
	if err := <-done; err != nil || b.State() != Closed {
		t.Fatalf("trial: err=%v state=%v, want closed", err, b.State())
	}
}

func TestBreakerCallerHangUpDecidesNothing(t *testing.T) {
	b, advance := newTestBreaker(1, time.Second)
	run(b, errDown)
	advance(time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.Do(ctx, func() error { return ctx.Err() }) // the trial's caller left
	if b.State() != HalfOpen {
		t.Fatalf("state %v, want still half-open", b.State())
	}
	if called, _ := run(b, nil); !called || b.State() != Closed {
		t.Fatalf("next caller should get the trial: called=%v state=%v", called, b.State())
	}
}

func TestNilBreakerLetsEverythingThrough(t *testing.T) {
	var b *Breaker
	for range 10 {
		if called, _ := run(b, errDown); !called {
			t.Fatal("nil breaker refused a call")
		}
	}
}

// The log is how people watch the breaker, so its story is part of the
// contract: every count change and transition, each with its reason.
func TestBreakerNarratesTheCycle(t *testing.T) {
	var lines []string
	b := NewBreaker(BreakerConfig{FailureThreshold: 3, OpenFor: time.Second}, IsInventoryFailure,
		func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) })
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }

	run(b, errDown)
	run(b, nil)
	run(b, errDown)
	run(b, errDown)
	run(b, errDown)
	now = now.Add(time.Second)
	run(b, errDown)
	now = now.Add(time.Second)
	run(b, nil)

	want := []string{
		"inventory failure 1 of 3 in a row, circuit stays CLOSED",
		"inventory answered, failure count reset (was 1 of 3), circuit stays CLOSED",
		"inventory failure 1 of 3 in a row, circuit stays CLOSED",
		"inventory failure 2 of 3 in a row, circuit stays CLOSED",
		"circuit CLOSED -> OPEN: 3 inventory failures in a row. Refusing calls for 1s",
		"circuit OPEN -> HALF-OPEN: 1s is up, letting one trial call through to see if inventory is back",
		"circuit HALF-OPEN -> OPEN: trial call failed (down). Refusing calls for another 1s",
		"circuit OPEN -> HALF-OPEN: 1s is up, letting one trial call through to see if inventory is back",
		"circuit HALF-OPEN -> CLOSED: trial call succeeded, inventory is back. Calls flow normally again",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\n\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}
