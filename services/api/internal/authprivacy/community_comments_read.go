package authprivacy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

type CommentQuery struct {
	ID, PostID, Cursor string
	Sort               comments.SortMode
	Replies, Expanded  bool
	Limit              int
	SnapshotRequest    string
}
type CommentAuthor struct {
	Ref      string `json:"ref"`
	Nickname string `json:"nickname"`
	Avatar   string `json:"avatar"`
	State    string `json:"state"`
}
type CommentRelation struct {
	CommentID string        `json:"commentId"`
	Author    CommentAuthor `json:"author"`
}
type TextComment struct {
	ID              string           `json:"id"`
	PostID          string           `json:"postId"`
	RootCommentID   *string          `json:"rootCommentId"`
	TargetCommentID *string          `json:"targetCommentId"`
	Body            string           `json:"body"`
	Image           any              `json:"image"`
	Author          CommentAuthor    `json:"author"`
	ReplyTo         *CommentRelation `json:"replyTo"`
	IsPostAuthor    bool             `json:"isPostAuthor"`
	PublishedAt     time.Time        `json:"publishedAt"`
	LikeCount       int64            `json:"likeCount"`
	LikedByMe       bool             `json:"likedByMe"`
	ReplyCount      int              `json:"replyCount"`
}
type TextCommentPage struct {
	SnapshotID     string        `json:"snapshotId"`
	RootCommentID  *string       `json:"rootCommentId,omitempty"`
	Comments       []TextComment `json:"comments"`
	NextCursor     *string       `json:"nextCursor"`
	TotalCount     *int          `json:"totalCount,omitempty"`
	RemainingCount *int          `json:"remainingCount,omitempty"`
}

// One visibility rule for comment context, comment pages and feed summaries.
// Includes published replies, excludes hidden/deleted roots and their floors.
func readVisibleCommentCounts(ctx context.Context, tx pgx.Tx, viewer uuid.UUID, ids []string) (map[string]int, error) {
	counts := make(map[string]int, len(ids))
	rows, err := tx.Query(ctx, `SELECT t.post_id,count(*) FROM c_comments.tasks t JOIN c_comments.attempts x ON x.task_id=t.task_id AND x.state='PUBLISHED' JOIN public.community_identities i ON i.identity_id=t.identity_id
 WHERE t.post_id=ANY($1::uuid[]) AND NOT c_posts.accounts_blocked($2,i.account_id) AND t.deleted_at IS NULL AND NOT COALESCE((to_jsonb(t)->>'moderation_hidden')::boolean,false)
 AND NOT EXISTS(SELECT 1 FROM c_comments.tasks root_row WHERE root_row.comment_id=t.root_comment_id AND (root_row.deleted_at IS NOT NULL OR COALESCE((to_jsonb(root_row)->>'moderation_hidden')::boolean,false)))
 GROUP BY t.post_id`, ids, viewer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		counts[id] = n
	}
	return counts, rows.Err()
}

