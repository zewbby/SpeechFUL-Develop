package authprivacy

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/channels"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

var feedDayZone = time.FixedZone("Asia/Shanghai", 8*60*60)

func recordPostView(ctx context.Context, tx pgx.Tx, account uuid.UUID, id string, at time.Time) (posts.PostView, error) {
	var owner uuid.UUID
	var authorAvailable bool
	result := posts.PostView{PostID: id}
	// Preserve projectPublicPostAuthor's integrity check without projecting the author.
	err := tx.QueryRow(ctx, `SELECT p.owner_account_id,COALESCE(v.view_count,0),
 (a.state='CLOSED' OR i.deleted_at IS NOT NULL OR (i.nickname IS NOT NULL AND i.avatar IS NOT NULL))`+
		publicPostFromSQL+` LEFT JOIN c_posts.post_view_totals v ON v.post_id=p.post_id`+publicPostWhereSQL,
		id, account).Scan(&owner, &result.ViewCount, &authorAvailable)
	if errors.Is(err, pgx.ErrNoRows) {
		return posts.PostView{}, postError("POST_NOT_FOUND", 404)
	}
	if err != nil {
		return posts.PostView{}, err
	}
	if !authorAvailable {
		return posts.PostView{}, ErrAuthorizationUnavailable
	}
	if owner == account {
		return result, nil
	}
	day := at.In(feedDayZone).Format("2006-01-02")
	// Old daily keys are unnecessary once the trusted day advances. Totals remain.
	if _, err = tx.Exec(ctx, `DELETE FROM c_posts.post_daily_views WHERE account_id=$1 AND view_day<$2::date`, account, day); err != nil {
		return result, err
	}
	inserted, err := tx.Exec(ctx, `INSERT INTO c_posts.post_daily_views(account_id,post_id,view_day) VALUES($1,$2,$3::date) ON CONFLICT(account_id,post_id,view_day) DO NOTHING`, account, id, day)
	if err != nil || inserted.RowsAffected() == 0 {
		return result, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO c_posts.post_view_totals(post_id,view_count) VALUES($1,1)
 ON CONFLICT(post_id) DO UPDATE SET view_count=c_posts.post_view_totals.view_count+1 RETURNING view_count`, id).Scan(&result.ViewCount)
	return result, err
}

func readPostViewCount(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
	var views int64
	err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT view_count FROM c_posts.post_view_totals WHERE post_id=$1),0)`, id).Scan(&views)
	return views, err
}

func readFeedPreferences(ctx context.Context, tx pgx.Tx, account uuid.UUID) (posts.FeedPreferences, int64, error) {
	p := posts.FeedPreferences{BlockedChannelIDs: []string{}}
	var revision int64
	err := tx.QueryRow(ctx, `SELECT blocked_channel_ids,revision FROM c_posts.feed_preferences WHERE account_id=$1`, account).Scan(&p.BlockedChannelIDs, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, 0, nil
	}
	return p, revision, err
}

// visibleFeedPreferences is the account setting as seen by this client.
func visibleFeedPreferences(ctx context.Context, p posts.FeedPreferences) posts.FeedPreferences {
	if channels.UsesLegacyCatalog(ctx) {
		p.BlockedChannelIDs = slices.DeleteFunc(slices.Clone(p.BlockedChannelIDs), func(id string) bool {
			return id == channels.DailySharingID
		})
	}
	return p
}

// effectiveFeedBlocks leaves stored preferences intact and excludes the new
// channel from discovery surfaces on legacy clients.
func effectiveFeedBlocks(ctx context.Context, ids []string) []string {
	if channels.UsesLegacyCatalog(ctx) && !slices.Contains(ids, channels.DailySharingID) {
		return append(slices.Clone(ids), channels.DailySharingID)
	}
	return ids
}

// ReplaceFeedPreferences replaces the complete account preference atomically.
// Replaying the same set is idempotent and does not invalidate existing cursors.
func (c *Community) ReplaceFeedPreferences(ctx context.Context, bearer [32]byte, input posts.FeedPreferences) (PostResponse, error) {
	if input.BlockedChannelIDs == nil || len(input.BlockedChannelIDs) > channels.CatalogSize {
		return PostResponse{}, postError("MALFORMED_REQUEST", 400)
	}
	ids := append([]string{}, input.BlockedChannelIDs...)
	sort.Strings(ids)
	legacy := channels.UsesLegacyCatalog(ctx)
	if legacy && slices.Contains(ids, channels.DailySharingID) {
		return PostResponse{}, postError("MALFORMED_REQUEST", 400)
	}
	for i, id := range ids {
		if _, err := posts.ParseResourceID(id); err != nil || i > 0 && id == ids[i-1] {
			return PostResponse{}, postError("MALFORMED_REQUEST", 400)
		}
	}
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT count(*)=cardinality($1::uuid[]) FROM public.channels WHERE id=ANY($1::uuid[])`, ids).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, postError("POST_CHANNEL_UNAVAILABLE", 404)
		}
		previous, _, err := readFeedPreferences(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		stored := ids
		if legacy && slices.Contains(previous.BlockedChannelIDs, channels.DailySharingID) {
			stored = append(slices.Clone(ids), channels.DailySharingID)
			sort.Strings(stored)
		}
		if !slices.Equal(previous.BlockedChannelIDs, stored) {
			if _, err = tx.Exec(ctx, `INSERT INTO c_posts.feed_preferences(account_id,blocked_channel_ids,revision) VALUES($1,$2,1)
 ON CONFLICT(account_id) DO UPDATE SET blocked_channel_ids=EXCLUDED.blocked_channel_ids,revision=c_posts.feed_preferences.revision+1`, account, stored); err != nil {
				return nil, err
			}
		}
		return posts.FeedPreferences{BlockedChannelIDs: ids}, nil
	})
}
