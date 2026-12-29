package authprivacy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// hasImagesCountExpr mirrors publicPostImageCount for both legacy and typed
// schemas. It intentionally derives the published attempt image count from a
// correlated subquery so it can be injected into document, alias and source
// queries without relying on a shared table alias.
const hasImagesCountExpr = `COALESCE(jsonb_array_length(NULLIF(to_jsonb(p)->'edited_image_ids','null'::jsonb)), (SELECT (to_jsonb(x2)->>'image_count')::int FROM c_posts.publication_tasks t2 JOIN c_posts.attempt_contents x2 ON x2.task_id=t2.task_id AND x2.version=p.published_attempt_version WHERE t2.post_id=p.post_id LIMIT 1), 0)`

func (c *Community) searchHasImagesCountSQL() string {
	return hasImagesCountExpr
}

// appendSearchFilterSQL builds the structured filter predicate and appends
// its parameter values after the caller's existing arguments. It always
// references the posts alias p. Empty filters return an empty clause.
func (c *Community) appendSearchFilterSQL(filters posts.SearchFilters, args []any) (string, []any) {
	if filters.Empty() {
		return "", args
	}
	var b strings.Builder
	if filters.PublishedAfter != nil {
		args = append(args, filters.PublishedAfter.UTC())
		fmt.Fprintf(&b, " AND p.published_at >= $%d::timestamptz", len(args))
	}
	if filters.PublishedBefore != nil {
		args = append(args, filters.PublishedBefore.UTC())
		fmt.Fprintf(&b, " AND p.published_at <= $%d::timestamptz", len(args))
	}
	if filters.HasImages != nil {
		expr := c.searchHasImagesCountSQL()
		if *filters.HasImages {
			b.WriteString(" AND (" + expr + ") > 0")
		} else {
			b.WriteString(" AND (" + expr + ") = 0")
		}
	}
	typed := c != nil && c.posts != nil && c.posts.typedSearchEnabled
	for _, tag := range filters.Tags {
		args = append(args, strings.ToLower(tag))
		if typed {
			fmt.Fprintf(&b, " AND EXISTS(SELECT 1 FROM unnest(p.tags) AS ft WHERE lower(ft COLLATE pg_catalog.\"und-x-icu\") = lower($%d::text COLLATE pg_catalog.\"und-x-icu\"))", len(args))
		} else {
			fmt.Fprintf(&b, " AND EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb)) AS ft WHERE lower(ft COLLATE pg_catalog.\"und-x-icu\") = lower($%d::text COLLATE pg_catalog.\"und-x-icu\"))", len(args))
		}
	}
	return b.String(), args
}

func injectSearchFilterSQL(sql, anchor, clause string) string {
	if clause == "" {
		return sql
	}
	if strings.Contains(sql, anchor) {
		return strings.Replace(sql, anchor, anchor+clause, 1)
	}
	return sql
}

// validatePhase3SearchOptions enforces opt-in capability gates. Old clients
// omit these optional fields and never reach these errors.
func (c *Community) validatePhase3SearchOptions(query posts.SearchQuery) error {
	cfg := searchrelevance.Config{}
	if c != nil && c.posts != nil && c.posts.search != nil {
		cfg = c.posts.search.effectiveConfig()
	}
	if !query.Filters.Empty() && !cfg.FiltersEnabled {
		return postError("SEARCH_FILTERS_DISABLED", 409)
	}
	if query.IncludeFacets && !cfg.FacetsEnabled {
		return postError("SEARCH_FACETS_DISABLED", 409)
	}
	return nil
}

