package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/channels"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

var errPostSearchChanged = errors.New("post search candidates or preferences changed")

const postSearchColumnsSQL = `SELECT count(*)=3 FROM pg_attribute
WHERE attrelid='c_posts.posts'::regclass AND NOT attisdropped AND
((attname IN ('edited_title','edited_body') AND atttypid='text'::regtype)
 OR (attname='tags' AND atttypid='text[]'::regtype AND attnotnull))`

func (c *Community) SearchPosts(ctx context.Context, bearer [32]byte, query posts.SearchQuery) (PostResponse, error) {
	keyword, err := posts.NormalizeSearchKeyword(query.Keyword)
	if err != nil {
		return PostResponse{}, err
	}
	query.Keyword = keyword
	if query.PostID != "" {
		if _, err := posts.ParseResourceID(query.PostID); err != nil {
			return PostResponse{}, err
		}
	}
	if query.ChannelID != "" {
		if _, err := posts.ParseResourceID(query.ChannelID); err != nil {
			return PostResponse{}, err
		}
	}
	if query.Sort == "" {
		query.Sort = posts.SearchRelevance
	}
	if query.Sort != posts.SearchRelevance && query.Sort != posts.SearchLatest {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if query.Limit == 0 {
		query.Limit = 20
	}
	if query.Limit < 1 || query.Limit > 50 || query.Cursor != "" && query.RecordHistory {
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
	requestMode, err := searchrelevance.ResolveRequestMode(query.Mode)
	if err != nil {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if !c.PostsEnabled() {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if c.rankings != nil {
		finishForeground := c.rankings.ForegroundStarted()
		defer finishForeground()
	}
	decision, err := c.postCandidateDecision(ctx, c.pool)
	if err != nil {
		return PostResponse{}, err
	}
	token := sha256.Sum256(bearer[:])
	account, generation, err := c.precheckPostSearchSession(ctx, token, decision)
	if err != nil {
		return PostResponse{}, err
	}
	headerMode := searchrelevance.ModeLexicalOnly
	if c.posts != nil && c.posts.search != nil && query.PostID == "" && query.Sort != posts.SearchLatest {
		headerMode = c.posts.search.resolveMode(account.String(), requestMode)
	}
	searchStarted := time.Now()
	// A candidate can disappear between the two queries. Retry outside the
	// Gate once so invalidated rows do not create holes or a false last page.
	for attempt := 0; attempt < 2; attempt++ {
		var prepared preparedPostSearch
		if headerMode == searchrelevance.ModeHybrid {
			prepared, err = c.preparePostSearchHybrid(ctx, account, query, decision.TrustedAt, requestMode)
		} else {
			binding := searchPrepareBinding{mode: searchrelevance.ModeLexicalOnly, requestMode: requestMode}
			if c.posts != nil && c.posts.search != nil {
				binding.bind = true
			}
			prepared, err = c.preparePostSearchBound(ctx, account, query, decision.TrustedAt, binding)
		}
		if err != nil {
			return PostResponse{}, err
		}
		response, err := c.withPostSessionAt(ctx, token, account, decision, &generation, func(tx pgx.Tx, account uuid.UUID, final AuthorizationDecision, _ restriction) (any, error) {
			var page posts.FeedPage
			var finishErr error
			if prepared.hybrid != nil {
				page, finishErr = c.finishPostSearchHybrid(ctx, tx, account, query, prepared, final.TrustedAt)
			} else {
				page, finishErr = c.finishPostSearch(ctx, tx, account, query, prepared, final.TrustedAt)
			}
			if finishErr != nil {
				return nil, finishErr
			}
			if query.RecordHistory {
				if err := recordPostSearchHistory(ctx, tx, account, query.ChannelID, query.Keyword, final.TrustedAt); err != nil {
					return nil, err
				}
			}
			return page, nil
		})
		if response.SearchMode == "" {
			response.SearchMode = prepared.mode
		}
		if err == nil {
			mode := response.SearchMode
			if mode == "" {
				mode = searchrelevance.ModeLexicalOnly
			}
			degraded := prepared.degraded || mode == searchrelevance.ModeLexicalFallback || mode == searchrelevance.ModeTrgmFallback
			reason := prepared.degradedReason
			if degraded && reason == "" {
				if mode == searchrelevance.ModeTrgmFallback {
					reason = "trgm_fallback"
				} else {
					reason = "embedding_fallback"
				}
			}
			lexCount, semCount, fusedCount := prepared.lexCount, prepared.semCount, prepared.fusedCount
			if prepared.hybrid == nil && lexCount == 0 {
				lexCount = len(prepared.candidates)
				fusedCount = len(prepared.candidates)
			}
			latencyMS := float64(time.Since(searchStarted).Microseconds()) / 1000
			zero := false
			resultCount := 0
			if page, ok := response.Value.(posts.FeedPage); ok {
				resultCount = len(page.Items)
				zero = resultCount == 0
				if query.IncludeSuggestion && prepared.suggestion != "" {
					page.Suggestion = prepared.suggestion
					response.Value = page
				}
			}
			searchrelevance.LogSearch(slog.Default(), searchrelevance.SearchLogFields{
				QueryLength: utf8.RuneCountInString(query.Keyword), ModeUsed: mode, Degraded: degraded,
				DegradedReason: reason, EmbCacheHit: prepared.embCacheHit, SingleflightShared: prepared.singleflightShared,
				LexCount: lexCount, SemCount: semCount, FusedCount: fusedCount, LatencyMS: latencyMS,
				EmbeddingMS: prepared.embeddingMS, LexicalMS: prepared.lexicalMS, SemanticMS: prepared.semanticMS,
				FusionMS: prepared.fusionMS, RerankMS: prepared.rerankMS,
				Route: prepared.route, RerankStatus: prepared.rerankStatus, RerankReason: prepared.rerankReason,
				ExperimentGroup: prepared.experimentGroup, ExpansionCount: prepared.expansionCount,
				NegationCount: prepared.negationCount, SuggestionAvailable: prepared.suggestion != "",
			})
			if c.posts != nil && c.posts.search != nil {
				c.posts.search.metrics.RecordSearch(mode, degraded, reason, prepared.embCacheHit, latencyMS, lexCount, semCount, fusedCount, zero)
				if prepared.route != "" || prepared.experimentGroup != "" {
					c.posts.search.metrics.RecordRoute(prepared.route, prepared.experimentGroup)
				}
				if prepared.suggestion != "" {
					c.posts.search.metrics.RecordSuggestion()
				}
				c.recordSearchEventForAccount(account.String(), query, mode, prepared.route, prepared.experimentGroup,
					prepared.rerankStatus, resultCount, zero, query.Cursor != "", latencyMS)
			}
		}
		if !errors.Is(err, errPostSearchChanged) {
			return response, err
		}
	}
	return PostResponse{}, ErrAuthorizationUnavailable
}

// This unlocked read rejects invalid bearers before scanning content. The
// final transaction locks these rows, samples trusted time and checks activity.
func (c *Community) precheckPostSearchSession(ctx context.Context, token [32]byte, decision AuthorizationDecision) (uuid.UUID, int64, error) {
	defer readtiming.Span(ctx, "precheck_session")()
	var account credentialAccount
	var session credentialSession
	err := c.pool.QueryRow(ctx, `SELECT a.account_id,a.state,a.session_generation,r.ban_state,r.ban_ends_at,
	s.session_generation,s.authorization_generation,s.expires_at,s.revoked_at,s.revocation_reason
FROM c_auth.sessions s JOIN c_auth.accounts a USING(account_id)
JOIN c_auth.account_restrictions r USING(account_id)
WHERE s.token_digest=$1`, token[:]).Scan(&account.account, &account.state, &account.generation, &account.ban.state, &account.ban.ends,
		&session.generation, &session.authGeneration, &session.expires, &session.revoked, &session.reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, 0, ErrSessionInvalid
	}
	if err != nil {
		return uuid.Nil, 0, ErrAuthorizationUnavailable
	}
	return account.account, session.generation, session.validate(account, decision)
}

// The first page fixes the channel order by each group's top hit. On continuation
// use that order even if a top hit disappears. Only publication keys and
// ordering metadata leave this query.
const searchCandidatesSQL = `
WITH matched AS (
	SELECT p.post_id, p.channel_id, p.published_at, p.publication_ordinal,
		CASE WHEN NOT $1::boolean THEN 0
			WHEN words.title = words.keyword THEN 3
			WHEN strpos(words.title, words.keyword) > 0 THEN 2
			ELSE 1
		END AS relevance
	FROM c_posts.posts p
	JOIN c_posts.publication_tasks t ON t.post_id = p.post_id
	JOIN c_posts.attempt_contents x ON x.task_id = t.task_id AND x.version = p.published_attempt_version
	CROSS JOIN LATERAL (
		SELECT lower(COALESCE(to_jsonb(p)->>'edited_title',x.title) COLLATE pg_catalog."und-x-icu") AS title,
			lower(COALESCE(to_jsonb(p)->>'edited_body',x.body) COLLATE pg_catalog."und-x-icu") AS body,
			lower($2::text COLLATE pg_catalog."und-x-icu") AS keyword
	) words
	WHERE p.visibility = 'PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
		AND p.publication_ordinal <= $3
		AND ($4::uuid IS NULL OR p.channel_id = $4)
		AND NOT (p.channel_id = ANY($5::uuid[]))
		AND NOT c_posts.accounts_blocked($12,p.owner_account_id)
		AND (strpos(words.title, words.keyword) > 0 OR strpos(words.body, words.keyword) > 0
   OR EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb)) tag WHERE strpos(lower(tag COLLATE pg_catalog."und-x-icu"),words.keyword)>0))
), best AS (
	SELECT DISTINCT ON (channel_id) channel_id, post_id, relevance, published_at, publication_ordinal
	FROM matched
	WHERE $6::uuid[] IS NULL
	ORDER BY channel_id, relevance DESC, published_at DESC, publication_ordinal DESC
), group_order AS (
	SELECT COALESCE($6::uuid[], array_agg(channel_id ORDER BY relevance DESC, published_at DESC, publication_ordinal DESC)) AS channels,
		array_agg(post_id ORDER BY relevance DESC, published_at DESC, publication_ordinal DESC) AS leaders
	FROM best
), ranked AS (
	SELECT m.*, array_position(g.channels, m.channel_id) AS group_position
	FROM matched m CROSS JOIN group_order g
), page AS (
	SELECT *
	FROM ranked
	WHERE group_position IS NOT NULL AND (
		$7::timestamptz IS NULL OR group_position > $8 OR (
			group_position = $8 AND (relevance, published_at, publication_ordinal) < ($9, $7, $10)
		)
	)
	ORDER BY group_position, relevance DESC, published_at DESC, publication_ordinal DESC
	LIMIT $11
)
SELECT p.post_id, p.published_at, p.publication_ordinal, p.group_position, p.relevance, g.channels, g.leaders
FROM page p CROSS JOIN group_order g
ORDER BY p.group_position, p.relevance DESC, p.published_at DESC, p.publication_ordinal DESC`

// Reuse the exact predicates/order/cursor rules while avoiding repeated whole
// post JSON conversion on schemas whose edit and tag columns have been checked.
// These replacements are fixed SQL expressions, never request values.
var typedSearchExpressions = strings.NewReplacer(
	"jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb))", "unnest(p.tags)",
	"COALESCE(to_jsonb(p)->'tags','[]'::jsonb)", "COALESCE(to_jsonb(p.tags),'[]'::jsonb)",
	"to_jsonb(p)->>'edited_title'", "p.edited_title",
	"to_jsonb(p)->>'edited_body'", "p.edited_body",
)

var typedSearchCandidatesSQL = typedSearchExpressions.Replace(searchCandidatesSQL)
var typedProjectSearchCandidatesSQL = typedSearchExpressions.Replace(projectSearchCandidatesSQL)

type searchCandidate struct {
	id          string
	publishedAt time.Time
	ordinal     int64
	group, rank int
}

type preparedPostSearch struct {
	position                                     posts.CursorPosition
	candidates                                   []searchCandidate
	leaders                                      []string
	mode                                         string
	hybrid                                       *preparedHybridSearch
	degraded                                     bool
	degradedReason                               string
	lexCount, semCount, fusedCount               int
	embCacheHit, singleflightShared              bool
	embeddingMS, lexicalMS, semanticMS, fusionMS float64
	suggestion                                   string
	route                                        string
	rerankStatus                                 string
	rerankReason                                 string
	rerankMS                                     float64
	experimentGroup                              string
	negationCount, expansionCount                int
}

type searchPrepareBinding struct {
	mode        string
	requestMode string
	bind        bool
}

type searchVectorSettings struct {
	formatVersion  string
	embeddingModel string
	dimension      int
	maxCodePoints  int
	configured     bool
	indexRevision  int64
	indexVersion   string
	versioned      bool
}

func (c *Community) readSearchVectorSettings(ctx context.Context, tx pgx.Tx) (searchVectorSettings, error) {
	var s searchVectorSettings
	err := tx.QueryRow(ctx, `SELECT s.format_version,s.embedding_model,s.dimension,s.max_code_points,s.configured,
 COALESCE((SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM c_posts.post_search_index_revision_seq),0)
 FROM c_posts.post_search_vector_settings s WHERE s.singleton`).Scan(&s.formatVersion, &s.embeddingModel, &s.dimension, &s.maxCodePoints, &s.configured, &s.indexRevision)
	return s, err
}

func (c *Community) resolveSearchVectorSettings(ctx context.Context, tx pgx.Tx, cfg searchrelevance.Config) (searchVectorSettings, error) {
	if !cfg.IndexVersioningEnabled {
		return c.readSearchVectorSettings(ctx, tx)
	}
	var version, model, format string
	var dim, maxCP int
	var revision int64
	err := tx.QueryRow(ctx, `SELECT version,embedding_model,dimension,format_version,max_code_points,revision
 FROM c_posts.post_search_index_versions WHERE state='active'`).Scan(&version, &model, &dim, &format, &maxCP, &revision)
	if err != nil {
		return searchVectorSettings{}, err
	}
	if version == "v1" {
		s, lerr := c.readSearchVectorSettings(ctx, tx)
		if lerr != nil {
			return s, lerr
		}
		s.indexVersion = "v1"
		return s, nil
	}
	return searchVectorSettings{
		formatVersion: format, embeddingModel: model, dimension: dim, maxCodePoints: maxCP,
		configured: true, indexRevision: revision, indexVersion: version, versioned: true,
	}, nil
}

func (c *Community) currentSearchBindingForConfig(ctx context.Context, tx pgx.Tx, cfg searchrelevance.Config) (string, int64, error) {
	settings, err := c.resolveSearchVectorSettings(ctx, tx, cfg)
	if err != nil {
		return "", 0, err
	}
	cfg.EmbeddingModel = settings.embeddingModel
	cfg.EmbeddingDimension = settings.dimension
	cfg.FormatVersion = settings.formatVersion
	cfg.MaxDocumentCodePoints = settings.maxCodePoints
	if cfg.IndexVersioningEnabled {
		cfg.IndexVersion = settings.indexVersion
	}
	return cfg.SearchBindingDigest(settings.indexRevision), settings.indexRevision, nil
}

func (c *Community) currentSearchBindingAt(ctx context.Context, tx pgx.Tx, account uuid.UUID, at time.Time) (string, int64, error) {
	cfg, _ := c.posts.search.configForAccount(account.String(), at)
	return c.currentSearchBindingForConfig(ctx, tx, cfg)
}

func (c *Community) currentSearchBinding(ctx context.Context, tx pgx.Tx) (string, int64, error) {
	cfg := c.posts.search.effectiveConfig()
	return c.currentSearchBindingForConfig(ctx, tx, cfg)
}

func (c *Community) postSearchContentRevision(ctx context.Context, tx pgx.Tx) (int64, error) {
	// The retained pre-edit schema has no mutable title/body or revision table.
	// Edit-capable schemas must have 0038; missing state remains an error.
	if !c.posts.editEnabled {
		return 0, nil
	}
	var revision int64
	err := tx.QueryRow(ctx, `SELECT revision FROM c_posts.search_content_revision WHERE singleton`).Scan(&revision)
	return revision, err
}

func (c *Community) preparePostSearch(ctx context.Context, account uuid.UUID, query posts.SearchQuery, at time.Time) (preparedPostSearch, error) {
	return c.preparePostSearchBound(ctx, account, query, at, searchPrepareBinding{mode: searchrelevance.ModeLexicalOnly})
}

func (c *Community) preparePostSearchBound(ctx context.Context, account uuid.UUID, query posts.SearchQuery, at time.Time, binding searchPrepareBinding) (preparedPostSearch, error) {
	defer readtiming.Span(ctx, "search_candidates")()
	var prepared preparedPostSearch
	finishBegin := readtiming.Span(ctx, "search_prepare_begin")
	tx, err := begin(ctx, c.pool)
	finishBegin()
	if err != nil {
		return prepared, err
	}
	defer tx.Rollback(ctx)
	useDocumentIndex := false
	useDocumentScan := false
	actualMode := binding.mode
	if actualMode == "" {
		actualMode = searchrelevance.ModeLexicalOnly
	}
	trgmFallback := false
	// A lexical_fallback session (embedding failed) must keep its lexical
	// ranking mode even when the literal document route also degrades to the
	// full scan. Otherwise the cursor would be labelled trgm_fallback and a
	// continuation could be mistaken for a hybrid session and re-enter fusion.
	preserveLexicalFallback := binding.mode == searchrelevance.ModeLexicalFallback
	fallbackAllowed := c.posts.search == nil || c.posts.search.effectiveConfig().TrgmFallbackEnabled
	if c.posts.searchDocuments && query.PostID == "" {
		var ready bool
		stateErr := tx.QueryRow(ctx, `SELECT ready AND normalization_version=pg_collation_actual_version('pg_catalog."und-x-icu"'::regcollation) FROM c_posts.post_search_document_state WHERE singleton`).Scan(&ready)
		if stateErr != nil || !ready {
			if !fallbackAllowed {
				return prepared, ErrAuthorizationUnavailable
			}
			// Literal main path unavailable: fall back to the full literal scan
			// and surface trgm_fallback + an operational warning.
			trgmFallback = true
			if !preserveLexicalFallback {
				actualMode = searchrelevance.ModeTrgmFallback
			}
			prepared.degraded = true
			prepared.degradedReason = "trgm_fallback"
			slog.Warn("post_search_trgm_fallback", "reason", "document_index_unavailable")
		} else {
			if postSearchHasTrigram(query.Keyword) {
				useDocumentIndex, err = c.postSearchIndexSelective(ctx, tx, query.Keyword)
				if err != nil {
					return prepared, err
				}
			}
			useDocumentScan = !useDocumentIndex
			if useDocumentIndex || useDocumentScan {
				// Keyword frequencies differ by orders of magnitude. Reusing a
				// generic rare-word plan for a high-hit query can force expensive
				// bitmap/row lookups; keep this setting local to the prepare tx.
				if _, err := tx.Exec(ctx, `SET LOCAL plan_cache_mode=force_custom_plan`); err != nil {
					return prepared, err
				}
			}
		}
	}
	if err := requirePostSearchChannel(ctx, tx, query.ChannelID); err != nil {
		return prepared, err
	}
	preferences, revision, err := readFeedPreferences(ctx, tx, account)
	if err != nil {
		return prepared, err
	}
	digest := sha256.Sum256([]byte(query.Sort + "\x00" + query.Keyword + "\x00" + query.PostID))
	position := posts.CursorPosition{
		Scope: posts.CursorSearch, AccountID: account.String(), ChannelID: query.ChannelID,
		Limit: query.Limit, FilterRevision: revision,
		SearchKey:     base64.RawURLEncoding.EncodeToString(digest[:]),
		SearchFilters: query.Filters.BindingKey(),
	}
	var groups []string
	var lastAt *time.Time
	contentRevision, err := c.postSearchContentRevision(ctx, tx)
	if err != nil {
		return prepared, err
	}
	prepared.mode = actualMode
	currentBinding := ""
	if binding.bind {
		currentBinding, _, err = c.currentSearchBindingAt(ctx, tx, account, at)
		if err != nil {
			return prepared, err
		}
	}
	if query.Cursor != "" {
		position, err = c.posts.cursors.Decode(query.Cursor, position, at)
		if err != nil {
			return prepared, err
		}
		if position.SearchRevision != contentRevision {
			return prepared, posts.ErrCursorInvalid
		}
		if binding.bind {
			if position.SearchMode == "" {
				// Legacy pre-feature cursors only have lexical ranking; never
				// silently upgrade them to hybrid.
				if binding.mode != searchrelevance.ModeLexicalOnly {
					return prepared, posts.ErrCursorInvalid
				}
				position.SearchMode = searchrelevance.ModeLexicalOnly
				position.SearchRequestMode = binding.requestMode
				position.SearchBinding = currentBinding
			} else {
				if position.SearchRequestMode != binding.requestMode || position.SearchBinding != currentBinding {
					return prepared, posts.ErrCursorInvalid
				}
				if binding.mode == searchrelevance.ModeLexicalOnly {
					switch position.SearchMode {
					case searchrelevance.ModeLexicalOnly:
						prepared.mode = searchrelevance.ModeLexicalOnly
					case searchrelevance.ModeLexicalFallback:
						// A session that degraded on its first page keeps its
						// lexical ranking and header until the cursor expires.
						prepared.mode = searchrelevance.ModeLexicalFallback
					case searchrelevance.ModeTrgmFallback:
						if binding.requestMode != searchrelevance.RequestModeLexical {
							return prepared, posts.ErrCursorInvalid
						}
						prepared.mode = searchrelevance.ModeTrgmFallback
					default:
						return prepared, posts.ErrCursorInvalid
					}
				} else if position.SearchMode != binding.mode {
					return prepared, posts.ErrCursorInvalid
				}
			}
		}
		groups = strings.Split(position.SearchGroups, ",")
		lastAt = &position.LastAt
	} else {
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(publication_ordinal),0) FROM c_posts.posts`).Scan(&position.Ceiling); err != nil {
			return prepared, err
		}
		if binding.bind {
			position.SearchMode = actualMode
			position.SearchRequestMode = binding.requestMode
			position.SearchBinding = currentBinding
		}
	}
	if trgmFallback {
		if preserveLexicalFallback {
			prepared.mode = searchrelevance.ModeLexicalFallback
		} else {
			prepared.mode = searchrelevance.ModeTrgmFallback
		}
		prepared.degraded = true
		prepared.degradedReason = "trgm_fallback"
	}
	position.SearchRevision = contentRevision
	defer readtiming.Span(ctx, "search_candidate_query")()
	baseSQL := searchCandidatesSQL
	if c.posts.typedSearchEnabled {
		baseSQL = typedSearchCandidatesSQL
	}
	if useDocumentIndex {
		baseSQL = indexedDocumentSearchCandidatesSQL
	} else if useDocumentScan {
		baseSQL = documentSearchCandidatesSQL
	}
	args := []any{query.Sort == posts.SearchRelevance, query.Keyword, position.Ceiling,
		nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs), groups, lastAt,
		position.SearchGroup, position.SearchRank, position.LastOrdinal, query.Limit + 1, account}
	if c.posts.hiddenPostsEnabled {
		args = append(args, account)
	}
	postIDParam := 0
	if query.PostID != "" {
		args = append(args, query.PostID)
		postIDParam = len(args)
	}
	filterClause, args := c.appendSearchFilterSQL(query.Filters, args)
	ocrEnabled := c.posts.search != nil && c.posts.search.effectiveConfig().OCRSearchEnabled
	ocrClause := ""
	if ocrEnabled {
		pred := c.ocrMatchPredicate("words.keyword")
		ocrClause = ",words.keyword)>0) OR (" + pred + "))"
	}
	applyCandidateFallback := func(sql string) string {
		sql = injectSearchFilterSQL(sql, "AND NOT c_posts.accounts_blocked($12,p.owner_account_id)", filterClause)
		if ocrEnabled {
			sql = strings.Replace(sql, ",words.keyword)>0))", ocrClause, 1)
		}
		if c.posts.hiddenPostsEnabled {
			sql = strings.Replace(sql, "AND NOT c_posts.accounts_blocked($12,p.owner_account_id)", "AND NOT c_posts.accounts_blocked($12,p.owner_account_id) AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$13 AND hp.post_id=p.post_id AND hp.hidden)", 1)
		}
		if query.PostID != "" {
			sql = strings.Replace(sql, "AND p.publication_ordinal <= $3", fmt.Sprintf("AND p.publication_ordinal <= $3 AND p.post_id=$%d::uuid", postIDParam), 1)
		}
		return sql
	}
	fallbackSQL := searchCandidatesSQL
	if c.posts.typedSearchEnabled {
		fallbackSQL = typedSearchCandidatesSQL
	}
	fallbackSQL = applyCandidateFallback(fallbackSQL)
	candidateSQL := applyCandidateFallback(baseSQL)
	useSavepoint := useDocumentIndex || useDocumentScan
	if useSavepoint {
		if _, err := tx.Exec(ctx, `SAVEPOINT search_document_fallback`); err != nil {
			return prepared, err
		}
	}
	rows, err := tx.Query(ctx, candidateSQL, args...)
	if err != nil && useSavepoint && fallbackAllowed {
		if _, rbErr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT search_document_fallback`); rbErr != nil {
			return prepared, err
		}
		trgmFallback = true
		if preserveLexicalFallback {
			prepared.mode = searchrelevance.ModeLexicalFallback
			if binding.bind {
				position.SearchMode = searchrelevance.ModeLexicalFallback
			}
		} else {
			prepared.mode = searchrelevance.ModeTrgmFallback
			if binding.bind {
				position.SearchMode = searchrelevance.ModeTrgmFallback
			}
		}
		prepared.degraded = true
		prepared.degradedReason = "trgm_fallback"
		slog.Warn("post_search_trgm_fallback", "reason", "document_query_failed")
		candidateSQL = fallbackSQL
		rows, err = tx.Query(ctx, candidateSQL, args...)
	}
	if err != nil {
		return prepared, err
	}
	defer rows.Close()
	prepared.candidates = make([]searchCandidate, 0, query.Limit+1)
	for rows.Next() {
		var hit searchCandidate
		if err := rows.Scan(&hit.id, &hit.publishedAt, &hit.ordinal, &hit.group, &hit.rank, &groups, &prepared.leaders); err != nil {
			return prepared, err
		}
		prepared.candidates = append(prepared.candidates, hit)
	}
	if len(prepared.leaders) > channels.CatalogSize {
		return prepared, ErrAuthorizationUnavailable
	}
	position.SearchGroups = strings.Join(groups, ",")
	prepared.position = position
	return prepared, rows.Err()
}

// The input is bounded by the page, one lookahead, and the complete catalog
// groups. LIMIT keeps the lookup correlated to one indexed post ID at a time.
const projectSearchCandidatesSQL = `
SELECT card.*
FROM unnest($1::uuid[]) WITH ORDINALITY AS candidate(post_id, ord)
JOIN LATERAL (
	SELECT p.post_id, p.channel_id, COALESCE(to_jsonb(p)->>'edited_title',x.title), p.published_at, a.state, i.deleted_at, i.nickname, i.avatar, l.short_code,COALESCE(to_jsonb(p)->'tags','[]'::jsonb)
	FROM c_posts.posts p
	JOIN c_posts.publication_tasks t ON t.post_id = p.post_id
	JOIN c_posts.attempt_contents x ON x.task_id = t.task_id AND x.version = p.published_attempt_version
	JOIN public.community_identities i ON i.identity_id = t.identity_id
	JOIN c_auth.accounts a ON a.account_id = p.owner_account_id
	JOIN c_posts.identity_public_labels l ON l.identity_id = i.identity_id
	WHERE p.post_id = candidate.post_id AND p.visibility = 'PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
		AND ($2::uuid IS NULL OR p.channel_id = $2)
        AND NOT (p.channel_id = ANY($3::uuid[]))
        AND NOT c_posts.accounts_blocked($5,p.owner_account_id)
        AND (strpos(lower(COALESCE(to_jsonb(p)->>'edited_title',x.title) COLLATE pg_catalog."und-x-icu"),lower($4::text COLLATE pg_catalog."und-x-icu"))>0
          OR strpos(lower(COALESCE(to_jsonb(p)->>'edited_body',x.body) COLLATE pg_catalog."und-x-icu"),lower($4::text COLLATE pg_catalog."und-x-icu"))>0
          OR EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb)) tag
             WHERE strpos(lower(tag COLLATE pg_catalog."und-x-icu"),lower($4::text COLLATE pg_catalog."und-x-icu"))>0))
 LIMIT 1
) card ON true
ORDER BY candidate.ord`

func (c *Community) finishPostSearch(ctx context.Context, tx pgx.Tx, account uuid.UUID, query posts.SearchQuery, prepared preparedPostSearch, at time.Time) (posts.FeedPage, error) {
	defer readtiming.Span(ctx, "search_projection")()
	page := posts.FeedPage{Items: make([]posts.PublicPostCard, 0, query.Limit)}
	if err := requirePostSearchChannel(ctx, tx, query.ChannelID); err != nil {
		return page, err
	}
	position := prepared.position
	contentRevision, err := c.postSearchContentRevision(ctx, tx)
	if err != nil {
		return page, err
	}
	if position.SearchRevision != contentRevision {
		if query.Cursor != "" {
			return page, posts.ErrCursorInvalid
		}
		return page, errPostSearchChanged
	}
	if position.SearchMode != "" && c.posts != nil && c.posts.search != nil {
		currentBinding, _, err := c.currentSearchBindingAt(ctx, tx, account, at)
		if err != nil {
			return page, err
		}
		if position.SearchBinding != currentBinding {
			if query.Cursor != "" {
				return page, posts.ErrCursorInvalid
			}
			return page, errPostSearchChanged
		}
	}
	preferences, revision, err := readFeedPreferences(ctx, tx, account)
	if err != nil {
		return page, err
	}
	if query.Cursor != "" {
		if revision != position.FilterRevision || !at.Before(position.ExpiresAt) || position.ExpiresAt.After(at.Add(posts.CursorTTL)) {
			return page, posts.ErrCursorInvalid
		}
	} else if revision != position.FilterRevision {
		return page, errPostSearchChanged
	} else {
		position.ExpiresAt = at.Add(posts.CursorTTL)
	}

	if query.IncludeFacets {
		facets, ferr := c.computeSearchFacets(ctx, tx, account, query, position.Ceiling, preferences)
		if ferr != nil {
			return page, ferr
		}
		page.Facets = facets
	}
	ids := make([]string, 0, len(prepared.candidates)+len(prepared.leaders))
	for _, hit := range prepared.candidates {
		ids = append(ids, hit.id)
	}
	// Even an undisplayed group's leader can affect first-page ordering.
	for _, leader := range prepared.leaders {
		if !slices.Contains(ids, leader) {
			ids = append(ids, leader)
		}
	}
	if len(ids) == 0 {
		return page, nil
	}
	projectionSQL := projectSearchCandidatesSQL
	if c.posts.typedSearchEnabled {
		projectionSQL = typedProjectSearchCandidatesSQL
	}
	if c.posts.search != nil && c.posts.search.effectiveConfig().OCRSearchEnabled {
		pred := c.ocrMatchPredicate(`lower($4::text COLLATE pg_catalog."und-x-icu")`)
		projectionSQL = strings.Replace(projectionSQL, ">0))\n LIMIT 1", ">0) OR ("+pred+"))\n LIMIT 1", 1)
	}
	args := []any{ids, nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs), query.Keyword, account}
	if c.posts.hiddenPostsEnabled {
		projectionSQL = strings.Replace(projectionSQL, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)", "AND NOT c_posts.accounts_blocked($5,p.owner_account_id) AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$6 AND hp.post_id=p.post_id AND hp.hidden)", 1)
		args = append(args, account)
	}
	filterClause, args := c.appendSearchFilterSQL(query.Filters, args)
	projectionSQL = injectSearchFilterSQL(projectionSQL, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)", filterClause)
	rows, err := tx.Query(ctx, projectionSQL, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var card posts.PublicPostCard
		var state, short string
		var deleted *time.Time
		var nickname, avatar *string
		if err := rows.Scan(&card.PostID, &card.ChannelID, &card.Title, &card.PublishedAt, &state, &deleted, &nickname, &avatar, &short, &card.Tags); err != nil {
			return page, err
		}
		if seen == len(ids) || card.PostID != ids[seen] {
			return page, errPostSearchChanged
		}
		if seen < min(len(prepared.candidates), query.Limit) {
			card.Author, err = projectPublicPostAuthor(state, deleted, nickname, avatar, short)
			if err != nil {
				return page, err
			}
			card.PublishedAt = card.PublishedAt.UTC()
			page.Items = append(page.Items, card)
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if seen != len(ids) {
		return page, errPostSearchChanged
	}
	if query.IncludeReasons && len(page.Items) > 0 {
		if err := c.populateLexicalSearchReasons(ctx, tx, query.Keyword, &page); err != nil {
			return page, err
		}
	}
	if len(prepared.candidates) > query.Limit {
		// Keep the checked lookahead for the next page and advance only to
		// the last card actually returned.
		last := prepared.candidates[query.Limit-1]
		position.LastAt, position.LastOrdinal = last.publishedAt, last.ordinal
		position.SearchGroup, position.SearchRank = last.group, last.rank
		cursor, err := c.posts.cursors.Encode(position)
		if err != nil {
			return page, err
		}
		page.NextCursor = &cursor
	}
	return page, nil
}
