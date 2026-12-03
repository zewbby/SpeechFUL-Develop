package authprivacy

import (
	"context"
	"errors"
	rw "github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/recommendation/transport"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

type PostReadKind string

const (
	PostComposerContext  PostReadKind = "composer"
	PostTaskList         PostReadKind = "tasks"
	PostTaskDetail       PostReadKind = "task"
	PostChannelFeed      PostReadKind = "channel"
	PostFeed             PostReadKind = "feed"
	PostViewRecord       PostReadKind = "view"
	PostFeedPreferences  PostReadKind = "feedPreferences"
	PostInteractions     PostReadKind = "interactions"
	PostInteractionBatch PostReadKind = "interactionBatch"
	PostLikeSet          PostReadKind = "likeSet"
	PostFavoriteSet      PostReadKind = "favoriteSet"
	PostDetail           PostReadKind = "post"
	PostAuthor           PostReadKind = "author"
	PostOwnList          PostReadKind = "own"
	PostLikedList        PostReadKind = "liked"
	PostFavoriteList     PostReadKind = "favorites"
	PostCapabilities     PostReadKind = "capabilities"
)

type PostQuery struct {
	Kind             PostReadKind
	ID, Cursor       string
	IdentityID       string
	Limit            int
	WindowPreviews   bool
	ImageSizes       bool
	EditCapabilities bool
	Incremental      bool
	RefreshCursor    string
	deferViewCounts  bool
}

func readOwnPostTask(ctx context.Context, tx pgx.Tx, account uuid.UUID, id string, at time.Time, mute restriction) (posts.OwnTaskDetail, error) {
	var r posts.OwnTaskDetail
	var state string
	var ownerVisible bool
	var deleted, erased *time.Time
	var title, body *string
	var tags []string
	var postVisibility string
	var cleanup bool
	var imageCount int
	var hidden bool
	err := tx.QueryRow(ctx, `SELECT t.task_id,t.post_id,t.channel_id,t.identity_id,t.latest_attempt_version,a.state,a.accepted_at,a.terminal_at,a.failure_code,t.owner_visible,i.deleted_at,x.erased_at,x.title,x.body,COALESCE(to_jsonb(x)->'tags','[]'::jsonb),p.visibility,
 EXISTS(SELECT 1 FROM c_posts.payload_cleanup q WHERE q.task_id=a.task_id AND q.version=a.version),COALESCE((to_jsonb(x)->>'image_count')::int,0),COALESCE((to_jsonb(p)->>'moderation_hidden')::boolean,false)
 FROM c_posts.publication_tasks t JOIN c_posts.publication_attempts a ON a.task_id=t.task_id AND a.version=t.latest_attempt_version
 JOIN public.community_identities i ON i.identity_id=t.identity_id JOIN c_posts.attempt_contents x ON x.task_id=a.task_id AND x.version=a.version JOIN c_posts.posts p ON p.post_id=t.post_id
 WHERE t.task_id=$1 AND t.owner_account_id=$2`, id, account).Scan(&r.Task.TaskID, &r.Task.PostID, &r.Task.ChannelID, &r.Task.IdentityID, &r.Task.AttemptVersion, &state, &r.Task.AcceptedAt, &r.Task.TerminalAt, &r.Task.FailureCode, &ownerVisible, &deleted, &erased, &title, &body, &tags, &postVisibility, &cleanup, &imageCount, &hidden)
	if err != nil {
		return r, err
	}
	r.Task.State = posts.TaskState(state)
	r.Task.AcceptedAt = r.Task.AcceptedAt.UTC()
	r.Task.ServerSortAt = r.Task.AcceptedAt
	if r.Task.TerminalAt != nil {
		utc := r.Task.TerminalAt.UTC()
		r.Task.TerminalAt = &utc
	}
	r.Task.Visible = ownerVisible && deleted == nil && (r.Task.State == posts.Accepted || r.Task.State == posts.Failed)
	r.Task.ContentAvailable = !hidden && ownerVisible && deleted == nil && erased == nil && !cleanup && title != nil && body != nil && r.Task.State != posts.Cancelled && postVisibility != "DELETED"
	if r.Task.ContentAvailable {
		r.Content = &posts.OwnTaskContent{Title: *title, Body: *body, ImageCount: imageCount, Tags: tags}
	}
	r.Task.CanCancel = r.Task.Visible && r.Task.State == posts.Accepted
	r.Task.CanHide = r.Task.Visible && r.Task.State == posts.Failed
	r.Task.CanRetry = r.Task.CanHide && r.Task.ContentAvailable && !mutedAt(mute, at)
	return r, nil
}

func (c *Community) ReadPosts(ctx context.Context, bearer [32]byte, query PostQuery) (PostResponse, error) {
	if query.IdentityID != "" {
		if query.Kind != PostOwnList {
			return PostResponse{}, posts.ErrInvalidIntent
		}
		if _, err := posts.ParseResourceID(query.IdentityID); err != nil {
			return PostResponse{}, err
		}
	}
	switch query.Kind {
	case PostTaskDetail, PostChannelFeed, PostDetail, PostAuthor, PostCapabilities, PostViewRecord:
		if _, err := posts.ParseResourceID(query.ID); err != nil {
			return PostResponse{}, err
		}
	case PostFeed:
		if query.ID != "" {
			if _, err := posts.ParseResourceID(query.ID); err != nil {
				return PostResponse{}, err
			}
		}
	case PostComposerContext, PostTaskList, PostOwnList, PostLikedList, PostFavoriteList, PostFeedPreferences:
		if query.ID != "" {
			return PostResponse{}, posts.ErrInvalidID
		}
	default:
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if query.Limit == 0 {
		query.Limit = 20
		if query.Incremental {
			query.Limit = 10
			if query.Cursor != "" || query.RefreshCursor != "" {
				query.Limit = 5
			}
		}
	}
	if query.Limit < 1 || query.Limit > 50 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if query.Incremental {
		if query.Kind != PostFeed || !c.PostsEnabled() || !c.posts.typedSearchEnabled || query.Cursor != "" && query.RefreshCursor != "" ||
			(query.Cursor == "" && query.RefreshCursor == "" && query.Limit != 10) || (query.Cursor != "" || query.RefreshCursor != "") && query.Limit != 5 {
			return PostResponse{}, posts.ErrInvalidIntent
		}
	} else if query.RefreshCursor != "" {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	if c.PostsEnabled() && c.posts.preparedFeedReads && c.nativePreparedReads() && (query.Kind == PostFeed || query.Kind == PostChannelFeed) {
		response, err := c.readPreparedFeed(ctx, bearer, query)
		if err == nil {
			capFeedPreviewExpiry(&response)
		}
		return response, err
	}
	var capability *rw.Capability
	// Read-only queries join the Gate read group; record/view and task
	// materialization keep the exclusive final commit.
	withSession := c.withPostSession
	if postReadOnlyKind(query.Kind) {
		withSession = c.withPostSessionRead
	}
	response, err := withSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, final AuthorizationDecision, mute restriction) (any, error) {
		if query.IdentityID != "" {
			var owned bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.community_identities WHERE identity_id=$1 AND account_id=$2 AND deleted_at IS NULL)`, query.IdentityID, account).Scan(&owned); err != nil {
				return nil, err
			}
			if !owned {
				return nil, postError("POST_IDENTITY_UNAVAILABLE", 409)
			}
		}
		switch query.Kind {
		case PostFeedPreferences:
			preferences, _, err := readFeedPreferences(ctx, tx, account)
			return visibleFeedPreferences(ctx, preferences), err
		case PostViewRecord:
			return recordPostView(ctx, tx, account, query.ID, final.TrustedAt)
		case PostComposerContext:
			return readPostComposerContext(ctx, tx, account)
		case PostTaskDetail:
			if err := materializePostStops(ctx, tx, account); err != nil {
				return nil, err
			}
			r, err := readOwnPostTask(ctx, tx, account, query.ID, final.TrustedAt, mute)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, postError("TASK_NOT_FOUND", 404)
			}
			return r, err
		case PostTaskList:
			if err := materializePostStops(ctx, tx, account); err != nil {
				return nil, err
			}
			return c.listPostTasks(ctx, tx, account, query, final.TrustedAt, mute)
		case PostCapabilities:
			if query.EditCapabilities && c.posts.editEnabled {
				subject, err := readPostEditSubject(ctx, tx, account, query.ID, mute, final.TrustedAt)
				if err != nil {
					return nil, err
				}
				if subject.blocked == "POST_EDIT_DELETED" {
					return nil, postError("POST_NOT_FOUND", 404)
				}
				return posts.OwnPostCapabilities{PostID: query.ID, CanDelete: true, CanEdit: subject.blocked == ""}, nil
			}
			var exists bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM c_posts.posts WHERE post_id=$1 AND owner_account_id=$2 AND visibility='PUBLISHED')`, query.ID, account).Scan(&exists)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, postError("POST_NOT_FOUND", 404)
			}
			return posts.OwnPostCapabilities{PostID: query.ID, CanDelete: true, CanEdit: false}, nil
		case PostDetail:
			r, _, err := readPublicPost(ctx, tx, account, query.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, postError("POST_NOT_FOUND", 404)
			}
			return posts.PublicPostResponse{Post: r}, err
		case PostAuthor:
			identity, err := readPublicAuthorIdentity(ctx, tx, account, query.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, postError("POST_NOT_FOUND", 404)
			}
			if err != nil {
				return nil, err
			}
			authorQuery := query
			authorQuery.IdentityID = identity
			return c.listPublicPosts(ctx, tx, account, authorQuery, final.TrustedAt)
		case PostChannelFeed, PostOwnList, PostFeed, PostLikedList, PostFavoriteList:
			value, e := c.listPublicPosts(ctx, tx, account, query, final.TrustedAt)
			if e == nil && query.Kind == PostFeed {
				capability, e = c.recommendationFeedCapability(ctx, tx, account, bearer, final, query.ID)
				if page, ok := value.(posts.IncrementalFeedPage); e == nil && ok && query.initialHomePreviews() {
					return c.feedWindowPreviews(ctx, tx, account, final.TrustedAt, page, feedWindowPostIDs(page))
				}
			}
			return value, e
		}
		return nil, posts.ErrInvalidIntent
	})
	if err == nil {
		response.Recommendation = capability
		capFeedPreviewExpiry(&response)
	}
	return response, err
}

