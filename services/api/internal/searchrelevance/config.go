// Package searchrelevance contains the deterministic, storage-independent
// pieces of phase-one hybrid search: normalization, embedding validation,
// query-vector caching and protection, RRF fusion, explanations, metrics and
// offline evaluation helpers. Database and authorization integration lives in
// internal/authprivacy so this package never decides visibility.
package searchrelevance

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	RequestModeHybrid  = "hybrid"
	RequestModeLexical = "lexical"

	ModeHybrid          = "hybrid"
	ModeLexicalOnly     = "lexical_only"
	ModeLexicalFallback = "lexical_fallback"
	ModeTrgmFallback    = "trgm_fallback"

	DefaultEmbeddingModel     = "BAAI/bge-m3"
	DefaultEmbeddingDimension = 1024
	DefaultFormatVersion      = "v1"
)

var ErrInvalidConfig = errors.New("invalid search relevance configuration")

// Config is the complete phase-one tunable surface. Zero values are treated as
// "unset" and replaced by the documented defaults; negative values are rejected.
// The global switch is intentionally off by default.
type Config struct {
	Enabled              bool     `json:"enabled,omitempty"`
	WorkerEnabled        bool     `json:"workerEnabled,omitempty"`
	RolloutPercent       int      `json:"rolloutPercent,omitempty"`
	RolloutAccountIDs    []string `json:"rolloutAccountIds,omitempty"`
	EmbeddingModel       string   `json:"embeddingModel,omitempty"`
	EmbeddingDimension   int      `json:"embeddingDimension,omitempty"`
	EmbeddingEndpoint    string   `json:"embeddingEndpoint,omitempty"`
	EmbeddingClient      string   `json:"embeddingClient,omitempty"` // "mock" (default) or "http"
	EmbeddingAPIKeyFile  string   `json:"embeddingApiKeyFile,omitempty"`
	EmbeddingAPIKey      string   `json:"-"`
	EmbeddingTimeoutMS   int      `json:"embeddingTimeoutMs,omitempty"`
	EmbeddingMaxInFlight int      `json:"embeddingMaxInFlight,omitempty"`
	EmbeddingGlobalQPS   int      `json:"embeddingGlobalQps,omitempty"`
	EmbeddingAccountQPS  int      `json:"embeddingAccountQps,omitempty"`
	EmbeddingMaxBatch    int      `json:"embeddingMaxBatch,omitempty"`
	EmbeddingCostPerCall float64  `json:"embeddingCostPerCall,omitempty"`

	FormatVersion         string `json:"formatVersion,omitempty"`
	MaxDocumentCodePoints int    `json:"maxDocumentCodePoints,omitempty"`

	CandidatePool     int     `json:"candidatePool,omitempty"`
	SemanticTopK      int     `json:"semanticTopK,omitempty"`
	MaxCosineDistance float64 `json:"maxCosineDistance,omitempty"`

	RRFK                float64 `json:"rrfK,omitempty"`
	LexicalWeight       float64 `json:"lexicalWeight,omitempty"`
	SemanticWeight      float64 `json:"semanticWeight,omitempty"`
	ExactMatchBoost     float64 `json:"exactMatchBoost,omitempty"`
	TitleExactWeight    float64 `json:"titleExactWeight,omitempty"`
	TitleContainsWeight float64 `json:"titleContainsWeight,omitempty"`
	BodyTagWeight       float64 `json:"bodyTagWeight,omitempty"`
	ParamsVersion       string  `json:"paramsVersion,omitempty"`

	CacheTTLSeconds int    `json:"cacheTtlSeconds,omitempty"`
	CacheCapacity   int    `json:"cacheCapacity,omitempty"`
	CacheNamespace  string `json:"cacheNamespace,omitempty"`

	BreakerFailureThreshold int     `json:"breakerFailureThreshold,omitempty"`
	BreakerWindowSeconds    int     `json:"breakerWindowSeconds,omitempty"`
	BreakerFailureRate      float64 `json:"breakerFailureRate,omitempty"`
	BreakerMinSamples       int     `json:"breakerMinSamples,omitempty"`
	BreakerOpenSeconds      int     `json:"breakerOpenSeconds,omitempty"`

	WorkerLeaseSeconds     int     `json:"workerLeaseSeconds,omitempty"`
	WorkerMaxAttempts      int     `json:"workerMaxAttempts,omitempty"`
	WorkerRetryInitialMS   int     `json:"workerRetryInitialMs,omitempty"`
	WorkerRetryFactor      float64 `json:"workerRetryFactor,omitempty"`
	WorkerRetryJitter      float64 `json:"workerRetryJitter,omitempty"`
	WorkerBatch            int     `json:"workerBatch,omitempty"`
	WorkerIntervalMS       int     `json:"workerIntervalMs,omitempty"`
	VectorLagTargetSeconds int     `json:"vectorLagTargetSeconds,omitempty"`

	SearchP95TargetMS      float64 `json:"searchP95TargetMs,omitempty"`
	DegradationRateAlert   float64 `json:"degradationRateAlert,omitempty"`
	QueueBacklogAlert      int     `json:"queueBacklogAlert,omitempty"`
	QueueOldestAgeSeconds  int     `json:"queueOldestAgeSeconds,omitempty"`
	ExternalErrorRateAlert float64 `json:"externalErrorRateAlert,omitempty"`
	CostAlert              float64 `json:"costAlert,omitempty"`

	TrgmFallbackEnabled bool `json:"trgmFallbackEnabled,omitempty"`
	DisableTrgmFallback bool `json:"disableTrgmFallback,omitempty"`

	// Phase-two query understanding, dictionary, rerank, diversity, feedback
	// and experiment controls. Every feature is opt-in and defaults off so
	// phase-one behavior remains byte-for-byte compatible.
	UnderstandingEnabled  bool    `json:"understandingEnabled,omitempty"`
	DictionaryEnabled     bool    `json:"dictionaryEnabled,omitempty"`
	DictionaryVersion     string  `json:"dictionaryVersion,omitempty"`
	RerankEnabled         bool    `json:"rerankEnabled,omitempty"`
	RerankClient          string  `json:"rerankClient,omitempty"` // "local" (stub) or "http"
	RerankEndpoint        string  `json:"rerankEndpoint,omitempty"`
	RerankModel           string  `json:"rerankModel,omitempty"`
	RerankAPIKeyFile      string  `json:"rerankApiKeyFile,omitempty"`
	RerankAPIKey          string  `json:"-"`
	RerankTimeoutMS       int     `json:"rerankTimeoutMs,omitempty"`
	RerankTopN            int     `json:"rerankTopN,omitempty"`
	RerankScoreScale      float64 `json:"rerankScoreScale,omitempty"`
	RerankCacheTTLSeconds int     `json:"rerankCacheTtlSeconds,omitempty"`
	RerankCacheCapacity   int     `json:"rerankCacheCapacity,omitempty"`
	RerankMaxInFlight     int     `json:"rerankMaxInFlight,omitempty"`
	RerankGlobalQPS       int     `json:"rerankGlobalQps,omitempty"`
	RerankAccountQPS      int     `json:"rerankAccountQps,omitempty"`
	RerankCostPerCall     float64 `json:"rerankCostPerCall,omitempty"`

	DiversityEnabled      bool               `json:"diversityEnabled,omitempty"`
	DiversityTemplateCap  int                `json:"diversityTemplateCap,omitempty"`
	DiversityAuthorCap    int                `json:"diversityAuthorCap,omitempty"`
	TemplatePenalty       float64            `json:"templatePenalty,omitempty"`
	AuthorPenalty         float64            `json:"authorPenalty,omitempty"`
	ClosedStatusPenalty   float64            `json:"closedStatusPenalty,omitempty"`
	FreshnessEnabled      bool               `json:"freshnessEnabled,omitempty"`
	FreshnessHalfLifeHrs  float64            `json:"freshnessHalfLifeHours,omitempty"`
	ChannelFreshnessHours map[string]float64 `json:"channelFreshnessHours,omitempty"`
	FreshnessMinFactor    float64            `json:"freshnessMinFactor,omitempty"`
	FreshnessBucketSecs   int                `json:"freshnessBucketSeconds,omitempty"`

	LongQueryRunes           int     `json:"longQueryRunes,omitempty"`
	ShortQueryRunes          int     `json:"shortQueryRunes,omitempty"`
	MaxExpansions            int     `json:"maxExpansions,omitempty"`
	ExpansionWeight          float64 `json:"expansionWeight,omitempty"`
	TypoWeight               float64 `json:"typoWeight,omitempty"`
	ShortRouteDistanceFactor float64 `json:"shortRouteDistanceFactor,omitempty"`
	GarbageCoverageThreshold float64 `json:"garbageCoverageThreshold,omitempty"`

	FeedbackEnabled               bool     `json:"feedbackEnabled,omitempty"`
	FeedbackRetentionDays         int      `json:"feedbackRetentionDays,omitempty"`
	FeedbackQueueCapacity         int      `json:"feedbackQueueCapacity,omitempty"`
	ExperimentEnabled             bool     `json:"experimentEnabled,omitempty"`
	ExperimentName                string   `json:"experimentName,omitempty"`
	ExperimentTreatmentPercent    int      `json:"experimentTreatmentPercent,omitempty"`
	ExperimentTreatmentAccountIDs []string `json:"experimentTreatmentAccountIds,omitempty"`

	// FreshnessBucketKey is an internal per-request binding value derived from
	// the trusted request time; it is never serialized or configured.
	FreshnessBucketKey int64 `json:"-"`

	RerankFailureRateAlert float64 `json:"rerankFailureRateAlert,omitempty"`
	ZeroResultRateAlert    float64 `json:"zeroResultRateAlert,omitempty"`
	ReSearchRateAlert      float64 `json:"reSearchRateAlert,omitempty"`

	// Phase-three scope extensions. Every capability is opt-in and defaults off
	// so phase-one/two contracts and default responses remain unchanged.
	FiltersEnabled         bool `json:"filtersEnabled,omitempty"`
	FacetsEnabled          bool `json:"facetsEnabled,omitempty"`
	UserSearchEnabled      bool `json:"userSearchEnabled,omitempty"`
	SuggestionsEnabled     bool `json:"suggestionsEnabled,omitempty"`
	FeedbackOpsEnabled     bool `json:"feedbackOpsEnabled,omitempty"`
	CommentSearchEnabled   bool `json:"commentSearchEnabled,omitempty"`
	OCRSearchEnabled       bool `json:"ocrSearchEnabled,omitempty"`
	IndexVersioningEnabled bool `json:"indexVersioningEnabled,omitempty"`

	SuggestionMinCount   int `json:"suggestionMinCount,omitempty"`
	CommentCandidatePool int `json:"commentCandidatePool,omitempty"`
	OCRCandidatePool     int `json:"ocrCandidatePool,omitempty"`

	// Phase-three model/index version evolution (default off).
	ShadowIndexEnabled  bool   `json:"shadowIndexEnabled,omitempty"`
	ShadowIndexVersion  string `json:"shadowIndexVersion,omitempty"`
	ActiveIndexVersion  string `json:"activeIndexVersion,omitempty"`
	IndexBackfillBatch  int    `json:"indexBackfillBatch,omitempty"`
	IndexCleanupEnabled bool   `json:"indexCleanupEnabled,omitempty"`
	ShadowEvalAssetsDir string `json:"shadowEvalAssetsDir,omitempty"`
	// IndexVersion is a runtime-only active version binding value.
	IndexVersion string `json:"-"`

	// Phase-three local OCR adapter. The binary path is optional; values are
	// operator configuration, never secrets or weights. Empty disables real
	// engine execution while deterministic local adapters can still be used in
	// tests.
	OCRBinPath          string  `json:"ocrBinPath,omitempty"`
	OCRTessdataPrefix   string  `json:"ocrTessdataPrefix,omitempty"`
	OCRLanguages        string  `json:"ocrLanguages,omitempty"`
	OCRTimeoutMS        int     `json:"ocrTimeoutMs,omitempty"`
	OCRMaxImageBytes    int     `json:"ocrMaxImageBytes,omitempty"`
	OCRWorkerBatch      int     `json:"ocrWorkerBatch,omitempty"`
	OCRWorkerIntervalMS int     `json:"ocrWorkerIntervalMs,omitempty"`
	OCRMinConfidence    float64 `json:"ocrMinConfidence,omitempty"`
}

