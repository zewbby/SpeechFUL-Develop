package hotrank

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

const (
	// BucketInterval is the 5-minute refresh interval.
	BucketInterval = time.Duration(BucketSeconds) * time.Second
	// DefaultRoundTimeout bounds one refresh round.
	DefaultRoundTimeout = 25 * time.Second
	// DefaultCleanupInterval is how often the worker retires old snapshots.
	DefaultCleanupInterval = time.Hour
)

// Worker refreshes Hot Rank snapshots on 5-minute bucket boundaries. Local
// time only schedules wake-ups; the bucket itself comes from the database clock.
type Worker struct {
	Store            *Store
	Policy           Policy
	Logger           *slog.Logger
	Now              func() time.Time
	RoundTimeout     time.Duration
	CleanupInterval  time.Duration
	CleanupOlderThan time.Duration
	CleanupBatch     int
}

// NewWorker validates the store and policy and returns a worker with defaults.
func NewWorker(store *Store, policy Policy) (*Worker, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: nil store", ErrInvalidArgument)
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	return &Worker{
		Store:            store,
		Policy:           policy,
		RoundTimeout:     DefaultRoundTimeout,
		CleanupInterval:  DefaultCleanupInterval,
		CleanupOlderThan: DefaultCleanupOlderThan,
		CleanupBatch:     DefaultCleanupBatch,
	}, nil
}

// Refresh computes or reuses the snapshot for bucketUnix within the round
// timeout and logs aggregate-only fields.
func (w *Worker) Refresh(ctx context.Context, bucketUnix int64) (RefreshResult, error) {
	roundCtx, cancel := context.WithTimeout(ctx, w.roundTimeout())
	defer cancel()
	return w.refreshBucket(roundCtx, bucketUnix, time.Now())
}

// RefreshCurrent resolves the trusted bucket from the database and refreshes it.
func (w *Worker) RefreshCurrent(ctx context.Context) (RefreshResult, error) {
	roundCtx, cancel := context.WithTimeout(ctx, w.roundTimeout())
	defer cancel()
	started := time.Now()
	if w == nil || w.Store == nil {
		result := RefreshResult{Outcome: "error"}
		w.logRefresh(0, started, result, fmt.Errorf("%w: nil worker store", ErrInvalidArgument))
		return result, fmt.Errorf("%w: nil worker store", ErrInvalidArgument)
	}
	bucketUnix, err := w.Store.CurrentBucket(roundCtx)
	if err != nil {
		result := RefreshResult{Outcome: "error"}
		w.logRefresh(0, started, result, err)
		return result, fmt.Errorf("read trusted hot rank bucket: %w", err)
	}
	return w.refreshBucket(roundCtx, bucketUnix, started)
}

func (w *Worker) refreshBucket(ctx context.Context, bucketUnix int64, started time.Time) (RefreshResult, error) {
	if w == nil || w.Store == nil {
		result := RefreshResult{Outcome: "error"}
		w.logRefresh(bucketUnix, started, result, fmt.Errorf("%w: nil worker store", ErrInvalidArgument))
		return result, fmt.Errorf("%w: nil worker store", ErrInvalidArgument)
	}
	result, err := w.Store.Refresh(ctx, bucketUnix, w.Policy)
	if err != nil {
		w.logRefresh(bucketUnix, started, result, err)
		return result, err
	}
	w.logRefresh(bucketUnix, started, result, nil)
	return result, nil
}

// Run refreshes on each 5-minute bucket boundary until ctx is canceled. A
// failed round is not retried immediately; it waits for the next boundary.
func (w *Worker) Run(ctx context.Context) {
	if w == nil || w.Store == nil {
		return
	}
	lastCleanup := w.now()
	for {
		if !waitUntil(ctx, nextBucketBoundary(w.now())) {
			return
		}
		_, _ = w.RefreshCurrent(ctx)
		now := w.now()
		if now.Sub(lastCleanup) >= w.cleanupInterval() {
			w.runCleanup(ctx)
			lastCleanup = w.now()
		}
	}
}

func (w *Worker) runCleanup(ctx context.Context) {
	cleanupCtx, cancel := context.WithTimeout(ctx, w.roundTimeout())
	defer cancel()
	started := time.Now()
	result, err := w.Store.Cleanup(cleanupCtx, w.cleanupOlderThan(), w.cleanupBatch())
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	w.logger().Info("hot_rank_cleaned",
		"snapshots_deleted", result.Snapshots,
		"batches", result.Batches,
		"elapsed_ms", time.Since(started).Milliseconds(),
		"outcome", outcome)
}

func (w *Worker) logRefresh(bucketUnix int64, started time.Time, result RefreshResult, err error) {
	outcome := result.Outcome
	if err != nil {
		outcome = "error"
	}
	w.logger().Info("hot_rank_refresh",
		"bucket_unix", bucketUnix,
		"elapsed_ms", time.Since(started).Milliseconds(),
		"channels", len(result.ChannelCounts),
		"items", result.Items,
		"outcome", outcome)
}

func (w *Worker) logger() *slog.Logger {
	if w != nil && w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}

func (w *Worker) roundTimeout() time.Duration {
	if w != nil && w.RoundTimeout > 0 {
		return w.RoundTimeout
	}
	return DefaultRoundTimeout
}

func (w *Worker) cleanupInterval() time.Duration {
	if w != nil && w.CleanupInterval > 0 {
		return w.CleanupInterval
	}
	return DefaultCleanupInterval
}

func (w *Worker) cleanupOlderThan() time.Duration {
	if w != nil && w.CleanupOlderThan > 0 {
		return w.CleanupOlderThan
	}
	return DefaultCleanupOlderThan
}

func (w *Worker) cleanupBatch() int {
	if w != nil && w.CleanupBatch > 0 {
		return w.CleanupBatch
	}
	return DefaultCleanupBatch
}

func (w *Worker) now() time.Time {
	if w != nil && w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func nextBucketBoundary(now time.Time) time.Time {
	unix := now.Unix()
	truncated := time.Unix(unix-unix%BucketSeconds, 0).In(now.Location())
	if now.Equal(truncated) {
		return now
	}
	return truncated.Add(BucketInterval)
}

func waitUntil(ctx context.Context, at time.Time) bool {
	delay := time.Until(at)
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
		}
	}
	return ctx.Err() == nil
}