// postReadOnlyKind reports queries whose final transaction never records a
// view, materializes task rows or writes business state beyond session renewal.
// They may validate in the shared Gate read group.
func postReadOnlyKind(kind PostReadKind) bool {
	switch kind {
	case PostComposerContext, PostChannelFeed, PostFeed, PostFeedPreferences,
		PostDetail, PostAuthor, PostOwnList, PostLikedList, PostFavoriteList,
		PostCapabilities:
		return true
	}
	return false
}

func readPostComposerContext(ctx context.Context, tx pgx.Tx, account uuid.UUID) (posts.ComposerContext, error) {
	items, err := readOwnIdentities(ctx, tx, account)
	if err != nil {
		return posts.ComposerContext{}, err
	}
	r := posts.ComposerContext{SelectionState: "SELECTION_REQUIRED"}
	if len(items) == 0 {
		r.SelectionState = "INITIAL_SETUP_REQUIRED"
		return r, nil
	}
	var last *uuid.UUID
	if err = tx.QueryRow(ctx, `SELECT last_public_identity_id FROM c_posts.account_publication_control WHERE account_id=$1`, account).Scan(&last); err != nil {
		return r, err
	}
	choose := func(id uuid.UUID) {
		value := id.String()
		r.DefaultIdentityID = &value
		r.SelectionState = "DEFAULT_AVAILABLE"
	}
	if last != nil {
		for _, item := range items {
			if item.ID == *last {
				choose(item.ID)
				return r, nil
			}
		}
	} else {
		for _, item := range items {
			if item.IsOriginal {
				choose(item.ID)
				return r, nil
			}
		}
	}
	if len(items) == 1 {
		choose(items[0].ID)
	}
	return r, nil
}