// Effective fills documented defaults. It never mutates the receiver.
func (c Config) Effective() Config {
	if c.EmbeddingModel == "" {
		c.EmbeddingModel = DefaultEmbeddingModel
	}
	if c.EmbeddingDimension == 0 {
		c.EmbeddingDimension = DefaultEmbeddingDimension
	}
	if c.EmbeddingClient == "" {
		c.EmbeddingClient = "mock"
	}
	if c.EmbeddingTimeoutMS == 0 {
		c.EmbeddingTimeoutMS = 200
	}
	if c.EmbeddingMaxInFlight == 0 {
		c.EmbeddingMaxInFlight = 32
	}
	if c.EmbeddingGlobalQPS == 0 {
		c.EmbeddingGlobalQPS = 50
	}
	if c.EmbeddingAccountQPS == 0 {
		c.EmbeddingAccountQPS = 10
	}
	if c.EmbeddingMaxBatch == 0 {
		c.EmbeddingMaxBatch = 32
	}
	if c.FormatVersion == "" {
		c.FormatVersion = DefaultFormatVersion
	}
	if c.MaxDocumentCodePoints == 0 {
		c.MaxDocumentCodePoints = 2000
	}
	if c.CandidatePool == 0 {
		c.CandidatePool = 200
	}
	if c.SemanticTopK == 0 {
		c.SemanticTopK = 200
	}
	if c.MaxCosineDistance == 0 {
		c.MaxCosineDistance = 0.55
	}
	if c.RRFK == 0 {
		c.RRFK = 60
	}
	if c.LexicalWeight == 0 {
		c.LexicalWeight = 1
	}
	if c.SemanticWeight == 0 {
		c.SemanticWeight = 1
	}
	if c.ExactMatchBoost == 0 {
		c.ExactMatchBoost = 1
	}
	if c.TitleExactWeight == 0 {
		c.TitleExactWeight = 3
	}
	if c.TitleContainsWeight == 0 {
		c.TitleContainsWeight = 2
	}
	if c.BodyTagWeight == 0 {
		c.BodyTagWeight = 1
	}
	if c.ParamsVersion == "" {
		c.ParamsVersion = "rrf-v1"
	}
	if c.CacheTTLSeconds == 0 {
		c.CacheTTLSeconds = 24 * 3600
	}
	if c.CacheCapacity == 0 {
		c.CacheCapacity = 4096
	}
	if c.CacheNamespace == "" {
		c.CacheNamespace = "default"
	}
	if c.BreakerFailureThreshold == 0 {
		c.BreakerFailureThreshold = 5
	}
	if c.BreakerWindowSeconds == 0 {
		c.BreakerWindowSeconds = 30
	}
	if c.BreakerFailureRate == 0 {
		c.BreakerFailureRate = 0.5
	}
	if c.BreakerMinSamples == 0 {
		c.BreakerMinSamples = 10
	}
	if c.BreakerOpenSeconds == 0 {
		c.BreakerOpenSeconds = 30
	}
	if c.WorkerLeaseSeconds == 0 {
		c.WorkerLeaseSeconds = 300
	}
	if c.WorkerMaxAttempts == 0 {
		c.WorkerMaxAttempts = 5
	}
	if c.WorkerRetryInitialMS == 0 {
		c.WorkerRetryInitialMS = 15000
	}
	if c.WorkerRetryFactor == 0 {
		c.WorkerRetryFactor = 2
	}
	if c.WorkerRetryJitter == 0 {
		c.WorkerRetryJitter = 0.2
	}
	if c.WorkerBatch == 0 {
		// Keep the default tick within the default 10 QPS vector-worker budget;
		// larger explicit batches are safe too (budget rejections are deferred
		// without consuming task attempts).
		c.WorkerBatch = 8
	}
	if c.WorkerIntervalMS == 0 {
		c.WorkerIntervalMS = 1000
	}
	if c.VectorLagTargetSeconds == 0 {
		c.VectorLagTargetSeconds = 30
	}
	if c.SearchP95TargetMS == 0 {
		c.SearchP95TargetMS = 250
	}
	if c.DegradationRateAlert == 0 {
		c.DegradationRateAlert = 0.2
	}
	if c.QueueBacklogAlert == 0 {
		c.QueueBacklogAlert = 1000
	}
	if c.QueueOldestAgeSeconds == 0 {
		c.QueueOldestAgeSeconds = 300
	}
	if c.ExternalErrorRateAlert == 0 {
		c.ExternalErrorRateAlert = 0.1
	}
	if c.CostAlert == 0 {
		c.CostAlert = 100
	}
	if !c.DisableTrgmFallback {
		c.TrgmFallbackEnabled = true
	}
	if c.DictionaryVersion == "" {
		c.DictionaryVersion = DefaultDictionaryVersion
	}
	if c.RerankClient == "" {
		c.RerankClient = "local"
	}
	if c.RerankModel == "" {
		c.RerankModel = "local-cross-encoder-stub-v1"
	}
	if c.RerankTimeoutMS == 0 {
		c.RerankTimeoutMS = 120
	}
	if c.RerankTopN == 0 {
		c.RerankTopN = 80
	}
	if c.RerankScoreScale == 0 {
		c.RerankScoreScale = 0.05
	}
	if c.RerankCacheTTLSeconds == 0 {
		c.RerankCacheTTLSeconds = 3600
	}
	if c.RerankCacheCapacity == 0 {
		c.RerankCacheCapacity = 2048
	}
	if c.RerankMaxInFlight == 0 {
		c.RerankMaxInFlight = 8
	}
	if c.RerankGlobalQPS == 0 {
		c.RerankGlobalQPS = 50
	}
	if c.RerankAccountQPS == 0 {
		c.RerankAccountQPS = 10
	}
	if c.RerankCostPerCall == 0 && c.RerankClient == "http" {
		c.RerankCostPerCall = 0.0005
	}
	if c.FeedbackRetentionDays == 0 {
		c.FeedbackRetentionDays = 30
	}
	if c.FeedbackQueueCapacity == 0 {
		c.FeedbackQueueCapacity = 512
	}
	if c.DiversityTemplateCap == 0 {
		c.DiversityTemplateCap = 2
	}
	if c.DiversityAuthorCap == 0 {
		c.DiversityAuthorCap = 3
	}
	if c.TemplatePenalty == 0 {
		c.TemplatePenalty = 0.65
	}
	if c.AuthorPenalty == 0 {
		c.AuthorPenalty = 0.75
	}
	if c.ClosedStatusPenalty == 0 {
		c.ClosedStatusPenalty = 0.5
	}
	if c.FreshnessHalfLifeHrs == 0 {
		c.FreshnessHalfLifeHrs = 720
	}
	if c.FreshnessMinFactor == 0 {
		c.FreshnessMinFactor = 0.35
	}
	if c.FreshnessBucketSecs == 0 {
		c.FreshnessBucketSecs = 3600
	}
	if c.LongQueryRunes == 0 {
		c.LongQueryRunes = 12
	}
	if c.ShortQueryRunes == 0 {
		c.ShortQueryRunes = 2
	}
	if c.MaxExpansions == 0 {
		c.MaxExpansions = 4
	}
	if c.ExpansionWeight == 0 {
		c.ExpansionWeight = 0.45
	}
	if c.TypoWeight == 0 {
		c.TypoWeight = 0.35
	}
	if c.ShortRouteDistanceFactor == 0 {
		c.ShortRouteDistanceFactor = 0.7
	}
	if c.GarbageCoverageThreshold == 0 {
		c.GarbageCoverageThreshold = 0.15
	}
	if c.ExperimentName == "" {
		c.ExperimentName = "phase2"
	}
	if c.RerankFailureRateAlert == 0 {
		c.RerankFailureRateAlert = 0.2
	}
	if c.ZeroResultRateAlert == 0 {
		c.ZeroResultRateAlert = 0.8
	}
	if c.ReSearchRateAlert == 0 {
		c.ReSearchRateAlert = 0.3
	}
	if c.SuggestionMinCount == 0 {
		c.SuggestionMinCount = 5
	}
	if c.CommentCandidatePool == 0 {
		c.CommentCandidatePool = 200
	}
	if c.OCRCandidatePool == 0 {
		c.OCRCandidatePool = 200
	}
	if c.ShadowIndexVersion == "" {
		c.ShadowIndexVersion = "v1"
	}
	if c.ActiveIndexVersion == "" {
		c.ActiveIndexVersion = "v1"
	}
	if c.IndexBackfillBatch == 0 {
		c.IndexBackfillBatch = 100
	}
	if c.ShadowEvalAssetsDir == "" {
		c.ShadowEvalAssetsDir = "testdata/search-eval-phase2"
	}
	if c.OCRLanguages == "" {
		c.OCRLanguages = "chi_sim+eng"
	}
	if c.OCRTimeoutMS == 0 {
		c.OCRTimeoutMS = 8000
	}
	if c.OCRMaxImageBytes == 0 {
		c.OCRMaxImageBytes = 10 * 1024 * 1024
	}
	if c.OCRWorkerBatch == 0 {
		c.OCRWorkerBatch = 4
	}
	if c.OCRWorkerIntervalMS == 0 {
		c.OCRWorkerIntervalMS = 1500
	}
	return c
}