func (c *Community) commentCursor(id uuid.UUID, offset int) string {
	b := make([]byte, 20)
	copy(b, id[:])
	binary.BigEndian.PutUint32(b[16:], uint32(offset))
	digest := sha256.Sum256(append([]byte("HNUHOLE/COMMENT-CURSOR/V1\x00"), b...))
	tag := c.comments.codec.IntentFingerprint(digest)
	return base64.RawURLEncoding.EncodeToString(append(b, tag[:]...))
}
func (c *Community) parseCommentCursor(s string) (uuid.UUID, int, error) {
	b, e := base64.RawURLEncoding.Strict().DecodeString(s)
	if e != nil || len(b) != 52 || base64.RawURLEncoding.EncodeToString(b) != s {
		return uuid.Nil, 0, postError("CURSOR_INVALID", 400)
	}
	var id uuid.UUID
	copy(id[:], b[:16])
	offset := binary.BigEndian.Uint32(b[16:20])
	expected, _ := base64.RawURLEncoding.DecodeString(c.commentCursor(id, int(offset)))
	if id == uuid.Nil || offset > 10000 || !hmac.Equal(b[20:], expected[20:]) {
		return uuid.Nil, 0, postError("CURSOR_INVALID", 400)
	}
	return id, int(offset), nil
}
func (c *Community) ReadComments(ctx context.Context, b [32]byte, q CommentQuery) (PostResponse, error) {
	if c.CommentsEnabled() && c.comments.preparedReads && c.nativePreparedReads() {
		return c.readCommentsPrepared(ctx, b, q, "", c.comments.snapshotConfig)
	}
	if c.CommentsEnabled() && c.comments.snapshotConfig != nil {
		return c.readCommentsWithSnapshots(ctx, b, q, "")
	}
	return c.readCommentsLegacy(ctx, b, q)
}
func (c *Community) readCommentsLegacy(ctx context.Context, b [32]byte, q CommentQuery) (PostResponse, error) {
	if _, e := posts.ParseResourceID(q.ID); e != nil {
		return PostResponse{}, e
	}
	if !q.Sort.Valid() || (q.Sort != "" && (q.Cursor != "" || q.Replies)) {
		return PostResponse{}, comments.ErrInvalid
	}
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.Limit < 1 || q.Limit > 50 {
		return PostResponse{}, comments.ErrInvalid
	}
	// Listing comments never writes comment state; only the session renewal and
	// snapshot rows share this transaction, so it validates under the Gate read
	// group.
	return c.withCommentSessionRead(ctx, b, func(tx pgx.Tx, account uuid.UUID, d AuthorizationDecision, _ restriction) (any, error) {
		postID := q.ID
		var root any
		if q.Replies {
			root = q.ID
			e := tx.QueryRow(ctx, `SELECT t.post_id::text FROM c_comments.tasks t JOIN c_comments.attempts x USING(task_id) JOIN public.community_identities ci ON ci.identity_id=t.identity_id WHERE t.comment_id=$1 AND NOT c_posts.accounts_blocked($2,ci.account_id) AND t.root_comment_id IS NULL AND t.deleted_at IS NULL AND NOT COALESCE((to_jsonb(t)->>'moderation_hidden')::boolean,false) AND NOT EXISTS(SELECT 1 FROM c_comments.tasks root_row WHERE root_row.comment_id=t.root_comment_id AND (root_row.deleted_at IS NOT NULL OR COALESCE((to_jsonb(root_row)->>'moderation_hidden')::boolean,false))) AND x.state='PUBLISHED'`, q.ID, account).Scan(&postID)
			if errors.Is(e, pgx.ErrNoRows) {
				return nil, postError("COMMENT_NOT_FOUND", 404)
			}
			if e != nil {
				return nil, e
			}
			if q.PostID != "" && q.PostID != postID {
				return nil, postError("COMMENT_NOT_FOUND", 404)
			}
		}
		var visible bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM c_posts.posts WHERE post_id=$1 AND visibility='PUBLISHED' AND NOT moderation_hidden AND NOT c_posts.accounts_blocked($2,owner_account_id))`, postID, account).Scan(&visible); e != nil {
			return nil, e
		}
		if !visible {
			return nil, postError("POST_NOT_FOUND", 404)
		}
		ids := []uuid.UUID{}
		snapshotID := uuid.New()
		offset := 0
		if q.Cursor != "" {
			var e error
			snapshotID, offset, e = c.parseCommentCursor(q.Cursor)
			if e != nil {
				return nil, e
			}
			e = tx.QueryRow(ctx, `SELECT comment_ids FROM c_comments.snapshots WHERE snapshot_id=$1 AND owner_account_id=$2 AND post_id=$3 AND root_comment_id IS NOT DISTINCT FROM $4::uuid AND expires_at>$5`, snapshotID, account, postID, root, d.TrustedAt).Scan(&ids)
			if errors.Is(e, pgx.ErrNoRows) {
				return nil, postError("CURSOR_INVALID", 400)
			}
			if e != nil {
				return nil, e
			}
			if offset > len(ids) {
				return nil, postError("CURSOR_INVALID", 400)
			}
		} else {
			rows, e := tx.Query(ctx, `SELECT t.comment_id::text,x.terminal_at,(SELECT count(*) FROM c_comments.likes l WHERE l.comment_id=t.comment_id) FROM c_comments.tasks t JOIN c_comments.attempts x USING(task_id) JOIN public.community_identities ci ON ci.identity_id=t.identity_id WHERE t.post_id=$1 AND t.root_comment_id IS NOT DISTINCT FROM $2::uuid AND x.state='PUBLISHED' AND NOT c_posts.accounts_blocked($3,ci.account_id) AND t.deleted_at IS NULL AND NOT COALESCE((to_jsonb(t)->>'moderation_hidden')::boolean,false) AND NOT EXISTS(SELECT 1 FROM c_comments.tasks root_row WHERE root_row.comment_id=t.root_comment_id AND (root_row.deleted_at IS NOT NULL OR COALESCE((to_jsonb(root_row)->>'moderation_hidden')::boolean,false))) LIMIT 10001`, postID, root, account)
			if e != nil {
				return nil, e
			}
			order := []comments.OrderItem{}
			for rows.Next() {
				var i comments.OrderItem
				if e = rows.Scan(&i.CommentID, &i.PublishedAt, &i.LikeCount); e != nil {
					break
				}
				order = append(order, i)
			}
			if e == nil {
				e = rows.Err()
			}
			rows.Close()
			if e != nil {
				return nil, e
			}
			if len(order) > 10000 {
				return nil, postError("RATE_LIMITED", 429)
			}
			kind := comments.MainComments
			if q.Replies {
				kind = comments.Replies
			}
			snapshot, e := comments.NewSortedSnapshot(kind, order, q.Sort)
			if e != nil {
				return nil, e
			}
			for i := 0; i < snapshot.Len(); i += 50 {
				page, e := snapshot.Page(i, 50)
				if e != nil {
					return nil, e
				}
				for _, item := range page.Items {
					ids = append(ids, uuid.MustParse(item.CommentID))
				}
			}
			if _, e = tx.Exec(ctx, `DELETE FROM c_comments.snapshots WHERE expires_at<=$1`, d.TrustedAt); e != nil {
				return nil, e
			}
			var count int
			if e = tx.QueryRow(ctx, `SELECT count(*) FROM c_comments.snapshots WHERE owner_account_id=$1`, account).Scan(&count); e != nil {
				return nil, e
			}
			if count >= 128 {
				return nil, &PostError{Code: "RATE_LIMITED", Status: 429, RetryAfter: 60}
			}
			if _, e = tx.Exec(ctx, `INSERT INTO c_comments.snapshots VALUES($1,$2,$3,$4,$5,$6)`, snapshotID, account, postID, root, ids, d.TrustedAt.Add(5*time.Minute)); e != nil {
				return nil, e
			}
			if q.Replies && q.Expanded {
				offset = min(5, len(ids))
			}
		}
		limit := q.Limit
		if q.Replies && !q.Expanded {
			limit = 5
			if offset != 0 {
				return nil, postError("CURSOR_INVALID", 400)
			}
		}
		end := min(offset+limit, len(ids))
		items, e := readTextComments(ctx, tx, ids[offset:end], account)
		if e != nil {
			return nil, e
		}
		r := TextCommentPage{SnapshotID: base64.RawURLEncoding.EncodeToString(snapshotID[:]), Comments: items}
		if end < len(ids) {
			cursor := c.commentCursor(snapshotID, end)
			r.NextCursor = &cursor
		}
		if q.Replies {
			remaining := len(ids) - end
			r.RemainingCount = &remaining
			r.RootCommentID = &q.ID
		} else {
			counts, e := readVisibleCommentCounts(ctx, tx, account, []string{postID})
			if e != nil {
				return nil, e
			}
			count := counts[postID]
			r.TotalCount = &count
		}
		return r, nil
	})
}

type PublishedCommentImage struct {
	MediaID          string `json:"mediaId"`
	ContentVersionID string `json:"contentVersionId"`
	PixelWidth       int    `json:"pixelWidth"`
	PixelHeight      int    `json:"pixelHeight"`
	MIME             string `json:"mimeType"`
	SaveAllowed      bool   `json:"saveAllowed"`
}

// Location uses a normal main-comment reading snapshot. The cursor opens its
// containing floor; the client can expand that floor to the exact reply ID.
type CommentLocation struct {
	SnapshotID    string  `json:"snapshotId"`
	CommentID     string  `json:"commentId"`
	RootCommentID *string `json:"rootCommentId"`
	Cursor        *string `json:"cursor"`
}

func (c *Community) LocateComment(ctx context.Context, b [32]byte, post, id string) (PostResponse, error) {
	if c.CommentsEnabled() && c.comments.preparedReads && c.nativePreparedReads() {
		return c.readCommentsPrepared(ctx, b, CommentQuery{ID: post, Limit: 50}, id, c.comments.snapshotConfig)
	}
	if c.CommentsEnabled() && c.comments.snapshotConfig != nil {
		return c.readCommentsWithSnapshots(ctx, b, CommentQuery{ID: post, Limit: 50}, id)
	}
	page, e := c.ReadComments(ctx, b, CommentQuery{ID: post, Limit: 50})
	if e != nil {
		return page, e
	}
	snapshot := page.Value.(TextCommentPage).SnapshotID
	return c.withCommentSession(ctx, b, func(tx pgx.Tx, a uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		row, e := readTextComment(ctx, tx, id, a)
		if errors.Is(e, pgx.ErrNoRows) || e == nil && row.PostID != post {
			return nil, postError("COMMENT_NOT_FOUND", 404)
		}
		if e != nil {
			return nil, e
		}
		raw, e := base64.RawURLEncoding.DecodeString(snapshot)
		if e != nil {
			return nil, e
		}
		sid, e := uuid.FromBytes(raw)
		if e != nil {
			return nil, e
		}
		var ids []uuid.UUID
		if e = tx.QueryRow(ctx, `SELECT comment_ids FROM c_comments.snapshots WHERE snapshot_id=$1 AND owner_account_id=$2`, sid, a).Scan(&ids); e != nil {
			return nil, e
		}
		floor := id
		if row.RootCommentID != nil {
			floor = *row.RootCommentID
		}
		for i, item := range ids {
			if item.String() == floor {
				cursor := c.commentCursor(sid, i/50*50)
				return CommentLocation{snapshot, id, row.RootCommentID, &cursor}, nil
			}
		}
		return nil, postError("COMMENT_NOT_FOUND", 404)
	})
}