// 投影只读取当前公开状态。没有账号ID、身份ID或本人权能进入公共DTO。
const publicPostImageCount = `COALESCE(jsonb_array_length(NULLIF(to_jsonb(p)->'edited_image_ids','null'::jsonb)),(to_jsonb(x)->>'image_count')::int,0)`

// Detail and view registration use the same visibility and publication facts.
const publicPostFromSQL = ` FROM c_posts.posts p
 JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
 JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
 JOIN public.community_identities i ON i.identity_id=t.identity_id
 JOIN c_auth.accounts a ON a.account_id=p.owner_account_id
 JOIN c_posts.identity_public_labels l ON l.identity_id=i.identity_id`

const publicPostWhereSQL = ` WHERE p.post_id=$1 AND p.visibility='PUBLISHED' AND NOT COALESCE((to_jsonb(p)->>'moderation_hidden')::boolean,false) AND x.erased_at IS NULL
 AND NOT c_posts.accounts_blocked($2, p.owner_account_id)`

func readPublicPost(ctx context.Context, tx pgx.Tx, viewer uuid.UUID, id string) (posts.PublicPost, int64, error) {
	var r posts.PublicPost
	var ordinal int64
	var accountState string
	var deleted *time.Time
	var nickname, avatar *string
	var short string
	err := tx.QueryRow(ctx, `SELECT p.post_id,p.channel_id,COALESCE(to_jsonb(p)->>'edited_title',x.title),COALESCE(to_jsonb(p)->>'edited_body',x.body),p.published_at,p.publication_ordinal,a.state,i.deleted_at,i.nickname,i.avatar,l.short_code,`+publicPostImageCount+`,(to_jsonb(p)->>'edited_at')::timestamptz,to_jsonb(p)->>'edited_image_ids' IS NOT NULL,COALESCE(to_jsonb(p)->'tags','[]'::jsonb)`+
		publicPostFromSQL+publicPostWhereSQL, id, viewer).Scan(&r.PostID, &r.ChannelID, &r.Title, &r.Body, &r.PublishedAt, &ordinal, &accountState, &deleted, &nickname, &avatar, &short, &r.ImageCount, &r.EditedAt, &r.ImagesEdited, &r.Tags)
	if err != nil {
		return r, 0, err
	}
	r.PublishedAt = r.PublishedAt.UTC()
	if r.EditedAt != nil {
		at := r.EditedAt.UTC()
		r.EditedAt = &at
	}
	r.Author, err = projectPublicPostAuthor(accountState, deleted, nickname, avatar, short)
	if err != nil {
		return r, 0, err
	}
	return r, ordinal, nil
}

