package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// searchServices owns the pure-logic embedding/cache/breaker stack and the
// runtime rollout switch. It never makes visibility or authorization decisions.
type searchServices struct {
	cfg       searchrelevance.Config
	embedding *searchrelevance.EmbeddingService
	metrics   *searchrelevance.Metrics

	mu              sync.RWMutex
	enabled         bool
	rolloutPercent  int
	rolloutAccounts map[string]bool

	indexMu     sync.Mutex
	indexKey    string
	vectorIndex *searchrelevance.ANNIndex
}

func (c *Community) newSearchServices(ctx context.Context, config PostConfig) (*searchServices, error) {
	e := config.Search.Effective()
	if err := e.Validate(); err != nil {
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
	if err := c.checkPostSearchVectorSchema(ctx); err != nil {
		return nil, err
	}
	if err := c.configurePostSearchVectors(ctx, e); err != nil {
		return nil, err
	}
	cache := config.SearchCache
	if cache == nil {
		cache = searchrelevance.NewCachedVectorCache(nil, searchrelevance.NewLRUVectorCache(e.CacheCapacity))
	}
	metrics := config.SearchMetrics
	if metrics == nil {
		metrics = searchrelevance.NewMetrics()
	}
	service, err := searchrelevance.NewEmbeddingService(e, client, cache, metrics)
	if err != nil {
		return nil, err
	}
	accounts := make(map[string]bool, len(e.RolloutAccountIDs))
	for _, id := range e.RolloutAccountIDs {
		accounts[id] = true
	}
	return &searchServices{
		cfg: e, embedding: service, metrics: metrics,
		enabled: e.Enabled, rolloutPercent: e.RolloutPercent, rolloutAccounts: accounts,
	}, nil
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
	cfg.RolloutAccountIDs = cfg.RolloutAccountIDs[:0]
	for id := range s.rolloutAccounts {
		cfg.RolloutAccountIDs = append(cfg.RolloutAccountIDs, id)
	}
	return cfg
}

func (s *searchServices) resolveMode(accountID, requestMode string) string {
	if s == nil {
		return searchrelevance.ModeLexicalOnly
	}
	return searchrelevance.ResolveHeaderMode(s.effectiveConfig(), requestMode, accountID)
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
	s.mu.Lock()
	s.enabled = enabled
	s.rolloutPercent = rolloutPercent
	s.rolloutAccounts = make(map[string]bool, len(accounts))
	for _, id := range accounts {
		if _, err := uuid.Parse(id); err != nil {
			s.mu.Unlock()
			return postsInvalidIntent()
		}
		s.rolloutAccounts[id] = true
	}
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
	c.posts.search.metrics.RecordVectorTask(backlog, oldest, 0, 0, dead, 0)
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
		if err := c.auditSearchDebug(ctx, tx, account, query.Keyword, "debug_search", map[string]any{
			"mode": mode, "sort": query.Sort, "limit": query.Limit,
		}); err != nil {
			return nil, err
		}
		prepared, err := c.preparePostSearchHybridDebug(ctx, tx, account, query, final.TrustedAt)
		if err != nil {
			return nil, err
		}
		return prepared, nil
	})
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
		if err := c.auditSearchDebug(ctx, tx, account, "", "set_rollout", map[string]any{
			"enabled": enabled, "rolloutPercent": rolloutPercent, "accounts": len(accounts),
		}); err != nil {
			return nil, err
		}
		s := c.posts.search
		s.mu.Lock()
		s.enabled = enabled
		s.rolloutPercent = rolloutPercent
		s.rolloutAccounts = make(map[string]bool, len(accounts))
		for _, id := range accounts {
			if _, err := uuid.Parse(id); err != nil {
				s.mu.Unlock()
				return nil, posts.ErrInvalidIntent
			}
			s.rolloutAccounts[id] = true
		}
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
		return SearchAdminMetrics{Metrics: snap, Alerts: alerts, QueueBacklog: backlog, QueueOldestAgeSec: oldest.Seconds(), DeadTasks: dead}, nil
	})
}

// vectorIndex returns the in-memory LSH index for the current vector settings
// and index revision, rebuilding it lazily when the revision changes. The index
// contains only valid (content_hash/model/dimension/format matched) vectors;
// visibility and account rules are still enforced in SQL and the final Gate.
func (s *searchServices) getVectorIndex(ctx context.Context, tx pgx.Tx, settings searchVectorSettings) (*searchrelevance.ANNIndex, error) {
	if s == nil {
		return nil, nil
	}
	key := fmt.Sprintf("%s|%s|%d|%d", settings.formatVersion, settings.embeddingModel, settings.dimension, settings.indexRevision)
	s.indexMu.Lock()
	if s.indexKey == key && s.vectorIndex != nil {
		idx := s.vectorIndex
		s.indexMu.Unlock()
		return idx, nil
	}
	s.indexMu.Unlock()
	rows, err := tx.Query(ctx, `SELECT e.post_id, e.embedding
 FROM c_posts.post_search_embeddings e
 JOIN c_posts.post_search_embedding_state st ON st.post_id=e.post_id AND st.content_hash=e.content_hash
 WHERE e.embedding_model=$1 AND e.dimension=$2 AND st.format_version=$3`,
		settings.embeddingModel, settings.dimension, settings.formatVersion)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	var vectors [][]float32
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		vec, err := searchrelevance.DecodeVector(raw, settings.dimension)
		if err != nil {
			continue
		}
		ids = append(ids, id)
		vectors = append(vectors, vec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	idx := searchrelevance.BuildANNIndex(ids, vectors)
	s.indexMu.Lock()
	s.indexKey, s.vectorIndex = key, idx
	s.indexMu.Unlock()
	return idx, nil
}
