package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func (c *Community) checkPostSearchIndexVersionSchema(ctx context.Context) error {
	if c == nil || c.pool == nil {
		return errPostSchema
	}
	var ok bool
	if err := c.pool.QueryRow(ctx, `SELECT
 to_regclass('c_posts.post_search_index_versions') IS NOT NULL
 AND to_regclass('c_posts.post_search_versioned_embeddings') IS NOT NULL
 AND to_regclass('c_posts.post_search_versioned_embedding_state') IS NOT NULL
 AND to_regclass('c_posts.post_search_versioned_vector_tasks') IS NOT NULL
 AND to_regclass('c_posts.post_search_versioned_backfill_state') IS NOT NULL
 AND to_regclass('c_posts.post_search_index_evaluations') IS NOT NULL
 AND to_regprocedure('c_posts.register_post_search_index_version(text,text,integer,text,integer,text,uuid)') IS NOT NULL
 AND to_regprocedure('c_posts.backfill_post_search_versioned_embeddings(text,integer)') IS NOT NULL
 AND to_regprocedure('c_posts.commit_post_search_versioned_embedding(text,uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea)') IS NOT NULL
 AND to_regprocedure('c_posts.switch_post_search_index_version(text)') IS NOT NULL
 AND to_regprocedure('c_posts.retire_post_search_index_version(text)') IS NOT NULL
 AND to_regprocedure('c_posts.record_post_search_index_evaluation(text,text,text,text,text,jsonb,text,boolean,uuid)') IS NOT NULL
 AND to_regprocedure('c_posts.import_post_search_versioned_embedding(text,uuid,text,text,integer,text,bytea,bytea,bytea,bytea)') IS NOT NULL`).Scan(&ok); err != nil || !ok {
		return errPostSchema
	}
	return nil
}

func (c *Community) readResolvedSearchVectorSettingsPool(ctx context.Context) (searchVectorSettings, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return searchVectorSettings{}, ErrAuthorizationUnavailable
	}
	cfg := c.posts.search.effectiveConfig()
	if !cfg.IndexVersioningEnabled {
		return ReadSearchVectorSettingsPool(ctx, c.pool)
	}
	var version, model, format string
	var dim, maxCP int
	var revision int64
	err := c.pool.QueryRow(ctx, `SELECT version,embedding_model,dimension,format_version,max_code_points,revision
 FROM c_posts.post_search_index_versions WHERE state='active'`).Scan(&version, &model, &dim, &format, &maxCP, &revision)
	if err != nil {
		return searchVectorSettings{}, err
	}
	if version == "v1" {
		s, lerr := ReadSearchVectorSettingsPool(ctx, c.pool)
		if lerr != nil {
			return s, lerr
		}
		s.indexVersion = "v1"
		return s, nil
	}
	return searchVectorSettings{formatVersion: format, embeddingModel: model, dimension: dim,
		maxCodePoints: maxCP, configured: true, indexRevision: revision, indexVersion: version, versioned: true}, nil
}

func (s *searchServices) embeddingClientForVersion(model string, dimension int) (searchrelevance.EmbeddingClient, error) {
	if s == nil || s.embedding == nil {
		return nil, ErrAuthorizationUnavailable
	}
	client := s.embedding.Client()
	if client == nil {
		return nil, ErrAuthorizationUnavailable
	}
	if client.Model() == model && client.Dimension() == dimension {
		return client, nil
	}
	if _, mock := client.(*searchrelevance.MockEmbeddingClient); mock {
		return searchrelevance.NewMockEmbeddingClient(model, dimension), nil
	}
	return nil, searchrelevance.ErrEmbeddingUpstream
}

type versionedVectorTask struct {
	Version        string
	PostID         string
	ContentHash    string
	EmbeddingModel string
	Dimension      int
	FormatVersion  string
	Attempts       int
	MaxCodePoints  int
	CreatedAt      time.Time
}

