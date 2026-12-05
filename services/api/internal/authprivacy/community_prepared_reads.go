package authprivacy

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

var errReadConflict = errors.New("prepared read changed")
var errReadCandidateSnapshot = errors.New("prepared read requires a separate authority check")

// readSubject binds private preparation to the exact session seen in the
// independent read snapshot. Only withPostSessionAt can authorize its release.
type readSubject struct {
	token      [32]byte
	account    uuid.UUID
	generation int64
	decision   AuthorizationDecision
}

type preparedReadAction func(pgx.Tx, uuid.UUID, AuthorizationDecision, restriction) (any, error)
type prepareReadAction func(context.Context, pgx.Tx, readSubject) (preparedReadAction, error)

// A plan owns private preparation until the final transaction commits. A
// non-nil plan returned with an error must still have a usable Revalidate:
// changed resources take precedence over a stale preparation/CPU error.
type preparedReadPlan struct {
	// Plain Feed completion can run in a shared final transaction. Its only
	// persistent effect is session maintenance performed by finalizePostSession.
	groupFeedAction feedFinalAction
	AfterPrepare    func(context.Context) error
	Revalidate      func(pgx.Tx, uuid.UUID, AuthorizationDecision, restriction) error
	Complete        preparedReadAction
	// AfterCommit runs once, outside the final transaction and authorization
	// lock, only after this attempt durably committed a successful response.
	// It must never block or change that response.
	AfterCommit func()
	// Release runs once per attempt, including success and panic. It must not
	// clear an array that Complete has transferred to the successful response.
	Release func()
}

type prepareReadPlanAction func(context.Context, pgx.Tx, readSubject) (*preparedReadPlan, error)
type preparedReadObserverKey struct{}

func (c *Community) nativePreparedReads() bool {
	g, ok := c.gate.(*PostgresAuthorizationGate)
	return ok && g.schema == "c_auth"
}

// withPreparedRead never holds caller or Gate write locks while preparing.
// Preparation errors stay private until the final authority and session check.
// A normal version race rolls back without renewal and is rebuilt once only.
func (c *Community) withPreparedRead(ctx context.Context, bearer [32]byte, prepare prepareReadAction) (PostResponse, error) {
	return c.withPreparedListReadPlan(ctx, bearer, postError("COMMENT_SNAPSHOT_UNAVAILABLE", 503), false,
		func(ctx context.Context, tx pgx.Tx, subject readSubject) (*preparedReadPlan, error) {
			action, err := prepare(ctx, tx, subject)
			if err != nil || action == nil {
				return nil, err
			}
			// M1 performs its resource proof inside action, and retains its
			// outer Redis reservation Publish/Abort ownership unchanged.
			return &preparedReadPlan{
				Revalidate: func(pgx.Tx, uuid.UUID, AuthorizationDecision, restriction) error { return nil },
				Complete:   action,
			}, nil
		})
}

// Limit in-flight SQL list/detail reads before taking a candidate snapshot.
// Allow one pool-width of active queries and another between SQL stages.
// Queued callers hold no transaction, lock or prepared response. Mutations,
// publication workers and CPU-heavy media plans use their own admission.
func (c *Community) enterListRead(ctx context.Context) (func(), error) {
	if c.listReadSlots == nil {
		return func() {}, nil
	}
	defer readtiming.Span(ctx, "list_read_admission")()
	select {
	case c.listReadSlots <- struct{}{}:
		return func() { <-c.listReadSlots }, nil
	case <-ctx.Done():
		return nil, ErrAuthorizationUnavailable
	}
}

// A list read owns one permit. A Feed follower can return it while no
// transaction or prepared page exists, then acquire a fresh one before work.
type listReadPermit struct {
	release func()
}

func (p *listReadPermit) giveBack() {
	if p.release != nil {
		p.release()
		p.release = nil
	}
}

