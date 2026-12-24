// search-eval runs the fixed offline evaluation report (calibration/holdout,
// baseline vs hybrid, ANN recall) using either the local deterministic mock
// embedding stub or a configurable OpenAI-compatible HTTP embedding endpoint.
// In mock mode it performs no external network calls.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func safeEndpoint(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/")
}

func main() {
	dir := flag.String("assets", "testdata/search-eval", "fixed evaluation assets directory")
	out := flag.String("out", "", "optional JSON report path")
	split := flag.String("split", "", "calibration, holdout or empty for all")
	model := flag.String("model", searchrelevance.DefaultEmbeddingModel, "embedding model label")
	dim := flag.Int("dim", searchrelevance.DefaultEmbeddingDimension, "embedding dimension")
	embeddingClient := flag.String("embedding-client", "mock", "embedding client: mock or http")
	embeddingEndpoint := flag.String("embedding-endpoint", "", "OpenAI-compatible embedding endpoint base URL (required for http)")
	embeddingModel := flag.String("embedding-model", "", "override embedding model for the configured client")
	embeddingDimension := flag.Int("embedding-dimension", 0, "override embedding dimension for the configured client")
	embeddingTimeoutMS := flag.Int("embedding-timeout-ms", 5000, "per-call embedding timeout in milliseconds")
	embeddingMaxBatch := flag.Int("embedding-max-batch", 16, "maximum texts per batch embedding request")
	embeddingMaxInFlight := flag.Int("embedding-max-in-flight", 4, "maximum concurrent embedding requests")
	embeddingGlobalQPS := flag.Int("embedding-global-qps", 1000, "evaluation embedding global QPS budget")
	embeddingAccountQPS := flag.Int("embedding-account-qps", 1000, "evaluation embedding per-account QPS budget")
	maxCosineDistance := flag.Float64("max-cosine-distance", 0, "override maxCosineDistance (0 uses config default)")
	rrfK := flag.Float64("rrf-k", 0, "override RRF k (0 uses config default)")
	lexicalWeight := flag.Float64("lexical-weight", 0, "override lexical weight (0 uses config default)")
	semanticWeight := flag.Float64("semantic-weight", 0, "override semantic weight (0 uses config default)")
	semanticTopK := flag.Int("semantic-top-k", 0, "override semantic top K (0 uses config default)")
	candidatePool := flag.Int("candidate-pool", 0, "override literal candidate pool (0 uses config default)")
	skipANN := flag.Bool("skip-ann", false, "skip ANN Recall@50 calculation (useful for calibration sweeps)")
	annDocs := flag.Int("ann-docs", 100000, "large synthetic corpus size for large ANN recall@50 (0 disables)")
	annQueries := flag.Int("ann-queries", 12, "large ANN recall query count")
	annLargeClient := flag.String("ann-large-client", "auto", "large synthetic ANN client: auto, mock, or skip")
	timeout := flag.Duration("timeout", 10*time.Minute, "command timeout")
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
	effectiveModel := *model
	if *embeddingModel != "" {
		effectiveModel = *embeddingModel
	}
	effectiveDim := *dim
	if *embeddingDimension > 0 {
		effectiveDim = *embeddingDimension
	}
	cfg := searchrelevance.Config{
		Enabled: true, EmbeddingClient: *embeddingClient, EmbeddingEndpoint: *embeddingEndpoint,
		EmbeddingModel: effectiveModel, EmbeddingDimension: effectiveDim,
		EmbeddingTimeoutMS: *embeddingTimeoutMS, EmbeddingMaxBatch: *embeddingMaxBatch,
		EmbeddingMaxInFlight: *embeddingMaxInFlight, EmbeddingGlobalQPS: *embeddingGlobalQPS,
		EmbeddingAccountQPS: *embeddingAccountQPS,
		MaxCosineDistance:   *maxCosineDistance, RRFK: *rrfK,
		LexicalWeight: *lexicalWeight, SemanticWeight: *semanticWeight,
		SemanticTopK: *semanticTopK, CandidatePool: *candidatePool,
	}
	if err := cfg.ValidateForEnvironment("dev"); err != nil {
		fmt.Fprintln(os.Stderr, "invalid evaluation configuration")
		os.Exit(1)
	}
	cfg = cfg.Effective()
	var client searchrelevance.EmbeddingClient
	clientLabel := "mock-local"
	switch *embeddingClient {
	case "mock":
		client = searchrelevance.NewMockEmbeddingClient(effectiveModel, effectiveDim)
	case "http":
		httpClient, err := searchrelevance.NewHTTPEmbeddingClient(searchrelevance.HTTPEmbeddingConfig{
			Endpoint: *embeddingEndpoint, Model: effectiveModel, Dimension: effectiveDim, Timeout: cfg.EmbeddingTimeout(),
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid http embedding configuration")
			os.Exit(1)
		}
		client = httpClient
		clientLabel = "http"
	default:
		fmt.Fprintln(os.Stderr, "unsupported embedding client")
		os.Exit(1)
	}
	cache := searchrelevance.NewEvalEmbeddingCache(client, cfg)
	report, err := searchrelevance.RunEvalWithCache(ctx, assets, cache, cfg, *split, !*skipANN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "evaluation failed: %v\n", err)
		os.Exit(1)
	}
	report.EmbeddingClient = clientLabel
	if *embeddingClient == "http" {
		report.EmbeddingEndpoint = safeEndpoint(*embeddingEndpoint)
	}
	if !*skipANN {
		report.ANNRecallAt50Source = clientLabel
	}
	if *annDocs > 0 {
		mode := strings.ToLower(strings.TrimSpace(*annLargeClient))
		if mode == "" || mode == "auto" {
			if *embeddingClient == "mock" {
				mode = "client"
			} else {
				mode = "mock"
			}
		}
		switch mode {
		case "skip":
		case "mock":
			largeClient := client
			source := clientLabel
			if *embeddingClient == "http" {
				largeClient = searchrelevance.NewMockEmbeddingClient(effectiveModel, effectiveDim)
				source = "mock-local-approximation"
				report.ANNRecallAt50LargeNote = "synthetic 100k corpus uses local deterministic mock vectors (not the real HTTP model); real HTTP large-corpus recall was not measured"
			}
			largeRecall, docs, err := searchrelevance.EvaluateANNRecallLarge(ctx, largeClient, cfg, *annDocs, *annQueries, 20261222)
			if err != nil {
				fmt.Fprintf(os.Stderr, "large ann evaluation failed: %v\n", err)
				os.Exit(1)
			}
			report.ANNRecallAt50Large = largeRecall
			report.ANNDocsLarge = docs
			report.ANNRecallAt50LargeSource = source
		case "client":
			if *embeddingClient == "http" {
				fmt.Fprintln(os.Stderr, "refusing to call the real HTTP embedding endpoint for 100k synthetic documents; use -ann-large-client mock or skip")
				os.Exit(1)
			}
			largeRecall, docs, err := searchrelevance.EvaluateANNRecallLarge(ctx, client, cfg, *annDocs, *annQueries, 20261222)
			if err != nil {
				fmt.Fprintf(os.Stderr, "large ann evaluation failed: %v\n", err)
				os.Exit(1)
			}
			report.ANNRecallAt50Large = largeRecall
			report.ANNDocsLarge = docs
			report.ANNRecallAt50LargeSource = clientLabel
		default:
			fmt.Fprintln(os.Stderr, "unsupported ann-large-client")
			os.Exit(1)
		}
	}
	report.Params["queries"] = len(assets.Queries)
	report.Params["corpus"] = len(assets.Corpus)
	report.Params["embeddingClient"] = clientLabel
	report.Params["splitQueries"] = len(assets.Queries)
	if *split != "" {
		n := 0
		for _, q := range assets.Queries {
			if q.Split == *split {
				n++
			}
		}
		report.Params["splitQueries"] = n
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
