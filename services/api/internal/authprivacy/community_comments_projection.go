package authprivacy

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

// Page membership and ordering come from the caller's snapshot. Recheck each
// requested row against the viewer's current permissions in this transaction.
const textCommentPageSQL = `WITH visible AS MATERIALIZED (
 SELECT requested.position, t.task_id, x.version, t.comment_id, t.post_id, t.root_comment_id,
        t.target_comment_id, t.identity_id, target.identity_id AS target_identity,
        x.body, x.terminal_at, x.image->>'mediaId' AS media_id, t.identity_id=p.identity_id AS is_post_author
 FROM unnest($1::uuid[]) WITH ORDINALITY requested(id,position)
 JOIN c_comments.tasks t ON t.comment_id=requested.id
 JOIN c_comments.attempts x ON x.task_id=t.task_id AND x.state='PUBLISHED'
 JOIN c_posts.posts pp ON pp.post_id=t.post_id AND pp.visibility='PUBLISHED' AND NOT pp.moderation_hidden
 JOIN c_posts.publication_tasks p ON p.post_id=t.post_id
 LEFT JOIN c_comments.tasks target ON target.comment_id=t.target_comment_id
 WHERE t.deleted_at IS NULL AND NOT COALESCE((to_jsonb(t)->>'moderation_hidden')::boolean,false)
 AND NOT c_posts.accounts_blocked($2,pp.owner_account_id)
 AND NOT EXISTS (SELECT 1 FROM c_comments.tasks root WHERE root.comment_id=t.root_comment_id
                 AND (root.deleted_at IS NOT NULL OR COALESCE((to_jsonb(root)->>'moderation_hidden')::boolean,false)))
), authors AS MATERIALIZED (
 SELECT i.identity_id, l.short_code, i.nickname, i.avatar, i.deleted_at, a.state
 FROM (SELECT identity_id FROM visible UNION SELECT target_identity FROM visible WHERE target_identity IS NOT NULL) wanted
 JOIN public.community_identities i ON i.identity_id=wanted.identity_id
 JOIN c_auth.accounts a ON a.account_id=i.account_id
 JOIN c_posts.identity_public_labels l ON l.identity_id=i.identity_id
 WHERE NOT c_posts.accounts_blocked($2,i.account_id)
)
SELECT v.comment_id::text, v.post_id::text, v.root_comment_id::text, v.target_comment_id::text,
       v.body, v.terminal_at, v.is_post_author,
       CASE WHEN v.root_comment_id IS NULL THEN (
         SELECT count(*) FROM c_comments.tasks z
         JOIN c_comments.attempts x ON x.task_id=z.task_id AND x.state='PUBLISHED'
         JOIN public.community_identities i ON i.identity_id=z.identity_id
         WHERE z.post_id=v.post_id AND z.root_comment_id=v.comment_id AND z.deleted_at IS NULL
           AND NOT COALESCE((to_jsonb(z)->>'moderation_hidden')::boolean,false)
           AND NOT c_posts.accounts_blocked($2,i.account_id)
       ) ELSE 0 END,
       likes.total, likes.mine, author.short_code, author.nickname, author.avatar, author.deleted_at, author.state,
       reply.short_code, reply.nickname, reply.avatar, reply.deleted_at, reply.state,
       m.content_version_id::text, m.metadata, v.media_id
FROM visible v JOIN authors author ON author.identity_id=v.identity_id
LEFT JOIN authors reply ON reply.identity_id=v.target_identity
LEFT JOIN c_comments.images m ON m.task_id=v.task_id AND m.version=v.version AND m.payload IS NOT NULL AND m.erased_at IS NULL
CROSS JOIN LATERAL (
 SELECT count(*) AS total, COALESCE(bool_or(l.account_id=$2),false) AS mine
 FROM c_comments.likes l WHERE l.comment_id=v.comment_id
) likes
ORDER BY v.position`

func projectCommentAuthor(ref, state string, nickname, avatar *string, deleted *time.Time) (CommentAuthor, error) {
	author := CommentAuthor{Ref: ref, State: "ACTIVE"}
	switch {
	case state == "CLOSED":
		author.State = "ACCOUNT_CLOSED"
	case deleted != nil:
		author.State = "IDENTITY_DELETED"
	case nickname == nil || avatar == nil:
		return CommentAuthor{}, ErrAuthorizationUnavailable
	default:
		author.Nickname, author.Avatar = *nickname, *avatar
		return author, nil
	}
	author.Nickname, author.Avatar = "已停用身份 "+ref, "inactive-v1"
	return author, nil
}

func scanTextComment(row pgx.CollectableRow) (TextComment, error) {
	var item TextComment
	var authorRef, authorState string
	var nickname, avatar, replyRef, replyNickname, replyAvatar, replyState *string
	var deleted, replyDeleted *time.Time
	var contentID, mediaID *string
	var metadata []byte
	err := row.Scan(&item.ID, &item.PostID, &item.RootCommentID, &item.TargetCommentID,
		&item.Body, &item.PublishedAt, &item.IsPostAuthor, &item.ReplyCount, &item.LikeCount, &item.LikedByMe,
		&authorRef, &nickname, &avatar, &deleted, &authorState, &replyRef, &replyNickname, &replyAvatar, &replyDeleted, &replyState,
		&contentID, &metadata, &mediaID)
	if err != nil {
		return item, err
	}
	item.PublishedAt = item.PublishedAt.UTC()
	item.Author, err = projectCommentAuthor(authorRef, authorState, nickname, avatar, deleted)
	if err != nil {
		return item, err
	}
	// A blocked target omits the reply-to relation while the reply stays visible.
	if replyRef != nil {
		author, err := projectCommentAuthor(*replyRef, *replyState, replyNickname, replyAvatar, replyDeleted)
		if err != nil {
			return item, err
		}
		item.ReplyTo = &CommentRelation{CommentID: *item.TargetCommentID, Author: author}
	}
	if contentID != nil {
		var meta struct {
			Width  int    `json:"displayWidth"`
			Height int    `json:"displayHeight"`
			MIME   string `json:"mimeType"`
		}
		if mediaID == nil || json.Unmarshal(metadata, &meta) != nil {
			return item, ErrAuthorizationUnavailable
		}
		item.Image = PublishedCommentImage{*mediaID, *contentID, meta.Width, meta.Height, meta.MIME, true}
	}
	return item, nil
}

func readTextComments(ctx context.Context, tx pgx.Tx, ids []uuid.UUID, account uuid.UUID) ([]TextComment, error) {
	if len(ids) == 0 {
		return []TextComment{}, nil
	}
	defer readtiming.Span(ctx, "comment_projection")()
	rows, err := tx.Query(ctx, textCommentPageSQL, ids, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanTextComment)
}

func readTextComment(ctx context.Context, tx pgx.Tx, id string, account uuid.UUID) (TextComment, error) {
	commentID, err := uuid.Parse(id)
	if err != nil {
		return TextComment{}, err
	}
	items, err := readTextComments(ctx, tx, []uuid.UUID{commentID}, account)
	if err != nil {
		return TextComment{}, err
	}
	if len(items) == 0 {
		return TextComment{}, pgx.ErrNoRows
	}
	return items[0], nil
}
