package searchrelevance

import (
	"context"
	"sync"
	"time"
)

// Budget bounds external embedding calls by global QPS, per-account QPS and
// global concurrency. Cache hits never call Acquire. Over-budget requests
// degrade to lexical_fallback instead of returning an error.
type Budget struct {
	mu             sync.Mutex
	globalQPS      int
	accountQPS     int
	maxConcurrency int
	inFlight       int
	globalWindow   []time.Time
	accountWindow  map[string][]time.Time
	now            func() time.Time
	calls          int64
	rejected       int64
}

func NewBudget(globalQPS, accountQPS, maxConcurrency int) *Budget {
	if globalQPS <= 0 {
		globalQPS = 50
	}
	if accountQPS <= 0 {
		accountQPS = 10
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 32
	}
	return &Budget{globalQPS: globalQPS, accountQPS: accountQPS, maxConcurrency: maxConcurrency, accountWindow: make(map[string][]time.Time), now: time.Now}
}

func (b *Budget) SetClock(now func() time.Time) {
	if now != nil {
		b.now = now
	}
}

// Acquire reserves one external call. The returned release must be called when
// the call finishes. The bool reports whether a call was admitted.
func (b *Budget) Acquire(accountID string) (func(), bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	at := b.now()
	cutoff := at.Add(-time.Second)
	b.globalWindow = trimTimes(b.globalWindow, cutoff)
	if len(b.globalWindow) >= b.globalQPS {
		b.rejected++
		return nil, false
	}
	acc := trimTimes(b.accountWindow[accountID], cutoff)
	if len(acc) >= b.accountQPS {
		b.accountWindow[accountID] = acc
		b.rejected++
		return nil, false
	}
	if b.inFlight >= b.maxConcurrency {
		b.rejected++
		return nil, false
	}
	b.globalWindow = append(b.globalWindow, at)
	acc = append(acc, at)
	b.accountWindow[accountID] = acc
	b.inFlight++
	b.calls++
	released := false
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if released {
			return
		}
		released = true
		if b.inFlight > 0 {
			b.inFlight--
		}
	}, true
}

func trimTimes(in []time.Time, cutoff time.Time) []time.Time {
	out := in[:0]
	for _, t := range in {
		if !t.Before(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

type BudgetSnapshot struct {
	GlobalQPS      int   `json:"globalQps"`
	AccountQPS     int   `json:"accountQps"`
	MaxConcurrency int   `json:"maxConcurrency"`
	InFlight       int   `json:"inFlight"`
	Calls          int64 `json:"calls"`
	Rejected       int64 `json:"rejected"`
}

func (b *Budget) Snapshot() BudgetSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BudgetSnapshot{GlobalQPS: b.globalQPS, AccountQPS: b.accountQPS, MaxConcurrency: b.maxConcurrency, InFlight: b.inFlight, Calls: b.calls, Rejected: b.rejected}
}

// AcquireContext wraps Acquire for symmetry with context-aware callers. It
// never blocks waiting for budget: over-budget is an immediate degradation.
func (b *Budget) AcquireContext(ctx context.Context, accountID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, ok := b.Acquire(accountID)
	if !ok {
		return nil, ErrEmbeddingBudget
	}
	return release, nil
}