func (c Config) Validate() error {
	if c.RolloutPercent < 0 || c.RolloutPercent > 100 {
		return fmt.Errorf("%w: rolloutPercent", ErrInvalidConfig)
	}
	e := c.Effective()
	if strings.TrimSpace(e.EmbeddingModel) == "" || len(e.EmbeddingModel) > 256 {
		return fmt.Errorf("%w: embeddingModel", ErrInvalidConfig)
	}
	if e.EmbeddingDimension < 1 || e.EmbeddingDimension > 8192 {
		return fmt.Errorf("%w: embeddingDimension", ErrInvalidConfig)
	}
	if e.EmbeddingClient != "mock" && e.EmbeddingClient != "http" {
		return fmt.Errorf("%w: embeddingClient", ErrInvalidConfig)
	}
	if e.EmbeddingClient == "http" && strings.TrimSpace(e.EmbeddingEndpoint) == "" {
		return fmt.Errorf("%w: embeddingEndpoint", ErrInvalidConfig)
	}
	if e.EmbeddingTimeoutMS < 1 || e.EmbeddingTimeoutMS > 5000 {
		return fmt.Errorf("%w: embeddingTimeoutMs", ErrInvalidConfig)
	}
	if e.EmbeddingMaxInFlight < 1 || e.EmbeddingMaxInFlight > 4096 || e.EmbeddingGlobalQPS < 1 || e.EmbeddingAccountQPS < 1 || e.EmbeddingMaxBatch < 1 || e.EmbeddingMaxBatch > 1024 {
		return fmt.Errorf("%w: embedding limits", ErrInvalidConfig)
	}
	if e.EmbeddingCostPerCall < 0 {
		return fmt.Errorf("%w: embeddingCostPerCall", ErrInvalidConfig)
	}
	if e.FormatVersion == "" || len(e.FormatVersion) > 32 || strings.ContainsAny(e.FormatVersion, "\x00\r\n\t ") {
		return fmt.Errorf("%w: formatVersion", ErrInvalidConfig)
	}
	if e.MaxDocumentCodePoints < 1 || e.MaxDocumentCodePoints > 100000 {
		return fmt.Errorf("%w: maxDocumentCodePoints", ErrInvalidConfig)
	}
	if e.CandidatePool < 1 || e.CandidatePool > 10000 || e.SemanticTopK < 1 || e.SemanticTopK > 10000 {
		return fmt.Errorf("%w: candidate pool", ErrInvalidConfig)
	}
	if e.MaxCosineDistance <= 0 || e.MaxCosineDistance > 2 {
		return fmt.Errorf("%w: maxCosineDistance", ErrInvalidConfig)
	}
	if e.RRFK <= 0 || e.RRFK > 10000 || e.LexicalWeight < 0 || e.SemanticWeight < 0 || e.LexicalWeight+e.SemanticWeight <= 0 || e.ExactMatchBoost < 0 {
		return fmt.Errorf("%w: fusion parameters", ErrInvalidConfig)
	}
	if e.TitleExactWeight < 0 || e.TitleContainsWeight < 0 || e.BodyTagWeight < 0 || e.TitleExactWeight <= 0 {
		return fmt.Errorf("%w: lexical weights", ErrInvalidConfig)
	}
	if e.TitleExactWeight < e.TitleContainsWeight || e.TitleContainsWeight < e.BodyTagWeight {
		// Field hierarchy must preserve exact title > title contains > body/tag.
		return fmt.Errorf("%w: lexical weight hierarchy", ErrInvalidConfig)
	}
	if e.CacheTTLSeconds < 1 || e.CacheTTLSeconds > 7*24*3600 || e.CacheCapacity < 1 || e.CacheCapacity > 1000000 {
		return fmt.Errorf("%w: cache limits", ErrInvalidConfig)
	}
	if e.CacheNamespace == "" || len(e.CacheNamespace) > 128 || strings.ContainsAny(e.CacheNamespace, " \t\r\n:") {
		return fmt.Errorf("%w: cacheNamespace", ErrInvalidConfig)
	}
	if e.BreakerFailureThreshold < 1 || e.BreakerWindowSeconds < 1 || e.BreakerFailureRate <= 0 || e.BreakerFailureRate > 1 || e.BreakerMinSamples < 1 || e.BreakerOpenSeconds < 1 {
		return fmt.Errorf("%w: breaker parameters", ErrInvalidConfig)
	}
	if e.WorkerLeaseSeconds < 1 || e.WorkerMaxAttempts < 1 || e.WorkerRetryInitialMS < 1 || e.WorkerRetryFactor < 1 || e.WorkerRetryJitter < 0 || e.WorkerRetryJitter > 1 || e.WorkerBatch < 1 || e.WorkerBatch > 1000 || e.WorkerIntervalMS < 1 {
		return fmt.Errorf("%w: worker parameters", ErrInvalidConfig)
	}
	if e.SearchP95TargetMS <= 0 || e.DegradationRateAlert <= 0 || e.DegradationRateAlert > 1 || e.QueueBacklogAlert < 1 || e.QueueOldestAgeSeconds < 1 || e.ExternalErrorRateAlert <= 0 || e.ExternalErrorRateAlert > 1 || e.CostAlert < 0 {
		return fmt.Errorf("%w: alert parameters", ErrInvalidConfig)
	}
	if e.RerankClient != "local" && e.RerankClient != "http" {
		return fmt.Errorf("%w: rerankClient", ErrInvalidConfig)
	}
	if e.RerankClient == "http" && strings.TrimSpace(e.RerankEndpoint) == "" {
		return fmt.Errorf("%w: rerankEndpoint", ErrInvalidConfig)
	}
	if len(e.RerankModel) > 128 || strings.ContainsAny(e.RerankModel, "\x00\r\n\t") || e.RerankTimeoutMS < 1 || e.RerankTimeoutMS > 500 || e.RerankTopN < 8 || e.RerankTopN > 100 || e.RerankScoreScale < 0 || e.RerankScoreScale > 1 || e.RerankCacheTTLSeconds < 1 || e.RerankCacheTTLSeconds > 7*24*3600 || e.RerankCacheCapacity < 1 || e.RerankCacheCapacity > 1000000 {
		return fmt.Errorf("%w: rerank parameters", ErrInvalidConfig)
	}
	if e.RerankMaxInFlight < 1 || e.RerankMaxInFlight > 4096 || e.RerankGlobalQPS < 1 || e.RerankGlobalQPS > 100000 || e.RerankAccountQPS < 1 || e.RerankAccountQPS > 100000 || e.RerankCostPerCall < 0 {
		return fmt.Errorf("%w: rerank budget parameters", ErrInvalidConfig)
	}
	if e.FeedbackRetentionDays < 1 || e.FeedbackRetentionDays > 3650 || e.FeedbackQueueCapacity < 1 || e.FeedbackQueueCapacity > 100000 {
		return fmt.Errorf("%w: feedback parameters", ErrInvalidConfig)
	}
	if e.DiversityTemplateCap < 1 || e.DiversityTemplateCap > 50 || e.DiversityAuthorCap < 1 || e.DiversityAuthorCap > 50 || e.TemplatePenalty < 0 || e.TemplatePenalty > 1 || e.AuthorPenalty < 0 || e.AuthorPenalty > 1 || e.ClosedStatusPenalty < 0 || e.ClosedStatusPenalty > 1 || e.FreshnessHalfLifeHrs < 0 || e.FreshnessMinFactor < 0 || e.FreshnessMinFactor > 1 || e.FreshnessBucketSecs < 1 || e.FreshnessBucketSecs > 86400 {
		return fmt.Errorf("%w: diversity/freshness parameters", ErrInvalidConfig)
	}
	for ch, hours := range e.ChannelFreshnessHours {
		if strings.TrimSpace(ch) == "" || len(ch) > 128 || hours < 0 || hours > 24*365*100 {
			return fmt.Errorf("%w: channel freshness", ErrInvalidConfig)
		}
	}
	if e.LongQueryRunes < 1 || e.LongQueryRunes > 100 || e.ShortQueryRunes < 0 || e.ShortQueryRunes > 20 || e.MaxExpansions < 1 || e.MaxExpansions > 16 || e.ExpansionWeight < 0 || e.ExpansionWeight > 1 || e.TypoWeight < 0 || e.TypoWeight > 1 || e.ShortRouteDistanceFactor <= 0 || e.ShortRouteDistanceFactor > 1 || e.GarbageCoverageThreshold < 0 || e.GarbageCoverageThreshold > 1 {
		return fmt.Errorf("%w: understanding parameters", ErrInvalidConfig)
	}
	if e.ExperimentTreatmentPercent < 0 || e.ExperimentTreatmentPercent > 100 || len(e.ExperimentName) > 64 || strings.ContainsAny(e.ExperimentName, "\x00\r\n\t") || e.RerankFailureRateAlert <= 0 || e.RerankFailureRateAlert > 1 || e.ZeroResultRateAlert <= 0 || e.ZeroResultRateAlert > 1 || e.ReSearchRateAlert <= 0 || e.ReSearchRateAlert > 1 {
		return fmt.Errorf("%w: experiment/guardrail parameters", ErrInvalidConfig)
	}
	if e.SuggestionMinCount < 1 || e.SuggestionMinCount > 100000 || e.CommentCandidatePool < 1 || e.CommentCandidatePool > 10000 || e.OCRCandidatePool < 1 || e.OCRCandidatePool > 10000 {
		return fmt.Errorf("%w: phase-three candidate parameters", ErrInvalidConfig)
	}
	if len(e.ShadowIndexVersion) > 64 || strings.ContainsAny(e.ShadowIndexVersion, "\x00\r\n\t ") || len(e.ActiveIndexVersion) > 64 || strings.ContainsAny(e.ActiveIndexVersion, "\x00\r\n\t ") || e.IndexBackfillBatch < 1 || e.IndexBackfillBatch > 10000 || len(e.ShadowEvalAssetsDir) > 512 || strings.ContainsAny(e.ShadowEvalAssetsDir, "\x00\r\n\t") {
		return fmt.Errorf("%w: index versioning parameters", ErrInvalidConfig)
	}
	if len(e.OCRBinPath) > 512 || len(e.OCRTessdataPrefix) > 512 || len(e.OCRLanguages) > 128 || strings.ContainsAny(e.OCRLanguages, "\x00\r\n\t") || e.OCRTimeoutMS < 100 || e.OCRTimeoutMS > 60000 || e.OCRMaxImageBytes < 1024 || e.OCRMaxImageBytes > 64*1024*1024 || e.OCRWorkerBatch < 1 || e.OCRWorkerBatch > 100 || e.OCRWorkerIntervalMS < 100 || e.OCRWorkerIntervalMS > 600000 || e.OCRMinConfidence < 0 || e.OCRMinConfidence > 100 {
		return fmt.Errorf("%w: ocr parameters", ErrInvalidConfig)
	}
	return nil
}

