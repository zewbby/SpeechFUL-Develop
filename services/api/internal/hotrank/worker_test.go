package hotrank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestNextBucketBoundary(t *testing.T) {
	base := time.Unix(1798656000, 0).UTC()
	if got := nextBucketBoundary(base); !got.Equal(base) {
		t.Fatalf("aligned boundary = %v, want %v", got, base)
	}
	if got := nextBucketBoundary(base.Add(time.Second)); !got.Equal(base.Add(BucketInterval)) {
		t.Fatalf("boundary after +1s = %v", got)
	}
	if got := nextBucketBoundary(base.Add(BucketInterval - time.Nanosecond)); !got.Equal(base.Add(BucketInterval)) {
		t.Fatalf("boundary before edge = %v", got)
	}
}

func TestNewWorkerValidation(t *testing.T) {
	if _, err := NewWorker(nil, DefaultPolicy()); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil store error = %v", err)
	}
	pool, err := pgxpool.New(context.Background(), "postgres://user@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store, err := NewStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	policy := DefaultPolicy()
	policy.Compression = "gzip"
	if _, err := NewWorker(store, policy); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("invalid policy error = %v", err)
	}
	if _, err := NewWorker(store, DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerLogsOnlyAggregateFields(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://user@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store, err := NewStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(store, DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	worker.Logger = slog.New(slog.NewJSONHandler(&buffer, nil))
	worker.RoundTimeout = 100 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = worker.Refresh(ctx, 1798656000); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Refresh error = %v", err)
	}
	line := strings.TrimSpace(buffer.String())
	if line == "" {
		t.Fatal("refresh did not log")
	}
	var fields map[string]any
	if err = json.Unmarshal([]byte(line), &fields); err != nil {
		t.Fatal(err)
	}
	if fields["msg"] != "hot_rank_refresh" || fields["outcome"] != "error" {
		t.Fatalf("unexpected log fields: %v", fields)
	}
	allowed := map[string]bool{
		"time": true, "level": true, "msg": true,
		"bucket_unix": true, "elapsed_ms": true, "channels": true, "items": true, "outcome": true,
	}
	for key := range fields {
		if !allowed[key] {
			t.Fatalf("worker log leaked unexpected field %q: %v", key, fields)
		}
	}
	for _, key := range []string{"bucket_unix", "elapsed_ms", "channels", "items", "outcome"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("worker log missing aggregate field %q", key)
		}
	}
}

func TestWorkerZeroValueReturnsErrors(t *testing.T) {
	worker := &Worker{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if _, err := worker.Refresh(context.Background(), 1798656000); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil store Refresh error = %v", err)
	}
	if _, err := worker.RefreshCurrent(context.Background()); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil store RefreshCurrent error = %v", err)
	}
}
