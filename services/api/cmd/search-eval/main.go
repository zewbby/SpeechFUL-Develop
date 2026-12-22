// search-eval runs the fixed offline evaluation report (calibration/holdout,
// baseline vs hybrid, ANN recall) using the local deterministic embedding stub.
// It performs no external network calls.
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
	dir := flag.String("assets", "testdata/search-eval", "fixed evaluation assets directory")
	out := flag.String("out", "", "optional JSON report path")
	split := flag.String("split", "", "calibration, holdout or empty for all")
	model := flag.String("model", searchrelevance.DefaultEmbeddingModel, "embedding model label")
	dim := flag.Int("dim", searchrelevance.DefaultEmbeddingDimension, "embedding dimension")
	annDocs := flag.Int("ann-docs", 100000, "large synthetic corpus size for ANN recall@50")
	annQueries := flag.Int("ann-queries", 12, "large ANN recall query count")
	timeout := flag.Duration("timeout", 2*time.Minute, "command timeout")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	assets, err := searchrelevance.LoadEvalAssets(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid evaluation assets")
		os.Exit(1)
	}
	if len(assets.Queries) < 150 {
		fmt.Fprintln(os.Stderr, "evaluation query set must contain at least 150 queries")
		os.Exit(1)
	}
	cfg := searchrelevance.Config{Enabled: true, EmbeddingModel: *model, EmbeddingDimension: *dim}
	client := searchrelevance.NewMockEmbeddingClient(*model, *dim)
	report, err := searchrelevance.RunEval(ctx, assets, client, cfg, *split)
	if err != nil {
		fmt.Fprintln(os.Stderr, "evaluation failed")
		os.Exit(1)
	}
	ann, err := searchrelevance.EvaluateANNRecall(ctx, assets, client, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ann evaluation failed")
		os.Exit(1)
	}
	report.ANNRecallAt50 = ann
	if *annDocs > 0 {
		largeRecall, docs, err := searchrelevance.EvaluateANNRecallLarge(ctx, client, cfg, *annDocs, *annQueries, 20261222)
		if err != nil {
			fmt.Fprintln(os.Stderr, "large ann evaluation failed")
			os.Exit(1)
		}
		report.ANNRecallAt50Large = largeRecall
		report.ANNDocsLarge = docs
	}
	report.Params["queries"] = len(assets.Queries)
	report.Params["corpus"] = len(assets.Corpus)
	report.Params["embeddingClient"] = "mock-local"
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