// ProcessVersionedSearchVectorTask claims and processes at most one shadow or
// active versioned embedding task. It never mixes model/dimension settings.
func (c *Community) ProcessVersionedSearchVectorTask(ctx context.Context, workerID string) (bool, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return false, ErrAuthorizationUnavailable
	}
	cfg := c.posts.search.effectiveConfig()
	if !cfg.IndexVersioningEnabled {
		return false, nil
	}
	var task versionedVectorTask
	err := c.pool.QueryRow(ctx, `WITH picked AS (
 SELECT t2.index_version,t2.post_id,t2.content_hash,t2.embedding_model,t2.dimension
 FROM c_posts.post_search_versioned_vector_tasks t2
 JOIN c_posts.post_search_index_versions v ON v.version=t2.index_version
 WHERE ((t2.state IN ('pending','retry') AND t2.available_at <= now())
        OR (t2.state='processing' AND t2.lease_expires_at < now()))
   AND v.state IN ('shadow','active','inactive') AND v.version<>'v1'
 ORDER BY t2.available_at, t2.index_version, t2.post_id
 LIMIT 1 FOR UPDATE SKIP LOCKED)
UPDATE c_posts.post_search_versioned_vector_tasks t
SET state='processing', attempts=t.attempts+1, lease_owner=$1,
    lease_expires_at=now() + make_interval(secs => $2), updated_at=now()
FROM picked, c_posts.post_search_index_versions v
WHERE t.index_version=picked.index_version AND t.post_id=picked.post_id AND t.content_hash=picked.content_hash
  AND t.embedding_model=picked.embedding_model AND t.dimension=picked.dimension AND v.version=t.index_version
RETURNING t.index_version, t.post_id::text, t.content_hash, t.embedding_model, t.dimension, t.format_version, t.attempts, v.max_code_points, t.created_at`,
		workerID, 120).Scan(&task.Version, &task.PostID, &task.ContentHash, &task.EmbeddingModel, &task.Dimension, &task.FormatVersion, &task.Attempts, &task.MaxCodePoints, &task.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var title, body string
	var tags []string
	var stateHash string
	err = c.pool.QueryRow(ctx, `SELECT COALESCE(p.edited_title,x.title), COALESCE(p.edited_body,x.body), p.tags, st.content_hash
FROM c_posts.posts p
JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
JOIN c_posts.post_search_versioned_embedding_state st ON st.index_version=$2 AND st.post_id=p.post_id
WHERE p.post_id=$1 AND p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL`,
		task.PostID, task.Version).Scan(&title, &body, &tags, &stateHash)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = c.cancelVersionedVectorTask(ctx, task, workerID)
		return true, nil
	}
	if err != nil {
		return true, err
	}
	if stateHash != task.ContentHash {
		_ = c.cancelVersionedVectorTask(ctx, task, workerID)
		return true, nil
	}
	maxCodePoints := task.MaxCodePoints
	if maxCodePoints <= 0 {
		maxCodePoints = cfg.MaxDocumentCodePoints
	}
	text, hash := searchrelevance.CanonicalDocument(title, body, tags, task.FormatVersion, maxCodePoints)
	if hash != task.ContentHash {
		_ = c.cancelVersionedVectorTask(ctx, task, workerID)
		return true, nil
	}
	client, cerr := c.posts.search.embeddingClientForVersion(task.EmbeddingModel, task.Dimension)
	if cerr != nil {
		_ = c.deferVersionedVectorTask(ctx, task, workerID, "embedding_config_mismatch")
		return true, nil
	}
	vecs, embedErr := client.Embed(ctx, []string{text})
	if embedErr != nil || len(vecs) != 1 {
		if embedErr == nil {
			embedErr = searchrelevance.ErrEmbeddingInvalid
		}
		if errors.Is(embedErr, searchrelevance.ErrEmbeddingBudget) || errors.Is(embedErr, searchrelevance.ErrEmbeddingCircuit) {
			_ = c.deferVersionedVectorTask(ctx, task, workerID, vectorErrorCode(embedErr))
			return true, nil
		}
		if failErr := c.failVersionedVectorTask(ctx, task, workerID, vectorErrorCode(embedErr), cfg); failErr != nil {
			return true, failErr
		}
		return true, nil
	}
	raw, encErr := searchrelevance.EncodeVector(vecs[0], task.Dimension)
	if encErr != nil {
		if failErr := c.failVersionedVectorTask(ctx, task, workerID, "invalid_vector", cfg); failErr != nil {
			return true, failErr
		}
		return true, nil
	}
	var committed bool
	if err := c.pool.QueryRow(ctx, `SELECT c_posts.commit_post_search_versioned_embedding($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		task.Version, task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, task.FormatVersion,
		workerID, task.Attempts, raw, searchrelevance.QuantizeInt8(vecs[0]), searchrelevance.QuantizeInt16(vecs[0]), searchrelevance.SignBitsBytes(vecs[0])).Scan(&committed); err != nil {
		return true, err
	}
	if !committed {
		_ = c.cancelVersionedVectorTask(ctx, task, workerID)
	}
	return true, nil
}

func (c *Community) cancelVersionedVectorTask(ctx context.Context, task versionedVectorTask, workerID string) error {
	_, err := c.pool.Exec(ctx, `DELETE FROM c_posts.post_search_versioned_vector_tasks
WHERE index_version=$1 AND post_id=$2::uuid AND content_hash=$3 AND embedding_model=$4 AND dimension=$5
  AND state='processing' AND lease_owner=$6 AND attempts=$7`,
		task.Version, task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, workerID, task.Attempts)
	return err
}

func (c *Community) deferVersionedVectorTask(ctx context.Context, task versionedVectorTask, workerID, code string) error {
	_, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_versioned_vector_tasks
SET state='pending', attempts=GREATEST(attempts-1,0), last_error=$1,
    available_at=now() + make_interval(secs => 5), lease_owner=NULL, lease_expires_at=NULL, updated_at=now()
WHERE index_version=$2 AND post_id=$3::uuid AND content_hash=$4 AND embedding_model=$5 AND dimension=$6
  AND state='processing' AND lease_owner=$7 AND attempts=$8`,
		code, task.Version, task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, workerID, task.Attempts)
	return err
}

