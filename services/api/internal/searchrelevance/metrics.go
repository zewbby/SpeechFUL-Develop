package searchrelevance

import (
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"
)

// SearchLogFields is the complete allowed search log surface. It deliberately
// has no keyword/body/tag fields: callers cannot accidentally log user text.
type SearchLogFields struct {
	QueryLength         int     `json:"q_len"`
	ModeUsed            string  `json:"mode_used"`
	Degraded            bool    `json:"degraded"`
	DegradedReason      string  `json:"degraded_reason,omitempty"`
	EmbCacheHit         bool    `json:"emb_cache_hit"`
	SingleflightShared  bool    `json:"singleflight_shared"`
	LexCount            int     `json:"lex_count"`
	SemCount            int     `json:"sem_count"`
	FusedCount          int     `json:"fused_count"`
	LatencyMS           float64 `json:"latency_ms"`
	EmbeddingMS         float64 `json:"embedding_ms"`
	LexicalMS           float64 `json:"lexical_ms"`
	SemanticMS          float64 `json:"semantic_ms"`
	FusionMS            float64 `json:"fusion_ms"`
	RerankMS            float64 `json:"rerank_ms"`
	Route               string  `json:"route,omitempty"`
	RerankStatus        string  `json:"rerank_status,omitempty"`
	RerankReason        string  `json:"rerank_reason,omitempty"`
	ExperimentGroup     string  `json:"experiment_group,omitempty"`
	ExpansionCount      int     `json:"expansion_count,omitempty"`
	NegationCount       int     `json:"negation_count,omitempty"`
	SuggestionAvailable bool    `json:"suggestion_available,omitempty"`
}

// LogSearch writes only the bounded structured fields above.
func LogSearch(logger *slog.Logger, f SearchLogFields) {
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("post_search",
		"q_len", f.QueryLength,
		"mode_used", f.ModeUsed,
		"degraded", f.Degraded,
		"degraded_reason", f.DegradedReason,
		"emb_cache_hit", f.EmbCacheHit,
		"singleflight_shared", f.SingleflightShared,
		"lex_count", f.LexCount,
		"sem_count", f.SemCount,
		"fused_count", f.FusedCount,
		"latency_ms", f.LatencyMS,
		"embedding_ms", f.EmbeddingMS,
		"lexical_ms", f.LexicalMS,
		"semantic_ms", f.SemanticMS,
		"fusion_ms", f.FusionMS,
		"rerank_ms", f.RerankMS,
		"route", f.Route,
		"rerank_status", f.RerankStatus,
		"rerank_reason", f.RerankReason,
		"experiment_group", f.ExperimentGroup,
		"expansion_count", f.ExpansionCount,
		"negation_count", f.NegationCount,
		"suggestion_available", f.SuggestionAvailable,
	)
}

type latencySample struct {
	ms       float64
	mode     string
	cache    bool
	degraded bool
}

// Metrics is an in-process observability registry for phase one. It backs the
// admin debug view and periodic metrics logs; it never labels metrics with
// query text or account identifiers.
type Metrics struct {
	mu sync.Mutex

	searchTotal    int64
	searchByMode   map[string]int64
	searchByResult map[string]int64
	zeroResults    int64
	degradedTotal  int64
	degradedReason map[string]int64
	latencies      []latencySample

	cacheHits          int64
	cacheMisses        int64
	embCalls           int64
	embErrors          int64
	embSuccess         int64
	embLatency         []float64
	embShared          int64
	budgetReject       int64
	breakerReject      int64
	breakerTransitions map[string]int64
	breakerState       string
	cost               float64
	budgetCalls        int64

	lexCandidates   int64
	semCandidates   int64
	fusedCandidates int64
	lexRounds       int64
	semRounds       int64

	// Vector task and queue observability (fed by the DB worker).
	taskBacklog      int64
	taskOldestAgeSec float64
	taskSuccess      int64
	taskFailed       int64
	taskDead         int64
	taskReclaimed    int64
	vectorLagSamples []float64

	// Phase-two observability: rerank, routing, experiment, feedback.
	rerankTotal      int64
	rerankByStatus   map[string]int64
	rerankCacheHits  int64
	rerankLatencies  []float64
	rerankBreaker    string
	rerankCost       float64
	routeCounts      map[string]int64
	experimentCounts map[string]int64
	feedbackCounts   map[string]int64
	feedbackDropped  int64
	reSearchTotal    int64
	suggestionTotal  int64
}

