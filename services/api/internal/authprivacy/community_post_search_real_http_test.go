package authprivacy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

type realHTTPE2EScenario struct {
	Name           string  `json:"name"`
	Mode           string  `json:"mode"`
	DegradedReason string  `json:"degradedReason,omitempty"`
	ResultCount    int     `json:"resultCount,omitempty"`
	SemCandidates  int64   `json:"semCandidates,omitempty"`
	LatencyMS      float64 `json:"latencyMs,omitempty"`
	Passed         bool    `json:"passed"`
	Detail         string  `json:"detail,omitempty"`
}

type realHTTPE2EReport struct {
	Environment       string                `json:"environment"`
	Endpoint          string                `json:"endpoint"`
	Model             string                `json:"model"`
	Dimension         int                   `json:"dimension"`
	Postgres          string                `json:"postgres"`
	WorkerTasks       int                   `json:"workerTasks"`
	EmbeddingRows     int                   `json:"embeddingRows"`
	EmbeddingBytes    int                   `json:"embeddingBytes"`
	EmbeddingI8Bytes  int                   `json:"embeddingI8Bytes"`
	EmbeddingI16Bytes int                   `json:"embeddingI16Bytes"`
	SignBytes         int                   `json:"signBytes"`
	SemanticItemCount int                   `json:"semanticItemCount"`
	Scenarios         []realHTTPE2EScenario `json:"scenarios"`
}

func envDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func publishRealHTTPPost(t *testing.T, l *lab, ownerToken [32]byte, identity uuid.UUID, channel, title, body string, tags []string) string {
	t.Helper()
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body, intent.Tags = channel, title, body, tags
	created := postTestCommand(t, l, ownerToken, postTestKey(t), intent)
	if created.State != "ACCEPTED" {
		t.Fatalf("real-http fixture command rejected: state=%s code=%s", created.State, created.ErrorCode)
	}
	postTestPublish(t, l)
	return created.PostID
}

