package authprivacy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postmedia"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func (c *Community) checkPostSearchOCRSchema(ctx context.Context) error {
	if c == nil || c.pool == nil {
		return errPostSchema
	}
	var ok bool
	if err := c.pool.QueryRow(ctx, `SELECT
 to_regclass('c_posts.post_search_ocr_documents') IS NOT NULL
 AND to_regclass('c_posts.post_search_ocr_tasks') IS NOT NULL
 AND to_regclass('c_posts.post_search_ocr_backfill_state') IS NOT NULL
 AND to_regprocedure('c_posts.current_post_search_ocr_sources(uuid)') IS NOT NULL
 AND to_regprocedure('c_posts.refresh_post_search_ocr_for_post(uuid)') IS NOT NULL
 AND to_regprocedure('c_posts.sync_post_search_ocr_source()') IS NOT NULL
 AND to_regprocedure('c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer)') IS NOT NULL
 AND to_regprocedure('c_posts.correct_post_search_ocr(uuid,uuid,text,uuid)') IS NOT NULL
 AND to_regprocedure('c_posts.requeue_post_search_ocr(uuid,uuid,text)') IS NOT NULL
 AND to_regprocedure('c_posts.backfill_post_search_ocr_tasks(integer)') IS NOT NULL`).Scan(&ok); err != nil || !ok {
		return errPostSchema
	}
	return nil
}

// ocrMatchPredicate builds a safe SQL EXISTS predicate against the synchronized
// OCR documents for outer posts alias p. keywordExpr must be a lowercased text
// SQL expression available in the surrounding query.
func (c *Community) ocrMatchPredicate(keywordExpr string) string {
	return fmt.Sprintf(`EXISTS(SELECT 1 FROM c_posts.post_search_ocr_documents ocr_d WHERE ocr_d.post_id = p.post_id AND ocr_d.search_key LIKE ('%%' || encode(convert_to(%s,'UTF8'),'hex') || '%%') COLLATE "C" AND strpos(ocr_d.body_norm, %s COLLATE "C") > 0)`, keywordExpr, keywordExpr)
}