func NewMetrics() *Metrics {
	return &Metrics{
		searchByMode: make(map[string]int64), searchByResult: make(map[string]int64),
		degradedReason: make(map[string]int64), breakerTransitions: make(map[string]int64),
		breakerState: string(BreakerClosed), rerankByStatus: make(map[string]int64),
		routeCounts: make(map[string]int64), experimentCounts: make(map[string]int64),
		feedbackCounts: make(map[string]int64), rerankBreaker: string(BreakerClosed),
	}
}

func (m *Metrics) RecordCache(hit bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if hit {
		m.cacheHits++
	} else {
		m.cacheMisses++
	}
}

func (m *Metrics) RecordEmbedding(err error, latency time.Duration, upstream bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if upstream {
		m.embCalls++
	}
	m.embLatency = appendBoundedFloat(m.embLatency, float64(latency.Microseconds())/1000, 4096)
	if err != nil {
		m.embErrors++
	} else {
		m.embSuccess++
	}
}

func (m *Metrics) RecordShared() {
	m.mu.Lock()
	m.embShared++
	m.mu.Unlock()
}
func (m *Metrics) RecordBudgetRejected() {
	m.mu.Lock()
	m.budgetReject++
	m.mu.Unlock()
}
func (m *Metrics) RecordBreakerRejected() {
	m.mu.Lock()
	m.breakerReject++
	m.mu.Unlock()
}
func (m *Metrics) RecordBreakerState(state BreakerState) {
	m.mu.Lock()
	m.breakerState = string(state)
	m.breakerTransitions[string(state)]++
	m.mu.Unlock()
}
func (m *Metrics) RecordCost(cost float64) {
	m.mu.Lock()
	m.cost += cost
	m.budgetCalls++
	m.mu.Unlock()
}

// RecordSearch records one completed search. latencyMS is the whole request's
// search-stage latency, cacheHit applies to the query embedding cache.
func (m *Metrics) RecordSearch(mode string, degraded bool, reason string, cacheHit bool, latencyMS float64, lexCount, semCount, fusedCount int, zero bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.searchTotal++
	m.searchByMode[mode]++
	if degraded {
		m.degradedTotal++
		if reason != "" {
			m.degradedReason[reason]++
		}
	}
	if zero {
		m.zeroResults++
		m.searchByResult["zero"]++
	} else {
		m.searchByResult["nonzero"]++
	}
	m.lexCandidates += int64(lexCount)
	m.semCandidates += int64(semCount)
	m.fusedCandidates += int64(fusedCount)
	m.lexRounds++
	if semCount > 0 || mode == ModeHybrid || mode == ModeLexicalFallback || mode == ModeTrgmFallback {
		m.semRounds++
	}
	if len(m.latencies) >= 4096 {
		copy(m.latencies, m.latencies[1:])
		m.latencies = m.latencies[:len(m.latencies)-1]
	}
	m.latencies = append(m.latencies, latencySample{ms: latencyMS, mode: mode, cache: cacheHit, degraded: degraded})
}

// RecordVectorTaskGauge updates the current queue gauges. dead is the current
// database count, never a cumulative counter, so alerts clear after requeue.
func (m *Metrics) RecordVectorTaskGauge(backlog int64, oldestAge time.Duration, dead int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.taskBacklog = backlog
	m.taskOldestAgeSec = oldestAge.Seconds()
	m.taskDead = dead
}

// RecordVectorTaskEvent accumulates transition counters.
func (m *Metrics) RecordVectorTaskEvent(success, failed, reclaimed int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.taskSuccess += success
	m.taskFailed += failed
	m.taskReclaimed += reclaimed
}