func (c *Community) failVersionedVectorTask(ctx context.Context, task versionedVectorTask, workerID, code string, cfg searchrelevance.Config) error {
	if task.Attempts >= cfg.WorkerMaxAttempts {
		_, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_versioned_vector_tasks
SET state='dead', last_error=$1, lease_owner=NULL, lease_expires_at=NULL, updated_at=now()
WHERE index_version=$2 AND post_id=$3::uuid AND content_hash=$4 AND embedding_model=$5 AND dimension=$6
  AND state='processing' AND lease_owner=$7 AND attempts=$8`,
			code, task.Version, task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, workerID, task.Attempts)
		return err
	}
	backoff := time.Duration(15*1<<min(task.Attempts-1, 6)) * time.Second
	_, err := c.pool.Exec(ctx, `UPDATE c_posts.post_search_versioned_vector_tasks
SET state='retry', last_error=$1, available_at=now() + make_interval(secs => $2),
    lease_owner=NULL, lease_expires_at=NULL, updated_at=now()
WHERE index_version=$3 AND post_id=$4::uuid AND content_hash=$5 AND embedding_model=$6 AND dimension=$7
  AND state='processing' AND lease_owner=$8 AND attempts=$9`,
		code, int(backoff.Seconds()), task.Version, task.PostID, task.ContentHash, task.EmbeddingModel, task.Dimension, workerID, task.Attempts)
	return err
}

func (c *Community) ProcessVersionedSearchVectorTasks(ctx context.Context, workerID string, max int) int {
	processed := 0
	for i := 0; i < max; i++ {
		if ctx.Err() != nil {
			break
		}
		ok, err := c.ProcessVersionedSearchVectorTask(ctx, workerID)
		if err != nil {
			slog.Warn("post_search_versioned_vector_worker_error")
			break
		}
		if !ok {
			break
		}
		processed++
	}
	return processed
}

// ManageSearchIndex admin input and response helpers --------------------------
type SearchIndexImportItem struct {
	PostID         string
	ContentHash    string
	EmbeddingModel string
	Dimension      int
	FormatVersion  string
	Embedding      string
	EmbeddingI8    string
	EmbeddingI16   string
	SignBits       string
}

type SearchIndexInput struct {
	Action         string
	Version        string
	EmbeddingModel string
	Dimension      int
	FormatVersion  string
	MaxCodePoints  int
	Description    string
	Reason         string
	BatchSize      int
	AfterPostID    string
	Limit          int
	Items          []SearchIndexImportItem
}

var indexVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func validateSearchIndexInput(in *SearchIndexInput) error {
	switch in.Action {
	case "status", "register", "backfill", "evaluate", "switch", "rollback", "cleanup", "export", "import":
	default:
		return posts.ErrInvalidIntent
	}
	if in.Action == "register" {
		if !indexVersionPattern.MatchString(in.Version) || in.Version == "v1" || strings.TrimSpace(in.EmbeddingModel) == "" || len(in.EmbeddingModel) > 256 ||
			in.Dimension < 1 || in.Dimension > 8192 || in.FormatVersion == "" || len(in.FormatVersion) > 32 ||
			in.MaxCodePoints < 1 || in.MaxCodePoints > 100000 || len(in.Description) > 512 || strings.ContainsAny(in.Description, "\x00\r\n\t") {
			return posts.ErrInvalidIntent
		}
	}
	if in.Action == "backfill" || in.Action == "evaluate" || in.Action == "switch" || in.Action == "rollback" || in.Action == "cleanup" || in.Action == "export" || in.Action == "import" {
		if in.Version != "" && !indexVersionPattern.MatchString(in.Version) {
			return posts.ErrInvalidIntent
		}
	}
	if in.Action == "backfill" {
		if in.Version == "" || in.Version == "v1" {
			return posts.ErrInvalidIntent
		}
		if in.BatchSize == 0 {
			in.BatchSize = 100
		}
		if in.BatchSize < 1 || in.BatchSize > 10000 {
			return posts.ErrInvalidIntent
		}
	}
	if in.Action == "switch" || in.Action == "rollback" || in.Action == "cleanup" {
		if in.Version == "" {
			return posts.ErrInvalidIntent
		}
	}
	if in.Action == "export" {
		if in.Limit == 0 {
			in.Limit = 50
		}
		if in.Limit < 1 || in.Limit > 100 {
			return posts.ErrInvalidIntent
		}
		if in.AfterPostID != "" {
			if _, err := posts.ParseResourceID(in.AfterPostID); err != nil {
				return posts.ErrInvalidIntent
			}
		}
	}
	if in.Action == "import" {
		if in.Version == "" || in.Version == "v1" || len(in.Items) == 0 || len(in.Items) > 100 {
			return posts.ErrInvalidIntent
		}
		for _, item := range in.Items {
			if _, err := posts.ParseResourceID(item.PostID); err != nil || len(item.ContentHash) != 64 {
				return posts.ErrInvalidIntent
			}
		}
	}
	if len(in.Reason) > 512 || strings.ContainsAny(in.Reason, "\x00\r\n\t") {
		return posts.ErrInvalidIntent
	}
	return nil
}

func (c *Community) ManageSearchIndex(ctx context.Context, bearer [32]byte, in SearchIndexInput) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if err := validateSearchIndexInput(&in); err != nil {
		return PostResponse{}, err
	}
	cfg := c.posts.search.effectiveConfig()
	if !cfg.IndexVersioningEnabled {
		return PostResponse{}, postError("SEARCH_INDEX_VERSIONING_DISABLED", 409)
	}
	if in.Action == "backfill" && in.BatchSize == 0 {
		in.BatchSize = cfg.IndexBackfillBatch
	}
	if in.Action == "evaluate" {
		return c.manageSearchIndexEvaluate(ctx, bearer, in, cfg)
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
			if err := c.auditSearchDebug(ctx, tx, account, "", "index_status", map[string]any{}); err != nil {
				return nil, err
			}
			return c.readSearchIndexStatus(ctx, tx, cfg)
		case "register":
			if err := c.auditSearchDebug(ctx, tx, account, "", "index_register", map[string]any{
				"version": in.Version, "model": in.EmbeddingModel, "dimension": in.Dimension,
				"formatVersion": in.FormatVersion, "maxCodePoints": in.MaxCodePoints,
			}); err != nil {
				return nil, err
			}
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT c_posts.register_post_search_index_version($1,$2,$3,$4,$5,$6,$7)`,
				in.Version, in.EmbeddingModel, in.Dimension, in.FormatVersion, in.MaxCodePoints, in.Description, account).Scan(&ok); err != nil {
				return nil, err
			}
			if !ok {
				return nil, postError("SEARCH_INDEX_VERSION_CONFLICT", 409)
			}
			return map[string]any{"action": "register", "version": in.Version, "state": "shadow", "embeddingModel": in.EmbeddingModel, "dimension": in.Dimension, "formatVersion": in.FormatVersion}, nil
		case "backfill":
			if err := c.auditSearchDebug(ctx, tx, account, "", "index_backfill", map[string]any{"version": in.Version, "batchSize": in.BatchSize}); err != nil {
				return nil, err
			}
			var processed int
			var ready bool
			var lastID string
			if err := tx.QueryRow(ctx, `SELECT processed,ready,last_post_id::text FROM c_posts.backfill_post_search_versioned_embeddings($1,$2)`,
				in.Version, in.BatchSize).Scan(&processed, &ready, &lastID); err != nil {
				return nil, err
			}
			return map[string]any{"action": "backfill", "version": in.Version, "processed": processed, "ready": ready, "lastPostId": lastID}, nil
		case "switch", "rollback":
			target := in.Version
			current, err := activeIndexVersion(ctx, tx)
			if err != nil {
				return nil, err
			}
			if target != current && target != "v1" {
				var passed bool
				if err := tx.QueryRow(ctx, `SELECT passed FROM c_posts.post_search_index_evaluations
 WHERE index_version=$1 ORDER BY id DESC LIMIT 1`, target).Scan(&passed); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return nil, postError("SEARCH_INDEX_NOT_EVALUATED", 409)
					}
					return nil, err
				}
				if !passed {
					return nil, postError("SEARCH_INDEX_EVALUATION_FAILED", 409)
				}
				coverage, total, err := searchIndexCoverage(ctx, tx, target)
				if err != nil {
					return nil, err
				}
				if total > 0 && coverage < total {
					return nil, postError("SEARCH_INDEX_NOT_READY", 409)
				}
			}
			action := "index_switch"
			if in.Action == "rollback" {
				action = "index_rollback"
			}
			if err := c.auditSearchDebug(ctx, tx, account, "", action, map[string]any{"from": current, "to": target, "reason": in.Reason}); err != nil {
				return nil, err
			}
			var switched bool
			if err := tx.QueryRow(ctx, `SELECT c_posts.switch_post_search_index_version($1)`, target).Scan(&switched); err != nil {
				return nil, err
			}
			if !switched {
				return nil, postError("SEARCH_INDEX_SWITCH_REJECTED", 409)
			}
			// Invalidate the in-memory sign snapshot so the next query reloads
			// from the newly active version only.
			c.posts.search.invalidateSignSnapshot()
			return map[string]any{"action": in.Action, "fromVersion": current, "activeVersion": target}, nil
		case "cleanup":
			if err := c.auditSearchDebug(ctx, tx, account, "", "index_cleanup", map[string]any{"version": in.Version}); err != nil {
				return nil, err
			}
			var retired bool
			if err := tx.QueryRow(ctx, `SELECT c_posts.retire_post_search_index_version($1)`, in.Version).Scan(&retired); err != nil {
				return nil, err
			}
			if !retired {
				return nil, postError("SEARCH_INDEX_RETIRE_REJECTED", 409)
			}
			return map[string]any{"action": "cleanup", "version": in.Version, "state": "retired"}, nil
		case "export":
			return c.exportSearchIndex(ctx, tx, cfg, in, account)
		default: // import
			return c.importSearchIndex(ctx, tx, in, account)
		}
	})
}

