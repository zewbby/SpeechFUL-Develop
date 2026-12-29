package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postmedia"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// searchServices owns the pure-logic embedding/cache/breaker stack and the
// runtime rollout switch. It never makes visibility or authorization decisions.
type searchServices struct {
	cfg         searchrelevance.Config
	environment string
	embedding   *searchrelevance.EmbeddingService
	cache       searchrelevance.VectorCache
	metrics     *searchrelevance.Metrics

	mu              sync.RWMutex
	enabled         bool
	rolloutPercent  int
	rolloutAccounts map[string]bool

	signMu       sync.RWMutex
	signKey      string
	signRevision int64
	signLoadedAt time.Time
	signSnapshot *searchrelevance.SignIndex

	// Phase-two runtime state.
	dictMu     sync.RWMutex
	dictionary *searchrelevance.Dictionary
	reranker   *searchrelevance.RerankerService

	experimentMu               sync.RWMutex
	experimentEnabled          bool
	experimentRollback         bool
	experimentName             string
	experimentTreatmentPercent int
	experimentAccounts         map[string]bool

	reSearchMu   sync.Mutex
	lastSearches map[string]lastSearchState

	miningMu    sync.Mutex
	miningTerms map[string]miningCandidate

	feedbackCh        chan searchFeedbackEvent
	feedbackPruneMu   sync.Mutex
	lastFeedbackPrune time.Time

	ocrClient postmedia.OCRClient
}

