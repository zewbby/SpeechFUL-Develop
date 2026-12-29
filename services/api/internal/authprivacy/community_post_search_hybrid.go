package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// preparedHybridSearch carries the fused page plus bounded diagnostic data.
// Internal scores never leave the server except through the admin debug view.
type preparedHybridSearch struct {
	mode         string
	requestMode  string
	degraded     bool
	reason       string
	candidates   []searchrelevance.FusedCandidate
	groupOrder   []string
	position     posts.CursorPosition
	lexCount     int
	semCount     int
	fusedCount   int
	embCacheHit  bool
	shared       bool
	embeddingMS  float64
	lexicalMS    float64
	semanticMS   float64
	fusionMS     float64
	trgmFallback bool
	debug        *HybridSearchDebug

	analysis        searchrelevance.QueryAnalysis
	suggestion      string
	route           string
	rerankStatus    string
	rerankReason    string
	rerankMS        float64
	experimentGroup string
	negationCount   int
	expansionCount  int
}

// HybridSearchDebug is the administrator-only diagnostic shape. It contains
// no post body, raw keyword, internal score in public responses, or secrets.
type HybridSearchDebug struct {
	Mode               string                         `json:"mode"`
	Degraded           bool                           `json:"degraded"`
	Reason             string                         `json:"degradedReason,omitempty"`
	LexCount           int                            `json:"lexCount"`
	SemCount           int                            `json:"semCount"`
	FusedCount         int                            `json:"fusedCount"`
	GroupOrder         []string                       `json:"groupOrder,omitempty"`
	Params             map[string]any                 `json:"params"`
	LexCandidates      []HybridDebugCandidate         `json:"lexCandidates,omitempty"`
	SemCandidates      []HybridDebugCandidate         `json:"semCandidates,omitempty"`
	FusedCandidates    []HybridDebugCandidate         `json:"fusedCandidates,omitempty"`
	StagesMS           map[string]float64             `json:"stagesMs"`
	Route              string                         `json:"route,omitempty"`
	RerankStatus       string                         `json:"rerankStatus,omitempty"`
	RerankReason       string                         `json:"rerankReason,omitempty"`
	RerankUsed         bool                           `json:"rerankUsed,omitempty"`
	RerankModel        string                         `json:"rerankModel,omitempty"`
	ExperimentGroup    string                         `json:"experimentGroup,omitempty"`
	NegationCount      int                            `json:"negationCount,omitempty"`
	ExpansionCount     int                            `json:"expansionCount,omitempty"`
	SuggestionEnabled  bool                           `json:"suggestionAvailable,omitempty"`
	QueryType          string                         `json:"queryType,omitempty"`
	Filters            map[string]any                 `json:"filters,omitempty"`
	FilterKey          string                         `json:"filterKey,omitempty"`
	FilteredCandidates []HybridDebugFilteredCandidate `json:"filteredCandidates,omitempty"`
	Exported           bool                           `json:"exported,omitempty"`
	GeneratedAt        string                         `json:"generatedAt,omitempty"`
}

type HybridDebugFilteredCandidate struct {
	PostID  string   `json:"postId"`
	Stage   string   `json:"stage"`
	Reasons []string `json:"reasons"`
}

type HybridDebugCandidate struct {
	PostID      string   `json:"postId"`
	ChannelID   string   `json:"channelId"`
	LexRank     int      `json:"lexRank,omitempty"`
	SemRank     int      `json:"semRank,omitempty"`
	LexScore    float64  `json:"lexScore,omitempty"`
	SemScore    float64  `json:"semScore,omitempty"`
	Distance    float64  `json:"distance,omitempty"`
	FusedScore  float64  `json:"fusedScore,omitempty"`
	Exact       bool     `json:"exact,omitempty"`
	Group       int      `json:"group,omitempty"`
	Supplement  bool     `json:"supplement,omitempty"`
	RerankScore float64  `json:"rerankScore,omitempty"`
	FinalScore  float64  `json:"finalScore,omitempty"`
	Adjustments []string `json:"adjustments,omitempty"`
	Sources     []string `json:"sources,omitempty"`
}