// FusionParamsVersion returns a stable version string covering every parameter
// that can change fused ordering. Cursors bind this value so a config edit
// invalidates continuation instead of silently mixing ranking systems.
func (c Config) FusionParamsVersion() string {
	e := c.Effective()
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|k=%s|lw=%s|sw=%s|boost=%s|lex=%s,%s,%s|pool=%d|semk=%d|dist=%s|fmt=%s|maxcp=%d",
		e.ParamsVersion, strconv.FormatFloat(e.RRFK, 'g', -1, 64),
		strconv.FormatFloat(e.LexicalWeight, 'g', -1, 64), strconv.FormatFloat(e.SemanticWeight, 'g', -1, 64),
		strconv.FormatFloat(e.ExactMatchBoost, 'g', -1, 64),
		strconv.FormatFloat(e.TitleExactWeight, 'g', -1, 64), strconv.FormatFloat(e.TitleContainsWeight, 'g', -1, 64),
		strconv.FormatFloat(e.BodyTagWeight, 'g', -1, 64), e.CandidatePool, e.SemanticTopK,
		strconv.FormatFloat(e.MaxCosineDistance, 'g', -1, 64), e.FormatVersion, e.MaxDocumentCodePoints)
	if e.Phase2RankingActive() {
		_, _ = fmt.Fprintf(h, "|p2=%s", e.Phase2ParamsVersion())
	}
	return e.ParamsVersion + ":" + hex.EncodeToString(h.Sum(nil))[:16]
}