// loadOCRMatches returns the best OCR effective text per post for a keyword.
// Only bounded text snippets leave this helper; image bytes never do.
func (c *Community) loadOCRMatches(ctx context.Context, tx pgx.Tx, postIDs []string, keyword string) (map[string]string, error) {
	out := make(map[string]string)
	if len(postIDs) == 0 || keyword == "" {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (o.post_id) o.post_id::text, o.text_content
FROM c_posts.post_search_ocr_documents o
WHERE o.post_id = ANY($1::uuid[])
  AND o.search_key LIKE ('%' || encode(convert_to(lower($2::text COLLATE pg_catalog."und-x-icu"),'UTF8'),'hex') || '%') COLLATE "C"
  AND strpos(o.body_norm, lower($2::text COLLATE pg_catalog."und-x-icu") COLLATE "C") > 0
ORDER BY o.post_id, length(o.text_content) ASC`, postIDs, keyword)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var postID, text string
		if err := rows.Scan(&postID, &text); err != nil {
			return nil, err
		}
		out[postID] = searchrelevance.Snippet(text, keyword, searchrelevance.DefaultSnippetRunes)
	}
	return out, rows.Err()
}

// OCR task worker -----------------------------------------------------------------

type searchOCRTask struct {
	PostID           string
	ContentVersionID string
	OCRVersion       string
	SourceKind       string
	SourceDigest     []byte
	Attempts         int
}

const maxOCRTaskAttempts = 5

// ProcessSearchOCRTask claims and processes at most one OCR task. It returns
// false when no task is currently claimable.
func (c *Community) ProcessSearchOCRTask(ctx context.Context, workerID string) (bool, error) {
	if c == nil || c.posts == nil || c.posts.search == nil || c.posts.search.ocrClient == nil {
		return false, nil
	}
	if !c.posts.search.effectiveConfig().OCRSearchEnabled {
		return false, nil
	}
	var task searchOCRTask
	err := c.pool.QueryRow(ctx, `UPDATE c_posts.post_search_ocr_tasks t
SET state='processing', attempts=t.attempts+1, lease_owner=$1,
    lease_expires_at=now() + make_interval(secs => $2), updated_at=now()
WHERE (t.post_id,t.content_version_id,t.ocr_version) = (
 SELECT t2.post_id,t2.content_version_id,t2.ocr_version
 FROM c_posts.post_search_ocr_tasks t2
 WHERE ((t2.state IN ('pending','retry') AND t2.available_at <= now())
        OR (t2.state='processing' AND t2.lease_expires_at < now()))
 ORDER BY t2.available_at, t2.post_id, t2.content_version_id
 LIMIT 1 FOR UPDATE SKIP LOCKED)
RETURNING t.post_id::text, t.content_version_id::text, t.ocr_version, t.source_kind, t.source_digest, t.attempts`,
		workerID, 120).Scan(&task.PostID, &task.ContentVersionID, &task.OCRVersion, &task.SourceKind, &task.SourceDigest, &task.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	cfg := c.posts.search.effectiveConfig()
	image, err := c.loadOCRSourcesBytes(ctx, task)
	if err != nil {
		// Missing/stale source: remove the task without OCR; triggers already
		// invalidate OCR documents when visibility changes.
		if errors.Is(err, pgx.ErrNoRows) {
			_, _ = c.pool.Exec(ctx, `DELETE FROM c_posts.post_search_ocr_tasks
WHERE post_id=$1 AND content_version_id=$2 AND ocr_version=$3 AND state='processing' AND lease_owner=$4 AND attempts=$5`,
				task.PostID, task.ContentVersionID, task.OCRVersion, workerID, task.Attempts)
			return true, nil
		}
		return true, c.failSearchOCRTask(ctx, task, workerID, "ocr_source_unavailable")
	}
	digest := sha256.Sum256(image)
	if !bytes.Equal(digest[:], task.SourceDigest) {
		return true, c.failSearchOCRTask(ctx, task, workerID, "ocr_source_digest_mismatch")
	}
	timeout := time.Duration(cfg.OCRTimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	text, ocrErr := c.posts.search.ocrClient.Recognize(runCtx, image)
	cancel()
	if ocrErr != nil {
		code := "ocr_unavailable"
		if errors.Is(ocrErr, postmedia.ErrOCRTimeout) || errors.Is(ocrErr, context.DeadlineExceeded) {
			code = "ocr_timeout"
		} else if errors.Is(ocrErr, postmedia.ErrOCRInvalid) {
			code = "ocr_invalid"
		}
		return true, c.failSearchOCRTask(ctx, task, workerID, code)
	}
	var committed bool
	err = c.pool.QueryRow(ctx, `SELECT c_posts.commit_post_search_ocr($1::uuid,$2::uuid,$3,$4,$5,$6,$7,$8,$9)`,
		task.PostID, task.ContentVersionID, task.OCRVersion, task.SourceDigest, text,
		c.posts.search.ocrClient.Name(), c.posts.search.ocrClient.Language(), workerID, task.Attempts).Scan(&committed)
	if err != nil {
		return true, c.failSearchOCRTask(ctx, task, workerID, "ocr_commit_failed")
	}
	// A false result means the source became stale, the lease/attempt token
	// was superseded (e.g. manual correction/deadline reclaim), or a newer task
	// was queued. The SQL commit only cleans its own matching task token, so
	// the worker must not delete another owner's task here.
	return true, nil
}

func (c *Community) failSearchOCRTask(ctx context.Context, task searchOCRTask, workerID, code string) error {
	if task.Attempts >= maxOCRTaskAttempts {
		_, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_ocr_tasks
SET state='dead', last_error=$1, lease_owner=NULL, lease_expires_at=NULL, updated_at=now()
WHERE post_id=$2 AND content_version_id=$3 AND ocr_version=$4 AND state='processing'
  AND lease_owner=$5 AND attempts=$6`,
			code, task.PostID, task.ContentVersionID, task.OCRVersion, workerID, task.Attempts)
		return err
	}
	backoff := time.Duration(15*1<<min(task.Attempts-1, 6)) * time.Second
	_, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_ocr_tasks
SET state='retry', last_error=$1, available_at=now() + make_interval(secs => $2),
    lease_owner=NULL, lease_expires_at=NULL, updated_at=now()