var (
	hybridLiteralCandidatesSQL = `
WITH matched AS (
	SELECT p.post_id, p.channel_id, p.published_at, p.publication_ordinal,
		CASE WHEN words.title = words.keyword THEN $6::float8
			WHEN strpos(words.title, words.keyword) > 0 THEN $7::float8
			ELSE $8::float8
		END AS relevance,
		(words.title = words.keyword) AS title_exact,
		(strpos(words.title, words.keyword) > 0) AS title_match,
		(strpos(words.body, words.keyword) > 0) AS body_match,
		taginfo.tag_match,
		taginfo.tag_exact
	FROM c_posts.posts p
	JOIN c_posts.publication_tasks t ON t.post_id = p.post_id
	JOIN c_posts.attempt_contents x ON x.task_id = t.task_id AND x.version = p.published_attempt_version
	CROSS JOIN LATERAL (
		SELECT lower(COALESCE(to_jsonb(p)->>'edited_title',x.title) COLLATE pg_catalog."und-x-icu") AS title,
			lower(COALESCE(to_jsonb(p)->>'edited_body',x.body) COLLATE pg_catalog."und-x-icu") AS body,
			lower($1::text COLLATE pg_catalog."und-x-icu") AS keyword
	) words
	CROSS JOIN LATERAL (
		SELECT COALESCE(bool_or(strpos(lower(tag COLLATE pg_catalog."und-x-icu"), words.keyword) > 0), false) AS tag_match,
			COALESCE(bool_or(lower(tag COLLATE pg_catalog."und-x-icu") = words.keyword), false) AS tag_exact
		FROM jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb)) tag
	) taginfo
	WHERE p.visibility = 'PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
		AND p.publication_ordinal <= $2
		AND ($3::uuid IS NULL OR p.channel_id = $3)
		AND NOT (p.channel_id = ANY($4::uuid[]))
		AND NOT c_posts.accounts_blocked($5,p.owner_account_id)
		AND (strpos(words.title, words.keyword) > 0 OR strpos(words.body, words.keyword) > 0
			OR taginfo.tag_match)
)
SELECT post_id, channel_id, published_at, publication_ordinal, relevance,
	(title_exact OR tag_exact) AS exact, title_match, tag_match, body_match
FROM matched
ORDER BY relevance DESC, published_at DESC, publication_ordinal DESC, post_id DESC
LIMIT $9`

	hybridTypedLiteralCandidatesSQL = typedSearchExpressions.Replace(hybridLiteralCandidatesSQL)

	// Index candidate variant: exact predicates are still evaluated in the
	// matched CTE; the trigram index only narrows candidate rows.
	hybridDocumentLiteralCandidatesSQL = strings.NewReplacer(
		`FROM c_posts.posts p
	JOIN c_posts.publication_tasks t ON t.post_id = p.post_id
	JOIN c_posts.attempt_contents x ON x.task_id = t.task_id AND x.version = p.published_attempt_version`,
		`FROM c_posts.post_search_documents d JOIN c_posts.posts p ON p.post_id=d.post_id`,
		`lower(COALESCE(to_jsonb(p)->>'edited_title',x.title) COLLATE pg_catalog."und-x-icu")`, `d.title_norm`,
		`lower(COALESCE(to_jsonb(p)->>'edited_body',x.body) COLLATE pg_catalog."und-x-icu")`, `d.body_norm`,
		`lower($1::text COLLATE pg_catalog."und-x-icu")`, `lower($1::text COLLATE pg_catalog."und-x-icu") COLLATE "C"`,
		`AND x.erased_at IS NULL`, `AND d.source_version=p.published_attempt_version AND d.content_revision=COALESCE(p.edit_revision,p.post_id)`,
		`jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb))`, `unnest(d.tags_norm)`,
		`lower(tag COLLATE pg_catalog."und-x-icu")`, `tag`,
	).Replace(hybridLiteralCandidatesSQL)

	hybridDocumentTypedLiteralCandidatesSQL = typedSearchExpressions.Replace(hybridDocumentLiteralCandidatesSQL)

	semanticEmbeddingsSQL = `
SELECT e.post_id, e.embedding
FROM c_posts.post_search_embeddings e
JOIN c_posts.post_search_embedding_state st ON st.post_id=e.post_id AND st.content_hash=e.content_hash
WHERE e.embedding_model=$1 AND e.dimension=$2 AND st.format_version=$3`

	semanticVersionedEmbeddingsSQL = `
SELECT e.post_id, e.embedding
FROM c_posts.post_search_versioned_embeddings e
JOIN c_posts.post_search_versioned_embedding_state st ON st.index_version=e.index_version AND st.post_id=e.post_id AND st.content_hash=e.content_hash
WHERE e.index_version=$1 AND e.embedding_model=$2 AND e.dimension=$3 AND st.format_version=$4`

	semanticEmbeddingsI8ByIDSQL = `
SELECT e.post_id, e.embedding_i8
FROM c_posts.post_search_embeddings e
WHERE e.post_id = ANY($1::uuid[])`

	semanticVersionedEmbeddingsI8ByIDSQL = `
SELECT e.post_id, e.embedding_i8
FROM c_posts.post_search_versioned_embeddings e
WHERE e.index_version=$1 AND e.post_id = ANY($2::uuid[])`

	semanticEmbeddingsI16ByIDSQL = `
SELECT e.post_id, e.embedding_i16
FROM c_posts.post_search_embeddings e
WHERE e.post_id = ANY($1::uuid[])`

	semanticVersionedEmbeddingsI16ByIDSQL = `
SELECT e.post_id, e.embedding_i16
FROM c_posts.post_search_versioned_embeddings e
WHERE e.index_version=$1 AND e.post_id = ANY($2::uuid[])`

	semanticMetadataSQL = `
SELECT p.post_id, p.channel_id, p.published_at, p.publication_ordinal
FROM c_posts.posts p
JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
WHERE p.post_id = ANY($1::uuid[])
	AND p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
	AND p.publication_ordinal <= $2
	AND ($3::uuid IS NULL OR p.channel_id=$3)
	AND NOT (p.channel_id = ANY($4::uuid[]))
	AND NOT c_posts.accounts_blocked($5,p.owner_account_id)`

	projectHybridSearchCandidatesSQL = `
SELECT card.*
FROM unnest($1::uuid[]) WITH ORDINALITY AS candidate(post_id, ord)
JOIN LATERAL (
	SELECT p.post_id, p.channel_id,
		COALESCE(to_jsonb(p)->>'edited_title',x.title) AS title,
		COALESCE(to_jsonb(p)->>'edited_body',x.body) AS body,
		p.published_at, a.state, i.deleted_at, i.nickname, i.avatar, l.short_code,
		COALESCE(to_jsonb(p)->'tags','[]'::jsonb) AS tags,
		(strpos(lower(COALESCE(to_jsonb(p)->>'edited_title',x.title) COLLATE pg_catalog."und-x-icu"),lower($4::text COLLATE pg_catalog."und-x-icu"))>0) AS title_match,
		(strpos(lower(COALESCE(to_jsonb(p)->>'edited_body',x.body) COLLATE pg_catalog."und-x-icu"),lower($4::text COLLATE pg_catalog."und-x-icu"))>0) AS body_match,
		EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb)) tag
			WHERE strpos(lower(tag COLLATE pg_catalog."und-x-icu"),lower($4::text COLLATE pg_catalog."und-x-icu"))>0) AS tag_match
	FROM c_posts.posts p
	JOIN c_posts.publication_tasks t ON t.post_id = p.post_id
	JOIN c_posts.attempt_contents x ON x.task_id = t.task_id AND x.version = p.published_attempt_version
	JOIN public.community_identities i ON i.identity_id = t.identity_id
	JOIN c_auth.accounts a ON a.account_id = p.owner_account_id
	JOIN c_posts.identity_public_labels l ON l.identity_id = i.identity_id
	WHERE p.post_id = candidate.post_id AND p.visibility = 'PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
		AND p.publication_ordinal <= $6
		AND ($2::uuid IS NULL OR p.channel_id = $2)
		AND NOT (p.channel_id = ANY($3::uuid[]))
		AND NOT c_posts.accounts_blocked($5,p.owner_account_id)
	LIMIT 1
) card ON true
ORDER BY candidate.ord`

	projectHybridTypedSearchCandidatesSQL = typedSearchExpressions.Replace(projectHybridSearchCandidatesSQL)
)

func degradeReason(err error) string {
	switch {
	case errors.Is(err, searchrelevance.ErrEmbeddingTimeout):
		return "embedding_timeout"
	case errors.Is(err, searchrelevance.ErrEmbeddingCircuit):
		return "circuit_open"
	case errors.Is(err, searchrelevance.ErrEmbeddingBudget):
		return "budget_exhausted"
	case errors.Is(err, searchrelevance.ErrEmbeddingInvalid), errors.Is(err, searchrelevance.ErrDimension), errors.Is(err, searchrelevance.ErrInvalidVector):
		return "invalid_vector"
	default:
		return "embedding_error"
	}
}

