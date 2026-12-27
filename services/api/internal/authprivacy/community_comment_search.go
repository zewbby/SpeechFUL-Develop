package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func (c *Community) checkPostSearchCommentSchema(ctx context.Context) error {
	if c == nil || c.pool == nil {
		return errPostSchema
	}
	var ok bool
	if err := c.pool.QueryRow(ctx, `SELECT
 to_regclass('c_posts.post_search_comment_documents') IS NOT NULL
 AND to_regclass('c_posts.post_search_comment_document_state') IS NOT NULL
 AND to_regprocedure('c_posts.current_post_search_comment_documents(uuid)') IS NOT NULL
 AND to_regprocedure('c_posts.refresh_post_search_comment_document(uuid)') IS NOT NULL
 AND to_regprocedure('c_posts.sync_post_search_comment_document()') IS NOT NULL
 AND to_regprocedure('c_posts.backfill_post_search_comment_documents(integer)') IS NOT NULL
 AND to_regprocedure('c_posts.reset_post_search_comment_document_state()') IS NOT NULL`).Scan(&ok); err != nil || !ok {
		return errPostSchema
	}
	return nil
}

// BackfillSearchCommentDocuments advances the comment search projection in
// bounded batches. It is safe to call from worker ticks or operator tooling;
// concurrent triggers keep live rows synchronized.
func (c *Community) BackfillSearchCommentDocuments(ctx context.Context, batchSize int) (int, error) {
	if c == nil || c.pool == nil {
		return 0, ErrAuthorizationUnavailable
	}
	if batchSize < 1 || batchSize > 10000 {
		batchSize = 1000
	}
	var processed int
	if err := c.pool.QueryRow(ctx, `SELECT c_posts.backfill_post_search_comment_documents($1)`, batchSize).Scan(&processed); err != nil {
		return 0, err
	}
	return processed, nil
}

