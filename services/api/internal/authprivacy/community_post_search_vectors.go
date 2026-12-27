package authprivacy

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// SearchVectorTask is one durable embedding task claimed by a worker.
type SearchVectorTask struct {
	PostID         string
	ContentHash    string
	EmbeddingModel string
	Dimension      int
	FormatVersion  string
	Attempts       int
	CreatedAt      time.Time
}

type SearchVectorTaskInfo struct {
	PostID         string     `json:"postId"`
	ContentHash    string     `json:"contentHash"`
	EmbeddingModel string     `json:"embeddingModel"`
	Dimension      int        `json:"dimension"`
	FormatVersion  string     `json:"formatVersion"`
	State          string     `json:"state"`
	Attempts       int        `json:"attempts"`
	AvailableAt    time.Time  `json:"availableAt"`
	LeaseOwner     *string    `json:"leaseOwner,omitempty"`
	LeaseExpiresAt *time.Time `json:"leaseExpiresAt,omitempty"`
	LastError      string     `json:"lastError,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

// ClaimSearchVectorTask atomically claims one pending/retry task with a lease
// and attempt token. Multiple workers are safe via FOR UPDATE SKIP LOCKED.
func (c *Community) ClaimSearchVectorTask(ctx context.Context, workerID string) (*SearchVectorTask, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return nil, ErrAuthorizationUnavailable
	}
	if workerID == "" {
		workerID = "worker"
	}
	cfg := c.posts.search.effectiveConfig()
	leaseSeconds := int(cfg.WorkerLease().Seconds())
	if leaseSeconds < 1 {
		leaseSeconds = 1
	}
	tx, err := begin(ctx, c.pool)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var task SearchVectorTask
	err = tx.QueryRow(ctx, `WITH candidate AS (
 SELECT post_id,content_hash,embedding_model,dimension,format_version
 FROM c_posts.post_search_vector_tasks
 WHERE state IN ('pending','retry') AND available_at <= now()
 ORDER BY available_at, post_id
 FOR UPDATE SKIP LOCKED LIMIT 1
)
UPDATE c_posts.post_search_vector_tasks t
 SET state='processing', attempts=t.attempts+1, lease_owner=$1,
     lease_expires_at=now() + ($2::integer * interval '1 second'), updated_at=now()
 FROM candidate c
 WHERE t.post_id=c.post_id AND t.content_hash=c.content_hash
   AND t.embedding_model=c.embedding_model AND t.dimension=c.dimension
 RETURNING t.post_id,t.content_hash,t.embedding_model,t.dimension,t.format_version,t.attempts,t.created_at`,
		workerID, leaseSeconds).Scan(&task.PostID, &task.ContentHash, &task.EmbeddingModel, &task.Dimension,
		&task.FormatVersion, &task.Attempts, &task.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	task.CreatedAt = task.CreatedAt.UTC()
	return &task, nil
}

// ProcessSearchVectorTask claims and processes at most one task. It returns
// false when the queue is empty. External calls happen outside transactions;
// vector write-back and task deletion are conditional on the exact tuple and
// lease/attempt token.
func (c *Community) ProcessSearchVectorTask(ctx context.Context, workerID string) (bool, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return false, ErrAuthorizationUnavailable
	}
	cfg := c.posts.search.effectiveConfig()
	if !cfg.VectorWorkerActive() {
		return false, nil
	}
	task, err := c.ClaimSearchVectorTask(ctx, workerID)
	if err != nil || task == nil {
		return false, err
	}
	// Recheck current visibility and content before any external call.
	var title, body string
	var tags []string
	var stateHash, formatVersion, model string
	var dimension int
	err = c.pool.QueryRow(ctx, `SELECT COALESCE(p.edited_title,x.title), COALESCE(p.edited_body,x.body), p.tags,
 s.content_hash, settings.format_version, settings.embedding_model, settings.dimension
 FROM c_posts.posts p
 JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
 JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
 JOIN c_posts.post_search_embedding_state s ON s.post_id=p.post_id
 CROSS JOIN c_posts.post_search_vector_settings settings
 WHERE p.post_id=$1 AND p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL`,
		task.PostID).Scan(&title, &body, &tags, &stateHash, &formatVersion, &model, &dimension)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = c.cancelSearchVectorTask(ctx, task, workerID)
		return true, nil
	}
	if err != nil {
		return true, err
	}
	if stateHash != task.ContentHash || formatVersion != task.FormatVersion || model != task.EmbeddingModel || dimension != task.Dimension {
		// Task is stale (content/config changed); conditional delete prevents
		// touching a newer task for the same post.
		_ = c.cancelSearchVectorTask(ctx, task, workerID)
		return true, nil
	}
	if !c.posts.search.matchesVectorSettings(model, dimension) {
		// Multi-instance/rolling-upgrade safety: never write vectors produced
		// by a client whose model/dimension differs from the DB task settings.
		if deferErr := c.deferSearchVectorTask(ctx, task, workerID, "embedding_config_mismatch"); deferErr != nil {
			return true, deferErr
		}
		return true, nil
	}
	text, hash := searchrelevance.CanonicalDocument(title, body, tags, formatVersion, cfg.MaxDocumentCodePoints)
	if hash != task.ContentHash {
		_ = c.cancelSearchVectorTask(ctx, task, workerID)
		return true, nil
	}
	vec, embedErr := c.posts.search.embedding.EmbedDocument(ctx, text)
	if embedErr != nil {
		if errors.Is(embedErr, searchrelevance.ErrEmbeddingBudget) || errors.Is(embedErr, searchrelevance.ErrEmbeddingCircuit) {
			// Quota/circuit rejection is not a failed embedding attempt. Return
			// the task to pending without consuming attempts so a batch fill or
			// initial backfill does not exhaust attempts and mark tasks dead.
			if deferErr := c.deferSearchVectorTask(ctx, task, workerID, vectorErrorCode(embedErr)); deferErr != nil {
				return true, deferErr
			}
			return true, nil
		}
		if failErr := c.failSearchVectorTask(ctx, task, workerID, embedErr, cfg); failErr != nil {
			return true, failErr
		}
		return true, nil
	}
	raw, err := searchrelevance.EncodeVector(vec, dimension)
	if err != nil {
		if failErr := c.failSearchVectorTask(ctx, task, workerID, searchrelevance.ErrEmbeddingInvalid, cfg); failErr != nil {
			return true, failErr
		}
		return true, nil
	}
	var committed bool
	if err := c.pool.QueryRow(ctx, `SELECT c_posts.commit_post_search_embedding($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, task.FormatVersion,
		workerID, task.Attempts, raw, searchrelevance.QuantizeInt8(vec), searchrelevance.QuantizeInt16(vec), searchrelevance.SignBitsBytes(vec)).Scan(&committed); err != nil {
		return true, err
	}
	if committed {
		lag := time.Since(task.CreatedAt)
		if lag < 0 {
			lag = 0
		}
		c.posts.search.metrics.RecordVectorLag(lag)
		slog.Info("post_search_vector_task", "result", "committed", "attempts", task.Attempts, "lag_ms", lag.Milliseconds())
	} else {
		// The task was cancelled/reclaimed or content changed while embedding.
		// A conditional delete avoids disturbing any newer task.
		_ = c.cancelSearchVectorTask(ctx, task, workerID)
		slog.Info("post_search_vector_task", "result", "stale", "attempts", task.Attempts)
	}
	return true, nil
}