func (c *Community) loadHybridLiteralCandidates(ctx context.Context, tx pgx.Tx, query posts.SearchQuery, account uuid.UUID, ceiling int64, preferences posts.FeedPreferences, cfg searchrelevance.Config) ([]searchrelevance.LiteralCandidate, bool, error) {
	defer readtiming.Span(ctx, "search_candidate_query")()
	sql := hybridLiteralCandidatesSQL
	if c.posts.typedSearchEnabled {
		sql = hybridTypedLiteralCandidatesSQL
	}
	useDocument := false
	trgmFallback := false
	if c.posts.searchDocuments && query.PostID == "" {
		var ready bool
		err := tx.QueryRow(ctx, `SELECT ready AND normalization_version=pg_collation_actual_version('pg_catalog."und-x-icu"'::regcollation) FROM c_posts.post_search_document_state WHERE singleton`).Scan(&ready)
		if err != nil {
			// The document state itself is unavailable: fall back to the full
			// literal scan and flag trgm_fallback instead of failing search.
			trgmFallback = cfg.TrgmFallbackEnabled
			ready = false
		}
		if ready {
			if postSearchHasTrigram(query.Keyword) {
				var selective bool
				selective, err = c.postSearchIndexSelective(ctx, tx, query.Keyword)
				if err != nil {
					return nil, false, err
				}
				useDocument = selective
			}
			if !useDocument {
				// Broad/short keywords use the full normalized document scan;
				// that is the established literal path, not a degraded mode.
				useDocument = true
				trgmFallback = false
			}
		} else if cfg.TrgmFallbackEnabled {
			trgmFallback = true
		}
	}
	baseSQL := hybridLiteralCandidatesSQL
	if c.posts.typedSearchEnabled {
		baseSQL = hybridTypedLiteralCandidatesSQL
	}
	if useDocument {
		if c.posts.typedSearchEnabled {
			sql = hybridDocumentTypedLiteralCandidatesSQL
		} else {
			sql = hybridDocumentLiteralCandidatesSQL
		}
		if postSearchHasTrigram(query.Keyword) {
			// Only selective queries use the trigram index; broad queries scan
			// the normalized documents with the original exact predicates.
			var selective bool
			var err error
			selective, err = c.postSearchIndexSelective(ctx, tx, query.Keyword)
			if err != nil {
				return nil, false, err
			}
			if selective {
				sql = strings.Replace(sql, `AND p.publication_ordinal <= $2`,
					`AND d.search_key LIKE ('%' || encode(convert_to(words.keyword,'UTF8'),'hex') || '%') COLLATE "C"
	AND p.publication_ordinal <= $2`, 1)
			}
		}
	}
	args := []any{query.Keyword, ceiling, nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs),
		account, cfg.TitleExactWeight, cfg.TitleContainsWeight, cfg.BodyTagWeight, cfg.CandidatePool}
	filterClause, args := c.appendSearchFilterSQL(query.Filters, args)
	ocrPredicate := ""
	if cfg.OCRSearchEnabled {
		ocrPredicate = c.ocrMatchPredicate("words.keyword")
	}
	applyHidden := func(statement string) string {
		statement = injectSearchFilterSQL(statement, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)", filterClause)
		if ocrPredicate != "" {
			statement = strings.Replace(statement, "OR taginfo.tag_match)", "OR taginfo.tag_match OR ("+ocrPredicate+"))", 1)
		}
		if c.posts.hiddenPostsEnabled {
			return strings.Replace(statement, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)",
				"AND NOT c_posts.accounts_blocked($5,p.owner_account_id) AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)", 1)
		}
		return statement
	}
	sql = applyHidden(sql)
	fallbackSQL := applyHidden(baseSQL)
	if useDocument {
		if _, err := tx.Exec(ctx, `SAVEPOINT search_hybrid_literal_fallback`); err != nil {
			return nil, false, err
		}
	}
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil && useDocument && cfg.TrgmFallbackEnabled {
		if _, rbErr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT search_hybrid_literal_fallback`); rbErr != nil {
			return nil, false, err
		}
		trgmFallback = true
		sql = fallbackSQL
		rows, err = tx.Query(ctx, sql, args...)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]searchrelevance.LiteralCandidate, 0, cfg.CandidatePool)
	for rows.Next() {
		var item searchrelevance.LiteralCandidate
		var relevance float64
		if err := rows.Scan(&item.PostID, &item.ChannelID, &item.PublishedAt, &item.Ordinal, &relevance,
			&item.Exact, &item.MatchedTitle, &item.MatchedTags, &item.MatchedBody); err != nil {
			return nil, false, err
		}
		item.Relevance = relevance
		item.PublishedAt = item.PublishedAt.UTC()
		if isIdentifierKeyword(query.Keyword) && item.MatchedBody {
			item.Exact = true
		}
		out = append(out, item)
	}
	return out, trgmFallback, rows.Err()
}

func (c *Community) loadHybridLiteralCandidatesFallback(ctx context.Context, tx pgx.Tx, query posts.SearchQuery, account uuid.UUID, ceiling int64, preferences posts.FeedPreferences, cfg searchrelevance.Config) ([]searchrelevance.LiteralCandidate, bool, error) {
	sql := hybridLiteralCandidatesSQL
	if c.posts.typedSearchEnabled {
		sql = hybridTypedLiteralCandidatesSQL
	}
	args := []any{query.Keyword, ceiling, nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs),
		account, cfg.TitleExactWeight, cfg.TitleContainsWeight, cfg.BodyTagWeight, cfg.CandidatePool}
	filterClause, args := c.appendSearchFilterSQL(query.Filters, args)
	sql = injectSearchFilterSQL(sql, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)", filterClause)
	if cfg.OCRSearchEnabled {
		sql = strings.Replace(sql, "OR taginfo.tag_match)", "OR taginfo.tag_match OR ("+c.ocrMatchPredicate("words.keyword")+"))", 1)
	}
	if c.posts.hiddenPostsEnabled {
		sql = strings.Replace(sql, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)",
			"AND NOT c_posts.accounts_blocked($5,p.owner_account_id) AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)", 1)
	}
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]searchrelevance.LiteralCandidate, 0, cfg.CandidatePool)
	for rows.Next() {
		var item searchrelevance.LiteralCandidate
		var relevance float64
		if err := rows.Scan(&item.PostID, &item.ChannelID, &item.PublishedAt, &item.Ordinal, &relevance,
			&item.Exact, &item.MatchedTitle, &item.MatchedTags, &item.MatchedBody); err != nil {
			return nil, false, err
		}
		item.Relevance = relevance
		item.PublishedAt = item.PublishedAt.UTC()
		if isIdentifierKeyword(query.Keyword) && item.MatchedBody {
			item.Exact = true
		}
		out = append(out, item)
	}
	return out, true, rows.Err()
}

func (c *Community) loadSemanticCandidates(ctx context.Context, tx pgx.Tx, account uuid.UUID, query posts.SearchQuery, ceiling int64, preferences posts.FeedPreferences, cfg searchrelevance.Config, settings searchVectorSettings, qvec []float32) ([]searchrelevance.SemanticCandidate, error) {
	defer readtiming.Span(ctx, "search_semantic_candidates")()
	// Small corpora use exact float vector scan; large corpora use the persisted
	// sign-bit Hamming prefilter (background snapshot when current, otherwise a
	// compact sign-code read), then int8 coarse ranking and int16 reranking.
	// Full vectors are never loaded or rebuilt in the request path.
	var small bool
	if snapshot := c.posts.search.currentSignSnapshot(settings); snapshot != nil {
		small = len(snapshot.IDs) <= 4096
	} else if settings.versioned {
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS(
 SELECT 1 FROM (SELECT 1 FROM c_posts.post_search_versioned_embeddings
  WHERE index_version=$1 AND embedding_model=$2 AND dimension=$3 LIMIT 4097) probe OFFSET 4096)`, settings.indexVersion, settings.embeddingModel, settings.dimension).Scan(&small); err != nil {
			return nil, err
		}
	} else if err := tx.QueryRow(ctx, `SELECT NOT EXISTS(
 SELECT 1 FROM (SELECT 1 FROM c_posts.post_search_embeddings
  WHERE embedding_model=$1 AND dimension=$2 LIMIT 4097) probe OFFSET 4096)`, settings.embeddingModel, settings.dimension).Scan(&small); err != nil {
		return nil, err
	}
	if small {
		return c.loadSemanticCandidatesExact(ctx, tx, account, query, ceiling, preferences, cfg, settings, qvec)
	}
	var shortlist []string
	if snapshot := c.posts.search.currentSignSnapshot(settings); snapshot != nil {
		if ids, ok := snapshot.CoarseTopIDs(qvec, searchrelevance.SignPrefilterLimit, searchrelevance.SignRerankShortlist); ok {
			shortlist = ids
		}
	}
	if shortlist == nil {
		ids, err := c.posts.search.signCandidates(ctx, tx, settings, qvec, searchrelevance.SignPrefilterLimit)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, nil
		}
		// Fallback when the background snapshot is unavailable: compact int8
		// payload over the Hamming prefilter candidates.
		i8SQL := semanticEmbeddingsI8ByIDSQL
		i8Args := []any{ids}
		if settings.versioned {
			i8SQL = semanticVersionedEmbeddingsI8ByIDSQL
			i8Args = []any{settings.indexVersion, ids}
		}
		i8Rows, err := tx.Query(ctx, i8SQL, i8Args...)
		if err != nil {
			return nil, err
		}
		type coarse struct {
			id   string
			dist float64
		}
		coarseList := make([]coarse, 0, len(ids))
		for i8Rows.Next() {
			var id string
			var raw []byte
			if err := i8Rows.Scan(&id, &raw); err != nil {
				i8Rows.Close()
				return nil, err
			}
			dist, ok := searchrelevance.CosineDistanceInt8(raw, qvec)
			if !ok {
				continue
			}
			coarseList = append(coarseList, coarse{id, dist})
		}
		if err := i8Rows.Err(); err != nil {
			i8Rows.Close()
			return nil, err
		}
		i8Rows.Close()
		if len(coarseList) == 0 {
			return nil, nil
		}
		sort.SliceStable(coarseList, func(i, j int) bool {
			if coarseList[i].dist != coarseList[j].dist {
				return coarseList[i].dist < coarseList[j].dist
			}
			return coarseList[i].id > coarseList[j].id
		})
		if len(coarseList) > searchrelevance.SignRerankShortlist {
			coarseList = coarseList[:searchrelevance.SignRerankShortlist]
		}
		shortlist = make([]string, len(coarseList))
		for i, item := range coarseList {
			shortlist[i] = item.id
		}
	}
	if len(shortlist) == 0 {
		return nil, nil
	}
	// Stage 2: int16 rerank on the compact payload, then metadata/visibility
	// lookup only for the bounded semantic candidate pool.
	i16SQL := semanticEmbeddingsI16ByIDSQL
	i16Args := []any{shortlist}
	if settings.versioned {
		i16SQL = semanticVersionedEmbeddingsI16ByIDSQL
		i16Args = []any{settings.indexVersion, shortlist}
	}
	rows, err := tx.Query(ctx, i16SQL, i16Args...)
	if err != nil {
		return nil, err
	}
	type reranked struct {
		id   string
		dist float64
	}
	ranked := make([]reranked, 0, len(shortlist))
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		dist, ok := searchrelevance.CosineDistanceInt16(raw, qvec)
		if !ok || dist > cfg.MaxCosineDistance {
			continue
		}
		ranked = append(ranked, reranked{id, dist})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(ranked) == 0 {
		return nil, nil
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].dist != ranked[j].dist {
			return ranked[i].dist < ranked[j].dist
		}
		return ranked[i].id > ranked[j].id
	})
	pool := cfg.SemanticTopK * 2
	if pool < cfg.SemanticTopK {
		pool = cfg.SemanticTopK
	}
	if len(ranked) > pool {
		ranked = ranked[:pool]
	}
	metaIDs := make([]string, len(ranked))
	distByID := make(map[string]float64, len(ranked))
	for i, item := range ranked {
		metaIDs[i] = item.id
		distByID[item.id] = item.dist
	}
	metaSQL := semanticMetadataSQL
	if c.posts.hiddenPostsEnabled {
		metaSQL += " AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)"
	}
	metaArgs := []any{metaIDs, ceiling, nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs), account}
	metaFilterClause, metaArgs := c.appendSearchFilterSQL(query.Filters, metaArgs)
	metaSQL = injectSearchFilterSQL(metaSQL, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)", metaFilterClause)
	metaRows, err := tx.Query(ctx, metaSQL, metaArgs...)
	if err != nil {
		return nil, err
	}
	defer metaRows.Close()
	out := make([]searchrelevance.SemanticCandidate, 0, len(ranked))
	for metaRows.Next() {
		var cand searchrelevance.SemanticCandidate
		if err := metaRows.Scan(&cand.PostID, &cand.ChannelID, &cand.PublishedAt, &cand.Ordinal); err != nil {
			return nil, err
		}
		cand.PublishedAt = cand.PublishedAt.UTC()
		cand.Distance = distByID[cand.PostID]
		out = append(out, cand)
	}
	if err := metaRows.Err(); err != nil {
		return nil, err
	}
	sortSemanticCandidates(out)
	if len(out) > cfg.SemanticTopK {
		out = out[:cfg.SemanticTopK]
	}
	return out, nil
}

