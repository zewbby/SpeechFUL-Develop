package authprivacy

import (
	"context"
	"errors"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

// Private candidate preparation needs verified time but neither renews a
// session nor establishes an authorization checkpoint. The final business
// transaction still uses CommitAuthorized. Unknown Gate implementations keep
// their original Snapshot behavior and their own generation source.
func (c *Community) postCandidateDecision(ctx context.Context, pool *pgxpool.Pool) (AuthorizationDecision, error) {
	defer readtiming.Span(ctx, "candidate_authority")()
	gate, ok := c.gate.(*PostgresAuthorizationGate)
	if !ok || gate.schema != "c_auth" {
		return c.gate.Snapshot(ctx)
	}
	if q := c.candidateReads; q != nil && q.gate == gate && q.pool == pool && gate.evidence == q.provider {
		return q.check(ctx, func(seal func()) (AuthorizationDecision, error) {
			return gate.readPostCandidate(ctx, pool, seal)
		})
	}
	return gate.readPostCandidate(ctx, pool, nil)
}

// Overlapping callers can join while waiting for the same database row.
// The cohort closes with that row locked, before the clock, evidence and
// anchor are inspected. A later arrival always needs a fresh verification.
type postCandidateReads struct {
	gate     *PostgresAuthorizationGate
	pool     *pgxpool.Pool
	provider *FileAuthorizationEvidenceProvider
	mu       sync.Mutex
	waiting  *postCandidateCheck
}

type postCandidateCheck struct {
	done     chan struct{}
	decision AuthorizationDecision
	err      error
	canceled bool
}

func (q *postCandidateReads) check(ctx context.Context, read func(func()) (AuthorizationDecision, error)) (AuthorizationDecision, error) {
	for ctx.Err() == nil {
		call, lead := q.join()
		if lead {
			return q.verify(ctx, call, read)
		}
		select {
		case <-ctx.Done():
			return AuthorizationDecision{}, ErrAuthorizationUnavailable
		case <-call.done:
			if !call.canceled && ctx.Err() == nil {
				return call.decision, call.err
			}
			// The verifying request was canceled. A live caller can take over.
		}
	}
	return AuthorizationDecision{}, ErrAuthorizationUnavailable
}

func (q *postCandidateReads) join() (*postCandidateCheck, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting != nil {
		return q.waiting, false
	}
	q.waiting = &postCandidateCheck{done: make(chan struct{}), err: ErrAuthorizationUnavailable}
	return q.waiting, true
}

func (q *postCandidateReads) verify(ctx context.Context, call *postCandidateCheck, read func(func()) (AuthorizationDecision, error)) (AuthorizationDecision, error) {
	// Only this leader clears its own slot. Once it seals, a new leader may
	// start even while this check still holds the database row.
	sealed := false
	seal := func() {
		if !sealed {
			q.mu.Lock()
			q.waiting = nil
			q.mu.Unlock()
			sealed = true
		}
	}
	defer func() {
		seal() // begin/lock failures and panics must release the slot too.
		call.canceled = ctx.Err() != nil
		close(call.done)
	}()
	call.decision, call.err = read(seal)
	if ctx.Err() != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return call.decision, call.err
}

func (gate *PostgresAuthorizationGate) readPostCandidate(ctx context.Context, pool *pgxpool.Pool, seal func()) (AuthorizationDecision, error) {
	tx, err := begin(ctx, pool)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	defer tx.Rollback(ctx)
	row, err := gate.readGateRow(ctx, tx)
	if seal != nil {
		seal()
	}
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	decision, err := gate.recheckLockedGateRow(ctx, tx, row)
	if err != nil {
		// A detected independent freeze must survive rollback of this read.
		_ = gate.Abort(ctx, tx)
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return decision, nil
}