// SearchComments searches visible comment/reply documents with the same
// visibility, block, moderation, hidden-post, channel-block and final session
// authorization checks as the rest of the community. It never searches DMs or
// non-published/private comment attempts.
func (c *Community) SearchComments(ctx context.Context, bearer [32]byte, in posts.CommentSearchInput) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	cfg := c.posts.search.effectiveConfig()
	if !cfg.CommentSearchEnabled {
		return PostResponse{}, postError("SEARCH_COMMENT_SEARCH_DISABLED", 409)
	}
	keyword, err := posts.NormalizeSearchKeyword(in.Keyword)
	if err != nil {
		return PostResponse{}, err
	}
	in.Keyword = keyword
	if in.ChannelID != "" {
		if _, err := posts.ParseResourceID(in.ChannelID); err != nil {
			return PostResponse{}, err
		}
	}
	if in.PostID != "" {
		if _, err := posts.ParseResourceID(in.PostID); err != nil {
			return PostResponse{}, err
		}
	}
	if in.Sort == "" {
		in.Sort = posts.SearchRelevance
	}
	if in.Sort != posts.SearchRelevance && in.Sort != posts.SearchLatest {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if in.Limit == 0 {
		in.Limit = 20
	}
	if in.Limit < 1 || in.Limit > 50 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	normalizedFilters, err := in.Filters.Normalize()
	if err != nil {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	in.Filters = normalizedFilters
	if !in.Filters.Empty() && !cfg.FiltersEnabled {
		return PostResponse{}, postError("SEARCH_FILTERS_DISABLED", 409)
	}
	if !c.PostsEnabled() {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	normalizedKeyword := searchrelevance.NormalizeQuery(keyword)
	if normalizedKeyword == "" {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	digestInput := "comment-search\x00" + normalizedKeyword + "\x00" + in.Sort + "\x00" + in.PostID
	digest := sha256.Sum256([]byte(digestInput))
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		if err := requirePostSearchChannel(ctx, tx, in.ChannelID); err != nil {
			return nil, err
		}
		preferences, revision, err := readFeedPreferences(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		at := time.Now().UTC()
		position := posts.CursorPosition{
			Scope: posts.CursorCommentSearch, AccountID: account.String(), ChannelID: in.ChannelID,
			Limit: in.Limit, FilterRevision: revision,
			SearchKey: digestInputKey(digest), SearchFilters: in.Filters.BindingKey(),
		}
		var ceiling time.Time
		if in.Cursor != "" {
			position, err = c.posts.cursors.Decode(in.Cursor, position, at)
			if err != nil {
				return nil, err
			}
			if position.CommentCeiling == nil {
				return nil, posts.ErrCursorInvalid
			}
			ceiling = position.CommentCeiling.UTC()
		} else {
			if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&ceiling); err != nil {
				return nil, err
			}
			ceiling = ceiling.UTC()
		}
		var ready bool
		if err := tx.QueryRow(ctx, `SELECT ready FROM c_posts.post_search_comment_document_state WHERE singleton`).Scan(&ready); err != nil {
			return nil, err
		}
		args := []any{keyword, in.Sort == posts.SearchLatest, ceiling, account, effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs)}
		filterClause, args := c.appendSearchFilterSQL(in.Filters, args)
		var sourceWhere strings.Builder
		if c.posts.hiddenPostsEnabled {
			sourceWhere.WriteString(" AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$4 AND hp.post_id=p.post_id AND hp.hidden)")
		}
		sourceWhere.WriteString(filterClause)
		if in.ChannelID != "" {
			args = append(args, in.ChannelID)
			fmt.Fprintf(&sourceWhere, " AND p.channel_id = $%d::uuid", len(args))
		}
		if in.PostID != "" {
			args = append(args, in.PostID)
			fmt.Fprintf(&sourceWhere, " AND p.post_id = $%d::uuid", len(args))
		}
		var sourceSQL string
		if ready {
			sourceSQL = `SELECT d.comment_id, d.post_id, d.root_comment_id, d.channel_id, d.published_at,
 d.author_account_id, d.author_identity_id, d.body_norm, d.search_key, a.body, t.identity_id
FROM c_posts.post_search_comment_documents d
JOIN c_comments.tasks t ON t.comment_id = d.comment_id
JOIN c_comments.attempts a ON a.task_id = t.task_id AND a.state = 'PUBLISHED'
JOIN c_posts.posts p ON p.post_id = d.post_id
JOIN c_posts.publication_tasks pt ON pt.post_id = p.post_id
JOIN c_posts.attempt_contents x ON x.task_id = pt.task_id AND x.version = p.published_attempt_version
WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
 AND t.deleted_at IS NULL AND NOT COALESCE((to_jsonb(t)->>'moderation_hidden')::boolean,false)
 AND NOT c_posts.accounts_blocked($4,t.owner_account_id)
 AND NOT c_posts.accounts_blocked($4,p.owner_account_id)
 AND NOT (p.channel_id = ANY($5::uuid[]))
 AND (t.root_comment_id IS NULL OR EXISTS(SELECT 1 FROM c_comments.tasks root WHERE root.comment_id=t.root_comment_id AND root.deleted_at IS NULL AND NOT COALESCE((to_jsonb(root)->>'moderation_hidden')::boolean,false)))
` + sourceWhere.String()
		} else {
			sourceSQL = `SELECT t.comment_id, t.post_id, t.root_comment_id, p.channel_id, COALESCE(a.terminal_at,a.accepted_at) AS published_at,
 t.owner_account_id AS author_account_id, t.identity_id AS author_identity_id,
 lower(a.body COLLATE pg_catalog."und-x-icu") COLLATE "C" AS body_norm,
 encode(convert_to(lower(a.body COLLATE pg_catalog."und-x-icu"),'UTF8'),'hex') COLLATE "C" AS search_key,
 a.body, t.identity_id
FROM c_comments.tasks t
JOIN c_comments.attempts a ON a.task_id = t.task_id AND a.state = 'PUBLISHED'
JOIN c_posts.posts p ON p.post_id = t.post_id
JOIN c_posts.publication_tasks pt ON pt.post_id = p.post_id
JOIN c_posts.attempt_contents x ON x.task_id = pt.task_id AND x.version = p.published_attempt_version
WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
 AND t.deleted_at IS NULL AND NOT COALESCE((to_jsonb(t)->>'moderation_hidden')::boolean,false)
 AND NOT c_posts.accounts_blocked($4,t.owner_account_id)
 AND NOT c_posts.accounts_blocked($4,p.owner_account_id)
 AND NOT (p.channel_id = ANY($5::uuid[]))
 AND (t.root_comment_id IS NULL OR EXISTS(SELECT 1 FROM c_comments.tasks root WHERE root.comment_id=t.root_comment_id AND root.deleted_at IS NULL AND NOT COALESCE((to_jsonb(root)->>'moderation_hidden')::boolean,false)))
` + sourceWhere.String()
		}
		cursorClause := ""
		if in.Cursor != "" {
			args = append(args, position.SearchRank, position.LastAt, position.LastID)
			cursorClause = fmt.Sprintf("WHERE (m.match_rank, m.published_at, m.comment_id) < ($%d::int, $%d::timestamptz, $%d::uuid)",
				len(args)-2, len(args)-1, len(args))
		}
		args = append(args, in.Limit+1)
		limitParam := len(args)
		sql := `WITH source AS MATERIALIZED (` + sourceSQL + `),
matched AS (
 SELECT s.*,
  CASE WHEN $2::boolean THEN 1
       WHEN s.body_norm = lower($1::text COLLATE pg_catalog."und-x-icu") COLLATE "C" THEN 3
       WHEN strpos(s.body_norm, lower($1::text COLLATE pg_catalog."und-x-icu") COLLATE "C") = 1 THEN 2
       ELSE 1 END AS match_rank
 FROM source s
 WHERE s.search_key LIKE ('%' || encode(convert_to(lower($1::text COLLATE pg_catalog."und-x-icu"),'UTF8'),'hex') || '%') COLLATE "C"
   AND strpos(s.body_norm, lower($1::text COLLATE pg_catalog."und-x-icu") COLLATE "C") > 0
   AND s.published_at <= $3
)
SELECT m.comment_id, m.post_id, m.root_comment_id, m.channel_id, m.published_at, m.match_rank,
 COALESCE(to_jsonb(p)->>'edited_title', x.title), m.body,
 acct.state, ident.deleted_at, ident.nickname, ident.avatar, l.short_code
FROM matched m
JOIN c_posts.posts p ON p.post_id = m.post_id
JOIN c_posts.publication_tasks pt ON pt.post_id = m.post_id
JOIN c_posts.attempt_contents x ON x.task_id = pt.task_id AND x.version = p.published_attempt_version
JOIN c_auth.accounts acct ON acct.account_id = m.author_account_id
JOIN public.community_identities ident ON ident.identity_id = m.author_identity_id
JOIN c_posts.identity_public_labels l ON l.identity_id = m.author_identity_id
` + cursorClause + `
ORDER BY m.match_rank DESC, m.published_at DESC, m.comment_id DESC
LIMIT $` + fmt.Sprintf("%d", limitParam)
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		page := posts.CommentSearchPage{Items: make([]posts.CommentSearchCard, 0, in.Limit)}
		count := 0
		var lastRank int
		var lastAt time.Time
		var lastID string
		for rows.Next() {
			var card posts.CommentSearchCard
			var rootCommentID, postTitle *string
			var state, shortCode string
			var deleted *time.Time
			var nickname, avatar *string
			var body string
			var rank int
			if err := rows.Scan(&card.CommentID, &card.PostID, &rootCommentID, &card.PostChannelID, &card.PublishedAt,
				&rank, &postTitle, &body, &state, &deleted, &nickname, &avatar, &shortCode); err != nil {
				return nil, err
			}
			count++
			if count > in.Limit {
				break
			}
			if rootCommentID != nil {
				card.RootCommentID = *rootCommentID
			}
			if postTitle == nil {
				return nil, ErrAuthorizationUnavailable
			}
			card.PostTitle = *postTitle
			card.PublishedAt = card.PublishedAt.UTC()
			card.Author, err = projectPublicPostAuthor(state, deleted, nickname, avatar, shortCode)
			if err != nil {
				return nil, err
			}
			card.Snippet = searchrelevance.Snippet(body, keyword, searchrelevance.DefaultSnippetRunes)
			card.HitSource = "comment"
			page.Items = append(page.Items, card)
			lastRank, lastAt, lastID = rank, card.PublishedAt, card.CommentID
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if count > in.Limit {
			ceilingCopy := ceiling
			position.SearchRank = lastRank
			position.LastAt = lastAt
			position.LastID = lastID
			position.CommentCeiling = &ceilingCopy
			position.ExpiresAt = at.Add(posts.CursorTTL)
			cursor, err := c.posts.cursors.Encode(position)
			if err != nil {
				return nil, err
			}
			page.NextCursor = &cursor
		}
		return page, nil
	})
}

func digestInputKey(digest [32]byte) string {
	return base64.RawURLEncoding.EncodeToString(digest[:])
}