func activeIndexVersion(ctx context.Context, tx pgx.Tx) (string, error) {
	var version string
	err := tx.QueryRow(ctx, `SELECT version FROM c_posts.post_search_index_versions WHERE state='active'`).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", postError("SEARCH_INDEX_NO_ACTIVE_VERSION", 409)
	}
	return version, err
}

type searchIndexVersionMeta struct {
	Version        string
	EmbeddingModel string
	FormatVersion  string
	State          string
	Dimension      int
	MaxCodePoints  int
	Revision       int64
}

// loadSearchIndexVersionMeta resolves the canonical metadata for a version.
// The v1 version is the legacy phase-one/phase-two table pair; its canonical
// settings always come from post_search_vector_settings (kept synchronized
// with the registry by configure_post_search_vectors), so coverage, export and
// evaluation never use stale migration seed metadata.
func (c *Community) loadSearchIndexVersionMeta(ctx context.Context, tx pgx.Tx, version string) (searchIndexVersionMeta, error) {
	var meta searchIndexVersionMeta
	if err := tx.QueryRow(ctx, `SELECT state,revision FROM c_posts.post_search_index_versions WHERE version=$1`, version).Scan(&meta.State, &meta.Revision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return meta, postError("SEARCH_INDEX_VERSION_NOT_FOUND", 404)
		}
		return meta, err
	}
	meta.Version = version
	if version == "v1" {
		if err := tx.QueryRow(ctx, `SELECT format_version,embedding_model,dimension,max_code_points FROM c_posts.post_search_vector_settings WHERE singleton`).Scan(
			&meta.FormatVersion, &meta.EmbeddingModel, &meta.Dimension, &meta.MaxCodePoints); err != nil {
			return meta, err
		}
		return meta, nil
	}
	if err := tx.QueryRow(ctx, `SELECT embedding_model,dimension,format_version,max_code_points FROM c_posts.post_search_index_versions WHERE version=$1`, version).Scan(
		&meta.EmbeddingModel, &meta.Dimension, &meta.FormatVersion, &meta.MaxCodePoints); err != nil {
		return meta, err
	}
	return meta, nil
}