// RecordVectorTask is kept for compatibility: dead is treated as a gauge and
// success/failed/reclaimed as transition counters.
func (m *Metrics) RecordVectorTask(backlog int64, oldestAge time.Duration, success, failed, dead, reclaimed int64) {
	m.RecordVectorTaskGauge(backlog, oldestAge, dead)
	m.RecordVectorTaskEvent(success, failed, reclaimed)
}
func (m *Metrics) RecordVectorLag(lag time.Duration) {
	m.mu.Lock()
	m.vectorLagSamples = appendBoundedFloat(m.vectorLagSamples, lag.Seconds(), 2048)
	m.mu.Unlock()
}

func appendBoundedFloat(in []float64, v float64, max int) []float64 {
	if len(in) >= max {
		copy(in, in[1:])
		in = in[:len(in)-1]
	}
	return append(in, v)
}

func quantile(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	x := append([]float64(nil), values...)
	sort.Float64s(x)
	idx := int(math.Ceil(q*float64(len(x)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(x) {
		idx = len(x) - 1
	}
	return x[idx]
}

type LatencySummary struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50"`
	P95   float64 `json:"p95"`
	P99   float64 `json:"p99"`
}

type SearchMetricsSnapshot struct {
	SearchTotal          int64                     `json:"searchTotal"`
	SearchByMode         map[string]int64          `json:"searchByMode"`
	SearchByResult       map[string]int64          `json:"searchByResult"`
	ZeroResults          int64                     `json:"zeroResults"`
	DegradedTotal        int64                     `json:"degradedTotal"`
	DegradedReason       map[string]int64          `json:"degradedReason"`
	LatencyOverall       LatencySummary            `json:"latencyOverall"`
	LatencyByMode        map[string]LatencySummary `json:"latencyByMode"`
	LatencyByCache       map[string]LatencySummary `json:"latencyByCache"`
	LatencyDegraded      LatencySummary            `json:"latencyDegraded"`
	CacheHits            int64                     `json:"cacheHits"`
	CacheMisses          int64                     `json:"cacheMisses"`
	CacheHitRate         float64                   `json:"cacheHitRate"`
	EmbeddingCalls       int64                     `json:"embeddingCalls"`
	EmbeddingErrors      int64                     `json:"embeddingErrors"`
	EmbeddingSuccess     int64                     `json:"embeddingSuccess"`
	EmbeddingErrorRate   float64                   `json:"embeddingErrorRate"`
	EmbeddingLatency     LatencySummary            `json:"embeddingLatency"`
	SingleflightShared   int64                     `json:"singleflightShared"`
	BudgetRejected       int64                     `json:"budgetRejected"`
	BreakerRejected      int64                     `json:"breakerRejected"`
	BreakerState         string                    `json:"breakerState"`
	BreakerTransitions   map[string]int64          `json:"breakerTransitions"`
	BudgetCalls          int64                     `json:"budgetCalls"`
	EstimatedCost        float64                   `json:"estimatedCost"`
	LexCandidatesTotal   int64                     `json:"lexCandidatesTotal"`
	SemCandidatesTotal   int64                     `json:"semCandidatesTotal"`
	FusedCandidatesTotal int64                     `json:"fusedCandidatesTotal"`
	AvgLexCandidates     float64                   `json:"avgLexCandidates"`
	AvgSemCandidates     float64                   `json:"avgSemCandidates"`
	AvgFusedCandidates   float64                   `json:"avgFusedCandidates"`
	TaskBacklog          int64                     `json:"taskBacklog"`
	TaskOldestAgeSec     float64                   `json:"taskOldestAgeSec"`
	TaskSuccess          int64                     `json:"taskSuccess"`
	TaskFailed           int64                     `json:"taskFailed"`
	TaskDead             int64                     `json:"taskDead"`
	TaskReclaimed        int64                     `json:"taskReclaimed"`
	VectorLagP95Sec      float64                   `json:"vectorLagP95Sec"`
	RerankTotal          int64                     `json:"rerankTotal,omitempty"`
	RerankCacheHits      int64                     `json:"rerankCacheHits,omitempty"`
	RerankByStatus       map[string]int64          `json:"rerankByStatus,omitempty"`
	RerankFailureRate    float64                   `json:"rerankFailureRate,omitempty"`
	RerankLatency        LatencySummary            `json:"rerankLatency,omitempty"`
	RerankBreakerState   string                    `json:"rerankBreakerState,omitempty"`
	RerankCost           float64                   `json:"rerankCost,omitempty"`
	RouteCounts          map[string]int64          `json:"routeCounts,omitempty"`
	ExperimentCounts     map[string]int64          `json:"experimentCounts,omitempty"`
	FeedbackCounts       map[string]int64          `json:"feedbackCounts,omitempty"`
	FeedbackDropped      int64                     `json:"feedbackDropped,omitempty"`
	ReSearchTotal        int64                     `json:"reSearchTotal,omitempty"`
	SuggestionTotal      int64                     `json:"suggestionTotal,omitempty"`
	ZeroResultRate       float64                   `json:"zeroResultRate,omitempty"`
}

func (m *Metrics) Snapshot() SearchMetricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := SearchMetricsSnapshot{
		RerankTotal: m.rerankTotal, RerankCacheHits: m.rerankCacheHits,
		RerankByStatus: copyCounts(m.rerankByStatus), RerankBreakerState: m.rerankBreaker, RerankCost: m.rerankCost,
		RouteCounts: copyCounts(m.routeCounts), ExperimentCounts: copyCounts(m.experimentCounts),
		FeedbackCounts: copyCounts(m.feedbackCounts), FeedbackDropped: m.feedbackDropped, ReSearchTotal: m.reSearchTotal, SuggestionTotal: m.suggestionTotal,
		SearchTotal: m.searchTotal, ZeroResults: m.zeroResults, DegradedTotal: m.degradedTotal,
		CacheHits: m.cacheHits, CacheMisses: m.cacheMisses,
		EmbeddingCalls: m.embCalls, EmbeddingErrors: m.embErrors, EmbeddingSuccess: m.embSuccess,
		SingleflightShared: m.embShared, BudgetRejected: m.budgetReject, BreakerRejected: m.breakerReject,
		BreakerState: m.breakerState, BudgetCalls: m.budgetCalls, EstimatedCost: m.cost,
		LexCandidatesTotal: m.lexCandidates, SemCandidatesTotal: m.semCandidates, FusedCandidatesTotal: m.fusedCandidates,
		TaskBacklog: m.taskBacklog, TaskOldestAgeSec: m.taskOldestAgeSec, TaskSuccess: m.taskSuccess,
		TaskFailed: m.taskFailed, TaskDead: m.taskDead, TaskReclaimed: m.taskReclaimed,
	}
	s.SearchByMode = copyCounts(m.searchByMode)
	s.SearchByResult = copyCounts(m.searchByResult)
	s.DegradedReason = copyCounts(m.degradedReason)
	s.BreakerTransitions = copyCounts(m.breakerTransitions)
	if m.cacheHits+m.cacheMisses > 0 {
		s.CacheHitRate = float64(m.cacheHits) / float64(m.cacheHits+m.cacheMisses)
	}
	if m.embCalls > 0 {
		s.EmbeddingErrorRate = float64(m.embErrors) / float64(m.embCalls)
	}
	all := make([]float64, 0, len(m.latencies))
	byMode := make(map[string][]float64)
	byCache := map[string][]float64{"hit": {}, "miss": {}}
	var degraded []float64
	for _, x := range m.latencies {
		all = append(all, x.ms)
		byMode[x.mode] = append(byMode[x.mode], x.ms)
		if x.cache {
			byCache["hit"] = append(byCache["hit"], x.ms)
		} else {
			byCache["miss"] = append(byCache["miss"], x.ms)
		}
		if x.degraded {
			degraded = append(degraded, x.ms)
		}
	}
	s.LatencyOverall = summary(all)
	s.LatencyByMode = make(map[string]LatencySummary, len(byMode))
	for k, v := range byMode {
		s.LatencyByMode[k] = summary(v)
	}
	s.LatencyByCache = make(map[string]LatencySummary, len(byCache))
	for k, v := range byCache {
		s.LatencyByCache[k] = summary(v)
	}
	s.LatencyDegraded = summary(degraded)
	s.EmbeddingLatency = summary(m.embLatency)
	s.RerankLatency = summary(m.rerankLatencies)
	if m.rerankTotal > 0 {
		s.RerankFailureRate = float64(m.rerankTotal-m.rerankByStatus[RerankStatusOK]) / float64(m.rerankTotal)
	}
	if m.searchTotal > 0 {
		s.ZeroResultRate = float64(m.zeroResults) / float64(m.searchTotal)
	}
	if m.lexRounds > 0 {
		s.AvgLexCandidates = float64(m.lexCandidates) / float64(m.lexRounds)
		s.AvgFusedCandidates = float64(m.fusedCandidates) / float64(m.lexRounds)
	}
	if m.semRounds > 0 {
		s.AvgSemCandidates = float64(m.semCandidates) / float64(m.semRounds)
	}
	if len(m.vectorLagSamples) > 0 {
		s.VectorLagP95Sec = quantile(m.vectorLagSamples, 0.95)
	}
	return s
}

func summary(values []float64) LatencySummary {
	return LatencySummary{Count: len(values), P50: quantile(values, 0.50), P95: quantile(values, 0.95), P99: quantile(values, 0.99)}
}
func copyCounts(in map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Alert is one actionable operational warning derived from metrics.
type Alert struct {
	Code      string  `json:"code"`
	Message   string  `json:"message"`
	Value     float64 `json:"value"`
	Threshold float64 `json:"threshold"`
}

// EvaluateAlerts checks the configured phase-one alert thresholds.
func EvaluateAlerts(cfg Config, s SearchMetricsSnapshot) []Alert {
	e := cfg.Effective()
	var out []Alert
	if s.BreakerState == string(BreakerOpen) {
		out = append(out, Alert{Code: "breaker_open", Message: "embedding circuit breaker is open", Value: 1, Threshold: 0})
	}
	if s.TaskDead > 0 {
		out = append(out, Alert{Code: "dead_tasks", Message: "dead vector tasks exist", Value: float64(s.TaskDead), Threshold: 0})
	}
	if s.TaskBacklog > int64(e.QueueBacklogAlert) {
		out = append(out, Alert{Code: "queue_backlog", Message: "vector task backlog exceeds threshold", Value: float64(s.TaskBacklog), Threshold: float64(e.QueueBacklogAlert)})
	}
	if s.TaskOldestAgeSec > float64(e.QueueOldestAgeSeconds) {
		out = append(out, Alert{Code: "queue_oldest_age", Message: "oldest vector task exceeds threshold", Value: s.TaskOldestAgeSec, Threshold: float64(e.QueueOldestAgeSeconds)})
	}
	if s.SearchTotal > 0 {
		rate := float64(s.DegradedTotal) / float64(s.SearchTotal)
		if rate > e.DegradationRateAlert {
			out = append(out, Alert{Code: "degradation_rate", Message: "search degradation rate elevated", Value: rate, Threshold: e.DegradationRateAlert})
		}
	}
	if s.LatencyOverall.P95 > e.SearchP95TargetMS {
		out = append(out, Alert{Code: "search_p95", Message: "search p95 exceeds target", Value: s.LatencyOverall.P95, Threshold: e.SearchP95TargetMS})
	}
	if s.EmbeddingErrorRate > e.ExternalErrorRateAlert {
		out = append(out, Alert{Code: "embedding_error_rate", Message: "external embedding error rate elevated", Value: s.EmbeddingErrorRate, Threshold: e.ExternalErrorRateAlert})
	}
	if s.EstimatedCost > e.CostAlert {
		out = append(out, Alert{Code: "embedding_cost", Message: "estimated external embedding cost exceeded", Value: s.EstimatedCost, Threshold: e.CostAlert})
	}
	if s.RerankTotal > 0 && s.RerankFailureRate > e.RerankFailureRateAlert {
		out = append(out, Alert{Code: "rerank_failure_rate", Message: "rerank fallback rate elevated", Value: s.RerankFailureRate, Threshold: e.RerankFailureRateAlert})
	}
	if s.SearchTotal > 0 && s.ZeroResultRate > e.ZeroResultRateAlert {
		out = append(out, Alert{Code: "zero_result_rate", Message: "zero-result rate elevated", Value: s.ZeroResultRate, Threshold: e.ZeroResultRateAlert})
	}
	if s.SearchTotal > 0 && float64(s.ReSearchTotal)/float64(s.SearchTotal) > e.ReSearchRateAlert {
		out = append(out, Alert{Code: "re_search_rate", Message: "re-search rate elevated", Value: float64(s.ReSearchTotal) / float64(s.SearchTotal), Threshold: e.ReSearchRateAlert})
	}
	return out
}

// RecordRerank records one rerank attempt outcome. Failures never fail search.
func (m *Metrics) RecordRerank(status string, latency time.Duration, cacheHit bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rerankTotal++
	m.rerankByStatus[status]++
	if cacheHit {
		m.rerankCacheHits++
	}
	m.rerankLatencies = appendBoundedFloat(m.rerankLatencies, float64(latency.Microseconds())/1000, 4096)
}

func (m *Metrics) RecordRerankBreaker(state string) {
	m.mu.Lock()
	m.rerankBreaker = state
	m.mu.Unlock()
}

func (m *Metrics) RecordRerankCost(cost float64) {
	if cost <= 0 {
		return
	}
	m.mu.Lock()
	m.rerankCost += cost
	m.cost += cost
	m.mu.Unlock()
}

func (m *Metrics) RecordFeedbackDrop() {
	m.mu.Lock()
	m.feedbackDropped++
	m.mu.Unlock()
}

func (m *Metrics) RecordRoute(route, experimentGroup string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if route != "" {
		m.routeCounts[route]++
	}
	if experimentGroup != "" {
		m.experimentCounts[experimentGroup]++
	}
}

func (m *Metrics) RecordFeedback(event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if event != "" {
		m.feedbackCounts[event]++
	}
}

func (m *Metrics) RecordReSearch() {
	m.mu.Lock()
	m.reSearchTotal++
	m.mu.Unlock()
}

func (m *Metrics) RecordSuggestion() {
	m.mu.Lock()
	m.suggestionTotal++
	m.mu.Unlock()
}

// FillPhase2Metrics adds rerank/route/experiment/feedback summaries to a
// snapshot (kept separate so phase-one callers of Snapshot stay unchanged).
func (m *Metrics) FillPhase2Metrics(s *SearchMetricsSnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.RerankTotal = m.rerankTotal
	s.RerankCacheHits = m.rerankCacheHits
	s.RerankByStatus = copyCounts(m.rerankByStatus)
	ok := m.rerankByStatus[RerankStatusOK]
	if m.rerankTotal > 0 {
		s.RerankFailureRate = float64(m.rerankTotal-ok) / float64(m.rerankTotal)
	}
	s.RerankLatency = summary(m.rerankLatencies)
	s.RerankBreakerState = m.rerankBreaker
	s.RerankCost = m.rerankCost
	s.RouteCounts = copyCounts(m.routeCounts)
	s.ExperimentCounts = copyCounts(m.experimentCounts)
	s.FeedbackCounts = copyCounts(m.feedbackCounts)
	s.FeedbackDropped = m.feedbackDropped
	s.ReSearchTotal = m.reSearchTotal
	s.SuggestionTotal = m.suggestionTotal
	if m.searchTotal > 0 {
		s.ZeroResultRate = float64(m.zeroResults) / float64(m.searchTotal)
	}
}
