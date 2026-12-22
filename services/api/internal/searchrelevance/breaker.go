package searchrelevance

import (
	"sync"
	"time"
)

// BreakerState is the observable circuit-breaker state.
type BreakerState string

const (
	BreakerClosed   BreakerState = "closed"
	BreakerOpen     BreakerState = "open"
	BreakerHalfOpen BreakerState = "half_open"
)

type BreakerConfig struct {
	ConsecutiveFailures int
	Window              time.Duration
	FailureRate         float64
	MinSamples          int
	OpenDuration        time.Duration
}

type BreakerSnapshot struct {
	State            BreakerState `json:"state"`
	ConsecutiveFails int          `json:"consecutiveFails"`
	WindowSamples    int          `json:"windowSamples"`
	WindowFailures   int          `json:"windowFailures"`
	OpenedAt         *time.Time   `json:"openedAt,omitempty"`
	Transitions      int          `json:"transitions"`
}

// CircuitBreaker implements closed/open/half-open with a single half-open
// probe. Time is injected so deterministic unit tests need no sleeps.
type CircuitBreaker struct {
	mu           sync.Mutex
	cfg          BreakerConfig
	now          func() time.Time
	state        BreakerState
	consecutive  int
	samples      []breakerSample
	openedAt     time.Time
	halfOpenBusy bool
	transitions  int
	onTransition func(from, to BreakerState)
}

type breakerSample struct {
	at      time.Time
	success bool
}

func NewCircuitBreaker(cfg BreakerConfig) *CircuitBreaker {
	if cfg.ConsecutiveFailures <= 0 {
		cfg.ConsecutiveFailures = 5
	}
	if cfg.Window <= 0 {
		cfg.Window = 30 * time.Second
	}
	if cfg.FailureRate <= 0 {
		cfg.FailureRate = 0.5
	}
	if cfg.MinSamples <= 0 {
		cfg.MinSamples = 10
	}
	if cfg.OpenDuration <= 0 {
		cfg.OpenDuration = 30 * time.Second
	}
	return &CircuitBreaker{cfg: cfg, now: time.Now, state: BreakerClosed}
}

func (b *CircuitBreaker) SetClock(now func() time.Time) {
	if now != nil {
		b.now = now
	}
}

func (b *CircuitBreaker) SetOnTransition(fn func(from, to BreakerState)) {
	b.mu.Lock()
	b.onTransition = fn
	b.mu.Unlock()
}

func (b *CircuitBreaker) transitionLocked(to BreakerState, at time.Time) {
	if b.state == to {
		return
	}
	from := b.state
	b.state = to
	b.transitions++
	if to == BreakerOpen {
		b.openedAt = at
		b.halfOpenBusy = false
	}
	if to == BreakerClosed {
		b.consecutive = 0
		b.samples = nil
		b.openedAt = time.Time{}
		b.halfOpenBusy = false
	}
	fn := b.onTransition
	if fn != nil {
		go fn(from, to)
	}
}

// Allow reports whether an external call may start. In half-open state only
// one probe is admitted at a time; concurrent callers are rejected.
func (b *CircuitBreaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	at := b.now()
	switch b.state {
	case BreakerClosed:
		return true
	case BreakerOpen:
		if at.Sub(b.openedAt) < b.cfg.OpenDuration {
			return false
		}
		b.transitionLocked(BreakerHalfOpen, at)
		b.halfOpenBusy = true
		return true
	case BreakerHalfOpen:
		if b.halfOpenBusy {
			return false
		}
		b.halfOpenBusy = true
		return true
	}
	return false
}

// Record updates state after an external call. A half-open probe closes on
// success and re-opens on failure.
func (b *CircuitBreaker) Record(success bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	at := b.now()
	if b.state == BreakerHalfOpen {
		b.halfOpenBusy = false
		if success {
			b.transitionLocked(BreakerClosed, at)
		} else {
			b.openedAt = at
			b.transitions++
			b.state = BreakerOpen
		}
		return
	}
	if b.state != BreakerClosed {
		return
	}
	b.samples = append(b.samples, breakerSample{at: at, success: success})
	cutoff := at.Add(-b.cfg.Window)
	keep := b.samples[:0]
	for _, s := range b.samples {
		if !s.at.Before(cutoff) {
			keep = append(keep, s)
		}
	}
	b.samples = keep
	if success {
		b.consecutive = 0
		return
	}
	b.consecutive++
	failures := 0
	for _, s := range b.samples {
		if !s.success {
			failures++
		}
	}
	rate := 0.0
	if len(b.samples) > 0 {
		rate = float64(failures) / float64(len(b.samples))
	}
	if b.consecutive >= b.cfg.ConsecutiveFailures || (len(b.samples) >= b.cfg.MinSamples && rate > b.cfg.FailureRate) {
		b.transitionLocked(BreakerOpen, at)
	}
}

// ReleaseProbe returns a half-open probe slot without recording an upstream
// success or failure (for example when quota prevented the call from starting).
func (b *CircuitBreaker) ReleaseProbe() {
	b.mu.Lock()
	if b.state == BreakerHalfOpen {
		b.halfOpenBusy = false
	}
	b.mu.Unlock()
}

func (b *CircuitBreaker) State() BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == BreakerOpen && b.now().Sub(b.openedAt) >= b.cfg.OpenDuration {
		return BreakerHalfOpen
	}
	return b.state
}

func (b *CircuitBreaker) Snapshot() BreakerSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	at := b.now()
	state := b.state
	if state == BreakerOpen && at.Sub(b.openedAt) >= b.cfg.OpenDuration {
		state = BreakerHalfOpen
	}
	cutoff := at.Add(-b.cfg.Window)
	failures := 0
	samples := 0
	for _, s := range b.samples {
		if !s.at.Before(cutoff) {
			samples++
			if !s.success {
				failures++
			}
		}
	}
	snap := BreakerSnapshot{State: state, ConsecutiveFails: b.consecutive, WindowSamples: samples, WindowFailures: failures, Transitions: b.transitions}
	if !b.openedAt.IsZero() {
		t := b.openedAt
		snap.OpenedAt = &t
	}
	return snap
}
