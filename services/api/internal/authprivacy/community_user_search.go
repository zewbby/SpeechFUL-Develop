package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// SearchUsers is the independent, privacy-preserving user/author search. It
// searches active public identities that own at least one currently visible
// anchor post; it never mixes into post relevance and never exposes internal
// account/identity IDs. Only public author fields and a visible anchor post ID
// are returned so existing author profile reads can be reused safely.
func (c *Community) SearchUsers(ctx context.Context, bearer [32]byte, in posts.UserSearchInput) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if !c.posts.search.effectiveConfig().UserSearchEnabled {
		return PostResponse{}, postError("SEARCH_USER_SEARCH_DISABLED", 409)
	}
	keyword, err := posts.NormalizeSearchKeyword(in.Keyword)
	if err != nil {
		return PostResponse{}, err
	}
	if in.Limit == 0 {
		in.Limit = 20
	}
	if in.Limit < 1 || in.Limit > 50 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	normalized := searchrelevance.NormalizeQuery(keyword)
	if normalized == "" || utf8.RuneCountInString(normalized) > 100 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if !c.PostsEnabled() {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	digest := sha256.Sum256([]byte("user-search\x00" + normalized))
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		preferences, revision, err := readFeedPreferences(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		at := time.Now().UTC()
		position := posts.CursorPosition{
			Scope: posts.CursorUserSearch, AccountID: account.String(), Limit: in.Limit,
			FilterRevision: revision, SearchKey: base64.RawURLEncoding.EncodeToString(digest[:]),
		}
		if in.Cursor != "" {
			expected := position
			position, err = c.posts.cursors.Decode(in.Cursor, expected, at)
			if err != nil {
				return nil, err
			}
		}
		var lastRank *int
		var lastName *string
		var lastID *string
		if in.Cursor != "" {
			rank := position.SearchRank
			name := position.UserSearchName
			id := position.LastID
			lastRank, lastName, lastID = &rank, &name, &id
		}
		args := []any{
			keyword,
			effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs),
			account,
			lastRank,
			lastName,
			lastID,
			in.Limit + 1,
		}
		hidden := ""
		if c.posts.hiddenPostsEnabled {
			hidden = "AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$3 AND hp.post_id=p.post_id AND hp.hidden)"
		}
		sql := `
WITH matched AS (
	SELECT i.identity_id, i.nickname, i.avatar, a.state, l.short_code,
		lower(i.nickname COLLATE pg_catalog."und-x-icu") AS sort_name,
		CASE
			WHEN lower(i.nickname COLLATE pg_catalog."und-x-icu") = lower($1::text COLLATE pg_catalog."und-x-icu") THEN 3
			WHEN strpos(lower(i.nickname COLLATE pg_catalog."und-x-icu"), lower($1::text COLLATE pg_catalog."und-x-icu")) = 1 THEN 2
			ELSE 1
		END AS match_rank,
		anchor.post_id AS anchor_post_id
	FROM public.community_identities i
	JOIN c_auth.accounts a ON a.account_id = i.account_id
	JOIN c_posts.identity_public_labels l ON l.identity_id = i.identity_id
	CROSS JOIN LATERAL (
		SELECT p.post_id
		FROM c_posts.posts p
		JOIN c_posts.publication_tasks t ON t.post_id = p.post_id
		JOIN c_posts.attempt_contents x ON x.task_id = t.task_id AND x.version = p.published_attempt_version
		WHERE t.identity_id = i.identity_id
			AND p.visibility = 'PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
			AND NOT (p.channel_id = ANY($2::uuid[]))
			AND NOT c_posts.accounts_blocked($3, p.owner_account_id)
			` + hidden + `
		ORDER BY p.published_at DESC, p.publication_ordinal DESC, p.post_id DESC
		LIMIT 1
	) anchor
	WHERE i.deleted_at IS NULL
		AND a.state = 'ACTIVE'
		AND NOT c_posts.accounts_blocked($3, i.account_id)
		AND strpos(lower(i.nickname COLLATE pg_catalog."und-x-icu"), lower($1::text COLLATE pg_catalog."und-x-icu")) > 0
)
SELECT identity_id, nickname, avatar, state, short_code, sort_name, match_rank, anchor_post_id
FROM matched
WHERE ($4::int IS NULL OR match_rank < $4
	OR (match_rank = $4 AND (sort_name COLLATE "C" > $5 COLLATE "C"
		OR (sort_name COLLATE "C" = $5 COLLATE "C" AND identity_id > $6::uuid))))
ORDER BY match_rank DESC, sort_name COLLATE "C" ASC, identity_id ASC
LIMIT $7`
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		page := posts.UserSearchPage{Items: make([]posts.UserSearchCard, 0, in.Limit)}
		var nextCursor *string
		var lastRow struct {
			rank int
			name string
			id   string
		}
		count := 0
		for rows.Next() {
			var identityID, nickname, avatar, state, shortCode, sortName string
			var rank int
			var anchorID string
			if err := rows.Scan(&identityID, &nickname, &avatar, &state, &shortCode, &sortName, &rank, &anchorID); err != nil {
				return nil, err
			}
			count++
			if count > in.Limit {
				// Keep one lookahead row only to decide whether to emit a cursor.
				break
			}
			author, err := projectPublicPostAuthor(state, nil, &nickname, &avatar, shortCode)
			if err != nil {
				return nil, err
			}
			page.Items = append(page.Items, posts.UserSearchCard{Author: author, AnchorPostID: anchorID})
			lastRow.rank, lastRow.name, lastRow.id = rank, sortName, identityID
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if count > in.Limit {
			position.SearchRank = lastRow.rank
			position.UserSearchName = lastRow.name
			position.LastID = lastRow.id
			position.LastAt = at
			position.ExpiresAt = at.Add(posts.CursorTTL)
			cursor, err := c.posts.cursors.Encode(position)
			if err != nil {
				return nil, err
			}
			nextCursor = &cursor
		}
		page.NextCursor = nextCursor
		return page, nil
	})
}