func (c *Community) withPreparedListReadPlan(ctx context.Context, bearer [32]byte, conflictUnavailable error, yieldDuringGateWait bool, prepare prepareReadPlanAction) (PostResponse, error) {
	release, err := c.enterListRead(ctx)
	if err != nil {
		return PostResponse{}, err
	}
	permit := listReadPermit{release: release}
	defer permit.giveBack()
	var yield *listReadPermit
	if yieldDuringGateWait && c.listReadSlots != nil {
		yield = &permit
	}
	return c.withPreparedReadPlanMode(ctx, bearer, conflictUnavailable, prepare, true, yield)
}

func (c *Community) withPreparedReadPlan(ctx context.Context, bearer [32]byte, conflictUnavailable error, prepare prepareReadPlanAction) (PostResponse, error) {
	return c.withPreparedReadPlanMode(ctx, bearer, conflictUnavailable, prepare, false, nil)
}

func (c *Community) withPreparedReadPlanMode(ctx context.Context, bearer [32]byte, conflictUnavailable error, prepare prepareReadPlanAction, inSnapshot bool, permit *listReadPermit) (PostResponse, error) {
	if !c.PostsEnabled() || !c.nativePreparedReads() {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if c.rankings != nil {
		finish := c.rankings.ForegroundStarted()
		defer finish()
	}
	token := sha256.Sum256(bearer[:])
	// Keep the original Gate and session generation across the bounded rebuild.
	subject := readSubject{token: token}
	var snapshotGate *PostgresAuthorizationGate
	if inSnapshot {
		gate := c.gate.(*PostgresAuthorizationGate)
		if _, ok := gate.evidence.(*FileAuthorizationEvidenceProvider); ok {
			snapshotGate = gate
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			readtiming.Span(ctx, "prepared_read_rebuild")()
		}
		var response PostResponse
		var e error
		if snapshotGate != nil {
			response, e = c.preparedReadAttempt(ctx, token, &subject, prepare, snapshotGate)
		}
		if snapshotGate == nil || errors.Is(e, errReadCandidateSnapshot) {
			// The authority check failed before any page was prepared. The
			// snapshot has been rolled back before a follower can yield.
			var yield *listReadPermit
			if snapshotGate != nil {
				readtiming.Span(ctx, "candidate_snapshot_fallback")()
				yield = permit
			}
			fresh, err := c.postReadCandidateDecisionWithPermit(ctx, yield)
			if err != nil {
				return PostResponse{}, err
			}
			if err = subject.setDecision(fresh); err != nil {
				return PostResponse{}, err
			}
			response, e = c.preparedReadAttempt(ctx, token, &subject, prepare, nil)
		}
		if !errors.Is(e, errReadConflict) {
			return response, e
		}
		readtiming.Span(ctx, "prepared_read_conflict")()
	}
	readtiming.Span(ctx, "prepared_read_conflicts_exhausted")()
	if conflictUnavailable == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	return PostResponse{}, conflictUnavailable
}

func (s *readSubject) setDecision(fresh AuthorizationDecision) error {
	if s.decision.Generation != 0 && s.decision.Generation != fresh.Generation {
		return ErrAuthorizationUnavailable
	}
	s.decision = fresh
	return nil
}

func (c *Community) preparedReadAttempt(ctx context.Context, token [32]byte, subject *readSubject, prepare prepareReadPlanAction, snapshotGate *PostgresAuthorizationGate) (PostResponse, error) {
	var plan *preparedReadPlan
	defer func() {
		if plan != nil && plan.Release != nil {
			plan.Release()
		}
	}()
	var pending error
	var authorityFailed bool
	func() {
		defer readtiming.Span(ctx, "prepare_read")()
		prepareCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		tx, e := c.pool.BeginTx(prepareCtx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly, BeginQuery: "begin isolation level repeatable read read only; " + transactionLocalTimeouts})
		if e != nil {
			pending = ErrAuthorizationUnavailable
			return
		}
		defer tx.Rollback(context.Background())
		if snapshotGate != nil {
			decision, err := snapshotGate.preparedSnapshotDecision(prepareCtx, tx)
			if err != nil {
				pending = errReadCandidateSnapshot
				authorityFailed = true
				return
			}
			if pending = subject.setDecision(decision); pending != nil {
				authorityFailed = true
				return
			}
		}
		a := credentialAccount{}
		s := credentialSession{}
		e = tx.QueryRow(prepareCtx, `SELECT a.account_id,a.state,a.session_generation,r.ban_state,r.ban_ends_at,
 s.session_generation,s.authorization_generation,s.expires_at,s.revoked_at,s.revocation_reason
 FROM c_auth.sessions s JOIN c_auth.accounts a USING(account_id) JOIN c_auth.account_restrictions r USING(account_id)
 WHERE s.token_digest=$1`, token[:]).Scan(&a.account, &a.state, &a.generation, &a.ban.state, &a.ban.ends,
			&s.generation, &s.authGeneration, &s.expires, &s.revoked, &s.reason)
		if e != nil {
			pending = ErrAuthorizationUnavailable
			if errors.Is(e, pgx.ErrNoRows) {
				pending = ErrSessionInvalid
			}
			return
		}
		if pending = s.validate(a, subject.decision); pending != nil {
			return
		}
		if subject.account == uuid.Nil {
			subject.account, subject.generation = a.account, s.generation
		}
		if a.account != subject.account || s.generation != subject.generation {
			pending = ErrSessionInvalid
			return
		}
		plan, pending = prepare(prepareCtx, tx, *subject)
		if e = tx.Rollback(ctx); e != nil && !errors.Is(e, pgx.ErrTxClosed) {
			pending = ErrAuthorizationUnavailable
		}
	}()
	if authorityFailed {
		return PostResponse{}, pending
	}
	if subject.account == uuid.Nil {
		// No session was bound and no private preparation ran. This has the
		// same error boundary as the former independent session precheck.
		if pending == nil {
			pending = ErrAuthorizationUnavailable
		}
		return PostResponse{}, pending
	}
	if plan != nil && plan.Revalidate == nil {
		// A plan without its resource proof must never release protected
		// data, including when preparation already produced an error.
		pending = ErrAuthorizationUnavailable
	}
	// The RO rollback and deferred connection release have both completed
	// before CPU preparation; no caller or Gate write lock exists yet.
	if pending == nil && plan != nil && plan.AfterPrepare != nil {
		pending = plan.AfterPrepare(ctx)
	}
	finalAt := time.Now()
	finalize := func(tx pgx.Tx, a uuid.UUID, d AuthorizationDecision, m restriction) (any, error) {
		defer readtiming.Span(ctx, "finalize_read")()
		if plan != nil && plan.Revalidate != nil {
			if err := plan.Revalidate(tx, a, d, m); err != nil {
				return nil, err
			}
		}
		if pending != nil {
			return nil, pending
		}
		if plan == nil || plan.Complete == nil {
			return nil, ErrSessionInvalid
		}
		return plan.Complete(tx, a, d, m)
	}
	var response PostResponse
	var e error
	groupableFeed := pending == nil && plan != nil && plan.groupFeedAction != nil
	if groupableFeed {
		ctx = c.preparedFeedCheckpoint(ctx, subject.decision)
	}
	if groupableFeed && snapshotGate != nil && snapshotGate.pool == c.pool &&
		c.posts.feedFinals != nil && len(c.listReadSlots) > 1 {
		call := &feedFinalCall{ctx: ctx, subject: *subject, action: plan.groupFeedAction}
		response, e = c.posts.feedFinals.submit(c, call)
	} else {
		response, e = c.withPostSessionAtPreparedShared(ctx, token, subject.account, subject.decision, &subject.generation, nil, finalize)
	}
	if e == nil && plan != nil && plan.AfterCommit != nil {
		// withPostSessionAt returns only after SQL commit. The fill decision was
		// captured before the transaction and cannot escape a failed attempt.
		plan.AfterCommit()
	}
	if observe, ok := ctx.Value(preparedReadObserverKey{}).(func(time.Duration)); ok {
		observe(time.Since(finalAt))
	}
	return response, e
}