// searchFacets computes optional facet counts over the same visible and
// literal-matched set as the current query. Facet counts are opt-in and run
// inside the final authorized transaction.
func (c *Community) computeSearchFacets(ctx context.Context, tx pgx.Tx, account uuid.UUID, query posts.SearchQuery, ceiling int64, preferences posts.FeedPreferences) (*posts.SearchFacets, error) {
	if !query.IncludeFacets {
		return nil, nil
	}
	baseArgs := []any{
		query.Keyword,
		nullablePostID(query.ChannelID),
		effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs),
		account,
		ceiling,
	}
	const baseSelect = `
SELECT p.post_id, p.channel_id, p.published_at, p.publication_ordinal,
	COALESCE(to_jsonb(p)->'tags','[]'::jsonb) AS tags_json,
	(` + hasImagesCountExpr + `) AS has_images
FROM c_posts.posts p
JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
	AND p.publication_ordinal <= $5
	AND ($2::uuid IS NULL OR p.channel_id=$2)
	AND NOT (p.channel_id = ANY($3::uuid[]))
	AND NOT c_posts.accounts_blocked($4,p.owner_account_id)
	__HIDDEN__
	AND (
		strpos(lower(COALESCE(to_jsonb(p)->>'edited_title',x.title) COLLATE pg_catalog."und-x-icu"), lower($1::text COLLATE pg_catalog."und-x-icu")) > 0
		OR strpos(lower(COALESCE(to_jsonb(p)->>'edited_body',x.body) COLLATE pg_catalog."und-x-icu"), lower($1::text COLLATE pg_catalog."und-x-icu")) > 0
		OR EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb)) tag
			WHERE strpos(lower(tag COLLATE pg_catalog."und-x-icu"), lower($1::text COLLATE pg_catalog."und-x-icu")) > 0)
	)
	__FILTER__
`
	hidden := ""
	if c.posts.hiddenPostsEnabled {
		hidden = "AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$4 AND hp.post_id=p.post_id AND hp.hidden)"
	}
	buildBase := func(filters posts.SearchFilters) (string, []any) {
		args := append([]any(nil), baseArgs...)
		clause, args := c.appendSearchFilterSQL(filters, args)
		sql := strings.Replace(baseSelect, "__HIDDEN__", hidden, 1)
		sql = strings.Replace(sql, "__FILTER__", clause, 1)
		if c.posts.search != nil && c.posts.search.effectiveConfig().OCRSearchEnabled {
			pred := c.ocrMatchPredicate(`lower($1::text COLLATE pg_catalog."und-x-icu")`)
			sql = strings.Replace(sql, "WHERE strpos(lower(tag COLLATE pg_catalog.\"und-x-icu\"), lower($1::text COLLATE pg_catalog.\"und-x-icu\")) > 0)\n\t)", "WHERE strpos(lower(tag COLLATE pg_catalog.\"und-x-icu\"), lower($1::text COLLATE pg_catalog.\"und-x-icu\")) > 0) OR ("+pred+")\n\t)", 1)
		}
		return sql, args
	}
	facets := &posts.SearchFacets{Tags: []posts.SearchFacetValue{}}
	// Total respects all active filters.
	totalSQL, totalArgs := buildBase(query.Filters)
	cte := "WITH base AS MATERIALIZED (" + totalSQL + ")"
	if err := tx.QueryRow(ctx, cte+" SELECT count(*) FROM base", totalArgs...).Scan(&facets.Total); err != nil {
		return nil, err
	}
	// hasImages facet ignores the hasImages criterion itself so both choices
	// remain visible while respecting all other filters.
	withoutImages := query.Filters
	withoutImages.HasImages = nil
	sql, args := buildBase(withoutImages)
	rows, err := tx.Query(ctx, "WITH base AS MATERIALIZED ("+sql+") SELECT count(*) FILTER (WHERE has_images > 0), count(*) FILTER (WHERE has_images = 0) FROM base", args...)
	if err != nil {
		return nil, err
	}
	var withCount, withoutCount int64
	if rows.Next() {
		if err := rows.Scan(&withCount, &withoutCount); err != nil {
			rows.Close()
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	facets.HasImages = &posts.SearchHasImagesFacet{With: withCount, Without: withoutCount}
	// Tag facet ignores the tags criterion itself and counts exact
	// case-insensitive tag values across the other active filters.
	withoutTags := query.Filters
	withoutTags.Tags = nil
	sql, args = buildBase(withoutTags)
	tagSQL := "WITH base AS MATERIALIZED (" + sql + ") " +
		"SELECT lower(tag) AS value, count(*)::bigint FROM base CROSS JOIN LATERAL jsonb_array_elements_text(base.tags_json) AS tag " +
		"WHERE tag <> '' GROUP BY lower(tag) ORDER BY count(*) DESC, lower(tag) ASC LIMIT 20"
	rows, err = tx.Query(ctx, tagSQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item posts.SearchFacetValue
		if err := rows.Scan(&item.Value, &item.Count); err != nil {
			return nil, err
		}
		facets.Tags = append(facets.Tags, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return facets, nil
}

// populateLexicalSearchReasons attaches opt-in public reason labels to
// literal-only results. It never emits internal scores or raw query keywords.
func (c *Community) populateLexicalSearchReasons(ctx context.Context, tx pgx.Tx, keyword string, page *posts.FeedPage) error {
	if page == nil || len(page.Items) == 0 {
		return nil
	}
	ids := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		ids = append(ids, item.PostID)
	}
	rows, err := tx.Query(ctx, `SELECT p.post_id,
 COALESCE(to_jsonb(p)->>'edited_title',x.title),
 COALESCE(to_jsonb(p)->>'edited_body',x.body),
 COALESCE(to_jsonb(p)->'tags','[]'::jsonb)::text
FROM c_posts.posts p
JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
WHERE p.post_id = ANY($1::uuid[])`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	type content struct {
		title, body string
		tags        []string
	}
	byID := make(map[string]content, len(ids))
	for rows.Next() {
		var id, title, body, tagsJSON string
		if err := rows.Scan(&id, &title, &body, &tagsJSON); err != nil {
			return err
		}
		var tags []string
		if err := json.Unmarshal([]byte(tagsJSON), &tags); err != nil {
			tags = nil
		}
		byID[id] = content{title: title, body: body, tags: tags}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	ocrSnippets := map[string]string{}
	if c.posts.search != nil && c.posts.search.effectiveConfig().OCRSearchEnabled {
		ocrSnippets, err = c.loadOCRMatches(ctx, tx, ids, keyword)
		if err != nil {
			return err
		}
	}
	needle := strings.ToLower(keyword)
	for i := range page.Items {
		item := &page.Items[i]
		bodyContent, ok := byID[item.PostID]
		if !ok {
			continue
		}
		titleMatch := needle != "" && strings.Contains(strings.ToLower(bodyContent.title), needle)
		bodyMatch := needle != "" && strings.Contains(strings.ToLower(bodyContent.body), needle)
		tagMatch := false
		for _, tag := range bodyContent.tags {
			if needle != "" && strings.Contains(strings.ToLower(tag), needle) {
				tagMatch = true
				break
			}
		}
		ocrSnippet := ocrSnippets[item.PostID]
		if !titleMatch && !bodyMatch && !tagMatch && ocrSnippet == "" {
			continue
		}
		ex := &posts.SearchExplanation{}
		if titleMatch {
			ex.MatchedFields = append(ex.MatchedFields, "title")
			ex.Reasons = append(ex.Reasons, posts.SearchReasonTitle)
		}
		if tagMatch {
			ex.MatchedFields = append(ex.MatchedFields, "tags")
			ex.Reasons = append(ex.Reasons, posts.SearchReasonTags)
		}
		if bodyMatch {
			ex.MatchedFields = append(ex.MatchedFields, "body")
			ex.Reasons = append(ex.Reasons, posts.SearchReasonBody)
		}
		ex.Snippet = searchrelevance.Snippet(bodyContent.body, keyword, searchrelevance.DefaultSnippetRunes)
		switch {
		case bodyMatch:
			ex.SnippetSource = posts.SearchReasonBody
		case titleMatch:
			ex.SnippetSource = posts.SearchReasonTitle
		case tagMatch:
			ex.SnippetSource = posts.SearchReasonTags
		case ocrSnippet != "":
			ex.SnippetSource = posts.SearchReasonOCR
		}
		if ocrSnippet != "" {
			ex.Reasons = append(ex.Reasons, posts.SearchReasonOCR)
			ex.OcrSnippet = ocrSnippet
			if len(ex.MatchedFields) == 0 {
				ex.Snippet = ocrSnippet
			}
		}
		if ex.Snippet == "" && bodyMatch == false && ocrSnippet != "" {
			ex.Snippet = ocrSnippet
		}
		item.Explanation = ex
	}
	return nil
}

func searchFiltersDebugMap(filters posts.SearchFilters) map[string]any {
	if filters.Empty() {
		return nil
	}
	out := map[string]any{}
	if filters.PublishedAfter != nil {
		out["publishedAfter"] = filters.PublishedAfter.UTC().Format(time.RFC3339Nano)
	}
	if filters.PublishedBefore != nil {
		out["publishedBefore"] = filters.PublishedBefore.UTC().Format(time.RFC3339Nano)
	}
	if len(filters.Tags) > 0 {
		out["tags"] = append([]string(nil), filters.Tags...)
	}
	if filters.HasImages != nil {
		out["hasImages"] = *filters.HasImages
	}
	return out
}

// loadDebugFilteredCandidates lists a bounded set of literal-matching posts
// that fail the active structured filters, with per-criterion reasons, for the
// admin diagnostic view only. It never returns post bodies or raw keywords.
func (c *Community) loadDebugFilteredCandidates(ctx context.Context, tx pgx.Tx, account uuid.UUID, query posts.SearchQuery, ceiling int64, limit int) ([]HybridDebugFilteredCandidate, error) {
	if query.Filters.Empty() {
		return nil, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	preferences, _, err := readFeedPreferences(ctx, tx, account)
	if err != nil {
		return nil, err
	}
	hidden := ""
	if c.posts.hiddenPostsEnabled {
		hidden = "AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)"
	}
	sql := `SELECT p.post_id::text, p.published_at, COALESCE(to_jsonb(p)->'tags','[]'::jsonb)::text,
 (` + hasImagesCountExpr + `) AS has_images
FROM c_posts.posts p
JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
 AND p.publication_ordinal <= $2
 AND ($3::uuid IS NULL OR p.channel_id=$3)
 AND NOT (p.channel_id = ANY($4::uuid[]))
 AND NOT c_posts.accounts_blocked($5,p.owner_account_id)
 ` + hidden + `
 AND (strpos(lower(COALESCE(to_jsonb(p)->>'edited_title',x.title) COLLATE pg_catalog."und-x-icu"), lower($1::text COLLATE pg_catalog."und-x-icu")) > 0
  OR strpos(lower(COALESCE(to_jsonb(p)->>'edited_body',x.body) COLLATE pg_catalog."und-x-icu"), lower($1::text COLLATE pg_catalog."und-x-icu")) > 0
  OR EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE(to_jsonb(p)->'tags','[]'::jsonb)) tag
    WHERE strpos(lower(tag COLLATE pg_catalog."und-x-icu"), lower($1::text COLLATE pg_catalog."und-x-icu")) > 0))
ORDER BY p.published_at DESC, p.publication_ordinal DESC, p.post_id DESC
LIMIT $6`
	rows, err := tx.Query(ctx, sql, query.Keyword, ceiling, nullablePostID(query.ChannelID),
		effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs), account, limit*4)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]HybridDebugFilteredCandidate, 0, limit)
	for rows.Next() && len(out) < limit {
		var postID, tagsJSON string
		var publishedAt time.Time
		var hasImages int
		if err := rows.Scan(&postID, &publishedAt, &tagsJSON, &hasImages); err != nil {
			return nil, err
		}
		var tags []string
		if err := json.Unmarshal([]byte(tagsJSON), &tags); err != nil {
			return nil, err
		}
		reasons := query.Filters.MismatchReasons(publishedAt.UTC(), tags, hasImages > 0)
		if len(reasons) > 0 {
			out = append(out, HybridDebugFilteredCandidate{PostID: postID, Stage: "structured_filter", Reasons: reasons})
		}
	}
	return out, rows.Err()
}
