// search-backfill is an operator CLI for phase-one vector task backfill. It
// never calls an external embedding API directly and never prints credentials.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
)

type summary struct {
	Batches    int                                `json:"batches"`
	Scanned    int                                `json:"scanned"`
	Enqueued   int                                `json:"enqueued"`
	Skipped    int                                `json:"skipped"`
	DryRun     bool                               `json:"dryRun"`
	LastPostID string                             `json:"lastPostId,omitempty"`
	Done       bool                               `json:"done"`
	Batch      []authprivacy.SearchBackfillReport `json:"batch,omitempty"`
}

func main() {
	dsn := flag.String("dsn", os.Getenv("SEARCH_BACKFILL_DSN"), "PostgreSQL runtime DSN (or SEARCH_BACKFILL_DSN)")
	batchSize := flag.Int("batch-size", 100, "posts scanned per batch (1-10000)")
	qps := flag.Int("qps", 5, "enqueue rate limit per second (0 = no delay)")
	dryRun := flag.Bool("dry-run", false, "report missing vectors without enqueueing")
	afterID := flag.String("after-id", "", "stable post_id cursor from a previous run")
	maxBatches := flag.Int("max-batches", 0, "maximum batches to process (0 = until done)")
	timeout := flag.Duration("timeout", 5*time.Minute, "overall command timeout")
	flag.Parse()
	if *dsn == "" || *batchSize < 1 || *batchSize > 10000 || *qps < 0 || *maxBatches < 0 {
		fmt.Fprintln(os.Stderr, "invalid search-backfill arguments; provide a DSN and bounded batch/qps values")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(*dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid database configuration")
		os.Exit(1)
	}
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "database unavailable")
		os.Exit(1)
	}
	defer pool.Close()
	sum := summary{DryRun: *dryRun}
	cursor := *afterID
	for {
		report, err := authprivacy.BackfillSearchVectorsPool(ctx, pool, authprivacy.SearchBackfillOptions{
			BatchSize: *batchSize, QPS: *qps, DryRun: *dryRun, AfterID: cursor,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "backfill batch failed")
			os.Exit(1)
		}
		sum.Batches++
		sum.Scanned += report.Scanned
		sum.Enqueued += report.Enqueued
		sum.Skipped += report.Skipped
		sum.Batch = append(sum.Batch, report)
		if report.LastPostID != "" {
			cursor = report.LastPostID
			sum.LastPostID = cursor
		}
		if report.Done || report.Scanned == 0 || (*maxBatches > 0 && sum.Batches >= *maxBatches) {
			sum.Done = report.Done
			break
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(sum); err != nil {
		os.Exit(1)
	}
}