func projectPublicPostAuthor(accountState string, deleted *time.Time, nickname, avatar *string, short string) (posts.PublicAuthor, error) {
	switch {
	case accountState == "CLOSED":
		return posts.PublicAuthor{State: "ACCOUNT_CLOSED", ShortCode: short, Avatar: "inactive-v1"}, nil
	case deleted != nil:
		return posts.PublicAuthor{State: "DELETED", ShortCode: short, Avatar: "inactive-v1"}, nil
	case nickname == nil || avatar == nil:
		return posts.PublicAuthor{}, ErrAuthorizationUnavailable
	default:
		return posts.PublicAuthor{State: "ACTIVE", Nickname: *nickname, Avatar: *avatar}, nil
	}
}

// readPublicAuthorIdentity resolves the identity used by a publicly readable
// anchor post. The post ID is the only selector; no identity ID enters the API.
func readPublicAuthorIdentity(ctx context.Context, tx pgx.Tx, viewer uuid.UUID, postID string) (string, error) {
	var identity string
	err := tx.QueryRow(ctx, `SELECT t.identity_id::text
 FROM c_posts.posts p JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
 JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
 WHERE p.post_id=$1 AND p.visibility='PUBLISHED' AND NOT COALESCE((to_jsonb(p)->>'moderation_hidden')::boolean,false) AND x.erased_at IS NULL
 AND NOT c_posts.accounts_blocked($2, p.owner_account_id)`, postID, viewer).Scan(&identity)
	return identity, err
}

