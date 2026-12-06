package authprivacy

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

func lockPreparedPostSession(ctx context.Context, tx pgx.Tx, account uuid.UUID, token [32]byte) (credentialAccount, credentialSession, restriction, error) {
	return lockPreparedPostSessionWithGate(ctx, tx, account, token, nil)
}

// The final transaction locks the account, restrictions and session in that
// order. When supplied, the Gate lock is appended as the last statement.
// The batch only acquires rows; the caller still evaluates authorization.
func lockPreparedPostSessionWithGate(ctx context.Context, tx pgx.Tx, account uuid.UUID, token [32]byte, gate *preparedGateLock) (a credentialAccount, session credentialSession, mute restriction, err error) {
	a.account, session.token = account, token
	batch := &pgx.Batch{}
	batch.Queue(`SELECT state,session_generation FROM c_auth.accounts WHERE account_id=$1 FOR UPDATE`, account)
	batch.Queue(`SELECT ban_state,ban_ends_at,mute_state,mute_ends_at FROM c_auth.account_restrictions WHERE account_id=$1 FOR UPDATE`, account)
	batch.Queue(lockCredentialSessionSQL, account, token[:])
	queued := false
	if gate != nil {
		queued = gate.queue(batch)
		defer readtiming.Span(ctx, "gate_session_batch")()
	}
	results := tx.SendBatch(ctx, batch)
	defer func() {
		if closeErr := results.Close(); closeErr != nil {
			err = ErrAuthorizationUnavailable
		}
	}()
	if err = results.QueryRow().Scan(&a.state, &a.generation); err != nil {
		return a, session, mute, ErrAuthorizationUnavailable
	}
	if err = results.QueryRow().Scan(&a.ban.state, &a.ban.ends, &mute.state, &mute.ends); err != nil {
		return a, session, mute, ErrAuthorizationUnavailable
	}
	err = results.QueryRow().Scan(&session.generation, &session.authGeneration, &session.expires, &session.lastActivity, &session.revoked, &session.reason)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrSessionInvalid
	} else if err != nil {
		err = ErrAuthorizationUnavailable
	}
	if queued && (err == nil || errors.Is(err, ErrSessionInvalid)) {
		if e := gate.scan(ctx, tx, results.QueryRow()); e != nil {
			err = ErrAuthorizationUnavailable
		}
	}
	return
}

// A prepared final read queues the Gate lock after the caller's locks, on
// the same transaction. The normal Gate checks consume that locked row.
//
// An elected leader does not queue its exclusive request with the session
// batch: it already holds the account, restriction and session rows, and
// PostgreSQL row locks let a continuous stream of shared readers starve a
// pending FOR UPDATE up to the transaction lock timeout. That would pin those
// session rows for seconds and queue every request for the same account behind
// them. The leader instead attempts the bounded exclusive commit at the end,
// where a busy row costs at most authorizationReadLeaderLockTimeout, and falls
// back to the shared follower in the same transaction.
type preparedGateLock struct {
	gate   *PostgresAuthorizationGate
	leader bool
	queued bool
	row    gateRow
}

func (p *preparedGateLock) queue(batch *pgx.Batch) bool {
	if p.leader {
		return false
	}
	batch.Queue(p.gate.gateRowSQL() + " FOR SHARE")
	p.queued = true
	return true
}

func (p *preparedGateLock) scan(ctx context.Context, tx pgx.Tx, source pgx.Row) error {
	row, err := scanGateRow(source)
	if err == nil {
		p.row = row
		observeGateRowAcquired(ctx, tx)
	}
	return err
}

func (p *preparedGateLock) commit(ctx context.Context, tx pgx.Tx, expected uint64, validate func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	if p.leader && !p.queued {
		readtiming.Span(ctx, "gate_read_leader_attempt")()
		decision, err, leader := p.gate.commitAuthorizedReadLeader(ctx, tx, expected, validate)
		observeReadLeaderResult(ctx, err)
		if leader {
			return decision, err
		}
		readtiming.Span(ctx, "gate_read_follower")()
		row, e := p.gate.readGateRowShared(ctx, tx)
		if e != nil {
			return AuthorizationDecision{}, ErrAuthorizationUnavailable
		}
		defer readtiming.Span(ctx, "gate_commit_authorized")()
		return p.gate.commitAuthorizedReadFollower(ctx, tx, row, expected, validate)
	}
	defer readtiming.Span(ctx, "gate_commit_authorized")()
	if p.leader {
		readtiming.Span(ctx, "gate_read_leader_attempt")()
		decision, err := p.gate.commitAuthorizedWithGateRow(ctx, tx, p.row, expected, validate)
		observeReadLeaderResult(ctx, err)
		return decision, err
	}
	readtiming.Span(ctx, "gate_read_follower")()
	return p.gate.commitAuthorizedReadFollower(ctx, tx, p.row, expected, validate)
}

// The proof and display counters remain two fresh SQL statements. They are
// sent together only after final account/session/Gate checks. A failed proof,
// scan, close or later cursor check discards the counts with the entire plan.
func (p *feedReadProof) revalidateWithViewCounts(ctx context.Context, tx pgx.Tx, account uuid.UUID, ids []string) (counts map[string]int64, err error) {
	batch := &pgx.Batch{}
	batch.Queue(feedReadVersionsSQL, account, p.ids, nullablePostID(p.channel), p.initial)
	batch.Queue(preparedViewCountsSQL, ids)
	finish := readtiming.Span(ctx, "list_proof")
	results := tx.SendBatch(ctx, batch)
	defer func() {
		if closeErr := results.Close(); closeErr != nil {
			err = closeErr
		}
		if err != nil {
			counts = nil
		}
	}()
	current, e := scanFeedReadProof(results.QueryRow())
	finish()
	if e != nil {
		return nil, e
	}
	if e = p.compare(ctx, current); e != nil {
		return nil, e
	}
	rows, e := results.Query()
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	counts = make(map[string]int64, len(ids))
	for rows.Next() {
		var id string
		var count int64
		if e = rows.Scan(&id, &count); e != nil {
			return nil, e
		}
		counts[id] = count
	}
	return counts, rows.Err()
}
