// search-eval-phase2 runs the fixed phase-two offline evaluation (baseline vs
// phase-one hybrid vs phase-two understanding/rerank/diversity ranking) over
// the fixed synthetic assets. The default embedding client is the local mock;
// pass -embedding-client http -embedding-endpoint http://127.0.0.1:11434/v1
// -embedding-model bge-m3 for the local Ollama model.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func main() {
	dir := flag.String("assets", "testdata/search-eval-phase2", "fixed evaluation assets directory")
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
	rrfK := flag.Float64("rrf-k", 0, "override RRF k")
	lexicalWeight := flag.Float64("lexical-weight", 0, "override lexical weight")
	semanticWeight := flag.Float64("semantic-weight", 0, "override semantic weight")
	semanticTopK := flag.Int("semantic-top-k", 0, "override semantic top K")
	candidatePool := flag.Int("candidate-pool", 0, "override literal candidate pool")
	understanding := flag.Bool("understanding", true, "enable phase-two query understanding")
	dictionary := flag.Bool("dictionary", true, "enable campus dictionary expansion")
	rerankEnabled := flag.Bool("rerank", true, "enable local/HTTP cross-encoder rerank")
	rerankClient := flag.String("rerank-client", "local", "rerank client: local or http")
	rerankEndpoint := flag.String("rerank-endpoint", "", "rerank HTTP endpoint (loopback http allowed for local models)")
	rerankModel := flag.String("rerank-model", "", "rerank model label")
	rerankTimeoutMS := flag.Int("rerank-timeout-ms", 120, "rerank hard timeout in milliseconds")
	rerankTopN := flag.Int("rerank-top-n", 80, "rerank top N candidates")
	rerankScale := flag.Float64("rerank-score-scale", 0.05, "rerank score blend scale")
	diversity := flag.Bool("diversity", true, "enable template/author/status diversity adjustments")
	templatePenalty := flag.Float64("template-penalty", 0, "override template penalty (0 uses config default)")
	authorPenalty := flag.Float64("author-penalty", 0, "override author penalty (0 uses config default)")
	closedStatusPenalty := flag.Float64("closed-status-penalty", 0, "override closed status penalty")
	freshness := flag.Bool("freshness", false, "enable per-channel freshness decay")
	freshnessHalfLife := flag.Float64("freshness-half-life-hours", 0, "default freshness half-life hours")
	channelFreshness := flag.String("channel-freshness", "", "optional comma channelId=hours list")
	shortRouteFactor := flag.Float64("short-route-distance-factor", 0, "semantic distance multiplier for short/broad route")
	expansionWeight := flag.Float64("expansion-weight", 0, "supplemental expansion weight")
	typoWeight := flag.Float64("typo-weight", 0, "pinyin/typo supplemental weight")
	maxExpansions := flag.Int("max-expansions", 0, "maximum expansion terms per query")
	skipANN := flag.Bool("skip-ann", true, "skip small-corpus ANN recall calculation")
	annDocs := flag.Int("ann-docs", 100000, "large synthetic corpus size for large ANN recall@50 (0 disables)")
	annQueries := flag.Int("ann-queries", 12, "large ANN recall query count")
	annLargeClient := flag.String("ann-large-client", "auto", "large synthetic ANN client: auto, mock, or skip")
	evalNow := flag.String("eval-now", "", "optional RFC3339 evaluation reference time")
	timeout := flag.Duration("timeout", 10*time.Minute, "command timeout")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	assets, err := searchrelevance.LoadEvalAssets(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid evaluation assets")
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
		UnderstandingEnabled: *understanding, DictionaryEnabled: *dictionary,
		RerankEnabled: *rerankEnabled, RerankClient: *rerankClient, RerankEndpoint: *rerankEndpoint,
		RerankModel: *rerankModel, RerankTimeoutMS: *rerankTimeoutMS, RerankTopN: *rerankTopN,
		RerankScoreScale: *rerankScale,
		DiversityEnabled: *diversity, TemplatePenalty: *templatePenalty, AuthorPenalty: *authorPenalty,
		ClosedStatusPenalty: *closedStatusPenalty,
		FreshnessEnabled:    *freshness, FreshnessHalfLifeHrs: *freshnessHalfLife,
		ShortRouteDistanceFactor: *shortRouteFactor, ExpansionWeight: *expansionWeight,
		TypoWeight: *typoWeight, MaxExpansions: *maxExpansions,
	}
	if *channelFreshness != "" {
		cfg.ChannelFreshnessHours = map[string]float64{}
		for _, pair := range strings.Split(*channelFreshness, ",") {
			kv := strings.SplitN(strings.TrimSpace(pair), "=", 2)
			if len(kv) != 2 {
				fmt.Fprintln(os.Stderr, "invalid channel-freshness")
				os.Exit(1)
			}
			var hours float64
			if _, err := fmt.Sscanf(kv[1], "%f", &hours); err != nil {
				fmt.Fprintln(os.Stderr, "invalid channel-freshness hours")
				os.Exit(1)
			}
			cfg.ChannelFreshnessHours[kv[0]] = hours
		}
	}
	if err := cfg.ValidateForEnvironment("dev"); err != nil {
		fmt.Fprintf(os.Stderr, "invalid evaluation configuration: %v\n", err)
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
	var reranker searchrelevance.Reranker
	switch *rerankClient {
	case "local", "":
		reranker = searchrelevance.NewLocalReranker(cfg.RerankModel)
	case "http":
		httpReranker, err := searchrelevance.NewHTTPReranker(searchrelevance.HTTPRerankConfig{
			Endpoint: *rerankEndpoint, Model: cfg.RerankModel, Timeout: cfg.RerankTimeout(),
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid http rerank configuration")
			os.Exit(1)
		}
		reranker = httpReranker
	default:
		fmt.Fprintln(os.Stderr, "unsupported rerank client")
		os.Exit(1)
	}
	cache := searchrelevance.NewEvalEmbeddingCache(client, cfg)
	opts := searchrelevance.Phase2EvalOptions{Reranker: reranker, Dict: searchrelevance.DefaultDictionary(), CalculateANN: !*skipANN}
	if *evalNow != "" {
		t, err := time.Parse(time.RFC3339, *evalNow)
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid eval-now")
			os.Exit(1)
		}
		opts.Now = t
	}
	report, err := searchrelevance.RunPhase2Eval(ctx, assets, cache, cfg, *split, opts)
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
				report.ANNRecallAt50LargeSource = source
			} else {
				report.ANNRecallAt50LargeSource = source
			}
			largeRecall, docs, err := searchrelevance.EvaluateANNRecallLarge(ctx, largeClient, cfg, *annDocs, *annQueries, 20261222)
			if err != nil {
				fmt.Fprintf(os.Stderr, "large ann evaluation failed: %v\n", err)
				os.Exit(1)
			}
			report.ANNRecallAt50Large = largeRecall
			_ = docs
			if report.ANNRecallAt50LargeSource == "" {
				report.ANNRecallAt50LargeSource = source
			}
		default:
			fmt.Fprintln(os.Stderr, "unsupported ann-large-client")
			os.Exit(1)
		}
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
	if *split == "holdout" && !report.Acceptance.AllPass {
		os.Exit(2)
	}
}

func safeEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	return raw
}
