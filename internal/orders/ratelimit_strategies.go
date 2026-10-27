package orders

import (
	"fmt"
	"sync"
	"time"
)

// Each strategy below keeps one small state per client in a map behind a
// mutex. The maps never shrink; a long-running service would evict clients
// that have been idle for longer than a window.

const clock = "15:04:05.000"

// ---------------------------------------------------------------------------
// Fixed window: count requests in windows aligned to the clock
// (12:00:00-12:00:01, 12:00:01-12:00:02, ...). Simple and cheap, but the
// count resets at every edge, so a client can send Limit at the end of one
// window and Limit more at the start of the next: twice the limit, back to back.

type fixedWindow struct {
	cfg     RateLimitConfig
	mu      sync.Mutex
	clients map[string]*fixedWindowState
}

type fixedWindowState struct {
	start time.Time
	count int
}

func newFixedWindow(cfg RateLimitConfig) *fixedWindow {
	return &fixedWindow{cfg: cfg, clients: map[string]*fixedWindowState{}}
}

func (l *fixedWindow) Name() string { return "fixed-window" }

func (l *fixedWindow) Allow(client string, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	start := now.Truncate(l.cfg.Window)
	end := start.Add(l.cfg.Window)
	st := l.clients[client]
	if st == nil || !st.start.Equal(start) {
		st = &fixedWindowState{start: start} // a new window: the count starts again
		l.clients[client] = st
	}
	if st.count < l.cfg.Limit {
		st.count++
		return Decision{Allowed: true, State: fmt.Sprintf("%d of %d used in window %s-%s",
			st.count, l.cfg.Limit, start.Format(clock), end.Format(clock))}
	}
	return Decision{RetryAfter: end.Sub(now), State: fmt.Sprintf("%d of %d used in window %s-%s",
		st.count, l.cfg.Limit, start.Format(clock), end.Format(clock))}
}

// ---------------------------------------------------------------------------
// Sliding log: remember the time of every allowed request, and allow a new
// one only if fewer than Limit happened in the last Window. Exact, with no
// edges to exploit, but it stores up to Limit timestamps per client.

type slidingLog struct {
	cfg     RateLimitConfig
	mu      sync.Mutex
	clients map[string][]time.Time
}

func newSlidingLog(cfg RateLimitConfig) *slidingLog {
	return &slidingLog{cfg: cfg, clients: map[string][]time.Time{}}
}

func (l *slidingLog) Name() string { return "sliding-log" }

func (l *slidingLog) Allow(client string, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	log := l.clients[client]
	for len(log) > 0 && now.Sub(log[0]) >= l.cfg.Window {
		log = log[1:] // older than the window: forget it
	}
	if len(log) < l.cfg.Limit {
		log = append(log, now)
		l.clients[client] = log
		return Decision{Allowed: true, State: fmt.Sprintf("%d of %d in the last %v", len(log), l.cfg.Limit, l.cfg.Window)}
	}
	l.clients[client] = log
	return Decision{
		RetryAfter: log[0].Add(l.cfg.Window).Sub(now), // when the oldest one drops out
		State: fmt.Sprintf("%d of %d in the last %v, oldest at %s",
			len(log), l.cfg.Limit, l.cfg.Window, log[0].Format(clock)),
	}
}

// ---------------------------------------------------------------------------
// Sliding window (counter): keep only two counts, this fixed window's and the
// last one's, and estimate the last Window as
//
//	last window's count x (how much of it still overlaps) + this window's count
//
// Nearly as smooth as the log, for the memory of two integers. The estimate
// assumes last window's requests were spread evenly.

type slidingWindow struct {
	cfg     RateLimitConfig
	mu      sync.Mutex
	clients map[string]*slidingWindowState
}

type slidingWindowState struct {
	start      time.Time // of the current fixed window
	prev, curr int
}

func newSlidingWindow(cfg RateLimitConfig) *slidingWindow {
	return &slidingWindow{cfg: cfg, clients: map[string]*slidingWindowState{}}
}

func (l *slidingWindow) Name() string { return "sliding-window" }

