package authprivacy

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func searchOpsTermValid(term string) bool {
	if term == "" || !utf8.ValidString(term) || utf8.RuneCountInString(term) > 100 {
		return false
	}
	for _, r := range term {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (c *Community) checkPostSearchPhase3OpsSchema(ctx context.Context) error {
	if c == nil || c.pool == nil {
		return errPostSchema
	}
	var ok bool
	if err := c.pool.QueryRow(ctx, `SELECT
 to_regclass('c_posts.post_search_query_trends') IS NOT NULL
 AND to_regclass('c_posts.post_search_query_candidates') IS NOT NULL`).Scan(&ok); err != nil || !ok {
		return errPostSchema
	}
	return nil
}

// SearchInsightsInput is the audited ADMIN feedback-operations request.
type SearchInsightsInput struct {
	Action      string
	WindowDays  int
	Status      string
	QuerySha256 string
	Decision    string
	Note        string
	Limit       int
	MinCount    int

	EntryID     string
	Standard    string
	Aliases     []string
	Pinyin      []string
	Initials    []string
	CourseCode  string
	Category    string
	Description string
}

var searchSha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func normalizeSearchInsightsInput(in *SearchInsightsInput) error {
	switch in.Action {
	case "dashboard", "candidates", "review", "promote", "export_eval":
	default:
		return posts.ErrInvalidIntent
	}
	if in.WindowDays == 0 {
		in.WindowDays = 30
	}
	if in.WindowDays < 1 || in.WindowDays > 90 {
		return posts.ErrInvalidIntent
	}
	if in.Limit == 0 {
		in.Limit = 50
	}
	if in.Limit < 1 || in.Limit > 100 {
		return posts.ErrInvalidIntent
	}
	if in.MinCount == 0 {
		in.MinCount = 1
	}
	if in.MinCount < 1 || in.MinCount > 100000 {
		return posts.ErrInvalidIntent
	}
	if in.Status != "" && in.Status != "pending" && in.Status != "approved" && in.Status != "rejected" && in.Status != "published" {
		return posts.ErrInvalidIntent
	}
	if len(in.Note) > 512 || strings.ContainsAny(in.Note, "\x00\r\n\t") {
		return posts.ErrInvalidIntent
	}
	switch in.Action {
	case "review":
		if !searchSha256Pattern.MatchString(in.QuerySha256) || (in.Decision != "approve" && in.Decision != "reject") {
			return posts.ErrInvalidIntent
		}
	case "promote":
		if !searchSha256Pattern.MatchString(in.QuerySha256) {
			return posts.ErrInvalidIntent
		}
		dictInput := SearchDictionaryInput{
			Action: "upsert", EntryID: in.EntryID, Standard: in.Standard, Aliases: in.Aliases,
			Pinyin: in.Pinyin, Initials: in.Initials, CourseCode: in.CourseCode, Category: in.Category,
			Description: in.Description,
		}
		if err := validateSearchDictionaryInput(dictInput); err != nil {
			return posts.ErrInvalidIntent
		}
	}
	return nil
}

// SuggestPostSearches returns aggregate-only hot/prefix suggestions. It never
// reads per-user search history and is disabled by default.
func (c *Community) SuggestPostSearches(ctx context.Context, bearer [32]byte, in posts.PostSearchSuggestionInput) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	cfg := c.posts.search.effectiveConfig()
	if !cfg.SuggestionsEnabled {
		return PostResponse{}, postError("SEARCH_SUGGESTIONS_DISABLED", 409)
	}
	if in.Limit == 0 {
		in.Limit = 10
	}
	if in.Limit < 1 || in.Limit > 20 || utf8.RuneCountInString(in.Prefix) > 50 || strings.ContainsAny(in.Prefix, "\x00\r\n\t") {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	prefix := searchrelevance.NormalizeQuery(in.Prefix)
	if len([]rune(prefix)) > 50 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	// Escape LIKE wildcards so prefix matching stays a literal prefix search.
	escaped := strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(prefix)
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, _ uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		retention := cfg.FeedbackRetentionDays
		if retention < 1 || retention > 3650 {
			retention = 30
		}
		minCount := cfg.SuggestionMinCount
		if minCount < 1 {
			minCount = 5
		}
		rows, err := tx.Query(ctx, `SELECT term, sum(search_count)::bigint AS total
FROM c_posts.post_search_query_trends
WHERE day >= ((now() AT TIME ZONE 'UTC')::date - $4::int)
  AND ($1::text = '' OR lower(term) LIKE $2 || '%')
GROUP BY term
HAVING sum(search_count) >= $3
ORDER BY total DESC, term ASC
LIMIT $5`, prefix, escaped, minCount, retention, in.Limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		page := posts.SearchSuggestionPage{Items: make([]posts.SearchSuggestionItem, 0, in.Limit)}
		for rows.Next() {
			var item posts.SearchSuggestionItem
			if err := rows.Scan(&item.Query, &item.Count); err != nil {
				return nil, err
			}
			page.Items = append(page.Items, item)
		}
		return page, rows.Err()
	})
}

// ManageSearchInsights is the audited ADMIN feedback operations endpoint:
// dashboard aggregates, candidate review/promote-to-dictionary and anonymized
// export for offline evaluation supplementation.
func (c *Community) ManageSearchInsights(ctx context.Context, bearer [32]byte, in SearchInsightsInput) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if err := normalizeSearchInsightsInput(&in); err != nil {
		return PostResponse{}, err
	}
	if !c.posts.search.effectiveConfig().FeedbackOpsEnabled {
		return PostResponse{}, postError("SEARCH_INSIGHTS_DISABLED", 409)
	}
	response, err := c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		role, err := moderationRole(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		if role != "ADMIN" {
			return nil, errSearchDebugDenied
		}
		switch in.Action {
		case "dashboard":
			if err := c.auditSearchDebug(ctx, tx, account, "", "insights_view", map[string]any{"view": "dashboard", "windowDays": in.WindowDays}); err != nil {
				return nil, err
			}
			return c.readSearchInsightsDashboard(ctx, tx, in.WindowDays, in.Limit)
		case "candidates":
			if err := c.auditSearchDebug(ctx, tx, account, "", "insights_view", map[string]any{"view": "candidates", "status": in.Status}); err != nil {
				return nil, err
			}
			return c.readSearchInsightCandidates(ctx, tx, in.Status, in.Limit)
		case "review":
			if err := c.auditSearchDebug(ctx, tx, account, in.QuerySha256, "candidate_review", map[string]any{
				"decision": in.Decision, "querySha256": in.QuerySha256,
			}); err != nil {
				return nil, err
			}
			status := "rejected"
			if in.Decision == "approve" {
				status = "approved"
			}
			tag, err := tx.Exec(ctx, `UPDATE c_posts.post_search_query_candidates
SET status=$2, review_note=$3, reviewed_by=$4, reviewed_at=now()
WHERE query_sha256=$1 AND status <> 'published'`, in.QuerySha256, status, in.Note, account)
			if err != nil {
				return nil, err
			}
			if tag.RowsAffected() == 0 {
				return nil, postError("SEARCH_CANDIDATE_NOT_FOUND", 404)
			}
			return c.readSearchInsightCandidateByHash(ctx, tx, in.QuerySha256)
		case "promote":
			if err := c.auditSearchDebug(ctx, tx, account, in.QuerySha256, "candidate_promote", map[string]any{
				"querySha256": in.QuerySha256, "entryId": strings.TrimSpace(in.EntryID),
			}); err != nil {
				return nil, err
			}
			enabled := true
			dictInput := SearchDictionaryInput{
				Action: "upsert", EntryID: in.EntryID, Standard: in.Standard, Aliases: in.Aliases,
				Pinyin: in.Pinyin, Initials: in.Initials, CourseCode: in.CourseCode, Category: in.Category,
				Enabled: &enabled, Description: in.Description,
			}
			entryID := strings.ToLower(strings.TrimSpace(dictInput.EntryID))
			aliases := append([]string(nil), dictInput.Aliases...)
			pinyin := append([]string(nil), dictInput.Pinyin...)
			initials := append([]string(nil), dictInput.Initials...)
			if aliases == nil {
				aliases = []string{}
			}
			if pinyin == nil {
				pinyin = []string{}
			}
			if initials == nil {
				initials = []string{}
			}
			var version int64
			if err := tx.QueryRow(ctx, `SELECT nextval('c_posts.post_search_dictionary_version_seq')`).Scan(&version); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO c_posts.post_search_dictionary_entries
 (entry_id,standard,aliases,pinyin,initials,course_code,category,enabled,version,updated_by,updated_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,true,$8,$9,now())
 ON CONFLICT(entry_id) DO UPDATE SET standard=EXCLUDED.standard,aliases=EXCLUDED.aliases,pinyin=EXCLUDED.pinyin,
  initials=EXCLUDED.initials,course_code=EXCLUDED.course_code,category=EXCLUDED.category,enabled=true,
  version=EXCLUDED.version,updated_by=EXCLUDED.updated_by,updated_at=now()`,
				entryID, strings.TrimSpace(dictInput.Standard), aliases, pinyin, initials,
				strings.ToUpper(strings.TrimSpace(dictInput.CourseCode)), strings.TrimSpace(dictInput.Category), version, account); err != nil {
				return nil, err
			}
			entryCount := 0
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM c_posts.post_search_dictionary_entries`).Scan(&entryCount); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO c_posts.post_search_dictionary_versions(version,description,entry_count,published_by)
 VALUES($1,$2,$3,$4)`, version, strings.TrimSpace(dictInput.Description), entryCount, account); err != nil {
				return nil, err
			}
			if err := resetAliasDocumentStateTx(ctx, tx); err != nil {
				return nil, err
			}
			if err := c.auditSearchDebug(ctx, tx, account, "", "dictionary_publish", map[string]any{
				"version": version, "entryCount": entryCount,
			}); err != nil {
				return nil, err
			}
			tag, err := tx.Exec(ctx, `UPDATE c_posts.post_search_query_candidates
SET status='published', review_note=CASE WHEN $2='' THEN review_note ELSE $2 END,
 reviewed_by=$3, reviewed_at=COALESCE(reviewed_at,now()), published_version=$4
WHERE query_sha256=$1`, in.QuerySha256, in.Note, account, version)
			if err != nil {
				return nil, err
			}
			if tag.RowsAffected() == 0 {
				return nil, postError("SEARCH_CANDIDATE_NOT_FOUND", 404)
			}
			return map[string]any{"action": "promote", "querySha256": in.QuerySha256, "entryId": entryID, "version": version, "entryCount": entryCount, "status": "published"}, nil
		default: // export_eval
			if err := c.auditSearchDebug(ctx, tx, account, "", "export_eval", map[string]any{
				"minCount": in.MinCount, "windowDays": in.WindowDays,
			}); err != nil {
				return nil, err
			}
			rows, err := tx.Query(ctx, `SELECT term, sum(search_count)::bigint, sum(zero_count)::bigint,
 sum(research_count)::bigint, sum(page_count)::bigint
FROM c_posts.post_search_query_trends
WHERE day >= ((now() AT TIME ZONE 'UTC')::date - $2::int)
GROUP BY term
HAVING sum(search_count) >= $1
ORDER BY sum(search_count) DESC, term ASC
LIMIT 200`, in.MinCount, in.WindowDays)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			items := make([]map[string]any, 0, 64)
			for rows.Next() {
				var term string
				var searches, zero, research, pages int64
				if err := rows.Scan(&term, &searches, &zero, &research, &pages); err != nil {
					return nil, err
				}
				items = append(items, map[string]any{
					"query": term, "searchCount": searches, "zeroCount": zero,
					"researchCount": research, "pageCount": pages,
				})
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			return map[string]any{
				"action": "export_eval", "generatedAt": time.Now().UTC().Format(time.RFC3339),
				"privacy":  "aggregated-normalized-queries-no-account-or-session",
				"minCount": in.MinCount, "windowDays": in.WindowDays, "items": items,
			}, nil
		}
	})
	if err != nil {
		return PostResponse{}, err
	}
	if in.Action == "promote" {
		if reloadErr := c.reloadSearchDictionary(ctx); reloadErr != nil {
			return PostResponse{}, reloadErr
		}
	}
	return response, nil
}

func (c *Community) readSearchInsightsDashboard(ctx context.Context, tx pgx.Tx, windowDays, limit int) (any, error) {
	var searches, clicks, dwells, pages, zeroResults, reSearches, continuations, noClickQueryCount, distinctQueries int64
	var avgDwell, avgLatency float64
	if err := tx.QueryRow(ctx, `SELECT
 count(*) FILTER (WHERE event_type='search'),
 count(*) FILTER (WHERE event_type='click'),
 count(*) FILTER (WHERE event_type='dwell'),
 count(*) FILTER (WHERE event_type='page'),
 count(*) FILTER (WHERE event_type='search' AND result_count=0),
 count(*) FILTER (WHERE event_type='search' AND re_search),
 count(*) FILTER (WHERE event_type='search' AND page_continuation),
 COALESCE(avg(dwell_ms) FILTER (WHERE event_type='dwell'),0),
 COALESCE(avg(latency_ms) FILTER (WHERE event_type='search'),0),
 count(DISTINCT query_sha256) FILTER (WHERE event_type='search')
FROM c_posts.post_search_feedback_events
WHERE created_at >= now() - make_interval(days => $1)`, windowDays).Scan(
		&searches, &clicks, &dwells, &pages, &zeroResults, &reSearches, &continuations,
		&avgDwell, &avgLatency, &distinctQueries); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM (
 SELECT query_sha256 FROM c_posts.post_search_feedback_events
 WHERE created_at >= now() - make_interval(days => $1)
 GROUP BY query_sha256
 HAVING count(*) FILTER (WHERE event_type='search') > 0
   AND count(*) FILTER (WHERE event_type='click') = 0
) zero_click`, windowDays).Scan(&noClickQueryCount); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT e.query_sha256, COALESCE(t.term,''),
 count(*) FILTER (WHERE e.event_type='search'),
 count(*) FILTER (WHERE e.event_type='click'),
 count(*) FILTER (WHERE e.event_type='search' AND e.result_count=0),
 count(*) FILTER (WHERE e.event_type='search' AND e.re_search),
 count(*) FILTER (WHERE e.event_type='search' AND e.page_continuation),
 COALESCE(avg(e.dwell_ms) FILTER (WHERE e.event_type='dwell'),0)
FROM c_posts.post_search_feedback_events e
LEFT JOIN LATERAL (
 SELECT term FROM c_posts.post_search_query_trends t
 WHERE t.query_sha256=e.query_sha256 ORDER BY t.day DESC LIMIT 1
) t ON true
WHERE e.created_at >= now() - make_interval(days => $1)
GROUP BY e.query_sha256, t.term
ORDER BY 3 DESC, e.query_sha256 ASC
LIMIT $2`, windowDays, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	queries := make([]map[string]any, 0, limit)
	noClick := make([]map[string]any, 0, limit)
	for rows.Next() {
		var queryHash, term string
		var qSearches, qClicks, qZero, qResearch, qPages int64
		var qDwell float64
		if err := rows.Scan(&queryHash, &term, &qSearches, &qClicks, &qZero, &qResearch, &qPages, &qDwell); err != nil {
			return nil, err
		}
		item := map[string]any{
			"queryHash": queryHash, "term": term, "searches": qSearches, "clicks": qClicks,
			"zeroResults": qZero, "reSearches": qResearch, "pageContinuations": qPages,
			"avgDwellMs": qDwell, "noClick": qClicks == 0 && qSearches > 0,
		}
		queries = append(queries, item)
		if qClicks == 0 && qSearches > 0 && len(noClick) < 20 {
			noClick = append(noClick, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	metrics := map[string]any{
		"searches": searches, "clicks": clicks, "dwells": dwells, "pages": pages,
		"zeroResults": zeroResults, "reSearches": reSearches, "pageContinuations": continuations,
		"noClickQueries": noClickQueryCount, "distinctQueries": distinctQueries,
		"avgDwellMs": avgDwell, "avgLatencyMs": avgLatency,
	}
	if searches > 0 {
		metrics["clickRate"] = float64(clicks) / float64(searches)
		metrics["zeroResultRate"] = float64(zeroResults) / float64(searches)
		metrics["reSearchRate"] = float64(reSearches) / float64(searches)
		metrics["continuationRate"] = float64(continuations) / float64(searches)
	}
	return map[string]any{
		"action": "dashboard", "windowDays": windowDays, "metrics": metrics,
		"queries": queries, "noClickQueries": noClick,
	}, nil
}

func (c *Community) readSearchInsightCandidates(ctx context.Context, tx pgx.Tx, status string, limit int) (any, error) {
	rows, err := tx.Query(ctx, `SELECT query_sha256, term, total_count, zero_count, research_count,
 status, review_note, reviewed_at, published_version, first_seen_at, last_seen_at
FROM c_posts.post_search_query_candidates
WHERE ($1::text='' OR status=$1)
ORDER BY total_count DESC, last_seen_at DESC, query_sha256 ASC
LIMIT $2`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	for rows.Next() {
		item, err := scanSearchInsightCandidate(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"action": "candidates", "candidates": items}, nil
}

func scanSearchInsightCandidate(rows pgx.Rows) (map[string]any, error) {
	var queryHash, term, status, note string
	var total, zero, research int64
	var reviewedAt *time.Time
	var publishedVersion *int64
	var firstSeen, lastSeen time.Time
	if err := rows.Scan(&queryHash, &term, &total, &zero, &research, &status, &note,
		&reviewedAt, &publishedVersion, &firstSeen, &lastSeen); err != nil {
		return nil, err
	}
	item := map[string]any{
		"querySha256": queryHash, "term": term, "totalCount": total,
		"zeroCount": zero, "reSearchCount": research, "status": status,
		"reviewNote": note, "firstSeenAt": firstSeen.UTC().Format(time.RFC3339),
		"lastSeenAt": lastSeen.UTC().Format(time.RFC3339),
	}
	if reviewedAt != nil {
		item["reviewedAt"] = reviewedAt.UTC().Format(time.RFC3339)
	}
	if publishedVersion != nil {
		item["publishedVersion"] = *publishedVersion
	}
	return item, nil
}

func (c *Community) readSearchInsightCandidateByHash(ctx context.Context, tx pgx.Tx, queryHash string) (any, error) {
	rows, err := tx.Query(ctx, `SELECT query_sha256, term, total_count, zero_count, research_count,
 status, review_note, reviewed_at, published_version, first_seen_at, last_seen_at
FROM c_posts.post_search_query_candidates WHERE query_sha256=$1`, queryHash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, postError("SEARCH_CANDIDATE_NOT_FOUND", 404)
	}
	return scanSearchInsightCandidate(rows)
}
