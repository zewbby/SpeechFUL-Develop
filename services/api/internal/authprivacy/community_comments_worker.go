package authprivacy

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
)

// Give overlapping receipt transactions the first turn at the shared Gate.
// A full transaction's worth of commits can be published immediately.
const commentPublicationBatchSize = 16
const commentPublicationCoalesceDelay = 25 * time.Millisecond

type commentPublicationHints struct {
	wake    chan struct{}
	mu      sync.Mutex
	writers int
	ready   int
	timer   *time.Timer
}

func (p *commentPublicationHints) beginWrite() {
	p.mu.Lock()
	p.writers++
	p.mu.Unlock()
}

func (p *commentPublicationHints) finishWrite(ready bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writers--
	if ready {
		p.ready++
	}
	if p.ready == 0 {
		return
	}
	if p.writers == 0 || p.ready >= commentPublicationBatchSize {
		p.releaseLocked()
	} else if p.timer == nil {
		// A slow outstanding writer might be the last one. Arm the deadline
		// on the first commit, independently of subsequent completions.
		var timer *time.Timer
		timer = time.AfterFunc(commentPublicationCoalesceDelay, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.timer == timer {
				p.releaseLocked()
			}
		})
		p.timer = timer
	}
}

func (p *commentPublicationHints) releaseLocked() {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.ready = 0
	p.signal()
}

func (p *commentPublicationHints) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// PublishAcceptedComments is bounded and restart-safe in PostgreSQL. A DB/Gate
// failure leaves ACCEPTED; transport uncertainty never becomes task failure.
func (c *Community) PublishAcceptedComments(ctx context.Context, limit int) (int64, error) {
	return c.driveAcceptedComments(ctx, limit, false)
}

// A send/upload hint need only drive tasks with all their inputs. Periodic
// polling also visits incomplete uploads to enforce expiry and account stops.
func (c *Community) publishReadyComments(ctx context.Context, limit int) (int64, error) {
	n, err := c.driveAcceptedComments(ctx, limit, true)
	if err == nil && n == int64(limit) {
		c.comments.publication.signal() // A burst may have coalesced more than one batch.
	}
	return n, err
}

func (c *Community) driveAcceptedComments(ctx context.Context, limit int, readyOnly bool) (int64, error) {
	if !c.CommentsEnabled() {
		return 0, nil
	}
	if limit < 1 || limit > 100 {
		return 0, ErrIntentInvalid
	}
	const ready = `x.image IS NULL OR EXISTS (
 SELECT 1 FROM c_comments.images m WHERE m.task_id=x.task_id AND m.version=x.version
 AND m.payload IS NOT NULL AND m.erased_at IS NULL)`
	query := `SELECT t.task_id,t.owner_account_id FROM c_comments.tasks t
 JOIN c_comments.attempts x USING(task_id) WHERE x.state='ACCEPTED'`
	if readyOnly {
		query += ` AND (` + ready + `) ORDER BY `
	} else {
		query += ` ORDER BY (` + ready + ` OR x.accepted_at<=clock_timestamp()-interval '15 minutes') DESC,`
	}
	rows, e := c.pool.Query(ctx, query+`x.accepted_at,t.task_id LIMIT $1`, limit)
	if e != nil {
		return 0, ErrAuthorizationUnavailable
	}
	jobs := []commentPublicationJob{}
	for rows.Next() {
		var j commentPublicationJob
		if e = rows.Scan(&j.task, &j.account); e != nil {
			break
		}
		jobs = append(jobs, j)
	}
	if e == nil {
		e = rows.Err()
	}
	rows.Close()
	if e != nil {
		return 0, ErrAuthorizationUnavailable
	}
	var processed int64
	for len(jobs) > 0 {
		// Bound the number of account locks and business checks per Gate commit,
		// even when a maintenance caller requests a larger sweep.
		n := min(len(jobs), commentPublicationBatchSize)
		completed, err := c.publishCommentBatch(ctx, jobs[:n])
		processed += int64(completed)
		if err != nil {
			return processed, err
		}
		jobs = jobs[n:]
	}
	return processed, nil
}

type commentPublicationJob struct{ task, account uuid.UUID }

type commentPublisher struct {
	state     string
	ban, mute restriction
}