func (l *slidingWindow) Allow(client string, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.cfg.Window
	start := now.Truncate(w)
	st := l.clients[client]
	switch {
	case st == nil:
		st = &slidingWindowState{start: start}
		l.clients[client] = st
	case start.Sub(st.start) == w: // moved on by one window
		st.prev, st.curr, st.start = st.curr, 0, start
	case !start.Equal(st.start): // moved on by more: both are stale
		st.prev, st.curr, st.start = 0, 0, start
	}

	elapsed := float64(now.Sub(start)) / float64(w) // 0..1 into this window
	overlap := 1 - elapsed                          // share of last window still inside the last Window
	estimate := float64(st.prev)*overlap + float64(st.curr)
	state := func(est float64) string {
		return fmt.Sprintf("estimate %.1f of %d (last window %d x %.0f%% + this window %d)",
			est, l.cfg.Limit, st.prev, overlap*100, st.curr)
	}
	const tolerance = 1e-9 // so 4.0000000001 + 1 still fits in 5: float noise, not a real excess
	if estimate+1 <= float64(l.cfg.Limit)+tolerance {
		st.curr++
		return Decision{Allowed: true, State: state(estimate + 1)}
	}

	// When will estimate+1 fit? Solve for the elapsed share at which it does.
	var retry time.Duration
	limit := float64(l.cfg.Limit)
	if float64(st.curr)+1 <= limit && st.prev > 0 {
		need := 1 - (limit-float64(st.curr)-1)/float64(st.prev) // elapsed share needed
		retry = time.Duration(need*float64(w)) - now.Sub(start)
	} else { // this window alone is full: wait for the next one, then for this one to fade
		retry = start.Add(w).Sub(now) + time.Duration(max(0, 1-(limit-1)/float64(st.curr))*float64(w))
	}
	// Round up to the next millisecond, so retrying at exactly RetryAfter is not
	// refused by a rounding error in the line above.
	retry = (retry + time.Millisecond - 1).Truncate(time.Millisecond)
	return Decision{RetryAfter: max(retry, time.Millisecond), State: state(estimate)}
}

// ---------------------------------------------------------------------------
// Token bucket: a bucket holds up to Limit tokens and refills at
// Limit/Window tokens a second. Each request takes one token. A full bucket
// allows a burst of Limit at once; after that, requests are allowed at the
// refill rate. The most common strategy in APIs.

type tokenBucket struct {
	cfg     RateLimitConfig
	rate    float64 // tokens per second
	mu      sync.Mutex
	clients map[string]*tokenBucketState
}

type tokenBucketState struct {
	tokens float64
	last   time.Time
}

func newTokenBucket(cfg RateLimitConfig) *tokenBucket {
	return &tokenBucket{cfg: cfg, rate: float64(cfg.Limit) / cfg.Window.Seconds(), clients: map[string]*tokenBucketState{}}
}

func (l *tokenBucket) Name() string { return "token-bucket" }

func (l *tokenBucket) Allow(client string, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	capacity := float64(l.cfg.Limit)
	st := l.clients[client]
	if st == nil {
		st = &tokenBucketState{tokens: capacity, last: now} // new clients start with a full bucket
		l.clients[client] = st
	}
	st.tokens = min(capacity, st.tokens+now.Sub(st.last).Seconds()*l.rate) // refill for the time since last
	st.last = now

	if st.tokens >= 1 {
		st.tokens--
		return Decision{Allowed: true, State: fmt.Sprintf("%.1f of %d tokens left", st.tokens, l.cfg.Limit)}
	}
	next := time.Duration((1 - st.tokens) / l.rate * float64(time.Second))
	return Decision{RetryAfter: next, State: fmt.Sprintf("%.1f of %d tokens left, refilling at %.0f per second",
		st.tokens, l.cfg.Limit, l.rate)}
}

// ---------------------------------------------------------------------------
// Leaky bucket (as a queue): requests pour into a bucket that leaks one out
// every Window/Limit, at a perfectly steady pace. A request that arrives
// while others are queued is held until its turn; one that would overflow a
// bucket of Limit is refused. Unlike the others it shapes traffic instead of
// only policing it: a burst comes out evenly spaced.

type leakyBucket struct {
	cfg      RateLimitConfig
	interval time.Duration // one request leaves every interval
	mu       sync.Mutex
	clients  map[string]time.Time // when the next request may leave
}

func newLeakyBucket(cfg RateLimitConfig) *leakyBucket {
	return &leakyBucket{cfg: cfg, interval: cfg.Window / time.Duration(cfg.Limit), clients: map[string]time.Time{}}
}

func (l *leakyBucket) Name() string { return "leaky-bucket" }

func (l *leakyBucket) Allow(client string, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	leaveAt := now // its turn: now, or after everyone already queued
	if next := l.clients[client]; next.After(now) {
		leaveAt = next
	}
	wait := leaveAt.Sub(now)
	ahead := int((wait + l.interval - 1) / l.interval) // requests still to leave before it, rounding up

	if ahead >= l.cfg.Limit {
		return Decision{RetryAfter: wait - time.Duration(l.cfg.Limit-1)*l.interval,
			State: fmt.Sprintf("bucket full: %d of %d queued, one leaves every %v", ahead, l.cfg.Limit, l.interval)}
	}
	l.clients[client] = leaveAt.Add(l.interval)
	if wait == 0 {
		return Decision{Allowed: true, State: fmt.Sprintf("bucket empty, goes straight through; next may leave in %v", l.interval)}
	}
	return Decision{Allowed: true, Wait: wait,
		State: fmt.Sprintf("held %v: %d ahead of it, one leaves every %v", wait.Round(time.Millisecond), ahead, l.interval)}
}