func searchIndexCoverage(ctx context.Context, tx pgx.Tx, version string) (int64, int64, error) {
	meta, err := (&Community{}).loadSearchIndexVersionMeta(ctx, tx, version)
	if err != nil {
		return 0, 0, err
	}
	model, format, dim, maxCP := meta.EmbeddingModel, meta.FormatVersion, meta.Dimension, meta.MaxCodePoints
	var total, covered int64
	if version == "v1" {
		err = tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE EXISTS (
 SELECT 1 FROM c_posts.post_search_embedding_state st
 JOIN c_posts.post_search_embeddings e ON e.post_id=st.post_id AND e.content_hash=st.content_hash
 WHERE st.post_id=p.post_id AND st.content_hash=c_posts.post_search_content_hash(
   COALESCE(p.edited_title,x.title), COALESCE(p.edited_body,x.body), p.tags, $1, $2)
   AND e.embedding_model=$3 AND e.dimension=$4))
FROM c_posts.posts p
JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL`,
			format, maxCP, model, dim).Scan(&total, &covered)
	} else {
		err = tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE EXISTS (
 SELECT 1 FROM c_posts.post_search_versioned_embedding_state st
 JOIN c_posts.post_search_versioned_embeddings e ON e.index_version=st.index_version AND e.post_id=st.post_id AND e.content_hash=st.content_hash
 WHERE st.index_version=$5 AND st.post_id=p.post_id AND st.content_hash=c_posts.post_search_content_hash(
   COALESCE(p.edited_title,x.title), COALESCE(p.edited_body,x.body), p.tags, $1, $2)
   AND e.embedding_model=$3 AND e.dimension=$4))
FROM c_posts.posts p
JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL`,
			format, maxCP, model, dim, version).Scan(&total, &covered)
	}
	return covered, total, err
}