WHERE post_id=$3 AND content_version_id=$4 AND ocr_version=$5 AND state='processing'
  AND lease_owner=$6 AND attempts=$7`,
		code, int(backoff.Seconds()), task.PostID, task.ContentVersionID, task.OCRVersion, workerID, task.Attempts)
	return err
}

func (c *Community) loadOCRSourcesBytes(ctx context.Context, task searchOCRTask) ([]byte, error) {
	var payload []byte
	if task.SourceKind == "images" {
		err := c.pool.QueryRow(ctx, `SELECT i.payload
FROM c_posts.images i
JOIN c_posts.publication_tasks pt ON pt.task_id = i.task_id
JOIN c_posts.posts p ON p.post_id = pt.post_id AND p.published_attempt_version = i.version
JOIN c_posts.attempt_contents x ON x.task_id = pt.task_id AND x.version = p.published_attempt_version
WHERE p.post_id=$1 AND i.content_version_id=$2
  AND p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
  AND i.erased_at IS NULL AND i.verified_at IS NOT NULL AND i.payload IS NOT NULL
  AND (p.edited_image_ids IS NULL OR i.content_version_id = ANY(p.edited_image_ids))`,
			task.PostID, task.ContentVersionID).Scan(&payload)
		return payload, err
	}
	err := c.pool.QueryRow(ctx, `SELECT m.payload