func (c *Community) newSearchServices(ctx context.Context, config PostConfig) (*searchServices, error) {
	e := config.Search.Effective()
	if err := e.Validate(); err != nil {
		return nil, err
	}
	environment := strings.TrimSpace(config.SearchEnvironment)
	if environment == "" {
		switch strings.ToLower(strings.TrimSpace(config.Environment)) {
		case "prod", "production", "stage", "staging":
			environment = strings.ToLower(strings.TrimSpace(config.Environment))
		default:
			environment = "dev"
		}
	}
	if err := e.ValidateForEnvironment(environment); err != nil {
		return nil, err
	}
	client := config.SearchEmbedding
	if client == nil {
		switch e.EmbeddingClient {
		case "http":
			httpClient, err := searchrelevance.NewHTTPEmbeddingClient(searchrelevance.HTTPEmbeddingConfig{
				Endpoint: e.EmbeddingEndpoint, Model: e.EmbeddingModel, Dimension: e.EmbeddingDimension,
				APIKey: e.EmbeddingAPIKey, Timeout: e.EmbeddingTimeout(),
			})
			if err != nil {
				return nil, err
			}
			client = httpClient
		default:
			client = searchrelevance.NewMockEmbeddingClient(e.EmbeddingModel, e.EmbeddingDimension)
		}
	}
	if err := searchrelevance.ValidateClientBinding(client, e); err != nil {
		return nil, err
	}
	// Disabled default (enabled=false, workerEnabled=false) must not configure
	// vector tables, enqueue existing posts or start external work. Operators
	// who want to prewarm vectors set workerEnabled=true explicitly.
	if e.VectorWorkerActive() {
		if err := c.checkPostSearchVectorSchema(ctx); err != nil {
			return nil, err
		}
		if err := c.configurePostSearchVectors(ctx, e); err != nil {
			return nil, err
		}
	}
	cache := config.SearchCache
	if cache == nil {
		cache = searchrelevance.NewCachedVectorCache(nil, searchrelevance.NewLRUVectorCache(e.CacheCapacity))
	}
	metrics := config.SearchMetrics
	if metrics == nil {
		metrics = searchrelevance.NewMetrics()
	}
	phase2Needed := e.Phase2RankingActive() || e.FeedbackEnabled || e.FeedbackOpsEnabled || e.SuggestionsEnabled || e.ExperimentEnabled || e.ExperimentTreatmentPercent > 0 || len(e.ExperimentTreatmentAccountIDs) > 0
	if e.FeedbackOpsEnabled || e.SuggestionsEnabled {
		if err := c.checkPostSearchPhase3OpsSchema(ctx); err != nil {
			return nil, err
		}
	}
	if e.CommentSearchEnabled {
		if err := c.checkPostSearchCommentSchema(ctx); err != nil {
			return nil, err
		}
	}
	var ocrClient postmedia.OCRClient
	if e.IndexVersioningEnabled {
		if err := c.checkPostSearchIndexVersionSchema(ctx); err != nil {
			return nil, err
		}
	}
	if e.OCRSearchEnabled {
		if err := c.checkPostSearchOCRSchema(ctx); err != nil {
			return nil, err
		}
		if config.OCRClient != nil {
			ocrClient = config.OCRClient
		} else {
			client, cerr := postmedia.NewTesseractOCR(e.OCRBinPath, e.OCRTessdataPrefix, e.OCRLanguages, time.Duration(e.OCRTimeoutMS)*time.Millisecond, e.OCRMaxImageBytes)
			if cerr != nil {
				return nil, searchConfigurationInvalid()
			}
			ocrClient = client
		}
	}
	var dict *searchrelevance.Dictionary
	var rerankerSvc *searchrelevance.RerankerService
	if phase2Needed {
		if err := c.checkPostSearchPhase2Schema(ctx); err != nil {
			return nil, err
		}
		var derr error
		dict, derr = c.loadSearchDictionary(ctx)
		if derr != nil {
			return nil, derr
		}
		if e.RerankEnabled {
			rerankKey := e.RerankAPIKey
			if rerankKey == "" && e.RerankAPIKeyFile != "" {
				raw, rerr := readSearchSecretFile(e.RerankAPIKeyFile)
				if rerr != nil {
					return nil, searchConfigurationInvalid()
				}
				rerankKey = strings.TrimSpace(string(raw))
			}
			rerankCfg := e
			rerankCfg.RerankAPIKey = rerankKey
			client, cerr := searchrelevance.NewRerankerForConfig(rerankCfg, rerankKey)
			if cerr != nil {
				return nil, searchConfigurationInvalid()
			}
			rerankerSvc, cerr = searchrelevance.NewRerankerService(rerankCfg, client, metrics)
			if cerr != nil {
				return nil, searchConfigurationInvalid()
			}
		} else {
			rerankerSvc, _ = searchrelevance.NewRerankerService(e, nil, metrics)
		}
	}
	expAccounts := make(map[string]bool, len(e.ExperimentTreatmentAccountIDs))
	for _, id := range e.ExperimentTreatmentAccountIDs {
		expAccounts[id] = true
	}
	service, err := searchrelevance.NewEmbeddingService(e, client, cache, metrics)
	if err != nil {
		return nil, err
	}
	accounts := make(map[string]bool, len(e.RolloutAccountIDs))
	for _, id := range e.RolloutAccountIDs {
		accounts[id] = true
	}
	if dict == nil {
		dict = searchrelevance.DefaultDictionary()
	}
	svc := &searchServices{
		cfg: e, environment: environment, embedding: service, cache: cache, metrics: metrics,
		enabled: e.Enabled, rolloutPercent: e.RolloutPercent, rolloutAccounts: accounts,
		dictionary: dict, reranker: rerankerSvc,
		experimentEnabled: e.ExperimentEnabled, experimentName: e.ExperimentName,
		experimentTreatmentPercent: e.ExperimentTreatmentPercent, experimentAccounts: expAccounts,
		ocrClient: ocrClient,
	}
	if e.FeedbackEnabled || e.FeedbackOpsEnabled || e.SuggestionsEnabled {
		svc.feedbackCh = make(chan searchFeedbackEvent, e.FeedbackQueueCapacity)
		go c.runSearchFeedbackWriter(svc)
	}
	return svc, nil
}

// readSearchSecretFile loads a small secret file that must not be readable by
// group/other users. Secrets are kept in memory only.
func readSearchSecretFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 || info.Mode().Perm()&0o077 != 0 {
		return nil, searchConfigurationInvalid()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, searchConfigurationInvalid()
	}
	return raw, nil
}