func (c *Community) cancelSearchVectorTask(ctx context.Context, task *SearchVectorTask, workerID string) error {
	_, err := c.pool.Exec(ctx, `DELETE FROM c_posts.post_search_vector_tasks
 WHERE post_id=$1 AND content_hash=$2 AND embedding_model=$3 AND dimension=$4 AND format_version=$5
   AND state='processing' AND lease_owner=$6 AND attempts=$7`,
		task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, task.FormatVersion, workerID, task.Attempts)
	return err
}

func vectorErrorCode(err error) string {
	switch {
	case errors.Is(err, searchrelevance.ErrEmbeddingTimeout):
		return "embedding_timeout"
	case errors.Is(err, searchrelevance.ErrEmbeddingCircuit):
		return "circuit_open"
	case errors.Is(err, searchrelevance.ErrEmbeddingBudget):
		return "budget_exhausted"
	case errors.Is(err, searchrelevance.ErrEmbeddingInvalid), errors.Is(err, searchrelevance.ErrDimension), errors.Is(err, searchrelevance.ErrInvalidVector):
		return "invalid_vector"
	default:
		return "embedding_upstream"
	}
}

func retryDelay(cfg searchrelevance.Config, attempts int) time.Duration {
	base := float64(cfg.WorkerRetryInitial())
	delay := base * math.Pow(cfg.WorkerRetryFactor, float64(attempts-1))
	jitter := cfg.WorkerRetryJitter
	if jitter > 0 {
		var b [8]byte
		if _, err := rand.Read(b[:]); err == nil {
			u := float64(binary.LittleEndian.Uint64(b[:])) / float64(math.MaxUint64)
			delay *= 1 + jitter*(2*u-1)
		}
	}
	if delay < 0 {
		delay = 0
	}
	return time.Duration(delay)
}

