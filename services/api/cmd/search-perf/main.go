// search-perf runs the synthetic fixed-seed performance harness and writes a
// JSON report. It uses only the local mock embedding client.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func main() {
	docs := flag.Int("docs", 100000, "synthetic documents")
	rounds := flag.Int("rounds", 3, "measurement rounds")
	queries := flag.Int("queries", 12, "reserved query count label")
	dim := flag.Int("dim", searchrelevance.DefaultEmbeddingDimension, "embedding dimension")
	seed := flag.Int64("seed", 20261222, "fixed corpus seed")
	out := flag.String("out", "", "optional report path")
	timeout := flag.Duration("timeout", 10*time.Minute, "command timeout")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	report, err := searchrelevance.RunPerf(ctx, searchrelevance.PerfOptions{Docs: *docs, Rounds: *rounds, Queries: *queries, Dim: *dim, Seed: *seed})
	if err != nil {
		fmt.Fprintln(os.Stderr, "performance harness failed")
		os.Exit(1)
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		os.Exit(1)
	}
	raw = append(raw, '\n')
	if *out != "" {
		if err := os.WriteFile(*out, raw, 0644); err != nil {
			fmt.Fprintln(os.Stderr, "cannot write report")
			os.Exit(1)
		}
	}
	fmt.Print(string(raw))
}
