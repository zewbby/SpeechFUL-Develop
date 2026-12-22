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
		c.WorkerBatch = 16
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
	if c.Enabled && c.RolloutPercent == 0 && len(c.RolloutAccountIDs) == 0 {
		// An operator who explicitly enables the feature without narrowing the
		// rollout expects it to be active; the default Config still has Enabled=false.
		c.RolloutPercent = 100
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
	return e.ParamsVersion + ":" + hex.EncodeToString(h.Sum(nil))[:16]
}

// SearchBindingDigest binds model, dimension, fusion parameters and index
// revision into one compact cursor field.
func (c Config) SearchBindingDigest(indexRevision int64) string {
	e := c.Effective()
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d", e.FusionParamsVersion(), e.EmbeddingModel, e.EmbeddingDimension, indexRevision)))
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
	if e.Enabled && e.EmbeddingClient == "mock" {
		return fmt.Errorf("%w: mock embedding client is not allowed when search is enabled outside development/test", ErrInvalidConfig)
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
