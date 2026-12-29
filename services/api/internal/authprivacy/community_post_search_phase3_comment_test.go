package authprivacy

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func phase3CommentPostID(t *testing.T, l *lab, bearer [32]byte, identity uuid.UUID, channel, title, body string, tags []string) string {
	t.Helper()
	return phase3PublishPost(t, l, bearer, identity, channel, title, body, tags)
}

func phase3CommentSend(t *testing.T, l *lab, bearer [32]byte, post, identity, body string, rootID, targetID string) string {
	t.Helper()
	intent := comments.Intent{
		Operation: comments.Create, TaskID: uuid.NewString(), PostID: post, IdentityID: identity,
		RootCommentID: rootID, TargetCommentID: targetID, Body: body,
	}
	receipt := commentTextSend(t, l, bearer, postTestKey(t), intent)
	if receipt.State != "ACCEPTED" {
		t.Fatalf("comment not accepted: %+v", receipt)
	}
	commentTextPublish(t, l)
	own := commentTextOwn(t, l, bearer, receipt.TaskID)
	if own.PublishedCommentID == nil {
		t.Fatalf("comment not published: %+v", own)
	}
	return *own.PublishedCommentID
}

func commentSearchPage(t *testing.T, l *lab, token [32]byte, in posts.CommentSearchInput) posts.CommentSearchPage {
	t.Helper()
	response, err := l.c.SearchComments(context.Background(), token, in)
	if err != nil {
		t.Fatal(err)
	}
	page, ok := response.Value.(posts.CommentSearchPage)
	if !ok || page.Items == nil {
		t.Fatalf("missing comment search page: %+v", response.Value)
	}
	return page
}

func commentIDs(items []posts.CommentSearchCard) map[string]bool {
	out := map[string]bool{}
	for _, item := range items {
		out[item.CommentID] = true
	}
	return out
}

