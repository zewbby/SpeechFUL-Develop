package authprivacy

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/channels"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

func TestFeedLegacyCatalogKeepsDiscoveryAndPreferencesCompatiblePostgres(t *testing.T) {
	l := preparedFeedLab(t)
	ctx := context.Background()
	legacy := channels.WithLegacyCatalog(ctx)
	owner := sessionTestAccount(t, l, "legacy_catalog_owner")
	reader := sessionTestAccount(t, l, "legacy_catalog_reader")
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "兼容分类作者").IdentityID
	intent := postTestIntent(t, l, identity)
	intent.Title = "分类兼容校验"
	existing := intent.ChannelID
	for i := range 12 {
		intent.ChannelID = existing
		if i == 11 {
			intent.ChannelID = channels.DailySharingID
		}
		postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
	}
	postTestPublish(t, l)

	for _, tc := range []struct {
		name string
		ctx  context.Context
		want int
	}{
		{"legacy", legacy, 11},
		{"v2", ctx, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := PostQuery{Kind: PostFeed, Limit: 10, Incremental: true}
			n := 0
			for range tc.want + 1 {
				response, err := l.c.ReadPosts(tc.ctx, reader.SessionToken, q)
				if err != nil {
					t.Fatal(err)
				}
				page := response.Value.(posts.IncrementalFeedPage)
				for _, item := range page.Items {
					if tc.name == "legacy" && item.ChannelID != existing {
						t.Fatal("legacy feed included the new category")
					}
					n++
				}
				if page.NextCursor == nil {
					break
				}
				q.Cursor, q.Limit = *page.NextCursor, 5
			}
			if n != tc.want {
				t.Fatalf("feed count %d, want %d", n, tc.want)
			}
			response, err := l.c.SearchPosts(tc.ctx, reader.SessionToken, posts.SearchQuery{Keyword: intent.Title})
			if err != nil {
				t.Fatal(err)
			}
			if page := response.Value.(posts.FeedPage); len(page.Items) != tc.want {
				t.Fatalf("search count %d, want %d", len(page.Items), tc.want)
			}
		})
	}

	set := func(ctx context.Context, ids ...string) {
		t.Helper()
		response, err := l.c.ReplaceFeedPreferences(ctx, reader.SessionToken, posts.FeedPreferences{BlockedChannelIDs: ids})
		if err != nil || !slices.Equal(response.Value.(posts.FeedPreferences).BlockedChannelIDs, ids) {
			t.Fatalf("preference replacement: %v", err)
		}
	}
	set(ctx, channels.DailySharingID)
	set(legacy, existing)
	for _, tc := range []struct {
		ctx  context.Context
		want []string
	}{
		{legacy, []string{existing}},
		{ctx, []string{existing, channels.DailySharingID}},
	} {
		response, err := l.c.ReadPosts(tc.ctx, reader.SessionToken, PostQuery{Kind: PostFeedPreferences})
		if err != nil || !slices.Equal(response.Value.(posts.FeedPreferences).BlockedChannelIDs, tc.want) {
			t.Fatalf("preference view: %v", err)
		}
	}
}