func readPublicAuthor(ctx context.Context, tx pgx.Tx, identityID string) (posts.PublicAuthor, error) {
	var accountState string
	var deleted *time.Time
	var nickname, avatar *string
	var short string
	err := tx.QueryRow(ctx, `SELECT a.state,i.deleted_at,i.nickname,i.avatar,l.short_code
 FROM public.community_identities i JOIN c_auth.accounts a ON a.account_id=i.account_id
 JOIN c_posts.identity_public_labels l ON l.identity_id=i.identity_id
 WHERE i.identity_id=$1`, identityID).Scan(&accountState, &deleted, &nickname, &avatar, &short)
	if err != nil {
		return posts.PublicAuthor{}, err
	}
	return projectPublicPostAuthor(accountState, deleted, nickname, avatar, short)
}

func postCard(r posts.PublicPost) posts.PublicPostCard {
	return posts.PublicPostCard{PostID: r.PostID, ChannelID: r.ChannelID, Title: r.Title, Tags: r.Tags, Author: r.Author, PublishedAt: r.PublishedAt}
}
func (c *Community) postCursor(ctx context.Context, tx pgx.Tx, account uuid.UUID, query PostQuery, at time.Time) (posts.CursorPosition, error) {
	scope := posts.CursorChannel
	channel := query.ID
	sequence := "publication_ordinal"
	if query.Kind == PostOwnList {
		scope = posts.CursorOwn
		channel = ""
	}
	if query.Kind == PostAuthor {
		scope = posts.CursorAuthor
		channel = ""
	}
	if query.Kind == PostLikedList {
		scope = posts.CursorLiked
		channel = ""
	}
	if query.Kind == PostFavoriteList {
		scope = posts.CursorFavorites
		channel = ""
	}
	if query.Kind == PostTaskList {
		scope = posts.CursorTask
		channel = ""
		sequence = "acceptance_ordinal"
	}
	p := posts.CursorPosition{IdentityID: query.IdentityID, Scope: scope, AccountID: account.String(), ChannelID: channel, Limit: query.Limit, ExpiresAt: at.Add(30 * time.Minute)}
	if query.Kind == PostFeed {
		p.Scope = posts.CursorFeed
		_, revision, err := readFeedPreferences(ctx, tx, account)
		if err != nil {
			return p, err
		}
		p.FilterRevision = revision
	}
	if query.Cursor != "" {
		return c.posts.cursors.Decode(query.Cursor, p, at)
	}
	sql := `SELECT COALESCE(MAX(publication_ordinal),0) FROM c_posts.posts`
	if sequence == "acceptance_ordinal" {
		sql = `SELECT COALESCE(MAX(acceptance_ordinal),0) FROM c_posts.publication_attempts`
	}
	err := tx.QueryRow(ctx, sql).Scan(&p.Ceiling)
	return p, err
}
func (c *Community) listPublicPosts(ctx context.Context, tx pgx.Tx, account uuid.UUID, query PostQuery, at time.Time) (any, error) {
	return c.listPublicPostsCaptured(ctx, tx, account, query, at, nil)
}

// capture retains the complete bounded candidate page, including lookahead,
// before public projection can produce a private preparation error.
func (c *Community) listPublicPostsCaptured(ctx context.Context, tx pgx.Tx, account uuid.UUID, query PostQuery, at time.Time, capture func(posts.CursorPosition, []string)) (any, error) {
	if c.posts.batchListReads || query.Incremental {
		return c.listPublicPostsBatchCaptured(ctx, tx, account, query, at, capture)
	}
	return c.listPublicPostsLegacyCaptured(ctx, tx, account, query, at, capture)
}