// deferSearchVectorTask returns a claimed task to pending without consuming an
// attempt when budget or circuit protection rejects an external call.
func (c *Community) deferSearchVectorTask(ctx context.Context, task *SearchVectorTask, workerID, code string) error {
	_, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_vector_tasks
 SET state='pending', attempts=attempts-1, available_at=now() + interval '250 milliseconds',
     lease_owner=NULL, lease_expires_at=NULL, last_error=$6, updated_at=now()
 WHERE post_id=$1 AND content_hash=$2 AND embedding_model=$3 AND dimension=$4 AND format_version=$5
   AND state='processing' AND lease_owner=$7 AND attempts=$8`,
		task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, task.FormatVersion,
		code, workerID, task.Attempts)
	if err == nil {
		slog.Info("post_search_vector_task", "result", "deferred", "reason", code, "attempts", task.Attempts-1)
	}
	return err
}

func (c *Community) failSearchVectorTask(ctx context.Context, task *SearchVectorTask, workerID string, cause error, cfg searchrelevance.Config) error {
	code := vectorErrorCode(cause)
	maxAttempts := cfg.WorkerMaxAttempts
	if task.Attempts >= maxAttempts {
		_, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_vector_tasks
 SET state='dead', lease_owner=NULL, lease_expires_at=NULL, last_error=$6, updated_at=now()
 WHERE post_id=$1 AND content_hash=$2 AND embedding_model=$3 AND dimension=$4 AND format_version=$5
   AND state='processing' AND lease_owner=$7 AND attempts=$8`,
			task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, task.FormatVersion, code, workerID, task.Attempts)
		if err == nil {
			c.posts.search.metrics.RecordVectorTaskEvent(0, 1, 0)
			slog.Warn("post_search_vector_task", "result", "dead", "reason", code, "attempts", task.Attempts)
		}
		return err
	}
	delay := retryDelay(cfg, task.Attempts)
	_, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_vector_tasks
 SET state='retry', available_at=now() + ($6::double precision * interval '1 second'),
     lease_owner=NULL, lease_expires_at=NULL, last_error=$7, updated_at=now()
 WHERE post_id=$1 AND content_hash=$2 AND embedding_model=$3 AND dimension=$4 AND format_version=$5
   AND state='processing' AND lease_owner=$8 AND attempts=$9`,
		task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, task.FormatVersion,
		delay.Seconds(), code, workerID, task.Attempts)
	if err == nil {
		c.posts.search.metrics.RecordVectorTaskEvent(0, 1, 0)
		slog.Warn("post_search_vector_task", "result", "retry", "reason", code, "attempts", task.Attempts)
	}
	return err
}

// ReclaimExpiredSearchVectorTasks returns expired processing leases to retry
// (or dead when attempts are exhausted) without touching renewed leases.
func (c *Community) ReclaimExpiredSearchVectorTasks(ctx context.Context) (reclaimed int64, dead int64, err error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return 0, 0, ErrAuthorizationUnavailable
	}
	cfg := c.posts.search.effectiveConfig()
	rows, err := c.pool.Query(ctx, `UPDATE c_posts.post_search_vector_tasks
 SET state=CASE WHEN attempts >= $1 THEN 'dead' ELSE 'retry' END,
     available_at=now(), lease_owner=NULL, lease_expires_at=NULL,
     last_error=CASE WHEN attempts >= $1 THEN 'lease_expired_dead' ELSE 'lease_expired' END,
     updated_at=now()
 WHERE state='processing' AND lease_expires_at IS NOT NULL AND lease_expires_at < now()
 RETURNING state`, cfg.WorkerMaxAttempts)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			return 0, 0, err
		}
		if state == "dead" {
			dead++
		} else {
			reclaimed++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if reclaimed+dead > 0 {
		c.posts.search.metrics.RecordVectorTaskEvent(0, 0, reclaimed)
	}
	return reclaimed, dead, nil
}

// RunSearchVectorWorker runs the durable vector worker until ctx is cancelled.
func (c *Community) RunSearchVectorWorker(ctx context.Context) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return
	}
	cfg := c.posts.search.effectiveConfig()
	interval := cfg.WorkerInterval()
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	workerID := "search-worker-" + uuid.NewString()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if c.posts.search.effectiveConfig().CommentSearchEnabled {
				bctx, bcancel := context.WithTimeout(ctx, 2*time.Second)
				if _, err := c.BackfillSearchCommentDocuments(bctx, 200); err != nil {
					slog.Warn("post_search_comment_backfill_failed")
				}
				bcancel()
			}
			if c.posts.search.effectiveConfig().OCRSearchEnabled {
				octx, ocancel := context.WithTimeout(ctx, 10*time.Second)
				if _, err := c.pool.Exec(octx, `SELECT c_posts.backfill_post_search_ocr_tasks($1)`, 100); err != nil {
					slog.Warn("post_search_ocr_backfill_failed")
				}
				c.ProcessSearchOCRBatch(octx, "ocr-"+workerID, c.posts.search.effectiveConfig().OCRWorkerBatch)
				ocancel()
			}
			if c.posts.search.effectiveConfig().IndexVersioningEnabled {
				vctx, vcancel := context.WithTimeout(ctx, 10*time.Second)
				c.ProcessVersionedSearchVectorTasks(vctx, "vindex-"+workerID, c.posts.search.effectiveConfig().WorkerBatch)
				vcancel()
			}
			if !c.posts.search.effectiveConfig().VectorWorkerActive() {
				continue
			}
			stepCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := c.refreshSignIndex(stepCtx, false); err != nil {
				slog.Warn("post_search_sign_index_refresh_failed")
			}
			c.refreshDictionaryIfChanged(stepCtx)
			if err := c.RefreshSearchAliasDocuments(stepCtx, 4); err != nil {
				slog.Warn("post_search_alias_backfill_failed")
			}
			c.pruneSearchFeedbackIfDue(stepCtx)
			_, _, _ = c.ReclaimExpiredSearchVectorTasks(stepCtx)
			for i := 0; i < cfg.WorkerBatch; i++ {
				if stepCtx.Err() != nil {
					break
				}
				processed, err := c.ProcessSearchVectorTask(stepCtx, workerID)
				if err != nil {
					slog.Warn("post_search_vector_worker_error")
					break
				}
				if !processed {
					break
				}
			}
			c.RefreshSearchVectorMetrics(stepCtx)
			cancel()
		}
	}
}

// SearchBackfillOptions controls the operator backfill tool. QPS <= 0 means no
// deliberate delay (tests/CI); production operators should set a bound.
type SearchBackfillOptions struct {
	BatchSize int
	QPS       int
	DryRun    bool
	AfterID   string
}

type SearchBackfillReport struct {
	Scanned    int    `json:"scanned"`
	Enqueued   int    `json:"enqueued"`
	Skipped    int    `json:"skipped"`
	DryRun     bool   `json:"dryRun"`
	LastPostID string `json:"lastPostId,omitempty"`
	Done       bool   `json:"done"`
}

// BackfillSearchVectors scans visible posts in stable post_id order after
// AfterID and enqueues tasks for posts lacking a valid vector. It is idempotent
// and does not call the external embedding API directly.
func (c *Community) BackfillSearchVectors(ctx context.Context, opts SearchBackfillOptions) (SearchBackfillReport, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return SearchBackfillReport{DryRun: opts.DryRun}, ErrAuthorizationUnavailable
	}
	return BackfillSearchVectorsPool(ctx, c.pool, opts)
}

// BackfillSearchVectorsPool is the operator-facing implementation used by the
// search-backfill CLI. It only needs a migrated runtime connection.
func BackfillSearchVectorsPool(ctx context.Context, pool *pgxpool.Pool, opts SearchBackfillOptions) (SearchBackfillReport, error) {
	report := SearchBackfillReport{DryRun: opts.DryRun}
	if pool == nil {
		return report, ErrAuthorizationUnavailable
	}
	if opts.BatchSize == 0 {
		opts.BatchSize = 100
	}
	if opts.BatchSize < 1 || opts.BatchSize > 10000 || opts.QPS < 0 {
		return report, posts.ErrInvalidIntent
	}
	after := uuid.Nil
	if opts.AfterID != "" {
		id, err := uuid.Parse(opts.AfterID)
		if err != nil {
			return report, posts.ErrInvalidIntent
		}
		after = id
	}
	settings, err := ReadSearchVectorSettingsPool(ctx, pool)
	if err != nil {
		return report, err
	}
	rows, err := pool.Query(ctx, `SELECT p.post_id, COALESCE(s.content_hash,''), COALESCE(s.format_version,'')
 FROM c_posts.posts p
 JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
 JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
 LEFT JOIN c_posts.post_search_embedding_state s ON s.post_id=p.post_id
 WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
   AND ($1::uuid IS NULL OR p.post_id > $1)
 ORDER BY p.post_id LIMIT $2`, nullableUUID(after), opts.BatchSize)
	if err != nil {
		return report, err
	}
	type row struct {
		id, hash, format string
	}
	var batch []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.hash, &r.format); err != nil {
			rows.Close()
			return report, err
		}
		batch = append(batch, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return report, err
	}
	rows.Close()
	var delay time.Duration
	if opts.QPS > 0 {
		delay = time.Second / time.Duration(opts.QPS)
	}
	for _, r := range batch {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		report.Scanned++
		report.LastPostID = r.id
		if r.hash == "" || r.format != settings.formatVersion {
			report.Skipped++
			continue
		}
		var hasEmbedding, hasTask bool
		if err := pool.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM c_posts.post_search_embeddings WHERE post_id=$1 AND content_hash=$2 AND embedding_model=$3 AND dimension=$4),
 EXISTS(SELECT 1 FROM c_posts.post_search_vector_tasks WHERE post_id=$1 AND content_hash=$2 AND embedding_model=$3 AND dimension=$4)`,
			r.id, r.hash, settings.embeddingModel, settings.dimension).Scan(&hasEmbedding, &hasTask); err != nil {
			return report, err
		}
		if hasEmbedding || hasTask {
			report.Skipped++
			continue
		}
		if opts.DryRun {
			report.Enqueued++
			continue
		}
		tag, err := pool.Exec(ctx, `INSERT INTO c_posts.post_search_vector_tasks
 (post_id,content_hash,embedding_model,dimension,format_version,state,available_at)
 VALUES($1,$2,$3,$4,$5,'pending',now()) ON CONFLICT DO NOTHING`,
			r.id, r.hash, settings.embeddingModel, settings.dimension, settings.formatVersion)
		if err != nil {
			return report, err
		}
		if tag.RowsAffected() > 0 {
			report.Enqueued++
		} else {
			report.Skipped++
		}
		if delay > 0 {
			select {
			case <-ctx.Done():
				return report, ctx.Err()
			case <-time.After(delay):
			}
		}
	}
	report.Done = len(batch) < opts.BatchSize
	return report, nil
}