// Phase2RankingActive reports whether any phase-two ranking feature is enabled.
func (c Config) Phase2RankingActive() bool {
	return c.UnderstandingEnabled || c.DictionaryEnabled || c.RerankEnabled || c.DiversityEnabled || c.FreshnessEnabled
}

// Phase2ParamsVersion binds every phase-two parameter that can change ordering
// into a stable short digest. Dictionary version changes invalidate cursors
// explicitly instead of mixing ranking systems mid-session.
func (c Config) Phase2ParamsVersion() string {
	e := c.Effective()
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "u=%v|d=%v|dv=%s|r=%v|rc=%s|rm=%s|rt=%d|rn=%d|rs=%s|div=%v|tc=%d|ac=%d|tp=%s|ap=%s|cp=%s|fr=%v|fh=%s|fm=%s|fb=%d|fbk=%d|long=%d|short=%d|maxe=%d|ew=%s|tw=%s|srf=%s|gct=%s",
		e.UnderstandingEnabled, e.DictionaryEnabled, e.DictionaryVersion,
		e.RerankEnabled, e.RerankClient, e.RerankModel, e.RerankTimeoutMS, e.RerankTopN,
		strconv.FormatFloat(e.RerankScoreScale, 'g', -1, 64),
		e.DiversityEnabled, e.DiversityTemplateCap, e.DiversityAuthorCap, strconv.FormatFloat(e.TemplatePenalty, 'g', -1, 64),
		strconv.FormatFloat(e.AuthorPenalty, 'g', -1, 64), strconv.FormatFloat(e.ClosedStatusPenalty, 'g', -1, 64),
		e.FreshnessEnabled, strconv.FormatFloat(e.FreshnessHalfLifeHrs, 'g', -1, 64),
		strconv.FormatFloat(e.FreshnessMinFactor, 'g', -1, 64), e.FreshnessBucketSecs, e.FreshnessBucketKey,
		e.LongQueryRunes, e.ShortQueryRunes, e.MaxExpansions,
		strconv.FormatFloat(e.ExpansionWeight, 'g', -1, 64), strconv.FormatFloat(e.TypoWeight, 'g', -1, 64),
		strconv.FormatFloat(e.ShortRouteDistanceFactor, 'g', -1, 64),
		strconv.FormatFloat(e.GarbageCoverageThreshold, 'g', -1, 64))
	channels := make([]string, 0, len(e.ChannelFreshnessHours))
	for ch := range e.ChannelFreshnessHours {
		channels = append(channels, ch)
	}
	sort.Strings(channels)
	for _, ch := range channels {
		_, _ = fmt.Fprintf(h, "|c:%s=%s", ch, strconv.FormatFloat(e.ChannelFreshnessHours[ch], 'g', -1, 64))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// SearchBindingDigest binds model, dimension, fusion parameters and index
// revision into one compact cursor field.
func (c Config) SearchBindingDigest(indexRevision int64) string {
	e := c.Effective()
	base := fmt.Sprintf("%s|%s|%d|%d", e.FusionParamsVersion(), e.EmbeddingModel, e.EmbeddingDimension, indexRevision)
	if e.IndexVersion != "" {
		base += "|" + e.IndexVersion
	}
	h := sha256.Sum256([]byte(base))
	return base64.RawURLEncoding.EncodeToString(h[:16])
}

// ValidateForEnvironment additionally rejects the local mock embedding client
// when hybrid search is enabled outside development/test environments.
func (c Config) ValidateForEnvironment(environment string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	e := c.Effective()
	env := strings.ToLower(strings.TrimSpace(environment))
	switch env {
	case "dev", "development", "test", "lab", "local":
		return nil
	}
	if e.EmbeddingClient == "mock" {
		return fmt.Errorf("%w: mock embedding client is not allowed outside development/test", ErrInvalidConfig)
	}
	if e.RerankEnabled && e.RerankClient == "local" {
		return fmt.Errorf("%w: local reranker stub is not allowed outside development/test", ErrInvalidConfig)
	}
	return nil
}

// VectorWorkerActive reports whether vector configuration/worker activity is
// permitted. enabled=false with workerEnabled=false disables configuration,
// enqueueing and worker claims; workerEnabled=true is the explicit prewarm path.
func (c Config) VectorWorkerActive() bool {
	e := c.Effective()
	return e.Enabled || e.WorkerEnabled
}

// ValidateRequestMode checks the optional request field. An empty string means
// the field was omitted and resolves to hybrid (subject to global switch and
// rollout eligibility).
func ValidateRequestMode(mode string) bool {
	return mode == "" || mode == RequestModeHybrid || mode == RequestModeLexical
}

func ResolveRequestMode(explicit string) (string, error) {
	if !ValidateRequestMode(explicit) {
		return "", errors.New("invalid search mode")
	}
	if explicit == "" {
		return RequestModeHybrid, nil
	}
	return explicit, nil
}

// EligibleForHybrid reports whether an account may use hybrid mode. Global
// switch, request mode and this eligibility are applied in that order by
// ResolveHeaderMode.
func EligibleForHybrid(c Config, accountID string) bool {
	e := c.Effective()
	if !e.Enabled {
		return false
	}
	for _, id := range e.RolloutAccountIDs {
		if id == accountID {
			return true
		}
	}
	if e.RolloutPercent >= 100 {
		return true
	}
	if e.RolloutPercent <= 0 || accountID == "" {
		return false
	}
	sum := sha256.Sum256([]byte("HNUHOLE/SEARCH-ROLLOUT/V1\x00" + e.EmbeddingModel + "\x00" + accountID))
	bucket := int(sum[0])<<8 | int(sum[1])
	return bucket%100 < e.RolloutPercent
}

// ResolveHeaderMode applies priority:
// global hard-off > explicit lexical > rollout/account eligibility > hybrid.
func ResolveHeaderMode(c Config, requestMode string, accountID string) string {
	if requestMode == RequestModeLexical {
		return ModeLexicalOnly
	}
	if !c.Effective().Enabled {
		return ModeLexicalOnly
	}
	if !EligibleForHybrid(c, accountID) {
		return ModeLexicalOnly
	}
	return ModeHybrid
}

// IsHybridMode reports whether the header mode uses hybrid fused ranking.
func IsHybridMode(mode string) bool {
	return mode == ModeHybrid || mode == ModeTrgmFallback
}

// IsValidModeHeader validates persisted cursor mode values.
func IsValidModeHeader(mode string) bool {
	switch mode {
	case ModeHybrid, ModeLexicalOnly, ModeLexicalFallback, ModeTrgmFallback:
		return true
	}
	return false
}

func (c Config) EmbeddingTimeout() time.Duration {
	return time.Duration(c.Effective().EmbeddingTimeoutMS) * time.Millisecond
}
func (c Config) CacheTTL() time.Duration {
	return time.Duration(c.Effective().CacheTTLSeconds) * time.Second
}
func (c Config) BreakerWindow() time.Duration {
	return time.Duration(c.Effective().BreakerWindowSeconds) * time.Second
}
func (c Config) BreakerOpen() time.Duration {
	return time.Duration(c.Effective().BreakerOpenSeconds) * time.Second
}
func (c Config) WorkerLease() time.Duration {
	return time.Duration(c.Effective().WorkerLeaseSeconds) * time.Second
}
func (c Config) WorkerRetryInitial() time.Duration {
	return time.Duration(c.Effective().WorkerRetryInitialMS) * time.Millisecond
}
func (c Config) WorkerInterval() time.Duration {
	return time.Duration(c.Effective().WorkerIntervalMS) * time.Millisecond
}
func (c Config) VectorLagTarget() time.Duration {
	return time.Duration(c.Effective().VectorLagTargetSeconds) * time.Second
}

func (c Config) RerankTimeout() time.Duration {
	return time.Duration(c.Effective().RerankTimeoutMS) * time.Millisecond
}
func (c Config) RerankCacheTTL() time.Duration {
	return time.Duration(c.Effective().RerankCacheTTLSeconds) * time.Second
}

// FreshnessAnchor returns the stable bucket-start reference time used for
// freshness decay so scores do not drift within the same cursor-bound bucket.
func (c Config) FreshnessAnchor(at time.Time) time.Time {
	e := c.Effective()
	if e.FreshnessBucketSecs <= 0 {
		return time.Time{}
	}
	key := e.FreshnessBucketKey
	if key == 0 {
		if at.IsZero() {
			return time.Time{}
		}
		key = at.Unix() / int64(e.FreshnessBucketSecs)
	}
	return time.Unix(key*int64(e.FreshnessBucketSecs), 0).UTC()
}
func (c Config) FreshnessBucket() time.Duration {
	return time.Duration(c.Effective().FreshnessBucketSecs) * time.Second
}