// effectiveConfig applies the live rollout state over the startup config.
func (s *searchServices) effectiveConfig() searchrelevance.Config {
	if s == nil {
		return searchrelevance.Config{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	cfg := s.cfg
	cfg.Enabled = s.enabled
	cfg.RolloutPercent = s.rolloutPercent
	ids := make([]string, 0, len(s.rolloutAccounts))
	for id := range s.rolloutAccounts {
		ids = append(ids, id)
	}
	cfg.RolloutAccountIDs = ids
	return cfg
}

func (s *searchServices) resolveMode(accountID, requestMode string) string {
	if s == nil {
		return searchrelevance.ModeLexicalOnly
	}
	return searchrelevance.ResolveHeaderMode(s.effectiveConfig(), requestMode, accountID)
}

// validateRuntimeEnable revalidates the startup environment and the actual
// embedding client before any runtime switch may enable hybrid search. A
// production process started disabled with mock configuration must not be able
// to enable mock embeddings through the admin rollout path.
func (s *searchServices) validateRuntimeEnable(cfg searchrelevance.Config) error {
	if s == nil || s.embedding == nil {
		return ErrAuthorizationUnavailable
	}
	next := cfg.Effective()
	next.Enabled = true
	if err := next.ValidateForEnvironment(s.environment); err != nil {
		return err
	}
	if _, mock := s.embedding.Client().(*searchrelevance.MockEmbeddingClient); mock {
		switch strings.ToLower(strings.TrimSpace(s.environment)) {
		case "dev", "development", "test", "lab", "local":
		default:
			return fmt.Errorf("%w: mock embedding client is not allowed outside development/test", searchrelevance.ErrInvalidConfig)
		}
	}
	return nil
}

func searchConfigurationInvalid() error {
	return postError("SEARCH_CONFIGURATION_INVALID", 400)
}

// ClearSearchQueryCache drops the in-process query-vector cache. It is used by
// deterministic cache-miss measurements and diagnostics.
func (c *Community) ClearSearchQueryCache() {
	if c == nil || c.posts == nil || c.posts.search == nil || c.posts.search.embedding == nil {
		return
	}
	c.posts.search.embedding.ClearCache()
}

// matchesVectorSettings verifies that this process's embedding client matches
// the database task/vector settings. A mismatch must not emit or consume
// vectors under the wrong model/dimension.
func (s *searchServices) matchesVectorSettings(model string, dimension int) bool {
	if s == nil || s.embedding == nil {
		return false
	}
	client := s.embedding.Client()
	return client != nil && client.Model() == model && client.Dimension() == dimension
}

func (s *searchServices) canServeVectorSettings(settings searchVectorSettings) bool {
	if s == nil || s.embedding == nil {
		return false
	}
	client := s.embedding.Client()
	if client == nil {
		return false
	}
	if client.Model() == settings.embeddingModel && client.Dimension() == settings.dimension {
		return true
	}
	_, mock := client.(*searchrelevance.MockEmbeddingClient)
	return mock
}

func (s *searchServices) embeddingServiceForSettings(cfg searchrelevance.Config, settings searchVectorSettings) (*searchrelevance.EmbeddingService, error) {
	if s == nil || s.embedding == nil {
		return nil, ErrAuthorizationUnavailable
	}
	client := s.embedding.Client()
	if client != nil && client.Model() == settings.embeddingModel && client.Dimension() == settings.dimension {
		return s.embedding, nil
	}
	if _, mock := client.(*searchrelevance.MockEmbeddingClient); mock {
		versionCfg := cfg.Effective()
		versionCfg.EmbeddingModel = settings.embeddingModel
		versionCfg.EmbeddingDimension = settings.dimension
		versionCfg.FormatVersion = settings.formatVersion
		versionCfg.MaxDocumentCodePoints = settings.maxCodePoints
		mockClient := searchrelevance.NewMockEmbeddingClient(settings.embeddingModel, settings.dimension)
		return searchrelevance.NewEmbeddingService(versionCfg, mockClient, s.cache, s.metrics)
	}
	return nil, searchrelevance.ErrEmbeddingUpstream
}

// verifySearchVectorsPrewarmed rejects runtime enable when the database vector
// settings were not configured for this exact client/model configuration.
// Callers must prewarm/configure (e.g. startup with enabled/workerEnabled or
// the backfill CLI) before switching a live instance in the admin API; this
// avoids running a potentially long configure transaction inside the C Gate.
func (c *Community) verifySearchVectorsPrewarmed(ctx context.Context, cfg searchrelevance.Config) error {
	settings, err := ReadSearchVectorSettingsPool(ctx, c.pool)
	if err != nil {
		return err
	}
	e := cfg.Effective()
	if !settings.configured || settings.formatVersion != e.FormatVersion || settings.embeddingModel != e.EmbeddingModel ||
		settings.dimension != e.EmbeddingDimension || settings.maxCodePoints != e.MaxDocumentCodePoints ||
		!c.posts.search.matchesVectorSettings(settings.embeddingModel, settings.dimension) {
		return postError("SEARCH_NOT_PREWARMED", 409)
	}
	return nil
}

// SetSearchRuntime updates the global switch/rollout for new searches without
// restart. Ongoing hybrid cursors are invalidated rather than silently
// switching ranking systems (FR-1.5.4/FR-1.7.8).
func (c *Community) SetSearchRuntime(enabled bool, rolloutPercent int, accounts []string) error {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return ErrAuthorizationUnavailable
	}
	if rolloutPercent < 0 || rolloutPercent > 100 {
		return postsInvalidIntent()
	}
	s := c.posts.search
	next := make(map[string]bool, len(accounts))
	for _, id := range accounts {
		if _, err := uuid.Parse(id); err != nil {
			return postsInvalidIntent()
		}
		next[id] = true
	}
	if enabled {
		cfg := s.cfg
		cfg.Enabled = true
		cfg.RolloutPercent = rolloutPercent
		cfg.RolloutAccountIDs = accounts
		if err := s.validateRuntimeEnable(cfg); err != nil {
			return searchConfigurationInvalid()
		}
		if err := c.checkPostSearchVectorSchema(context.Background()); err != nil {
			return err
		}
		if err := c.configurePostSearchVectors(context.Background(), cfg); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.enabled = enabled
	s.rolloutPercent = rolloutPercent
	s.rolloutAccounts = next
	s.mu.Unlock()
	return nil
}

func postsInvalidIntent() error { return posts.ErrInvalidIntent }

// SearchMetricsSnapshot returns the current in-process metrics plus alerts.
func (c *Community) SearchMetricsSnapshot() (searchrelevance.SearchMetricsSnapshot, []searchrelevance.Alert) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return searchrelevance.SearchMetricsSnapshot{}, nil
	}
	s := c.posts.search
	snap := s.metrics.Snapshot()
	return snap, searchrelevance.EvaluateAlerts(s.cfg, snap)
}

