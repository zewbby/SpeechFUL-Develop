package searchrelevance

import (
	"context"
	"errors"
	"sync"
	"time"
)

type EmbedQueryMeta struct {
	CacheHit        bool
	Shared          bool
	Latency         time.Duration
	BudgetRejected  bool
	BreakerRejected bool
	UpstreamCalls   int
}

type flightCall struct {
	done   chan struct{}
	vector []float32
	err    error
}

// EmbeddingService is the query-vector entry point. It composes cache,
// singleflight, hard timeout, circuit breaker and budget. All failures are
// returned as errors for the caller to degrade; no query text is logged.
type EmbeddingService struct {
	client  EmbeddingClient
	cache   VectorCache
	breaker *CircuitBreaker
	budget  *Budget
	cfg     Config
	metrics *Metrics

	mu       sync.Mutex
	inflight map[string]*flightCall
	// bounded waiters/leaders for upstream calls
	slots chan struct{}
	now   func() time.Time
}

func NewEmbeddingService(cfg Config, client EmbeddingClient, cache VectorCache, metrics *Metrics) (*EmbeddingService, error) {
	e := cfg.Effective()
	if err := e.Validate(); err != nil {
		return nil, err
	}
	if err := ValidateClientBinding(client, e); err != nil {
		return nil, err
	}
	if cache == nil {
		cache = NewLRUVectorCache(e.CacheCapacity)
	}
	if metrics == nil {
		metrics = NewMetrics()
	}
	return &EmbeddingService{
		client: client, cache: cache,
		breaker: NewCircuitBreaker(BreakerConfig{
			ConsecutiveFailures: e.BreakerFailureThreshold, Window: e.BreakerWindow(),
			FailureRate: e.BreakerFailureRate, MinSamples: e.BreakerMinSamples, OpenDuration: e.BreakerOpen(),
		}),
		budget: NewBudget(e.EmbeddingGlobalQPS, e.EmbeddingAccountQPS, e.EmbeddingMaxInFlight),
		cfg:    e, metrics: metrics,
		inflight: make(map[string]*flightCall),
		slots:    make(chan struct{}, e.EmbeddingMaxInFlight),
		now:      time.Now,
	}, nil
}

// ClearCache drops in-process cached query vectors; it is intended for
// diagnostics and deterministic cache-miss measurement.
func (s *EmbeddingService) ClearCache() {
	if clearer, ok := s.cache.(interface{ Clear() }); ok {
		clearer.Clear()
	}
}

func (s *EmbeddingService) Client() EmbeddingClient { return s.client }
func (s *EmbeddingService) Config() Config          { return s.cfg }
func (s *EmbeddingService) Breaker() *CircuitBreaker {
	return s.breaker
}
func (s *EmbeddingService) Budget() *Budget { return s.budget }
func (s *EmbeddingService) Metrics() *Metrics {
	return s.metrics
}

// EmbedQuery returns the query vector. On a cache hit no budget or breaker is
// consulted. Concurrent misses for the same normalized query share one
// upstream call whose timeout is independent of each caller's context; each
// waiter still returns early when its own context is cancelled.
func (s *EmbeddingService) EmbedQuery(ctx context.Context, query, accountID string) ([]float32, EmbedQueryMeta, error) {
	var meta EmbedQueryMeta
	start := s.now()
	normalized := NormalizeQuery(query)
	if normalized == "" {
		meta.Latency = s.now().Sub(start)
		return nil, meta, ErrEmbeddingInvalid
	}
	key := QueryCacheKey(s.cfg.EmbeddingModel, s.cfg.EmbeddingDimension, s.cfg.CacheNamespace, normalized)
	if vec, ok := s.cacheGet(ctx, key); ok {
		meta.CacheHit = true
		meta.Latency = s.now().Sub(start)
		s.metrics.RecordCache(true)
		return vec, meta, nil
	}
	s.metrics.RecordCache(false)

	// Register or join the singleflight call.
	s.mu.Lock()
	if existing, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		meta.Shared = true
		meta.Latency = s.now().Sub(start)
		select {
		case <-existing.done:
			if existing.err != nil {
				s.metrics.RecordEmbedding(existing.err, s.now().Sub(start), false)
				return nil, meta, existing.err
			}
			return append([]float32(nil), existing.vector...), meta, nil
		case <-ctx.Done():
			return nil, meta, ctx.Err()
		}
	}
	call := &flightCall{done: make(chan struct{})}
	s.inflight[key] = call
	s.mu.Unlock()

	// Leader: run the shared call in a goroutine with an independent timeout
	// context so a cancelled first caller cannot cancel other waiters.
	go s.runShared(key, normalized, accountID, call)

	select {
	case <-call.done:
		meta.Latency = s.now().Sub(start)
		if call.err != nil {
			return nil, meta, call.err
		}
		return append([]float32(nil), call.vector...), meta, nil
	case <-ctx.Done():
		meta.Latency = s.now().Sub(start)
		return nil, meta, ctx.Err()
	}
}