FROM c_posts.post_edit_media m
JOIN c_posts.posts p ON p.post_id = m.post_id
JOIN c_posts.publication_tasks pt ON pt.post_id = p.post_id
JOIN c_posts.attempt_contents x ON x.task_id = pt.task_id AND x.version = p.published_attempt_version
WHERE m.post_id=$1 AND m.content_version_id=$2 AND m.command_digest IS NULL
  AND p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
  AND p.edited_image_ids IS NOT NULL AND m.content_version_id = ANY(p.edited_image_ids)`,
		task.PostID, task.ContentVersionID).Scan(&payload)
	return payload, err
}

// ProcessSearchOCRBatch drains up to max claimable OCR tasks.
func (c *Community) ProcessSearchOCRBatch(ctx context.Context, workerID string, max int) int {
	processed := 0
	for i := 0; i < max; i++ {
		if ctx.Err() != nil {
			break
		}
		ok, err := c.ProcessSearchOCRTask(ctx, workerID)
		if err != nil {
			slog.Warn("post_search_ocr_worker_error")
			break
		}
		if !ok {
			break
		}
		processed++
	}
	return processed
}

// SearchOCRInput is the audited ADMIN OCR operations request.
type SearchOCRInput struct {
	Action           string
	PostID           string
	ContentVersionID string
	Text             string
	OCRVersion       string
}

var ocrVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func validateSearchOCRInput(in *SearchOCRInput) error {
	if in.Action != "status" && in.Action != "list" && in.Action != "correct" && in.Action != "reprocess" {
		return posts.ErrInvalidIntent
	}
	if in.OCRVersion == "" {
		in.OCRVersion = "v1"
	}
	if !ocrVersionPattern.MatchString(in.OCRVersion) {
		return posts.ErrInvalidIntent
	}
	switch in.Action {
	case "list":
		if _, err := posts.ParseResourceID(in.PostID); err != nil {
			return posts.ErrInvalidIntent
		}
	case "correct", "reprocess":
		if _, err := posts.ParseResourceID(in.PostID); err != nil {
			return posts.ErrInvalidIntent
		}
		if _, err := posts.ParseResourceID(in.ContentVersionID); err != nil {
			return posts.ErrInvalidIntent
		}
	}
	if in.Action == "correct" {
		if in.Text == "" || !utf8.ValidString(in.Text) || utf8.RuneCountInString(in.Text) > 10000 || strings.ContainsAny(in.Text, "\x00") {
			return posts.ErrInvalidIntent
		}
	}
	return nil
}

func (c *Community) ManageSearchOCR(ctx context.Context, bearer [32]byte, in SearchOCRInput) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if err := validateSearchOCRInput(&in); err != nil {
		return PostResponse{}, err
	}
	if !c.posts.search.effectiveConfig().OCRSearchEnabled {
		return PostResponse{}, postError("SEARCH_OCR_DISABLED", 409)
	}
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		role, err := moderationRole(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		if role != "ADMIN" {
			return nil, errSearchDebugDenied
		}
		switch in.Action {
		case "status":
			if err := c.auditSearchDebug(ctx, tx, account, "", "ocr_view", map[string]any{"view": "status"}); err != nil {
				return nil, err
			}
			var documents, pending, processing, retry, dead int64
			if err := tx.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM c_posts.post_search_ocr_documents),
 (SELECT count(*) FROM c_posts.post_search_ocr_tasks WHERE state='pending'),
 (SELECT count(*) FROM c_posts.post_search_ocr_tasks WHERE state='processing'),
 (SELECT count(*) FROM c_posts.post_search_ocr_tasks WHERE state='retry'),
 (SELECT count(*) FROM c_posts.post_search_ocr_tasks WHERE state='dead')`).Scan(&documents, &pending, &processing, &retry, &dead); err != nil {
				return nil, err
			}
			var ready bool
			if err := tx.QueryRow(ctx, `SELECT ready FROM c_posts.post_search_ocr_backfill_state WHERE singleton`).Scan(&ready); err != nil {
				return nil, err
			}
			return map[string]any{"action": "status", "documents": documents, "pending": pending, "processing": processing, "retry": retry, "dead": dead, "backfillReady": ready}, nil
		case "list":
			if err := c.auditSearchDebug(ctx, tx, account, "", "ocr_view", map[string]any{"view": "list", "postId": in.PostID}); err != nil {
				return nil, err
			}
			rows, err := tx.Query(ctx, `SELECT content_version_id::text, ocr_version, manually_corrected, corrected_at,
 left(text_content, 2000), updated_at
FROM c_posts.post_search_ocr_documents WHERE post_id=$1 ORDER BY content_version_id LIMIT 20`, in.PostID)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			items := make([]map[string]any, 0, 8)
			for rows.Next() {
				var contentID, version, text string
				var corrected bool
				var correctedAt *time.Time
				var updatedAt time.Time
				if err := rows.Scan(&contentID, &version, &corrected, &correctedAt, &text, &updatedAt); err != nil {
					return nil, err
				}
				item := map[string]any{"contentVersionId": contentID, "ocrVersion": version, "manuallyCorrected": corrected, "text": text, "updatedAt": updatedAt.UTC().Format(time.RFC3339)}
				if correctedAt != nil {
					item["correctedAt"] = correctedAt.UTC().Format(time.RFC3339)
				}
				items = append(items, item)
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			return map[string]any{"action": "list", "postId": in.PostID, "documents": items}, nil
		case "correct":
			if err := c.auditSearchDebug(ctx, tx, account, "", "ocr_correct", map[string]any{"postId": in.PostID, "contentVersionId": in.ContentVersionID}); err != nil {
				return nil, err
			}
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT c_posts.correct_post_search_ocr($1::uuid,$2::uuid,$3,$4)`, in.PostID, in.ContentVersionID, in.Text, account).Scan(&ok); err != nil {
				return nil, err
			}
			if !ok {
				return nil, postError("OCR_DOCUMENT_NOT_FOUND", 404)
			}
			return map[string]any{"action": "correct", "postId": in.PostID, "contentVersionId": in.ContentVersionID, "corrected": true}, nil
		default: // reprocess
			if err := c.auditSearchDebug(ctx, tx, account, "", "ocr_reprocess", map[string]any{"postId": in.PostID, "contentVersionId": in.ContentVersionID, "ocrVersion": in.OCRVersion}); err != nil {
				return nil, err
			}
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT c_posts.requeue_post_search_ocr($1::uuid,$2::uuid,$3)`, in.PostID, in.ContentVersionID, in.OCRVersion).Scan(&ok); err != nil {
				return nil, err
			}
			if !ok {
				return nil, postError("OCR_SOURCE_NOT_FOUND", 404)
			}
			return map[string]any{"action": "reprocess", "postId": in.PostID, "contentVersionId": in.ContentVersionID, "ocrVersion": in.OCRVersion, "queued": true}, nil
		}
	})
}

// unused helper anchor kept for static analysis of allowed reason labels.
var _ = posts.SearchReasonOCR