func (c *Community) readSearchIndexStatus(ctx context.Context, tx pgx.Tx, cfg searchrelevance.Config) (any, error) {
	rows, err := tx.Query(ctx, `SELECT version,embedding_model,dimension,format_version,max_code_points,description,state,revision,
 created_by::text,created_at,activated_at,retired_at,updated_at
FROM c_posts.post_search_index_versions ORDER BY created_at, version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type versionRow struct {
		version, model, format, desc, state, createdBy string
		dim, maxCP                                     int
		revision                                       int64
		createdAt, updatedAt                           time.Time
		activatedAt, retiredAt                         *time.Time
	}
	var list []versionRow
	for rows.Next() {
		var r versionRow
		if err := rows.Scan(&r.version, &r.model, &r.dim, &r.format, &r.maxCP, &r.desc, &r.state, &r.revision,
			&r.createdBy, &r.createdAt, &r.activatedAt, &r.retiredAt, &r.updatedAt); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	versions := make([]map[string]any, 0, len(list))
	active := ""
	for _, r := range list {
		if r.version == "v1" {
			if meta, merr := c.loadSearchIndexVersionMeta(ctx, tx, "v1"); merr == nil {
				r.model, r.dim, r.format, r.maxCP = meta.EmbeddingModel, meta.Dimension, meta.FormatVersion, meta.MaxCodePoints
			}
		}
		if r.state == "active" {
			active = r.version
		}
		covered, total, cerr := searchIndexCoverage(ctx, tx, r.version)
		if cerr != nil {
			return nil, cerr
		}
		item := map[string]any{
			"version": r.version, "embeddingModel": r.model, "dimension": r.dim,
			"formatVersion": r.format, "maxCodePoints": r.maxCP, "description": r.desc,
			"state": r.state, "revision": r.revision, "coverage": covered, "visiblePosts": total,
		}
		if r.activatedAt != nil {
			item["activatedAt"] = r.activatedAt.UTC().Format(time.RFC3339)
		}
		if r.retiredAt != nil {
			item["retiredAt"] = r.retiredAt.UTC().Format(time.RFC3339)
		}
		var pending, processing, retry, dead int64
		if r.version == "v1" {
			_ = tx.QueryRow(ctx, `SELECT
 count(*) FILTER (WHERE state='pending'), count(*) FILTER (WHERE state='processing'),
 count(*) FILTER (WHERE state='retry'), count(*) FILTER (WHERE state='dead')
 FROM c_posts.post_search_vector_tasks`).Scan(&pending, &processing, &retry, &dead)
		} else {
			_ = tx.QueryRow(ctx, `SELECT
 count(*) FILTER (WHERE state='pending'), count(*) FILTER (WHERE state='processing'),
 count(*) FILTER (WHERE state='retry'), count(*) FILTER (WHERE state='dead')
 FROM c_posts.post_search_versioned_vector_tasks WHERE index_version=$1`, r.version).Scan(&pending, &processing, &retry, &dead)
			var ready bool
			var lastID string
			if err := tx.QueryRow(ctx, `SELECT ready,last_post_id::text FROM c_posts.post_search_versioned_backfill_state WHERE index_version=$1`, r.version).Scan(&ready, &lastID); err == nil {
				item["backfillReady"] = ready
				item["backfillLastPostId"] = lastID
			}
		}
		item["tasks"] = map[string]any{"pending": pending, "processing": processing, "retry": retry, "dead": dead}
		var evalID int64
		var passed bool
		var reportSha string
		var createdAt time.Time
		if err := tx.QueryRow(ctx, `SELECT id,passed,report_sha256,created_at FROM c_posts.post_search_index_evaluations
 WHERE index_version=$1 ORDER BY id DESC LIMIT 1`, r.version).Scan(&evalID, &passed, &reportSha, &createdAt); err == nil {
			item["latestEvaluation"] = map[string]any{"id": evalID, "passed": passed, "reportSha256": reportSha, "createdAt": createdAt.UTC().Format(time.RFC3339)}
		}
		versions = append(versions, item)
	}
	return map[string]any{"action": "status", "activeVersion": active, "versions": versions}, nil
}

func (c *Community) manageSearchIndexEvaluate(ctx context.Context, bearer [32]byte, in SearchIndexInput, cfg searchrelevance.Config) (PostResponse, error) {
	assetsDir := strings.TrimSpace(cfg.ShadowEvalAssetsDir)
	if assetsDir == "" {
		assetsDir = "testdata/search-eval-phase2"
	}
	assets, err := searchrelevance.LoadEvalAssets(assetsDir)
	if err != nil {
		return PostResponse{}, postError("SEARCH_EVAL_ASSETS_UNAVAILABLE", 409)
	}
	manifestRaw, err := os.ReadFile(filepath.Join(assetsDir, "manifest.json"))
	if err != nil {
		return PostResponse{}, postError("SEARCH_EVAL_ASSETS_UNAVAILABLE", 409)
	}
	manifestSum := sha256.Sum256(manifestRaw)
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		role, err := moderationRole(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		if role != "ADMIN" {
			return nil, errSearchDebugDenied
		}
		target := in.Version
		baseline, err := activeIndexVersion(ctx, tx)
		if err != nil {
			return nil, err
		}
		if target == "" {
			target = baseline
		}
		if !indexVersionPattern.MatchString(target) {
			return nil, posts.ErrInvalidIntent
		}
		meta, err := c.loadSearchIndexVersionMeta(ctx, tx, target)
		if err != nil {
			return nil, err
		}
		model, format, dim, maxCP, state := meta.EmbeddingModel, meta.FormatVersion, meta.Dimension, meta.MaxCodePoints, meta.State
		if state == "retired" {
			return nil, postError("SEARCH_INDEX_RETIRE_REJECTED", 409)
		}
		evalCfg := cfg
		evalCfg.Enabled = true
		evalCfg.EmbeddingClient = "mock"
		evalCfg.EmbeddingEndpoint = ""
		evalCfg.EmbeddingModel = model
		evalCfg.EmbeddingDimension = dim
		evalCfg.FormatVersion = format
		evalCfg.MaxDocumentCodePoints = maxCP
		// Full phase-two metric suite is evaluated deterministically with the
		// local stub reranker; no external API is called.
		evalCfg.UnderstandingEnabled = true
		evalCfg.DictionaryEnabled = true
		evalCfg.RerankEnabled = true
		evalCfg.RerankClient = "local"
		evalCfg.RerankModel = "local-cross-encoder-stub-v1"
		evalCfg.RerankTimeoutMS = 120
		evalCfg.RerankTopN = 80
		if evalCfg.RerankScoreScale == 0 {
			evalCfg.RerankScoreScale = 0.05
		}
		evalCfg.DiversityEnabled = true
		evalCfg.FreshnessEnabled = false
		client := searchrelevance.NewMockEmbeddingClient(model, dim)
		cache := searchrelevance.NewEvalEmbeddingCache(client, evalCfg)
		report, err := searchrelevance.RunPhase2Eval(ctx, assets, cache, evalCfg, "holdout", searchrelevance.Phase2EvalOptions{
			Now:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Dict:     c.posts.search.dictionarySnapshot(),
			Reranker: searchrelevance.NewLocalReranker("local-cross-encoder-stub-v1"),
		})
		if err != nil {
			return nil, err
		}
		rawReport, err := json.Marshal(report)
		if err != nil {
			return nil, err
		}
		reportSum := sha256.Sum256(rawReport)
		configDigest := sha256.Sum256([]byte(fmt.Sprintf("v1|%s|%s|%d|%s|%d|%s|%s|%v", target, model, dim, format, maxCP, assets.Manifest.Version, strings.ToLower(hex.EncodeToString(manifestSum[:])), report.Params["dictionaryVersion"])))
		passed := report.Acceptance.AllPass
		if err := c.auditSearchDebug(ctx, tx, account, "", "index_shadow_eval", map[string]any{
			"version": target, "baselineVersion": baseline, "passed": passed, "reportSha256": hex.EncodeToString(reportSum[:]),
		}); err != nil {
			return nil, err
		}
		var recorded bool
		if err := tx.QueryRow(ctx, `SELECT c_posts.record_post_search_index_evaluation($1,$2,$3,$4,$5,$6::jsonb,$7,$8,$9)`,
			target, baseline, assets.Manifest.Version, hex.EncodeToString(manifestSum[:]), hex.EncodeToString(configDigest[:]),
			string(rawReport), hex.EncodeToString(reportSum[:]), passed, account).Scan(&recorded); err != nil {
			return nil, err
		}
		if !recorded {
			return nil, ErrAuthorizationUnavailable
		}
		return map[string]any{
			"action": "evaluate", "version": target, "baselineVersion": baseline,
			"passed": passed, "reportSha256": hex.EncodeToString(reportSum[:]),
			"assetsVersion": assets.Manifest.Version, "report": json.RawMessage(rawReport),
		}, nil
	})
}

func (c *Community) exportSearchIndex(ctx context.Context, tx pgx.Tx, cfg searchrelevance.Config, in SearchIndexInput, account uuid.UUID) (any, error) {
	version := in.Version
	if version == "" {
		active, err := activeIndexVersion(ctx, tx)
		if err != nil {
			return nil, err
		}
		version = active
	}
	if err := c.auditSearchDebug(ctx, tx, account, "", "index_export", map[string]any{"version": version, "limit": in.Limit}); err != nil {
		return nil, err
	}
	meta, err := c.loadSearchIndexVersionMeta(ctx, tx, version)
	if err != nil {
		return nil, err
	}
	model, format, dim, maxCP := meta.EmbeddingModel, meta.FormatVersion, meta.Dimension, meta.MaxCodePoints
	var after *string
	if in.AfterPostID != "" {
		after = &in.AfterPostID
	}
	var rows pgx.Rows
	if version == "v1" {
		rows, err = tx.Query(ctx, `SELECT e.post_id::text,e.content_hash,e.embedding_model,e.dimension,st.format_version,
 e.embedding,e.embedding_i8,e.embedding_i16,e.sign_bits
FROM c_posts.post_search_embeddings e
JOIN c_posts.post_search_embedding_state st ON st.post_id=e.post_id AND st.content_hash=e.content_hash
WHERE ($1::uuid IS NULL OR e.post_id > $1::uuid)
ORDER BY e.post_id LIMIT $2`, after, in.Limit+1)
	} else {
		rows, err = tx.Query(ctx, `SELECT e.post_id::text,e.content_hash,e.embedding_model,e.dimension,st.format_version,
 e.embedding,e.embedding_i8,e.embedding_i16,e.sign_bits
FROM c_posts.post_search_versioned_embeddings e
JOIN c_posts.post_search_versioned_embedding_state st ON st.index_version=e.index_version AND st.post_id=e.post_id AND st.content_hash=e.content_hash
WHERE e.index_version=$1 AND ($2::uuid IS NULL OR e.post_id > $2::uuid)
ORDER BY e.post_id LIMIT $3`, version, after, in.Limit+1)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, in.Limit)
	nextAfter := ""
	count := 0
	for rows.Next() {
		var postID, hash, itemModel, itemFormat string
		var itemDim int
		var embedding, i8, i16, sign []byte
		if err := rows.Scan(&postID, &hash, &itemModel, &itemDim, &itemFormat, &embedding, &i8, &i16, &sign); err != nil {
			return nil, err
		}
		count++
		if count > in.Limit {
			break
		}
		items = append(items, map[string]any{
			"postId": postID, "contentHash": hash, "embeddingModel": itemModel, "dimension": itemDim,
			"formatVersion": itemFormat, "embedding": base64.StdEncoding.EncodeToString(embedding),
			"embeddingI8": base64.StdEncoding.EncodeToString(i8), "embeddingI16": base64.StdEncoding.EncodeToString(i16),
			"signBits": base64.StdEncoding.EncodeToString(sign),
		})
		nextAfter = postID
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var next *string
	if count > in.Limit {
		next = &nextAfter
	}
	return map[string]any{
		"action": "export", "version": version, "embeddingModel": model, "dimension": dim,
		"formatVersion": format, "maxCodePoints": maxCP, "items": items, "nextAfterPostId": next,
	}, nil
}

func (c *Community) importSearchIndex(ctx context.Context, tx pgx.Tx, in SearchIndexInput, account uuid.UUID) (any, error) {
	if err := c.auditSearchDebug(ctx, tx, account, "", "index_import", map[string]any{"version": in.Version, "count": len(in.Items)}); err != nil {
		return nil, err
	}
	imported, skipped := 0, 0
	for _, item := range in.Items {
		embedding, err1 := base64.StdEncoding.DecodeString(item.Embedding)
		i8, err2 := base64.StdEncoding.DecodeString(item.EmbeddingI8)
		i16, err3 := base64.StdEncoding.DecodeString(item.EmbeddingI16)
		sign, err4 := base64.StdEncoding.DecodeString(item.SignBits)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			skipped++
			continue
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT c_posts.import_post_search_versioned_embedding($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10)`,
			in.Version, item.PostID, item.ContentHash, item.EmbeddingModel, item.Dimension, item.FormatVersion,
			embedding, i8, i16, sign).Scan(&ok); err != nil {
			return nil, err
		}
		if ok {
			imported++
		} else {
			skipped++
		}
	}
	c.posts.search.invalidateSignSnapshot()
	return map[string]any{"action": "import", "version": in.Version, "imported": imported, "skipped": skipped}, nil
}

func (s *searchServices) invalidateSignSnapshot() {
	if s == nil {
		return
	}
	s.signMu.Lock()
	s.signSnapshot = nil
	s.signKey = ""
	s.signRevision = 0
	s.signMu.Unlock()
}

var _ = sort.Strings
var _ = json.Marshal
var _ = pgxpool.Pool{}