func (s *EmbeddingService) cacheGet(ctx context.Context, key string) ([]float32, bool) {
	if s.cache == nil {
		return nil, false
	}
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	vec, ok, err := s.cache.Get(cctx, key)
	if err != nil || !ok {
		return nil, false
	}
	if err := ValidateVector(vec, s.cfg.EmbeddingDimension); err != nil {
		return nil, false
	}
	return vec, true
}

func (s *EmbeddingService) runShared(key, normalized, accountID string, call *flightCall) {
	start := s.now()
	var vec []float32
	var err error
	defer func() {
		call.vector, call.err = vec, err
		close(call.done)
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
	}()
	// Bound in-flight shared calls; over capacity degrades immediately.
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		err = ErrEmbeddingBudget
		s.metrics.RecordBudgetRejected()
		return
	}
	// Cache double-check: another flight may have filled it.
	if cached, ok := s.cacheGet(context.Background(), key); ok {
		vec = cached
		s.metrics.RecordCache(true)
		return
	}
	if !s.breaker.Allow() {
		err = ErrEmbeddingCircuit
		s.metrics.RecordBreakerRejected()
		return
	}
	release, ok := s.budget.Acquire(accountID)
	if !ok {
		// Budget exhaustion is not an upstream failure; release a half-open
		// probe slot without opening the breaker from quota pressure.
		s.breaker.ReleaseProbe()
		err = ErrEmbeddingBudget
		s.metrics.RecordBudgetRejected()
		return
	}
	defer release()
	timeout := s.cfg.EmbeddingTimeout()
	sharedCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	vecs, callErr := s.client.Embed(sharedCtx, []string{normalized})
	if callErr != nil {
		if errors.Is(callErr, context.DeadlineExceeded) || errors.Is(sharedCtx.Err(), context.DeadlineExceeded) || errors.Is(callErr, ErrEmbeddingTimeout) {
			err = ErrEmbeddingTimeout
		} else if errors.Is(callErr, ErrEmbeddingInvalid) || errors.Is(callErr, ErrDimension) || errors.Is(callErr, ErrInvalidVector) {
			err = ErrEmbeddingInvalid
		} else {
			err = ErrEmbeddingUpstream
		}
		s.breaker.Record(false)
		s.metrics.RecordEmbedding(err, s.now().Sub(start), false)
		return
	}
	if len(vecs) != 1 {
		err = ErrEmbeddingInvalid
		s.breaker.Record(false)
		s.metrics.RecordEmbedding(err, s.now().Sub(start), false)
		return
	}
	vec = vecs[0]
	if vErr := ValidateVector(vec, s.cfg.EmbeddingDimension); vErr != nil {
		err = ErrEmbeddingInvalid
		s.breaker.Record(false)
		s.metrics.RecordEmbedding(err, s.now().Sub(start), false)
		return
	}
	s.breaker.Record(true)
	s.metrics.RecordCost(s.cfg.EmbeddingCostPerCall)
	// Cache write failure never fails the search.
	if s.cache != nil {
		cctx, cCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_ = s.cache.Set(cctx, key, vec, s.cfg.CacheTTL())
		cCancel()
	}
	s.metrics.RecordEmbedding(nil, s.now().Sub(start), true)
}

// EmbedDocument embeds one already-visible canonical document for the vector
// worker. It shares timeout, breaker and budget protection but never uses the
// query-vector cache.
func (s *EmbeddingService) EmbedDocument(ctx context.Context, text string) ([]float32, error) {
	start := s.now()
	if !s.breaker.Allow() {
		s.metrics.RecordBreakerRejected()
		return nil, ErrEmbeddingCircuit
	}
	release, ok := s.budget.Acquire("vector-worker")
	if !ok {
		s.breaker.ReleaseProbe()
		s.metrics.RecordBudgetRejected()
		return nil, ErrEmbeddingBudget
	}
	defer release()
	timeout := s.cfg.EmbeddingTimeout()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	vecs, err := s.client.Embed(callCtx, []string{text})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) || errors.Is(err, ErrEmbeddingTimeout) {
			err = ErrEmbeddingTimeout
		} else if errors.Is(err, ErrEmbeddingInvalid) || errors.Is(err, ErrDimension) || errors.Is(err, ErrInvalidVector) {
			err = ErrEmbeddingInvalid
		} else {
			err = ErrEmbeddingUpstream
		}
		s.breaker.Record(false)
		s.metrics.RecordEmbedding(err, s.now().Sub(start), false)
		return nil, err
	}
	if len(vecs) != 1 || ValidateVector(vecs[0], s.cfg.EmbeddingDimension) != nil {
		s.breaker.Record(false)
		s.metrics.RecordEmbedding(ErrEmbeddingInvalid, s.now().Sub(start), false)
		return nil, ErrEmbeddingInvalid
	}
	s.breaker.Record(true)
	s.metrics.RecordCost(s.cfg.EmbeddingCostPerCall)
	s.metrics.RecordEmbedding(nil, s.now().Sub(start), true)
	return append([]float32(nil), vecs[0]...), nil
}

// InFlight returns the number of active shared embedding calls (test/observability).
func (s *EmbeddingService) InFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inflight)
}