func (c *Community) listPublicPostsLegacyCaptured(ctx context.Context, tx pgx.Tx, account uuid.UUID, query PostQuery, at time.Time, capture func(posts.CursorPosition, []string)) (any, error) {
	if query.Kind == PostChannelFeed || query.Kind == PostFeed && query.ID != "" {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.channels WHERE id=$1)`, query.ID).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, postError("POST_CHANNEL_UNAVAILABLE", 404)
		}
	}
	position, err := c.postCursor(ctx, tx, account, query, at)
	if err != nil {
		return nil, err
	}
	if capture != nil {
		capture(position, nil)
	}
	var lastAt any
	var lastOrdinal any
	if !position.LastAt.IsZero() {
		lastAt = position.LastAt
		lastOrdinal = position.LastOrdinal
	}
	var channel, owner any
	if query.Kind == PostChannelFeed || query.Kind == PostFeed && query.ID != "" {
		channel = query.ID
	} else if query.Kind == PostOwnList {
		owner = account
	}
	var identity any
	if query.IdentityID != "" {
		identity = query.IdentityID
	}
	blocked := []string{}
	if query.Kind == PostFeed {
		preferences, _, e := readFeedPreferences(ctx, tx, account)
		if e != nil {
			return nil, e
		}
		blocked = effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs)
	}
	hiddenFilter := ""
	if c.posts.hiddenPostsEnabled {
		hiddenFilter = ` AND ($8::text NOT IN ('feed','channel','liked','favorites','author') OR NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$9 AND hp.post_id=p.post_id AND hp.hidden))`
	}
	rows, err := tx.Query(ctx, `SELECT p.post_id FROM c_posts.posts p JOIN c_posts.publication_tasks t ON t.post_id=p.post_id JOIN public.community_identities i ON i.identity_id=t.identity_id
 WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND p.publication_ordinal<=$1 AND ($2::uuid IS NULL OR p.channel_id=$2) AND ($3::uuid IS NULL OR (p.owner_account_id=$3 AND i.deleted_at IS NULL))
 AND ($10::uuid IS NULL OR t.identity_id=$10)
 AND NOT (p.channel_id=ANY($7::uuid[]))`+hiddenFilter+`
 AND NOT c_posts.accounts_blocked($9, p.owner_account_id)
 AND ($8::text <> 'liked' OR EXISTS(SELECT 1 FROM c_posts.post_likes l WHERE l.post_id=p.post_id AND l.account_id=$9))
 AND ($8::text <> 'favorites' OR EXISTS(SELECT 1 FROM c_posts.post_favorites f WHERE f.post_id=p.post_id AND f.account_id=$9))
 AND ($8::text NOT IN ('liked','favorites','author') OR EXISTS(SELECT 1 FROM c_posts.attempt_contents x WHERE x.task_id=t.task_id AND x.version=p.published_attempt_version AND x.erased_at IS NULL))
 AND ($4::timestamptz IS NULL OR (p.published_at,p.publication_ordinal)<($4,$5::bigint)) ORDER BY p.published_at DESC,p.publication_ordinal DESC LIMIT $6`, position.Ceiling, channel, owner, lastAt, lastOrdinal, query.Limit+1, blocked, string(query.Kind), account, identity)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if capture != nil {
		capture(position, ids)
	}
	if err != nil {
		return nil, err
	}
	page := posts.FeedPage{Items: make([]posts.PublicPostCard, 0, query.Limit)}
	feed := posts.CrossChannelFeedPage{Items: make([]posts.FeedPost, 0, query.Limit)}
	own := posts.OwnPostPage{Items: make([]posts.OwnPostCard, 0, query.Limit)}
	author := posts.AuthorProfilePage{Items: make([]posts.FeedPost, 0, query.Limit)}
	if query.Kind == PostAuthor {
		author.Author, err = readPublicAuthor(ctx, tx, query.IdentityID)
		if err != nil {
			return nil, err
		}
	}
	more := len(ids) > query.Limit
	allIDs := ids
	if more {
		ids = ids[:query.Limit]
	}
	for _, id := range ids {
		item, ordinal, e := readPublicPost(ctx, tx, account, id)
		if e != nil {
			return nil, e
		}
		card := postCard(item)
		if query.Kind == PostFeed || query.Kind == PostAuthor {
			views, e := readPostViewCount(ctx, tx, id)
			if e != nil {
				return nil, e
			}
			projection := posts.FeedPost{PublicPost: item, ViewCount: views}
			if query.ImageSizes && item.ImageCount > 0 {
				images, err := tx.Query(ctx, `SELECT display_width,display_height FROM (`+currentPostImageRows(item.ImagesEdited)+`) m ORDER BY position`, id)
				if err != nil {
					return nil, err
				}
				for images.Next() {
					var size posts.ImageSize
					if err = images.Scan(&size.Width, &size.Height); err != nil {
						images.Close()
						return nil, err
					}
					projection.ImageSizes = append(projection.ImageSizes, size)
				}
				err = images.Err()
				images.Close()
				if err != nil {
					return nil, err
				}
				if len(projection.ImageSizes) != item.ImageCount {
					return nil, ErrAuthorizationUnavailable
				}
			}
			if query.Kind == PostAuthor {
				author.Items = append(author.Items, projection)
			} else {
				feed.Items = append(feed.Items, projection)
			}
		}
		page.Items = append(page.Items, card)
		own.Items = append(own.Items, posts.OwnPostCard{Post: card, ServerSortAt: item.PublishedAt})
		position.LastAt = item.PublishedAt
		position.LastOrdinal = ordinal
	}
	if capture != nil {
		capture(position, allIDs)
	}
	if more {
		cursor, e := c.posts.cursors.Encode(position)
		if e != nil {
			return nil, e
		}
		page.NextCursor = &cursor
		feed.NextCursor = &cursor
		own.NextCursor = &cursor
		author.NextCursor = &cursor
	}
	if query.Kind == PostOwnList {
		return own, nil
	}
	if query.Kind == PostFeed {
		return feed, nil
	}
	if query.Kind == PostAuthor {
		return author, nil
	}
	return page, nil
}
func (c *Community) listPostTasks(ctx context.Context, tx pgx.Tx, account uuid.UUID, query PostQuery, at time.Time, mute restriction) (posts.OwnTaskList, error) {
	page := posts.OwnTaskList{Items: make([]posts.OwnTaskDetail, 0, query.Limit)}
	position, err := c.postCursor(ctx, tx, account, query, at)
	if err != nil {
		return page, err
	}
	var lastAt, lastID any
	if !position.LastAt.IsZero() {
		lastAt = position.LastAt
		lastID = position.LastID
	}
	rows, err := tx.Query(ctx, `SELECT t.task_id,a.acceptance_ordinal FROM c_posts.publication_tasks t JOIN c_posts.publication_attempts a ON a.task_id=t.task_id AND a.version=t.latest_attempt_version
 JOIN public.community_identities i ON i.identity_id=t.identity_id WHERE t.owner_account_id=$1 AND t.owner_visible AND i.deleted_at IS NULL AND a.state IN ('ACCEPTED','FAILED') AND a.acceptance_ordinal<=$2
 AND ($3::timestamptz IS NULL OR (a.accepted_at,t.task_id)<($3,$4::uuid)) ORDER BY a.accepted_at DESC,t.task_id DESC LIMIT $5`, account, position.Ceiling, lastAt, lastID, query.Limit+1)
	if err != nil {
		return page, err
	}
	type ref struct {
		id      string
		ordinal int64
	}
	var refs []ref
	for rows.Next() {
		var item ref
		if err = rows.Scan(&item.id, &item.ordinal); err != nil {
			break
		}
		refs = append(refs, item)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return page, err
	}
	more := len(refs) > query.Limit
	if more {
		refs = refs[:query.Limit]
	}
	for _, ref := range refs {
		item, e := readOwnPostTask(ctx, tx, account, ref.id, at, mute)
		if e != nil {
			return page, e
		}
		page.Items = append(page.Items, item)
		position.LastAt = item.Task.AcceptedAt
		position.LastID = ref.id
	}
	if more {
		cursor, e := c.posts.cursors.Encode(position)
		if e != nil {
			return page, e
		}
		page.NextCursor = &cursor
	}
	return page, nil
}