func ReadSearchVectorSettingsPool(ctx context.Context, pool *pgxpool.Pool) (searchVectorSettings, error) {
	var s searchVectorSettings
	err := pool.QueryRow(ctx, `SELECT s.format_version,s.embedding_model,s.dimension,s.max_code_points,s.configured,
 COALESCE((SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM c_posts.post_search_index_revision_seq),0)
 FROM c_posts.post_search_vector_settings s WHERE s.singleton`).Scan(&s.formatVersion, &s.embeddingModel, &s.dimension, &s.maxCodePoints, &s.configured, &s.indexRevision)
	return s, err
}

// ListSearchVectorTasks lists tasks for operator diagnostics (state may be
// empty for all states).
func (c *Community) ListSearchVectorTasks(ctx context.Context, state string, limit int) ([]SearchVectorTaskInfo, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return nil, ErrAuthorizationUnavailable
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	if state != "" && state != "pending" && state != "processing" && state != "retry" && state != "dead" {
		return nil, posts.ErrInvalidIntent
	}
	rows, err := c.pool.Query(ctx, `SELECT post_id,content_hash,embedding_model,dimension,format_version,state,attempts,
 available_at,lease_owner,lease_expires_at,last_error,created_at,updated_at
 FROM c_posts.post_search_vector_tasks
 WHERE ($1::text='' OR state=$1)
 ORDER BY available_at, post_id LIMIT $2`, state, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SearchVectorTaskInfo, 0, limit)
	for rows.Next() {
		var t SearchVectorTaskInfo
		if err := rows.Scan(&t.PostID, &t.ContentHash, &t.EmbeddingModel, &t.Dimension, &t.FormatVersion,
			&t.State, &t.Attempts, &t.AvailableAt, &t.LeaseOwner, &t.LeaseExpiresAt, &t.LastError,
			&t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		t.AvailableAt = t.AvailableAt.UTC()
		t.CreatedAt = t.CreatedAt.UTC()
		t.UpdatedAt = t.UpdatedAt.UTC()
		if t.LeaseExpiresAt != nil {
			u := t.LeaseExpiresAt.UTC()
			t.LeaseExpiresAt = &u
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RequeueDeadSearchVectorTasks resets dead tasks to pending with a fresh
// attempt budget. It is idempotent and returns the number requeued.
func (c *Community) RequeueDeadSearchVectorTasks(ctx context.Context, limit int) (int64, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return 0, ErrAuthorizationUnavailable
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	tag, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_vector_tasks t
 SET state='pending', attempts=0, available_at=now(), lease_owner=NULL, lease_expires_at=NULL,
     last_error='', updated_at=now()
 WHERE t.post_id IN (
   SELECT post_id FROM c_posts.post_search_vector_tasks
   WHERE state='dead' ORDER BY updated_at, post_id LIMIT $1 FOR UPDATE SKIP LOCKED
 )`, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ListSearchVectorTasksPool is used by the operator CLI.
func ListSearchVectorTasksPool(ctx context.Context, pool *pgxpool.Pool, state string, limit int) ([]SearchVectorTaskInfo, error) {
	if pool == nil {
		return nil, ErrAuthorizationUnavailable
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	if state != "" && state != "pending" && state != "processing" && state != "retry" && state != "dead" {
		return nil, posts.ErrInvalidIntent
	}
	rows, err := pool.Query(ctx, `SELECT post_id,content_hash,embedding_model,dimension,format_version,state,attempts,
 available_at,lease_owner,lease_expires_at,last_error,created_at,updated_at
 FROM c_posts.post_search_vector_tasks
 WHERE ($1::text='' OR state=$1)
 ORDER BY available_at, post_id LIMIT $2`, state, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SearchVectorTaskInfo, 0, limit)
	for rows.Next() {
		var t SearchVectorTaskInfo
		if err := rows.Scan(&t.PostID, &t.ContentHash, &t.EmbeddingModel, &t.Dimension, &t.FormatVersion,
			&t.State, &t.Attempts, &t.AvailableAt, &t.LeaseOwner, &t.LeaseExpiresAt, &t.LastError,
			&t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		t.AvailableAt, t.CreatedAt, t.UpdatedAt = t.AvailableAt.UTC(), t.CreatedAt.UTC(), t.UpdatedAt.UTC()
		if t.LeaseExpiresAt != nil {
			u := t.LeaseExpiresAt.UTC()
			t.LeaseExpiresAt = &u
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RequeueDeadSearchVectorTasksPool resets dead tasks to pending.
func RequeueDeadSearchVectorTasksPool(ctx context.Context, pool *pgxpool.Pool, limit int) (int64, error) {
	if pool == nil {
		return 0, ErrAuthorizationUnavailable
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	tag, err := pool.Exec(ctx, `WITH picked AS (
 SELECT ctid FROM c_posts.post_search_vector_tasks
 WHERE state='dead' ORDER BY updated_at, post_id LIMIT $1 FOR UPDATE SKIP LOCKED
)
UPDATE c_posts.post_search_vector_tasks t
 SET state='pending', attempts=0, available_at=now(), lease_owner=NULL, lease_expires_at=NULL,
     last_error='', updated_at=now()
 FROM picked WHERE t.ctid=picked.ctid`, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// SearchVectorQueueStatsPool reports backlog, oldest age and dead count.
func SearchVectorQueueStatsPool(ctx context.Context, pool *pgxpool.Pool) (backlog int64, oldestAge time.Duration, dead int64, err error) {
	var oldest *time.Time
	err = pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE state IN ('pending','processing','retry')),
 COALESCE(min(created_at) FILTER(WHERE state IN ('pending','processing','retry')), now()),
 count(*) FILTER(WHERE state='dead')
 FROM c_posts.post_search_vector_tasks`).Scan(&backlog, &oldest, &dead)
	if err != nil {
		return 0, 0, 0, err
	}
	if oldest != nil {
		oldestAge = time.Since(*oldest)
		if oldestAge < 0 {
			oldestAge = 0
		}
	}
	return backlog, oldestAge, dead, nil
}