// loadSemanticCandidatesExact scans float32 embeddings for small corpora where
// the ANN recall tradeoff is unnecessary.
func (c *Community) loadSemanticCandidatesExact(ctx context.Context, tx pgx.Tx, account uuid.UUID, query posts.SearchQuery, ceiling int64, preferences posts.FeedPreferences, cfg searchrelevance.Config, settings searchVectorSettings, qvec []float32) ([]searchrelevance.SemanticCandidate, error) {
	exactSQL := semanticEmbeddingsSQL
	exactArgs := []any{settings.embeddingModel, settings.dimension, settings.formatVersion}
	if settings.versioned {
		exactSQL = semanticVersionedEmbeddingsSQL
		exactArgs = []any{settings.indexVersion, settings.embeddingModel, settings.dimension, settings.formatVersion}
	}
	rows, err := tx.Query(ctx, exactSQL, exactArgs...)
	if err != nil {
		return nil, err
	}
	type scored struct {
		id   string
		dist float64
	}
	candidates := make([]scored, 0, 256)
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		dist, ok := searchrelevance.CosineDistanceRaw(raw, qvec)
		if !ok || dist > cfg.MaxCosineDistance {
			continue
		}
		candidates = append(candidates, scored{id, dist})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(candidates) == 0 {
		return nil, nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].dist != candidates[j].dist {
			return candidates[i].dist < candidates[j].dist
		}
		return candidates[i].id > candidates[j].id
	})
	pool := cfg.SemanticTopK * 2
	if pool < cfg.SemanticTopK {
		pool = cfg.SemanticTopK
	}
	if len(candidates) > pool {
		candidates = candidates[:pool]
	}
	ids := make([]string, len(candidates))
	distByID := make(map[string]float64, len(candidates))
	for i, c := range candidates {
		ids[i] = c.id
		distByID[c.id] = c.dist
	}
	metaSQL := semanticMetadataSQL
	if c.posts.hiddenPostsEnabled {
		metaSQL += " AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)"
	}
	metaArgs := []any{ids, ceiling, nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs), account}
	metaFilterClause, metaArgs := c.appendSearchFilterSQL(query.Filters, metaArgs)
	metaSQL = injectSearchFilterSQL(metaSQL, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)", metaFilterClause)
	metaRows, err := tx.Query(ctx, metaSQL, metaArgs...)
	if err != nil {
		return nil, err
	}
	defer metaRows.Close()
	out := make([]searchrelevance.SemanticCandidate, 0, len(candidates))
	for metaRows.Next() {
		var cand searchrelevance.SemanticCandidate
		if err := metaRows.Scan(&cand.PostID, &cand.ChannelID, &cand.PublishedAt, &cand.Ordinal); err != nil {
			return nil, err
		}
		cand.PublishedAt = cand.PublishedAt.UTC()
		cand.Distance = distByID[cand.PostID]
		out = append(out, cand)
	}
	if err := metaRows.Err(); err != nil {
		return nil, err
	}
	sortSemanticCandidates(out)
	if len(out) > cfg.SemanticTopK {
		out = out[:cfg.SemanticTopK]
	}
	return out, nil
}
func sortSemanticCandidates(c []searchrelevance.SemanticCandidate) {
	// Keep the same deterministic tie order as fusion.
	for i := 1; i < len(c); i++ {
		for j := i; j > 0; j-- {
			a, b := c[j-1], c[j]
			swap := false
			if a.Distance != b.Distance {
				swap = a.Distance > b.Distance
			} else if !a.PublishedAt.Equal(b.PublishedAt) {
				swap = a.PublishedAt.Before(b.PublishedAt)
			} else if a.Ordinal != b.Ordinal {
				swap = a.Ordinal < b.Ordinal
			} else {
				swap = a.PostID < b.PostID
			}
			if !swap {
				break
			}
			c[j-1], c[j] = c[j], c[j-1]
		}
	}
}

