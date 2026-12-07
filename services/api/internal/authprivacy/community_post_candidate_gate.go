package authprivacy

import (
	"context"
	"errors"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

var errCandidateExclusiveCheck = errors.New("candidate requires exclusive safety check")

const maxYieldedFeedGateWaiters = 8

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
	// Concurrent prechecks take the shared SQL row and shared anchor locks.
	// Anything that needs checkpoint replay or freeze persistence falls back
	// to the exclusive path so the write semantics stay unchanged.
	if decision, err := c.postCandidateDecisionShared(ctx, gate, pool, nil); err == nil {
		return decision, nil
	} else if !errors.Is(err, errCandidateExclusiveCheck) {
		// No anchor inspection or business operation began. Retrying the same
		// unavailable pool/row exclusively adds contention without safety work.
		readtiming.Span(ctx, "candidate_unavailable_before_inspection")()
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	readtiming.Span(ctx, "candidate_exclusive_recheck")()
	return c.postCandidateDecisionExclusive(ctx, gate, pool)
}

func (c *Community) postCandidateDecisionShared(ctx context.Context, gate *PostgresAuthorizationGate, pool *pgxpool.Pool, beforeInspect func()) (AuthorizationDecision, error) {
	tx, err := begin(ctx, pool)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	defer tx.Rollback(ctx)
	row, err := gate.readGateRowShared(ctx, tx)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if beforeInspect != nil {
		beforeInspect()
	}
	decision, err := gate.recheckSharedGateRow(ctx, row)
	if err != nil {
		return AuthorizationDecision{}, errCandidateExclusiveCheck
	}
	if err := tx.Rollback(ctx); err != nil {
		return AuthorizationDecision{}, errCandidateExclusiveCheck
	}
	return decision, nil
}

func (c *Community) postCandidateDecisionExclusive(ctx context.Context, gate *PostgresAuthorizationGate, pool *pgxpool.Pool) (AuthorizationDecision, error) {
	tx, err := begin(ctx, pool)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	defer tx.Rollback(ctx)
	row, err := gate.readGateRow(ctx, tx)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	decision, err := gate.recheckLockedGateRow(ctx, tx, row)
	if err != nil {
		// A detected independent freeze must survive rollback of this read.
		_ = c.gate.Abort(ctx, tx)
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return decision, nil
}

// Private read preparations waiting for the same Gate row can inspect it once.
// Membership closes before sampling trusted time or evidence. There is no
// reusable decision after that point. Each caller binds its own session and
// still takes the Gate in its own final business transaction.
type candidateReadGroup struct {
	mu      sync.Mutex
	pending *candidateReadFlight
	yielded chan struct{}
}

type candidateReadFlight struct {
	gate     *PostgresAuthorizationGate
	done     chan struct{}
	decision AuthorizationDecision
	ok       bool
}

func (g *candidateReadGroup) join(gate *PostgresAuthorizationGate) (*candidateReadFlight, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending != nil && g.pending.gate == gate {
		return g.pending, false
	}
	f := &candidateReadFlight{gate: gate, done: make(chan struct{})}
	g.pending = f
	return f, true
}

func (g *candidateReadGroup) seal(f *candidateReadFlight) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending == f {
		g.pending = nil
	}
}

// Keep the yielded slot until the request has reacquired read admission or
// exited. This bounds both sleeping followers and followers queued to resume.
func (c *Community) waitCandidateReadFlight(ctx context.Context, g *candidateReadGroup, flight *candidateReadFlight, permit *listReadPermit) error {
	yielded := false
	if permit != nil {
		select {
		case <-flight.done:
			// A completed probe does not need a handoff.
		default:
			select {
			case g.yielded <- struct{}{}:
				defer func() { <-g.yielded }()
				permit.giveBack()
				yielded = true
			default:
				readtiming.Span(ctx, "candidate_group_yield_limit")()
			}
		}
	}

	wait := readtiming.Span(ctx, "candidate_group_wait")
	if yielded {
		readtiming.Span(ctx, "candidate_group_yielded")()
	}
	select {
	case <-ctx.Done():
	case <-flight.done:
	}
	wait()
	if ctx.Err() != nil {
		return ErrAuthorizationUnavailable
	}
	if yielded {
		finish := readtiming.Span(ctx, "candidate_group_readmission")
		release, err := c.enterListRead(ctx)
		finish()
		if err != nil {
			return err
		}
		permit.release = release
		if ctx.Err() != nil {
			return ErrAuthorizationUnavailable
		}
	}
	return nil
}

func (c *Community) postReadCandidateDecision(ctx context.Context) (AuthorizationDecision, error) {
	return c.postReadCandidateDecisionWithPermit(ctx, nil)
}

// sweepDecision validates the current evidence without advancing the durable
// read checkpoint. Maintenance sweeps use it to discover candidates; any
// mutation still takes CommitAuthorized, which revalidates the Gate and
// advances the checkpoint only when there is work to authorize.
func (c *Community) sweepDecision(ctx context.Context) (AuthorizationDecision, error) {
	return c.postCandidateDecision(ctx, c.pool)
}

func (c *Community) postReadCandidateDecisionWithPermit(ctx context.Context, permit *listReadPermit) (AuthorizationDecision, error) {
	gate, ok := c.gate.(*PostgresAuthorizationGate)
	if !ok || gate.schema != "c_auth" || gate.pool != c.pool || gate.readCandidates == nil {
		return c.postCandidateDecision(ctx, c.pool)
	}
	// A custom evidence source may use request-specific context values.
	if _, shared := gate.evidence.(*FileAuthorizationEvidenceProvider); !shared {
		return c.postCandidateDecision(ctx, c.pool)
	}
	if ctx.Err() != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	g := gate.readCandidates
	flight, leader := g.join(gate)
	if !leader {
		if err := c.waitCandidateReadFlight(ctx, g, flight, permit); err != nil {
			return AuthorizationDecision{}, err
		}
		if flight.ok {
			return flight.decision, nil
		}
		// The originating request may have been cancelled. A failed probe
		// grants nothing; use this caller's own context and normal recovery.
		return c.postCandidateDecision(ctx, c.pool)
	}

	var decision AuthorizationDecision
	var err error
	func() {
		defer readtiming.Span(ctx, "candidate_authority")()
		defer close(flight.done)
		defer g.seal(flight) // Also detach if pool/row acquisition fails.
		decision, err = c.postCandidateDecisionShared(ctx, gate, c.pool, func() { g.seal(flight) })
		if err == nil {
			flight.decision, flight.ok = decision, true
		}
	}()
	if errors.Is(err, errCandidateExclusiveCheck) {
		return c.postCandidateDecisionExclusive(ctx, gate, c.pool)
	}
	return decision, err
}

// The read-only preparation has a single repeatable-read snapshot. Read the
// committed Gate row there without locking it across page construction. The
// signed independent anchor must agree with that row. An unmatched checkpoint
// is resolved only after releasing the snapshot, using the original precheck.
// This decision never authorizes release or mutation.
func (g *PostgresAuthorizationGate) preparedSnapshotDecision(ctx context.Context, tx pgx.Tx) (AuthorizationDecision, error) {
	defer readtiming.Span(ctx, "candidate_snapshot_authority")()
	row, err := scanGateRow(tx.QueryRow(ctx, g.gateRowSQL()))
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return g.recheckSharedGateRow(ctx, row)
}