// Account bindings are immutable. Lock the union of authors and notification
// recipients once in UUID order before the Gate. An author who is also a
// recipient takes the stronger author lock on the first visit.
func lockCommentPublishers(ctx context.Context, tx pgx.Tx, jobs []commentPublicationJob) (map[uuid.UUID]*commentPublisher, error) {
	tasks := make([]uuid.UUID, len(jobs))
	owners := make([]uuid.UUID, len(jobs))
	publishers := make(map[uuid.UUID]*commentPublisher)
	for i, job := range jobs {
		tasks[i], owners[i] = job.task, job.account
		publishers[job.account] = &commentPublisher{}
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT i.account_id FROM unnest($1::uuid[], $2::uuid[]) requested(task_id, owner)
 JOIN c_comments.tasks t ON t.task_id=requested.task_id AND t.owner_account_id=requested.owner
 LEFT JOIN c_posts.publication_tasks p ON t.target_comment_id IS NULL AND p.post_id=t.post_id
 LEFT JOIN c_comments.tasks target ON target.comment_id=t.target_comment_id
 JOIN public.community_identities i ON i.identity_id=COALESCE(target.identity_id,p.identity_id)`, tasks, owners)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, err
	}
	for id := range publishers {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	ids = slices.Compact(ids)
	locks := &pgx.Batch{}
	for _, id := range ids {
		if author := publishers[id]; author != nil {
			locks.Queue(`SELECT state FROM c_auth.accounts WHERE account_id=$1 FOR NO KEY UPDATE`, id).
				QueryRow(func(row pgx.Row) error { return row.Scan(&author.state) })
		} else {
			locks.Queue(`SELECT 1 FROM c_auth.accounts WHERE account_id=$1 FOR KEY SHARE`, id)
		}
	}
	// PostgreSQL executes the queued locks in order, acquiring every account
	// before its restriction. Drain the batch before entering the Gate.
	for _, id := range ids {
		author := publishers[id]
		if author == nil {
			continue
		}
		locks.Queue(`SELECT ban_state,ban_ends_at,mute_state,mute_ends_at
 FROM c_auth.account_restrictions WHERE account_id=$1 FOR UPDATE`, id).QueryRow(func(row pgx.Row) error {
			return row.Scan(&author.ban.state, &author.ban.ends, &author.mute.state, &author.mute.ends)
		})
	}
	return publishers, tx.SendBatch(ctx, locks).Close()
}

func (c *Community) publishComment(ctx context.Context, account, task uuid.UUID) error {
	_, err := c.publishCommentBatch(ctx, []commentPublicationJob{{task, account}})
	return err
}

func (c *Community) publishCommentBatch(ctx context.Context, jobs []commentPublicationJob) (int, error) {
	decision, err := c.postCandidateDecision(ctx, c.pool)
	if err != nil {
		return 0, err
	}
	tx, err := begin(ctx, c.pool)
	if err != nil {
		return 0, ErrAuthorizationUnavailable
	}
	finished := false
	defer func() {
		if !finished {
			_ = c.gate.Abort(ctx, tx)
		}
	}()
	publishers, err := lockCommentPublishers(ctx, tx, jobs)
	if err != nil {
		return 0, err
	}
	failedAt := 0
	_, err = c.gate.CommitAuthorized(ctx, tx, decision.Generation, func(final AuthorizationDecision) error {
		if err := c.checkPostProtocolKeys(ctx, tx); err != nil {
			return err
		}
		if err := c.checkCommentKeys(ctx, tx); err != nil {
			return err
		}
		for i, job := range jobs {
			if err := publishAuthorizedComment(ctx, tx, job, publishers[job.account], final); err != nil {
				failedAt = i
				return err
			}
		}
		return nil
	})
	if err == nil {
		finished = true
		return len(jobs), nil
	}
	if errors.Is(err, errPostProtocolIntegrity) {
		_ = c.gate.Abort(ctx, tx)
		finished = true
		return 0, c.freezePostProtocol(ctx)
	}
	// If one candidate failed before checkpoint publication, roll back the
	// entire group and let its valid prefix make progress under a fresh Gate.
	// Unknown commits and Gate failures never enter this retry path.
	if failedAt > 0 && ctx.Err() == nil {
		if abortErr := c.gate.Abort(ctx, tx); abortErr != nil {
			return 0, abortErr
		}
		finished = true
		completed, prefixErr := c.publishCommentBatch(ctx, jobs[:failedAt])
		if prefixErr != nil {
			return completed, prefixErr
		}
		return completed, err
	}
	return 0, err
}

func publishAuthorizedComment(ctx context.Context, tx pgx.Tx, job commentPublicationJob, author *commentPublisher, final AuthorizationDecision) error {
	account, task := job.account, job.task
	t, e := loadCommentTask(ctx, tx, account, task.String())
	if e != nil {
		return e
	}
	v := t.View()
	if v.State != comments.Accepted {
		return nil
	}
	failure := comments.FailureCode("")
	if author.state != "ACTIVE" || bannedAt(author.ban, final.TrustedAt) || mutedAt(author.mute, final.TrustedAt) {
		failure = comments.FailurePublishingStopped
	} else {
		e = checkCommentContext(ctx, tx, account, v.Binding)
		var business *PostError
		if errors.As(e, &business) {
			switch business.Code {
			case "IDENTITY_INACTIVE":
				failure = comments.FailureIdentityInactive
			case "POST_UNAVAILABLE":
				failure = comments.FailurePostUnavailable
			case "COMMENT_TARGET_DELETED":
				failure = comments.FailureTargetDeleted
			default:
				return e
			}
		} else if e != nil {
			return e
		}
	}
	var acceptedGeneration, currentGeneration int64
	if e = tx.QueryRow(ctx, `SELECT x.accepted_stop_generation,c.stop_generation FROM c_comments.attempts x,c_posts.account_publication_control c WHERE x.task_id=$1 AND x.version=$2 AND c.account_id=$3`, v.TaskID, v.AttemptVersion, account).Scan(&acceptedGeneration, &currentGeneration); e != nil {
		return e
	}
	if acceptedGeneration != currentGeneration {
		failure = comments.FailurePublishingStopped
	}
	if failure == "" && v.Content != nil && v.Content.Image != nil {
		var ready bool
		if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM c_comments.images WHERE task_id=$1 AND version=$2 AND payload IS NOT NULL AND erased_at IS NULL)`, v.TaskID, v.AttemptVersion).Scan(&ready); e != nil {
			return e
		}
		if !ready {
			if final.TrustedAt.Before(v.AcceptedAt.Add(15 * time.Minute)) {
				return nil
			}
			failure = comments.FailurePublication
		}
	}
	if failure == "" {
		t, e = t.Publish(v.AttemptVersion, final.TrustedAt)
	} else {
		t, e = t.Fail(v.AttemptVersion, failure, final.TrustedAt)
	}
	if e != nil {
		return e
	}
	v = t.View()
	_, e = tx.Exec(ctx, `UPDATE c_comments.attempts SET state=$3,terminal_at=$4,failure_code=$5 WHERE task_id=$1 AND version=$2 AND state='ACCEPTED'`, v.TaskID, v.AttemptVersion, v.State, v.TerminalAt, nullablePostID(string(v.FailureCode)))
	return e
}