// TestHybridRealHTTPEmbeddingEndToEndPostgres is opt-in because it requires a
// running local OpenAI-compatible embedding endpoint (for example Ollama with
// bge-m3). It exercises the real HTTP client, PostgreSQL worker write-back and
// SearchPosts hybrid path, then verifies HTTP failure/timeout degradation.
func TestHybridRealHTTPEmbeddingEndToEndPostgres(t *testing.T) {
	if os.Getenv("SEARCH_REAL_HTTP_E2E") != "1" {
		t.Skip("opt-in real HTTP embedding PostgreSQL end-to-end")
	}
	endpoint := envDefault("SEARCH_REAL_HTTP_ENDPOINT", "http://127.0.0.1:11434/v1")
	model := envDefault("SEARCH_REAL_HTTP_MODEL", "bge-m3")
	dim, err := strconv.Atoi(envDefault("SEARCH_REAL_HTTP_DIM", "1024"))
	if err != nil || dim <= 0 {
		t.Fatal("invalid SEARCH_REAL_HTTP_DIM")
	}
	timeoutMS, err := strconv.Atoi(envDefault("SEARCH_REAL_HTTP_TIMEOUT_MS", "5000"))
	if err != nil || timeoutMS < 1 || timeoutMS > 5000 {
		t.Fatal("invalid SEARCH_REAL_HTTP_TIMEOUT_MS")
	}
	maxDistance := 0.55
	if raw := os.Getenv("SEARCH_REAL_HTTP_MAX_DISTANCE"); raw != "" {
		parsed, parseErr := strconv.ParseFloat(raw, 64)
		if parseErr != nil || parsed <= 0 || parsed > 2 {
			t.Fatal("invalid SEARCH_REAL_HTTP_MAX_DISTANCE")
		}
		maxDistance = parsed
	}
	report := realHTTPE2EReport{
		Environment: "disposable PostgreSQL 16 + real local HTTP embedding endpoint",
		Endpoint:    endpoint, Model: model, Dimension: dim,
	}
	defer func() {
		if path := os.Getenv("SEARCH_REAL_HTTP_E2E_OUTPUT"); path != "" {
			raw, err := json.MarshalIndent(report, "", "  ")
			if err == nil {
				if writeErr := os.WriteFile(path, raw, 0600); writeErr != nil {
					t.Errorf("write real-http report: %v", writeErr)
				}
			}
		}
		for _, s := range report.Scenarios {
			if !s.Passed {
				t.Errorf("real-http scenario %s failed: mode=%s reason=%s detail=%s", s.Name, s.Mode, s.DegradedReason, s.Detail)
			}
		}
	}()

	t.Run("real_http_worker_and_hybrid_search", func(t *testing.T) {
		l := newLab(t)
		ctx := context.Background()
		cfg := searchrelevance.Config{
			Enabled: true, RolloutPercent: 100,
			EmbeddingClient: "http", EmbeddingEndpoint: endpoint, EmbeddingModel: model, EmbeddingDimension: dim,
			EmbeddingTimeoutMS: timeoutMS, EmbeddingMaxBatch: 4, EmbeddingMaxInFlight: 2,
			EmbeddingGlobalQPS: 1000, EmbeddingAccountQPS: 1000,
			MaxCosineDistance: maxDistance,
		}
		enableSearchLab(t, l, cfg, nil)
		if err := l.cp.QueryRow(ctx, `SELECT version()`).Scan(&report.Postgres); err != nil {
			t.Fatal(err)
		}
		owner := sessionTestAccount(t, l, "real_http_owner")
		reader := sessionTestAccount(t, l, "real_http_reader")
		channels := feedTestChannels(t, l)
		identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "真实模型").IdentityID
		semanticID := publishRealHTTPPost(t, l, owner.SessionToken, identity, channels[0],
			"阅览室安静学习", "期末复习需要安静环境，适合阅读和整理笔记", []string{"学习"})
		publishRealHTTPPost(t, l, owner.SessionToken, identity, channels[1],
			"食堂窗口", "今天中午食堂供应米饭和炒菜", []string{"食堂"})
		publishRealHTTPPost(t, l, owner.SessionToken, identity, channels[2],
			"羽毛球拼单", "周末体育馆约人打羽毛球", []string{"运动"})

		processed := processAllVectors(t, l)
		if processed < 3 {
			t.Fatalf("worker processed %d real HTTP vector tasks", processed)
		}
		if err := l.cp.QueryRow(ctx, `SELECT count(*), COALESCE(min(octet_length(embedding)),0),
 COALESCE(min(octet_length(embedding_i8)),0), COALESCE(min(octet_length(embedding_i16)),0), COALESCE(min(octet_length(sign_bits)),0)
 FROM c_posts.post_search_embeddings WHERE embedding_model=$1 AND dimension=$2`, model, dim).Scan(
			&report.EmbeddingRows, &report.EmbeddingBytes, &report.EmbeddingI8Bytes, &report.EmbeddingI16Bytes, &report.SignBytes); err != nil {
			t.Fatal(err)
		}
		if report.EmbeddingRows != 3 || report.EmbeddingBytes != dim*4 || report.EmbeddingI8Bytes != dim || report.EmbeddingI16Bytes != dim*2 || report.SignBytes != 128 {
			t.Fatalf("unexpected embedding payloads: rows=%d bytes=%d i8=%d i16=%d sign=%d", report.EmbeddingRows, report.EmbeddingBytes, report.EmbeddingI8Bytes, report.EmbeddingI16Bytes, report.SignBytes)
		}
		report.WorkerTasks = processed
		start := time.Now()
		response, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆自习", Limit: 20, IncludeExplanation: true})
		latency := float64(time.Since(start).Microseconds()) / 1000
		if err != nil {
			t.Fatalf("real HTTP hybrid search failed: %v", err)
		}
		page, ok := response.Value.(posts.FeedPage)
		if !ok {
			t.Fatal("missing real HTTP search page")
		}
		snap, _ := l.c.SearchMetricsSnapshot()
		semanticItem := false
		for _, item := range page.Items {
			if item.PostID == semanticID && item.Explanation != nil && item.Explanation.Semantic {
				semanticItem = true
			}
		}
		if semanticItem {
			report.SemanticItemCount++
		}
		passed := response.SearchMode == searchrelevance.ModeHybrid && len(page.Items) > 0 && snap.SemCandidatesTotal > 0 && semanticItem
		report.Scenarios = append(report.Scenarios, realHTTPE2EScenario{
			Name: "real_http_worker_and_hybrid_search", Mode: response.SearchMode,
			ResultCount: len(page.Items), SemCandidates: snap.SemCandidatesTotal, LatencyMS: latency, Passed: passed,
			Detail: fmt.Sprintf("worker_tasks=%d embedding_rows=%d semantic_item=%v", processed, report.EmbeddingRows, semanticItem),
		})
	})

	t.Run("unreachable_endpoint_fallback", func(t *testing.T) {
		l := newLab(t)
		ctx := context.Background()
		cfg := searchrelevance.Config{
			Enabled: true, RolloutPercent: 100,
			EmbeddingClient: "http", EmbeddingEndpoint: "http://127.0.0.1:1", EmbeddingModel: model, EmbeddingDimension: dim,
			EmbeddingTimeoutMS: 300, MaxCosineDistance: maxDistance,
		}
		enableSearchLab(t, l, cfg, nil)
		owner := sessionTestAccount(t, l, "rhfb_owner")
		reader := sessionTestAccount(t, l, "rhfb_reader")
		channels := feedTestChannels(t, l)
		identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "降级作者").IdentityID
		publishRealHTTPPost(t, l, owner.SessionToken, identity, channels[0], "图书馆自习", "图书馆自习正文", []string{"学习"})
		response, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆", Limit: 20})
		if err != nil {
			t.Fatalf("fallback search failed: %v", err)
		}
		snap, _ := l.c.SearchMetricsSnapshot()
		reason := ""
		for key, count := range snap.DegradedReason {
			if count > 0 {
				reason = key
			}
		}
		passed := response.SearchMode == searchrelevance.ModeLexicalFallback && reason != ""
		report.Scenarios = append(report.Scenarios, realHTTPE2EScenario{
			Name: "unreachable_endpoint_fallback", Mode: response.SearchMode, DegradedReason: reason, Passed: passed,
			Detail: "closed 127.0.0.1:1 endpoint; HTTP client error degrades to literal",
		})
	})

	t.Run("http_timeout_fallback", func(t *testing.T) {
		l := newLab(t)
		ctx := context.Background()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(400 * time.Millisecond):
			}
		}))
		defer server.Close()
		cfg := searchrelevance.Config{
			Enabled: true, RolloutPercent: 100,
			EmbeddingClient: "http", EmbeddingEndpoint: server.URL, EmbeddingModel: model, EmbeddingDimension: dim,
			EmbeddingTimeoutMS: 50, MaxCosineDistance: maxDistance,
		}
		enableSearchLab(t, l, cfg, nil)
		owner := sessionTestAccount(t, l, "rhto_owner")
		reader := sessionTestAccount(t, l, "rhto_reader")
		channels := feedTestChannels(t, l)
		identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "超时作者").IdentityID
		publishRealHTTPPost(t, l, owner.SessionToken, identity, channels[0], "图书馆自习", "图书馆自习正文", []string{"学习"})
		response, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆", Limit: 20})
		if err != nil {
			t.Fatalf("timeout fallback search failed: %v", err)
		}
		snap, _ := l.c.SearchMetricsSnapshot()
		reason := ""
		for key, count := range snap.DegradedReason {
			if count > 0 {
				reason = key
			}
		}
		passed := response.SearchMode == searchrelevance.ModeLexicalFallback && reason == "embedding_timeout"
		report.Scenarios = append(report.Scenarios, realHTTPE2EScenario{
			Name: "http_timeout_fallback", Mode: response.SearchMode, DegradedReason: reason, Passed: passed,
			Detail: "local stub exceeds 50ms HTTP timeout; degrades to lexical_fallback",
		})
	})
}