// SearchVectorQueueStats reads current task queue counters for metrics/alerts.
func (c *Community) SearchVectorQueueStats(ctx context.Context) (backlog int64, oldestAge time.Duration, dead int64, err error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return 0, 0, 0, nil
	}
	var oldest *time.Time
	err = c.pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE state IN ('pending','processing','retry')),
 COALESCE(min(created_at) FILTER(WHERE state IN ('pending','processing','retry')), now()),
 count(*) FILTER(WHERE state='dead')
 FROM c_posts.post_search_vector_tasks`).Scan(&backlog, &oldest, &dead)
	if err != nil {
		return 0, 0, 0, err
	}
	if oldest != nil {
		oldestAge = time.Since(*oldest)
		if oldestAge < 0 {
			oldestAge = 0
		}
	}
	return backlog, oldestAge, dead, nil
}

// RefreshSearchVectorMetrics updates queue gauges and logs alerts.
func (c *Community) RefreshSearchVectorMetrics(ctx context.Context) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return
	}
	backlog, oldest, dead, err := c.SearchVectorQueueStats(ctx)
	if err != nil {
		return
	}
	c.posts.search.metrics.RecordVectorTaskGauge(backlog, oldest, dead)
	snap := c.posts.search.metrics.Snapshot()
	for _, alert := range searchrelevance.EvaluateAlerts(c.posts.search.cfg, snap) {
		slog.Warn("post_search_alert", "code", alert.Code, "value", alert.Value, "threshold", alert.Threshold)
	}
}

// auditSearchDebug records an admin/operator debug or rollout action without
// storing the raw query keyword.
func (c *Community) auditSearchDebug(ctx context.Context, tx pgx.Tx, actor uuid.UUID, query, action string, detail map[string]any) error {
	if c.posts == nil || c.posts.search == nil {
		return ErrAuthorizationUnavailable
	}
	sum := sha256.Sum256([]byte(searchrelevance.NormalizeQuery(query)))
	raw, err := json.Marshal(detail)
	if err != nil {
		raw = []byte("{}")
	}
	_, err = tx.Exec(ctx, `INSERT INTO c_posts.post_search_debug_audit(actor_account_id,query_sha256,action,detail)
 VALUES($1,$2,$3,$4)`, actor, hex.EncodeToString(sum[:]), action, raw)
	return err
}

var errSearchDebugDenied = postError("MODERATION_FORBIDDEN", 403)

// DebugSearch executes a hybrid/literal diagnostic for an administrator. It
// returns only bounded diagnostic data (no post bodies or raw keywords) and
// writes an audit row. Access requires the existing moderation ADMIN role.
func (c *Community) DebugSearch(ctx context.Context, bearer [32]byte, query posts.SearchQuery, mode string) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	keyword, err := posts.NormalizeSearchKeyword(query.Keyword)
	if err != nil {
		return PostResponse{}, err
	}
	query.Keyword = keyword
	if query.Sort == "" {
		query.Sort = posts.SearchRelevance
	}
	if query.Sort != posts.SearchRelevance && query.Sort != posts.SearchLatest {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if query.Limit == 0 {
		query.Limit = 20
	}
	if query.Limit < 1 || query.Limit > 50 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if normalizedFilters, filterErr := query.Filters.Normalize(); filterErr != nil {
		return PostResponse{}, posts.ErrInvalidIntent
	} else {
		query.Filters = normalizedFilters
	}
	if err := c.validatePhase3SearchOptions(query); err != nil {
		return PostResponse{}, err
	}
	if mode == "" {
		mode = searchrelevance.RequestModeHybrid
	}
	if !searchrelevance.ValidateRequestMode(mode) {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	query.Mode = mode
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, final AuthorizationDecision, _ restriction) (any, error) {
		role, err := moderationRole(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		if role != "ADMIN" {
			return nil, errSearchDebugDenied
		}
		auditAction := "debug_search"
		auditDetail := map[string]any{"mode": mode, "sort": query.Sort, "limit": query.Limit, "filterKey": query.Filters.BindingKey()}
		if query.DebugExport {
			auditAction = "export_diagnostics"
			auditDetail["export"] = true
		}
		if err := c.auditSearchDebug(ctx, tx, account, query.Keyword, auditAction, auditDetail); err != nil {
			return nil, err
		}
		// Lexical debug, sort=latest and postId bypass semantic retrieval and
		// must never call the external embedding client. Hybrid debug only runs
		// for relevance-sorted queries without postId.
		if mode != searchrelevance.RequestModeHybrid || query.Sort != posts.SearchRelevance || query.PostID != "" {
			return c.preparePostSearchLexicalDebug(ctx, tx, account, query, final.TrustedAt)
		}
		prepared, err := c.preparePostSearchHybridDebug(ctx, tx, account, query, final.TrustedAt)
		if err != nil {
			return nil, err
		}
		return prepared, nil
	})
}

// preparePostSearchLexicalDebug runs only the literal path for administrator
// diagnostics and never touches the embedding client.
func (c *Community) preparePostSearchLexicalDebug(ctx context.Context, tx pgx.Tx, account uuid.UUID, query posts.SearchQuery, at time.Time) (any, error) {
	start := time.Now()
	prepared, err := c.preparePostSearchBound(ctx, account, query, at, searchPrepareBinding{mode: searchrelevance.ModeLexicalOnly, requestMode: searchrelevance.RequestModeLexical})
	if err != nil {
		return nil, err
	}
	cfg := c.posts.search.effectiveConfig()
	mode := prepared.mode
	if mode == "" {
		mode = searchrelevance.ModeLexicalOnly
	}
	lexMS := float64(time.Since(start).Microseconds()) / 1000
	debug := &HybridSearchDebug{
		Mode: mode, Degraded: prepared.degraded, Reason: prepared.degradedReason,
		LexCount: len(prepared.candidates), FusedCount: len(prepared.candidates),
		QueryType: "lexical", Filters: searchFiltersDebugMap(query.Filters), FilterKey: query.Filters.BindingKey(),
		Params: map[string]any{
			"rrfK": cfg.RRFK, "lexicalWeight": cfg.LexicalWeight, "semanticWeight": cfg.SemanticWeight,
			"candidatePool": cfg.CandidatePool, "semanticTopK": cfg.SemanticTopK,
			"maxCosineDistance": cfg.MaxCosineDistance, "paramsVersion": cfg.FusionParamsVersion(),
			"route": "lexical", "sort": query.Sort, "postIdFiltered": query.PostID != "",
		},
		StagesMS: map[string]float64{"lexical": lexMS, "embedding": 0, "semantic": 0, "fusion": 0, "rerank": 0},
	}
	for i, hit := range prepared.candidates {
		if i >= query.Limit {
			break
		}
		debug.LexCandidates = append(debug.LexCandidates, HybridDebugCandidate{
			PostID: hit.id, LexRank: i + 1, Group: hit.group, Sources: []string{"literal"},
		})
		debug.FusedCandidates = append(debug.FusedCandidates, HybridDebugCandidate{
			PostID: hit.id, LexRank: i + 1, Group: hit.group, Sources: []string{"literal"},
		})
	}
	if query.DebugExport {
		debug.Exported = true
		debug.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if filteredList, ferr := c.loadDebugFilteredCandidates(ctx, tx, account, query, prepared.position.Ceiling, 20); ferr == nil {
		debug.FilteredCandidates = filteredList
	}
	return debug, nil
}

func (c *Community) SetSearchRuntimeAudited(ctx context.Context, bearer [32]byte, enabled bool, rolloutPercent int, accounts []string) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if rolloutPercent < 0 || rolloutPercent > 100 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		role, err := moderationRole(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		if role != "ADMIN" {
			return nil, errSearchDebugDenied
		}
		s := c.posts.search
		next := make(map[string]bool, len(accounts))
		for _, id := range accounts {
			if _, err := uuid.Parse(id); err != nil {
				return nil, posts.ErrInvalidIntent
			}
			next[id] = true
		}
		if enabled {
			cfg := s.cfg
			cfg.Enabled = true
			cfg.RolloutPercent = rolloutPercent
			cfg.RolloutAccountIDs = accounts
			if err := s.validateRuntimeEnable(cfg); err != nil {
				return nil, searchConfigurationInvalid()
			}
			if err := c.verifySearchVectorsPrewarmed(ctx, cfg); err != nil {
				return nil, err
			}
		}
		if err := c.auditSearchDebug(ctx, tx, account, "", "set_rollout", map[string]any{
			"enabled": enabled, "rolloutPercent": rolloutPercent, "accounts": len(accounts),
		}); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.enabled = enabled
		s.rolloutPercent = rolloutPercent
		s.rolloutAccounts = next
		s.mu.Unlock()
		return map[string]any{"enabled": enabled, "rolloutPercent": rolloutPercent, "accountCount": len(accounts)}, nil
	})
}

// SearchAdminMetrics is the administrator metrics/alerts view.
type SearchAdminMetrics struct {
	Metrics           searchrelevance.SearchMetricsSnapshot `json:"metrics"`
	Alerts            []searchrelevance.Alert               `json:"alerts"`
	QueueBacklog      int64                                 `json:"queueBacklog"`
	QueueOldestAgeSec float64                               `json:"queueOldestAgeSec"`
	DeadTasks         int64                                 `json:"deadTasks"`
	Feedback          SearchFeedbackSummary                 `json:"feedback"`
	ExperimentGroups  map[string]ExperimentGroupMetrics     `json:"experimentGroups,omitempty"`
	Guardrails        map[string]float64                    `json:"guardrails,omitempty"`
}

func (c *Community) ReadSearchAdminMetrics(ctx context.Context, bearer [32]byte) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		role, err := moderationRole(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		if role != "ADMIN" {
			return nil, errSearchDebugDenied
		}
		backlog, oldest, dead, err := c.SearchVectorQueueStats(ctx)
		if err != nil {
			return nil, err
		}
		if err := c.auditSearchDebug(ctx, tx, account, "", "debug_search", map[string]any{"view": "metrics"}); err != nil {
			return nil, err
		}
		snap, alerts := c.SearchMetricsSnapshot()
		feedback, groups := c.readSearchFeedbackSummary(ctx)
		guardrails := map[string]float64{
			"clickRate": feedback.ClickRate, "reSearchRate": feedback.ReSearchRate,
			"zeroResultRate": feedback.ZeroResultRate, "continuationRate": feedback.ContinuationRate,
			"rerankFailureRate": snap.RerankFailureRate, "degradedRate": 0,
			"estimatedCost": snap.EstimatedCost, "rerankCost": snap.RerankCost,
			"feedbackDropped": float64(snap.FeedbackDropped),
		}
		if snap.SearchTotal > 0 {
			guardrails["degradedRate"] = float64(snap.DegradedTotal) / float64(snap.SearchTotal)
		}
		return SearchAdminMetrics{Metrics: snap, Alerts: alerts, QueueBacklog: backlog, QueueOldestAgeSec: oldest.Seconds(), DeadTasks: dead,
			Feedback: feedback, ExperimentGroups: groups, Guardrails: guardrails}, nil
	})
}

func signCacheKey(settings searchVectorSettings) string {
	if settings.versioned {
		return fmt.Sprintf("%s|%s|%s|%d|%d", settings.indexVersion, settings.formatVersion, settings.embeddingModel, settings.dimension, settings.indexRevision)
	}
	return fmt.Sprintf("%s|%s|%d", settings.formatVersion, settings.embeddingModel, settings.dimension)
}

const signIndexRefreshMinInterval = 5 * time.Second

// RefreshSignIndex loads the compact persisted sign codes into memory. It is
// invoked by the background vector worker (and explicit ops warm-up), never by
// the request path, and is keyed by the index revision.
func (c *Community) RefreshSignIndex(ctx context.Context) error {
	return c.refreshSignIndex(ctx, true)
}

// refreshSignIndex loads the compact snapshot. Background worker ticks pass
// force=false so a bulk backfill cannot trigger a full 100k snapshot reload on
// every revision bump; explicit/ops calls force a refresh.
func (c *Community) refreshSignIndex(ctx context.Context, force bool) error {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return nil
	}
	settings, err := c.readResolvedSearchVectorSettingsPool(ctx)
	if err != nil {
		return err
	}
	s := c.posts.search
	key := signCacheKey(settings)
	s.signMu.RLock()
	sameSnapshot := s.signSnapshot != nil && s.signKey == key
	sameRevision := sameSnapshot && s.signRevision == settings.indexRevision
	loadedAt := s.signLoadedAt
	s.signMu.RUnlock()
	if sameRevision {
		return nil
	}
	if sameSnapshot && !force && time.Since(loadedAt) < signIndexRefreshMinInterval {
		return nil
	}
	signSQL := `SELECT e.post_id, e.sign_bits, e.embedding_i8
 FROM c_posts.post_search_embeddings e
 JOIN c_posts.post_search_embedding_state st ON st.post_id=e.post_id AND st.content_hash=e.content_hash
 WHERE e.embedding_model=$1 AND e.dimension=$2 AND st.format_version=$3
 ORDER BY e.post_id`
	signArgs := []any{settings.embeddingModel, settings.dimension, settings.formatVersion}
	if settings.versioned {
		signSQL = `SELECT e.post_id, e.sign_bits, e.embedding_i8
 FROM c_posts.post_search_versioned_embeddings e
 JOIN c_posts.post_search_versioned_embedding_state st ON st.index_version=e.index_version AND st.post_id=e.post_id AND st.content_hash=e.content_hash
 WHERE e.index_version=$1 AND e.embedding_model=$2 AND e.dimension=$3 AND st.format_version=$4
 ORDER BY e.post_id`
		signArgs = []any{settings.indexVersion, settings.embeddingModel, settings.dimension, settings.formatVersion}
	}
	rows, err := c.pool.Query(ctx, signSQL, signArgs...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	var codes [][]byte
	var i8 [][]byte
	for rows.Next() {
		var id string
		var code, coarse []byte
		if err := rows.Scan(&id, &code, &coarse); err != nil {
			return err
		}
		if len(code) != searchrelevance.SignBytesLen {
			continue
		}
		ids = append(ids, id)
		codes = append(codes, code)
		i8 = append(i8, coarse)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	snapshot := searchrelevance.BuildSignIndexWithInt8(ids, codes, i8, settings.dimension)
	s.signMu.Lock()
	s.signKey = key
	s.signRevision = settings.indexRevision
	s.signLoadedAt = time.Now()
	s.signSnapshot = snapshot
	s.signMu.Unlock()
	return nil
}

func (s *searchServices) currentSignSnapshot(settings searchVectorSettings) *searchrelevance.SignIndex {
	key := signCacheKey(settings)
	s.signMu.RLock()
	defer s.signMu.RUnlock()
	if s.signKey == key {
		return s.signSnapshot
	}
	return nil
}

func (s *searchServices) signCandidates(ctx context.Context, tx pgx.Tx, settings searchVectorSettings, qvec []float32, limit int) ([]string, error) {
	if snapshot := s.currentSignSnapshot(settings); snapshot != nil {
		return snapshot.TopIDs(qvec, limit), nil
	}
	// Background snapshot not ready/current: read only compact sign codes (not
	// full vectors) and compute the same Hamming prefilter in-process.
	signSQL := `SELECT e.post_id, e.sign_bits
 FROM c_posts.post_search_embeddings e
 JOIN c_posts.post_search_embedding_state st ON st.post_id=e.post_id AND st.content_hash=e.content_hash
 WHERE e.embedding_model=$1 AND e.dimension=$2 AND st.format_version=$3
 ORDER BY e.post_id`
	signArgs := []any{settings.embeddingModel, settings.dimension, settings.formatVersion}
	if settings.versioned {
		signSQL = `SELECT e.post_id, e.sign_bits
 FROM c_posts.post_search_versioned_embeddings e
 JOIN c_posts.post_search_versioned_embedding_state st ON st.index_version=e.index_version AND st.post_id=e.post_id AND st.content_hash=e.content_hash
 WHERE e.index_version=$1 AND e.embedding_model=$2 AND e.dimension=$3 AND st.format_version=$4
 ORDER BY e.post_id`
		signArgs = []any{settings.indexVersion, settings.embeddingModel, settings.dimension, settings.formatVersion}
	}
	rows, err := tx.Query(ctx, signSQL, signArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	var codes [][]byte
	for rows.Next() {
		var id string
		var code []byte
		if err := rows.Scan(&id, &code); err != nil {
			return nil, err
		}
		if len(code) != searchrelevance.SignBytesLen {
			continue
		}
		ids = append(ids, id)
		codes = append(codes, code)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return searchrelevance.BuildSignIndex(ids, codes).TopIDs(qvec, limit), nil
}