func TestPhase3CommentSearchVisibilityCursorAndInvalidationPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		CommentSearchEnabled: true, FiltersEnabled: true,
	}
	phase3EnableSearch(t, l, cfg, nil)
	phase3WithComments(t, l)
	owner := sessionTestAccount(t, l, "p3c_owner")
	commenter := sessionTestAccount(t, l, "p3c_commenter")
	other := sessionTestAccount(t, l, "p3c_other")
	reader := sessionTestAccount(t, l, "p3c_reader")
	channels := feedTestChannels(t, l)
	ownerID := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "评论帖作者").IdentityID
	commenterID := identityChange(t, l.c, commenter.SessionToken, "CREATE", uuid.Nil, "评论作者甲").IdentityID
	otherID := identityChange(t, l.c, other.SessionToken, "CREATE", uuid.Nil, "评论作者乙").IdentityID
	post := phase3CommentPostID(t, l, owner.SessionToken, ownerID, channels[0], "图书馆指南", "校园生活帖子", []string{"校园"})
	// A commenter-owned post is only needed to address the author block API.
	commenterPost := phase3CommentPostID(t, l, commenter.SessionToken, commenterID, channels[0], "评论作者帖子", "用于拉黑测试", nil)

	root1 := phase3CommentSend(t, l, commenter.SessionToken, post, commenterID.String(), "图书馆占座攻略数学教材", "", "")
	reply1 := phase3CommentSend(t, l, other.SessionToken, post, otherID.String(), "图书馆回复占座", root1, root1)
	root2 := phase3CommentSend(t, l, other.SessionToken, post, otherID.String(), "食堂通知窗口调整", "", "")
	_ = commenterPost

	page := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20})
	ids := commentIDs(page.Items)
	if !ids[root1] || !ids[reply1] || ids[root2] {
		t.Fatalf("comment search results wrong: %+v", page.Items)
	}
	for _, item := range page.Items {
		if item.PostID != post || item.PostTitle != "图书馆指南" || item.PostChannelID != channels[0] || item.Snippet == "" || item.Author.State != "ACTIVE" {
			t.Fatalf("comment card projection wrong: %+v", item)
		}
		if item.CommentID == reply1 && item.RootCommentID != root1 {
			t.Fatalf("reply root relation wrong: %+v", item)
		}
		if item.CommentID == root1 && item.RootCommentID != "" {
			t.Fatalf("root unexpectedly has root id: %+v", item)
		}
	}
	// When the projection state is not ready (e.g. pre-backfill), the reader
	// degrades to the direct source query with the same visibility rules.
	mustExec(t, l.cp, `UPDATE c_posts.post_search_comment_document_state SET ready=false WHERE singleton`)
	if fallback := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20}); len(fallback.Items) != 2 {
		t.Fatalf("comment direct-source fallback wrong: %+v", fallback.Items)
	}
	mustExec(t, l.cp, `UPDATE c_posts.post_search_comment_document_state SET ready=true WHERE singleton`)
	// postId / channelId scoping.
	scoped := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", PostID: post, Limit: 20})
	if len(scoped.Items) != 2 {
		t.Fatalf("postId filter wrong: %+v", scoped.Items)
	}
	wrongChannel := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", ChannelID: channels[1], Limit: 20})
	if len(wrongChannel.Items) != 0 {
		t.Fatalf("channelId filter wrong: %+v", wrongChannel.Items)
	}
	// Cursor pagination binds keyword/sort/filter identity.
	first := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 1})
	if len(first.Items) != 1 || first.NextCursor == nil {
		t.Fatalf("comment search lookahead missing: %+v", first)
	}
	second := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 1, Cursor: *first.NextCursor})
	if len(second.Items) != 1 || second.Items[0].CommentID == first.Items[0].CommentID {
		t.Fatalf("comment continuation wrong: %+v", second)
	}
	if _, err := l.c.SearchComments(ctx, reader.SessionToken, posts.CommentSearchInput{Keyword: "食堂", Limit: 1, Cursor: *first.NextCursor}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("comment cursor keyword mismatch not rejected: %v", err)
	}

	// Post moderation hide removes all comments from the index; restore
	// repopulates them through the change trigger.
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=true WHERE post_id=$1`, post)
	if got := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20}); len(got.Items) != 0 {
		t.Fatalf("hidden post comments leaked: %+v", got.Items)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_comment_documents WHERE post_id=$1`, post); n != 0 {
		t.Fatalf("hidden post comment docs not invalidated: %d", n)
	}
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=false WHERE post_id=$1`, post)
	if got := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20}); len(got.Items) != 2 {
		t.Fatalf("restored post comments missing: %+v", got.Items)
	}
	// Comment deletion invalidates its own document immediately.
	mustExec(t, l.cp, `UPDATE c_comments.tasks SET deleted_at=now() WHERE comment_id=$1`, reply1)
	if got := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20}); commentIDs(got.Items)[reply1] {
		t.Fatalf("deleted comment still searchable: %+v", got.Items)
	}
	// Root moderation hide hides the whole floor (root + replies); restore brings it back.
	mustExec(t, l.cp, `UPDATE c_comments.tasks SET moderation_hidden=true WHERE comment_id=$1`, root1)
	if got := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20}); len(got.Items) != 0 {
		t.Fatalf("hidden root floor leaked: %+v", got.Items)
	}
	mustExec(t, l.cp, `UPDATE c_comments.tasks SET moderation_hidden=false WHERE comment_id=$1`, root1)
	if got := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20}); !commentIDs(got.Items)[root1] || commentIDs(got.Items)[reply1] {
		t.Fatalf("root restore floor state wrong: %+v", got.Items)
	}
	// Author block hides the blocked author's comments while keeping others.
	blockResp, err := l.c.BlockPostAuthor(ctx, reader.SessionToken, commenterPost)
	if err != nil {
		t.Fatal(err)
	}
	blockReceipt := blockResp.Value.(posts.AuthorBlockReceipt)
	if got := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20}); commentIDs(got.Items)[root1] {
		t.Fatalf("blocked commenter returned: %+v", got.Items)
	}
	if _, err := l.c.UnblockPostAuthor(ctx, reader.SessionToken, blockReceipt.BlockID); err != nil {
		t.Fatal(err)
	}
	if got := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "图书馆", Limit: 20}); !commentIDs(got.Items)[root1] {
		t.Fatalf("unblocked commenter missing: %+v", got.Items)
	}
	// sort=latest and deleted post propagation.
	latest := commentSearchPage(t, l, reader.SessionToken, posts.CommentSearchInput{Keyword: "食堂", Sort: posts.SearchLatest, Limit: 20})
	if len(latest.Items) != 1 || latest.Items[0].CommentID != root2 {
		t.Fatalf("comment latest sort wrong: %+v", latest.Items)
	}
}