func (c *Community) preparePostSearchHybrid(ctx context.Context, account uuid.UUID, query posts.SearchQuery, at time.Time, requestMode string) (preparedPostSearch, error) {
	defer readtiming.Span(ctx, "search_candidates")()
	var prepared preparedPostSearch
	start := time.Now()
	tx, err := begin(ctx, c.pool)
	if err != nil {
		return prepared, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL plan_cache_mode=force_custom_plan`); err != nil {
		return prepared, err
	}
	cfg, experimentGroup := c.posts.search.configForAccount(account.String(), at)
	settings, err := c.resolveSearchVectorSettings(ctx, tx, cfg)
	if err != nil {
		return prepared, err
	}
	cfg.EmbeddingModel, cfg.EmbeddingDimension = settings.embeddingModel, settings.dimension
	cfg.FormatVersion, cfg.MaxDocumentCodePoints = settings.formatVersion, settings.maxCodePoints
	if cfg.IndexVersioningEnabled {
		cfg.IndexVersion = settings.indexVersion
	}
	phase2Active := cfg.Phase2RankingActive()
	if !c.posts.search.canServeVectorSettings(settings) {
		_ = tx.Rollback(ctx)
		fallback, ferr := c.preparePostSearchBound(ctx, account, query, at, searchPrepareBinding{mode: searchrelevance.ModeLexicalFallback, requestMode: requestMode, bind: true})
		if ferr != nil {
			return fallback, ferr
		}
		fallback.degraded = true
		fallback.degradedReason = "embedding_config_mismatch"
		fallback.experimentGroup = experimentGroup
		return fallback, nil
	}
	embSvc, embSvcErr := c.posts.search.embeddingServiceForSettings(cfg, settings)
	if embSvcErr != nil {
		_ = tx.Rollback(ctx)
		fallback, ferr := c.preparePostSearchBound(ctx, account, query, at, searchPrepareBinding{mode: searchrelevance.ModeLexicalFallback, requestMode: requestMode, bind: true})
		if ferr != nil {
			return fallback, ferr
		}
		fallback.degraded = true
		fallback.degradedReason = "embedding_config_mismatch"
		fallback.experimentGroup = experimentGroup
		return fallback, nil
	}
	currentBinding := cfg.SearchBindingDigest(settings.indexRevision)
	if err := requirePostSearchChannel(ctx, tx, query.ChannelID); err != nil {
		return prepared, err
	}
	preferences, revision, err := readFeedPreferences(ctx, tx, account)
	if err != nil {
		return prepared, err
	}
	contentRevision, err := c.postSearchContentRevision(ctx, tx)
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
	var boundary *searchrelevance.PageBoundary
	if query.Cursor != "" {
		position, err = c.posts.cursors.Decode(query.Cursor, position, at)
		if err != nil {
			return prepared, err
		}
		if position.SearchRevision != contentRevision {
			return prepared, posts.ErrCursorInvalid
		}
		if position.SearchMode == "" {
			// Legacy cursor predates hybrid ranking; do not silently change it.
			return prepared, posts.ErrCursorInvalid
		}
		if position.SearchRequestMode != requestMode || position.SearchBinding != currentBinding {
			return prepared, posts.ErrCursorInvalid
		}
		if position.SearchMode == searchrelevance.ModeLexicalOnly || position.SearchMode == searchrelevance.ModeLexicalFallback {
			_ = tx.Rollback(ctx)
			return c.preparePostSearchBound(ctx, account, query, at, searchPrepareBinding{mode: position.SearchMode, requestMode: requestMode, bind: true})
		}
		if position.SearchMode != searchrelevance.ModeHybrid && position.SearchMode != searchrelevance.ModeTrgmFallback {
			return prepared, posts.ErrCursorInvalid
		}
		groups = strings.Split(position.SearchGroups, ",")
		boundary = &searchrelevance.PageBoundary{
			Group: position.SearchGroup, FusedScore: position.SearchScore,
			PublishedAt: position.LastAt, Ordinal: position.LastOrdinal, PostID: position.SearchLastID,
		}
	} else {
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(publication_ordinal),0) FROM c_posts.posts`).Scan(&position.Ceiling); err != nil {
			return prepared, err
		}
	}
	position.SearchRevision = contentRevision
	// Phase-two analysis happens once per request from the immutable runtime
	// dictionary snapshot; control accounts keep the phase-one configuration.
	var analysis searchrelevance.QueryAnalysis
	literalKeyword := query.Keyword
	semanticMaxDist := cfg.MaxCosineDistance
	if phase2Active {
		analysis = searchrelevance.AnalyzeQuery(query.Keyword, c.posts.search.dictionarySnapshot(), cfg, at)
		if strings.TrimSpace(analysis.LiteralKeyword) != "" {
			literalKeyword = analysis.LiteralKeyword
		}
		semanticMaxDist = analysis.SemanticMaxDist
	}
	literalQuery := query
	literalQuery.Keyword = literalKeyword
	semanticEnabled := !phase2Active || analysis.SemanticEnabled

	// Run the literal candidate query (plus bounded supplemental recall when
	// phase-two understanding is active) and the embedding/semantic path
	// concurrently. Both use read-only transactions; the semantic path keeps
	// its own consistency checks against the metadata revision captured above.
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	type semanticResult struct {
		candidates        []searchrelevance.SemanticCandidate
		embMeta           searchrelevance.EmbedQueryMeta
		embeddingDuration time.Duration
		semanticDuration  time.Duration
		embedErr          error
		err               error
	}
	semCfg := cfg
	if phase2Active {
		semCfg.MaxCosineDistance = semanticMaxDist
	}
	semCh := make(chan semanticResult, 1)
	if !semanticEnabled {
		semCh <- semanticResult{}
	} else {
		go func() {
			var res semanticResult
			embStart := time.Now()
			qvec, embMeta, embedErr := embSvc.EmbedQuery(workCtx, query.Keyword, account.String())
			res.embeddingDuration = time.Since(embStart)
			res.embMeta = embMeta
			res.embedErr = embedErr
			if embedErr != nil {
				semCh <- res
				return
			}
			tx2, err := begin(workCtx, c.pool)
			if err != nil {
				res.err = err
				semCh <- res
				return
			}
			defer tx2.Rollback(workCtx)
			if _, err := tx2.Exec(workCtx, `SET LOCAL plan_cache_mode=force_custom_plan`); err != nil {
				res.err = err
				semCh <- res
				return
			}
			settings2, err := c.resolveSearchVectorSettings(workCtx, tx2, cfg)
			if err != nil {
				res.err = err
				semCh <- res
				return
			}
			contentRevision2, err := c.postSearchContentRevision(workCtx, tx2)
			if err != nil {
				res.err = err
				semCh <- res
				return
			}
			if settings2.indexRevision != settings.indexRevision || settings2.indexVersion != settings.indexVersion || settings2.versioned != settings.versioned || contentRevision2 != contentRevision {
				if query.Cursor != "" {
					res.err = posts.ErrCursorInvalid
				} else {
					res.err = errPostSearchChanged
				}
				semCh <- res
				return
			}
			if err := requirePostSearchChannel(workCtx, tx2, query.ChannelID); err != nil {
				res.err = err
				semCh <- res
				return
			}
			preferences2, revision2, err := readFeedPreferences(workCtx, tx2, account)
			if err != nil {
				res.err = err
				semCh <- res
				return
			}
			if revision2 != revision {
				if query.Cursor != "" {
					res.err = posts.ErrCursorInvalid
				} else {
					res.err = errPostSearchChanged
				}
				semCh <- res
				return
			}
			semStart := time.Now()
			semantic, err := c.loadSemanticCandidates(workCtx, tx2, account, query, position.Ceiling, preferences2, semCfg, settings2, qvec)
			res.semanticDuration = time.Since(semStart)
			res.candidates = semantic
			res.err = err
			semCh <- res
		}()
	}

	lexStart := time.Now()
	literal, trgmFallback, err := c.loadHybridLiteralCandidates(workCtx, tx, literalQuery, account, position.Ceiling, preferences, cfg)
	var phase2Supplement []searchrelevance.LiteralCandidate
	if err == nil && phase2Active && analysis.Route != searchrelevance.RouteIdentifier && analysis.Route != searchrelevance.RouteGarbage &&
		(len(analysis.RecallTerms) > 0 || len(analysis.PinyinTokens) > 0) {
		if _, spErr := tx.Exec(ctx, `SAVEPOINT search_phase2_supplement`); spErr != nil {
			err = spErr
		} else {
			var supp []searchrelevance.LiteralCandidate
			supp, spErr = c.loadPhase2SupplementalCandidates(ctx, tx, literalQuery, account, position.Ceiling, preferences, cfg, analysis)
			if spErr != nil {
				if _, rbErr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT search_phase2_supplement`); rbErr != nil {
					err = rbErr
				} else {
					slog.Warn("post_search_phase2_supplement_fallback", "reason", "supplement_query_failed")
				}
			} else {
				seen := make(map[string]bool, len(literal))
				for _, lc := range literal {
					seen[lc.PostID] = true
				}
				for _, sc := range supp {
					if !seen[sc.PostID] {
						seen[sc.PostID] = true
						phase2Supplement = append(phase2Supplement, sc)
					}
				}
			}
		}
	}
	lexicalMS := time.Since(lexStart)
	_ = tx.Rollback(ctx)
	if err != nil {
		cancelWork()
		<-semCh
		return prepared, err
	}
	sem := <-semCh
	embeddingMS := sem.embeddingDuration
	embMeta := sem.embMeta
	if sem.embedErr != nil {
		literal = append(literal, phase2Supplement...)
		fallback, ferr := c.preparePostSearchBound(ctx, account, query, at, searchPrepareBinding{mode: searchrelevance.ModeLexicalFallback, requestMode: requestMode, bind: true})
		if ferr != nil {
			return fallback, ferr
		}
		fallback.degraded = true
		fallback.degradedReason = degradeReason(sem.embedErr)
		fallback.lexCount = len(literal)
		fallback.fusedCount = len(literal)
		fallback.embeddingMS = float64(embeddingMS.Microseconds()) / 1000
		fallback.embCacheHit = embMeta.CacheHit
		fallback.singleflightShared = embMeta.Shared
		fallback.suggestion = analysis.Suggestion
		fallback.route = analysis.Route
		fallback.experimentGroup = experimentGroup
		return fallback, nil
	}
	if sem.err != nil {
		return prepared, sem.err
	}
	semantic := sem.candidates
	semanticMS := sem.semanticDuration
	phase2Supplement = searchrelevance.FilterPhase2SupplementCandidates(phase2Supplement, semantic, analysis)
	literal = append(literal, phase2Supplement...)
	fusionStart := time.Now()
	fused := searchrelevance.Fuse(literal, semantic, searchrelevance.FusionConfigFrom(cfg))
	fusionMS := time.Since(fusionStart)

	rerankStatus, rerankReason, rerankUsed := "", "", false
	rerankMS := 0.0
	var rerankNormalized map[string]float64
	rankingFallback := false
	if phase2Active && len(fused) > 0 {
		// Load metadata for the whole fused candidate pool before rerank and
		// before diversity/status/freshness adjustments and final clipping, so
		// topN-outside duplicates cannot bypass caps/status penalties.
		needContent := cfg.RerankEnabled || cfg.DiversityEnabled
		metadataOK := true
		if needContent {
			ids := make([]string, 0, len(fused))
			for i := range fused {
				ids = append(ids, fused[i].PostID)
			}
			content, contentErr := c.loadPhase2Content(ctx, ids, account, query, position.Ceiling, preferences)
			if contentErr != nil {
				metadataOK = false
				rerankStatus, rerankReason = searchrelevance.RerankStatusError, "content_error"
				slog.Warn("post_search_phase2_content_fallback", "reason", "content_query_failed")
			} else {
				missing := false
				for i := range fused {
					doc, ok := content[fused[i].PostID]
					if !ok {
						missing = true
						break
					}
					fused[i].Title, fused[i].Body, fused[i].Tags, fused[i].AuthorID = doc.title, doc.body, doc.tags, doc.authorID
				}
				if missing {
					metadataOK = false
					rerankStatus, rerankReason = searchrelevance.RerankStatusError, "content_missing"
					slog.Warn("post_search_phase2_content_fallback", "reason", "content_missing")
				}
			}
		}
		if !metadataOK {
			// Explicitly fall back to pre-rerank fusion ordering instead of
			// silently applying diversity/status penalties without metadata.
			rankingFallback = true
		} else {
			if cfg.RerankEnabled && analysis.RerankAllowed && c.posts.search.reranker != nil {
				topN := cfg.RerankTopN
				if topN > len(fused) {
					topN = len(fused)
				}
				req := searchrelevance.RerankRequest{Query: analysis, Model: c.posts.search.reranker.ClientName(), AccountID: account.String()}
				req.Candidates = make([]searchrelevance.RerankCandidate, 0, topN)
				for i := 0; i < topN; i++ {
					fc := fused[i]
					req.Candidates = append(req.Candidates, searchrelevance.RerankCandidate{
						PostID: fc.PostID, Title: fc.Title, Tags: fc.Tags, Body: truncateRerankBody(fc.Body),
						ChannelID: fc.ChannelID, PublishedAt: fc.PublishedAt, Exact: fc.Exact,
					})
				}
				out := c.posts.search.reranker.Rerank(ctx, req)
				rerankStatus, rerankReason = out.Status, out.Reason
				rerankMS = float64(out.Latency.Microseconds()) / 1000
				if out.Status == searchrelevance.RerankStatusOK && len(out.Normalized) > 0 {
					rerankNormalized = out.Normalized
					searchrelevance.ApplyRerank(fused, out.Normalized, cfg.RerankScoreScale)
					rerankUsed = true
					for i := range fused {
						if score, ok := out.Normalized[fused[i].PostID]; ok {
							fused[i].RerankScore = score
							fused[i].RerankStatus = out.Status
						}
					}
				}
			}
			fused, _ = searchrelevance.AdjustRanking(fused, analysis, cfg, at)
		}
	}
	if phase2Active {
		rankBinding := searchRankBinding(analysis, rerankStatus, rerankUsed, rerankNormalized)
		if query.Cursor != "" {
			if position.SearchRankBinding != rankBinding {
				return prepared, posts.ErrCursorInvalid
			}
		} else {
			position.SearchRankBinding = rankBinding
		}
	}

	groupOrder := groups
	if query.Cursor == "" || len(groupOrder) == 0 {
		groupOrder = searchrelevance.BuildGroupOrder(fused, query.ChannelID)
	}
	ordered := searchrelevance.OrderByGroups(fused, groupOrder)
	pageCandidates := searchrelevance.PageAfterBoundary(ordered, boundary, query.Limit)

	mode := searchrelevance.ModeHybrid
	degraded := false
	reason := ""
	if trgmFallback {
		mode = searchrelevance.ModeTrgmFallback
		degraded = true
		reason = "trgm_fallback"
	}
	if rankingFallback {
		degraded = true
		if reason == "" {
			reason = "phase2_ranking_fallback"
		}
	}
	position.SearchGroups = strings.Join(groupOrder, ",")
	position.SearchMode = mode
	position.SearchRequestMode = requestMode
	position.SearchBinding = currentBinding
	position.SearchRank = 0
	debug := &HybridSearchDebug{
		Mode: mode, Degraded: degraded, Reason: reason,
		LexCount: len(literal), SemCount: len(semantic), FusedCount: len(fused),
		GroupOrder: groupOrder,
		Route:      analysis.Route, RerankStatus: rerankStatus, RerankReason: rerankReason, RerankUsed: rerankUsed,
		RerankModel: c.rerankerName(), ExperimentGroup: experimentGroup,
		NegationCount: len(analysis.Negations), ExpansionCount: len(analysis.Expansions),
		SuggestionEnabled: analysis.Suggestion != "",
		Params: map[string]any{
			"rrfK": cfg.RRFK, "lexicalWeight": cfg.LexicalWeight, "semanticWeight": cfg.SemanticWeight,
			"exactMatchBoost": cfg.ExactMatchBoost, "candidatePool": cfg.CandidatePool,
			"semanticTopK": cfg.SemanticTopK, "maxCosineDistance": cfg.MaxCosineDistance,
			"paramsVersion": cfg.FusionParamsVersion(), "embeddingModel": settings.embeddingModel,
			"dimension": settings.dimension, "formatVersion": settings.formatVersion,
			"indexRevision": settings.indexRevision,
			"route":         analysis.Route, "dictionaryVersion": cfg.DictionaryVersion,
			"rerankEnabled": cfg.RerankEnabled, "rerankClient": cfg.RerankClient, "rerankTimeoutMs": cfg.RerankTimeoutMS,
			"rerankTopN": cfg.RerankTopN, "rerankScoreScale": cfg.RerankScoreScale,
			"maxPerTemplate": cfg.DiversityTemplateCap, "maxPerAuthor": cfg.DiversityAuthorCap,
		},
		StagesMS: map[string]float64{
			"embedding": float64(embeddingMS.Microseconds()) / 1000,
			"lexical":   float64(lexicalMS.Microseconds()) / 1000,
			"semantic":  float64(semanticMS.Microseconds()) / 1000,
			"fusion":    float64(fusionMS.Microseconds()) / 1000,
			"rerank":    rerankMS,
		},
	}
	for _, lc := range literal {
		debug.LexCandidates = append(debug.LexCandidates, HybridDebugCandidate{PostID: lc.PostID, ChannelID: lc.ChannelID, Exact: lc.Exact, Supplement: lc.Supplement})
	}
	for i, sc := range semantic {
		debug.SemCandidates = append(debug.SemCandidates, HybridDebugCandidate{PostID: sc.PostID, ChannelID: sc.ChannelID, SemRank: i + 1, Distance: sc.Distance})
	}
	for _, fc := range ordered {
		sources := make([]string, 0, 4)
		if fc.MatchedTitle {
			sources = append(sources, posts.SearchReasonTitle)
		}
		if fc.MatchedTags {
			sources = append(sources, posts.SearchReasonTags)
		}
		if fc.MatchedBody {
			sources = append(sources, posts.SearchReasonBody)
		}
		if fc.Supplement {
			sources = append(sources, "supplement")
		}
		if fc.SemRank > 0 {
			sources = append(sources, posts.SearchReasonSemantic)
		}
		debug.FusedCandidates = append(debug.FusedCandidates, HybridDebugCandidate{
			PostID: fc.PostID, ChannelID: fc.ChannelID, LexRank: fc.LexRank, SemRank: fc.SemRank,
			LexScore: fc.LexScore, SemScore: fc.SemScore, Distance: fc.Distance, FusedScore: fc.FusedScore,
			Exact: fc.Exact, Group: fc.GroupPosition, Supplement: fc.Supplement, RerankScore: fc.RerankScore,
			FinalScore: fc.FinalScore(), Adjustments: append([]string(nil), fc.Adjustments...),
			Sources: sources,
		})
	}
	prepared.hybrid = &preparedHybridSearch{
		mode: mode, requestMode: requestMode, degraded: degraded, reason: reason,
		candidates: pageCandidates, groupOrder: groupOrder, position: position,
		lexCount: len(literal), semCount: len(semantic), fusedCount: len(fused),
		embCacheHit: embMeta.CacheHit, shared: embMeta.Shared,
		embeddingMS:  float64(embeddingMS.Microseconds()) / 1000,
		lexicalMS:    float64(lexicalMS.Microseconds()) / 1000,
		semanticMS:   float64(semanticMS.Microseconds()) / 1000,
		fusionMS:     float64(fusionMS.Microseconds()) / 1000,
		trgmFallback: trgmFallback, debug: debug,
		analysis: analysis, suggestion: analysis.Suggestion, route: analysis.Route,
		rerankStatus: rerankStatus, rerankReason: rerankReason, rerankMS: rerankMS,
		experimentGroup: experimentGroup, negationCount: len(analysis.Negations), expansionCount: len(analysis.Expansions),
	}
	prepared.position = position
	prepared.mode = mode
	prepared.degraded = degraded
	prepared.degradedReason = reason
	prepared.lexCount, prepared.semCount, prepared.fusedCount = len(literal), len(semantic), len(fused)
	prepared.embCacheHit, prepared.singleflightShared = embMeta.CacheHit, embMeta.Shared
	prepared.embeddingMS = float64(embeddingMS.Microseconds()) / 1000
	prepared.lexicalMS = float64(lexicalMS.Microseconds()) / 1000
	prepared.semanticMS = float64(semanticMS.Microseconds()) / 1000
	prepared.fusionMS = float64(fusionMS.Microseconds()) / 1000
	prepared.suggestion = analysis.Suggestion
	prepared.route = analysis.Route
	prepared.rerankStatus = rerankStatus
	prepared.rerankReason = rerankReason
	prepared.rerankMS = rerankMS
	prepared.experimentGroup = experimentGroup
	prepared.negationCount = len(analysis.Negations)
	prepared.expansionCount = len(analysis.Expansions)
	_ = start
	return prepared, nil
}

func (c *Community) finishPostSearchHybrid(ctx context.Context, tx pgx.Tx, account uuid.UUID, query posts.SearchQuery, prepared preparedPostSearch, at time.Time) (posts.FeedPage, error) {
	defer readtiming.Span(ctx, "search_projection")()
	page := posts.FeedPage{Items: make([]posts.PublicPostCard, 0, query.Limit)}
	hy := prepared.hybrid
	if hy == nil {
		return page, posts.ErrCursorInvalid
	}
	if err := requirePostSearchChannel(ctx, tx, query.ChannelID); err != nil {
		return page, err
	}
	position := hy.position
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
	if len(hy.candidates) == 0 {
		return page, nil
	}
	ids := make([]string, len(hy.candidates))
	for i, cand := range hy.candidates {
		ids[i] = cand.PostID
	}
	projectionSQL := projectHybridSearchCandidatesSQL
	if c.posts.typedSearchEnabled {
		projectionSQL = projectHybridTypedSearchCandidatesSQL
	}
	if c.posts.hiddenPostsEnabled {
		projectionSQL = strings.Replace(projectionSQL, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)",
			"AND NOT c_posts.accounts_blocked($5,p.owner_account_id) AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)", 1)
	}
	keywordForMatch := query.Keyword
	if hy.analysis.Normalized != "" && hy.analysis.LiteralKeyword != "" {
		keywordForMatch = hy.analysis.LiteralKeyword
	}
	args := []any{ids, nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs), keywordForMatch, account, position.Ceiling}
	filterClause, args := c.appendSearchFilterSQL(query.Filters, args)
	projectionSQL = injectSearchFilterSQL(projectionSQL, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)", filterClause)
	ocrSnippets := map[string]string{}
	if c.posts.search != nil && c.posts.search.effectiveConfig().OCRSearchEnabled {
		ocrSnippets, err = c.loadOCRMatches(ctx, tx, ids, keywordForMatch)
		if err != nil {
			return page, err
		}
	}
	rows, err := tx.Query(ctx, projectionSQL, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var card posts.PublicPostCard
		var body, title string
		var tags []string
		var titleMatch, bodyMatch, tagMatch bool
		var state, short string
		var deleted *time.Time
		var nickname, avatar *string
		if err := rows.Scan(&card.PostID, &card.ChannelID, &title, &body, &card.PublishedAt,
			&state, &deleted, &nickname, &avatar, &short, &tags, &titleMatch, &bodyMatch, &tagMatch); err != nil {
			return page, err
		}
		if seen >= len(hy.candidates) || card.PostID != ids[seen] {
			return page, errPostSearchChanged
		}
		cand := hy.candidates[seen]
		ocrSnippet := ocrSnippets[card.PostID]
		if cand.LexRank > 0 && !cand.Supplement && !titleMatch && !bodyMatch && !tagMatch && ocrSnippet == "" {
			// Literal candidates must still match the current visible content.
			return page, errPostSearchChanged
		}
		if cand.Supplement && !verifyPhase2SupplementMatch(hy.analysis, title, body, tags) {
			// Supplemental (dictionary/pinyin/typo) candidates must still match
			// the current visible content after the final C Gate projection.
			return page, errPostSearchChanged
		}
		if seen < minInt(len(hy.candidates), query.Limit) {
			card.Title = title
			card.Tags = tags
			card.Author, err = projectPublicPostAuthor(state, deleted, nickname, avatar, short)
			if err != nil {
				return page, err
			}
			card.PublishedAt = card.PublishedAt.UTC()
			ex := &posts.SearchExplanation{Semantic: cand.SemRank > 0}
			if titleMatch {
				ex.MatchedFields = append(ex.MatchedFields, "title")
			}
			if tagMatch {
				ex.MatchedFields = append(ex.MatchedFields, "tags")
			}
			if bodyMatch {
				ex.MatchedFields = append(ex.MatchedFields, "body")
			}
			if len(ex.MatchedFields) > 0 {
				ex.Snippet = searchrelevance.Snippet(body, query.Keyword, searchrelevance.DefaultSnippetRunes)
			} else if ex.Semantic {
				ex.Snippet = searchrelevance.Snippet(body, "", searchrelevance.DefaultSnippetRunes)
			}
			if ocrSnippet != "" && len(ex.MatchedFields) == 0 && ex.Snippet == "" {
				ex.Snippet = ocrSnippet
				if query.IncludeReasons {
					ex.SnippetSource = posts.SearchReasonOCR
				}
			}
			if query.IncludeReasons {
				if titleMatch {
					ex.Reasons = append(ex.Reasons, posts.SearchReasonTitle)
				}
				if tagMatch {
					ex.Reasons = append(ex.Reasons, posts.SearchReasonTags)
				}
				if bodyMatch {
					ex.Reasons = append(ex.Reasons, posts.SearchReasonBody)
				}
				if ocrSnippet != "" {
					ex.Reasons = append(ex.Reasons, posts.SearchReasonOCR)
					ex.OcrSnippet = ocrSnippet
				}
				if ex.Semantic {
					ex.Reasons = append(ex.Reasons, posts.SearchReasonSemantic)
				}
				if ex.SnippetSource == "" {
					switch {
					case bodyMatch:
						ex.SnippetSource = posts.SearchReasonBody
					case titleMatch:
						ex.SnippetSource = posts.SearchReasonTitle
					case tagMatch:
						ex.SnippetSource = posts.SearchReasonTags
					case ocrSnippet != "":
						ex.SnippetSource = posts.SearchReasonOCR
					case ex.Semantic:
						ex.SnippetSource = posts.SearchReasonSemantic
					}
				}
			}
			if query.IncludeExplanation && (len(ex.MatchedFields) > 0 || ex.Snippet != "" || ex.Semantic || len(ex.Reasons) > 0) {
				card.Explanation = ex
			}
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
	if len(hy.candidates) > query.Limit {
		last := hy.candidates[query.Limit-1]
		position.SearchGroup = last.GroupPosition
		position.SearchScore = last.FinalScore()
		position.LastAt = last.PublishedAt
		position.LastOrdinal = last.Ordinal
		position.SearchLastID = last.PostID
		position.SearchRank = 0
		position.SearchGroups = strings.Join(hy.groupOrder, ",")
		cursor, err := c.posts.cursors.Encode(position)
		if err != nil {
			return page, err
		}
		page.NextCursor = &cursor
	}
	return page, nil
}

// preparePostSearchHybridDebug runs the hybrid preparation inside an admin
// transaction and returns bounded diagnostics for the admin debug view.
func (c *Community) preparePostSearchHybridDebug(ctx context.Context, tx pgx.Tx, account uuid.UUID, query posts.SearchQuery, at time.Time) (any, error) {
	// Run a lightweight in-transaction preparation for diagnostics. The admin
	// view must not release protected content; only IDs/ranks/counts leave.
	prepared, err := c.preparePostSearchHybrid(ctx, account, query, at, searchrelevance.RequestModeHybrid)
	if err != nil {
		return nil, err
	}
	if prepared.hybrid != nil && prepared.hybrid.debug != nil {
		dbg := prepared.hybrid.debug
		dbg.QueryType = prepared.hybrid.analysis.Route
		if dbg.QueryType == "" {
			dbg.QueryType = "standard"
		}
		dbg.Filters = searchFiltersDebugMap(query.Filters)
		dbg.FilterKey = query.Filters.BindingKey()
		if query.DebugExport {
			dbg.Exported = true
			dbg.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
		}
		cfg := c.posts.search.effectiveConfig()
		if cfg.OCRSearchEnabled {
			ids := make([]string, 0, len(prepared.hybrid.candidates))
			for _, cand := range prepared.hybrid.candidates {
				ids = append(ids, cand.PostID)
			}
			for _, cand := range prepared.hybrid.debug.FusedCandidates {
				ids = append(ids, cand.PostID)
			}
			keyword := query.Keyword
			if prepared.hybrid.analysis.LiteralKeyword != "" {
				keyword = prepared.hybrid.analysis.LiteralKeyword
			}
			if ocrMatches, oerr := c.loadOCRMatches(ctx, tx, ids, keyword); oerr == nil && len(ocrMatches) > 0 {
				for i := range dbg.FusedCandidates {
					if _, ok := ocrMatches[dbg.FusedCandidates[i].PostID]; ok {
						dbg.FusedCandidates[i].Sources = append(dbg.FusedCandidates[i].Sources, posts.SearchReasonOCR)
					}
				}
			}
		}
		if filtered, ferr := c.loadDebugFilteredCandidates(ctx, tx, account, query, prepared.hybrid.position.Ceiling, 20); ferr == nil {
			dbg.FilteredCandidates = filtered
		}
		return dbg, nil
	}
	return map[string]any{"mode": prepared.mode, "degraded": prepared.degraded, "degradedReason": prepared.degradedReason,
		"queryType": "standard", "filters": searchFiltersDebugMap(query.Filters), "filterKey": query.Filters.BindingKey()}, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// isIdentifierKeyword recognizes pure ASCII alphanumeric/number/code queries
// that must keep exact/prefix priority over semantic-only candidates.
func isIdentifierKeyword(keyword string) bool {
	if keyword == "" {
		return false
	}
	hasDigit, hasUpper := false, false
	for _, r := range keyword {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
		case r == '-', r == '_':
		default:
			return false
		}
	}
	// Plain lowercase English words must not be treated as exact identifier
	// matches merely because they are short.
	return hasDigit || hasUpper
}

// truncateRerankBody bounds the context sent to a cross-encoder adapter.
func truncateRerankBody(body string) string {
	r := []rune(body)
	if len(r) <= 800 {
		return body
	}
	return string(r[:800])
}

func searchRankBinding(analysis searchrelevance.QueryAnalysis, rerankStatus string, rerankUsed bool, normalized map[string]float64) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%v|", analysisFingerprintString(analysis), rerankStatus, rerankUsed)
	if len(normalized) > 0 {
		keys := make([]string, 0, len(normalized))
		for id := range normalized {
			keys = append(keys, id)
		}
		sort.Strings(keys)
		for _, id := range keys {
			_, _ = fmt.Fprintf(h, "%s=%.12g;", id, normalized[id])
		}
	}
	sum := h.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

func analysisFingerprintString(analysis searchrelevance.QueryAnalysis) string {
	return searchrelevance.QueryAnalysisFingerprint(analysis)
}

func (c *Community) rerankerName() string {
	if c == nil || c.posts == nil || c.posts.search == nil || c.posts.search.reranker == nil {
		return ""
	}
	return c.posts.search.reranker.ClientName()
}
