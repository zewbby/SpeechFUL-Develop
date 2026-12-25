// searchctl is an explicit operator tool for phase-one vector task diagnostics
// and dead-task requeue. It does not migrate schemas or print credentials.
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

func main() {
	dsn := flag.String("dsn", os.Getenv("SEARCH_BACKFILL_DSN"), "PostgreSQL runtime DSN (or SEARCH_BACKFILL_DSN)")
	op := flag.String("op", "", "operation: list-dead | requeue-dead | stats | tasks")
	state := flag.String("state", "", "task state filter for tasks")
	limit := flag.Int("limit", 100, "maximum tasks")
	timeout := flag.Duration("timeout", 30*time.Second, "command timeout")
	flag.Parse()
	if *dsn == "" || *limit < 1 || *limit > 1000 {
		fmt.Fprintln(os.Stderr, "invalid searchctl arguments")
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
	var out any
	switch *op {
	case "list-dead":
		out, err = authprivacy.ListSearchVectorTasksPool(ctx, pool, "dead", *limit)
	case "requeue-dead":
		var n int64
		n, err = authprivacy.RequeueDeadSearchVectorTasksPool(ctx, pool, *limit)
		out = map[string]any{"requeued": n}
	case "stats":
		var backlog, dead int64
		var oldest time.Duration
		backlog, oldest, dead, err = authprivacy.SearchVectorQueueStatsPool(ctx, pool)
		out = map[string]any{"backlog": backlog, "oldestAgeSeconds": oldest.Seconds(), "dead": dead}
	case "tasks":
		out, err = authprivacy.ListSearchVectorTasksPool(ctx, pool, *state, *limit)
	default:
		fmt.Fprintln(os.Stderr, "choose -op list-dead|requeue-dead|stats|tasks")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "searchctl operation failed")
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}
