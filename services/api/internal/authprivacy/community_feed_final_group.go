package authprivacy

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

const (
	feedFinalMaxMembers     = 8
	feedFinalWindow         = 2 * time.Millisecond
	feedFinalExtendedWindow = 4 * time.Millisecond
	feedFinalBusyWindow     = 7 * time.Millisecond
)

type feedFinalAction func(context.Context, pgx.Tx, uuid.UUID, AuthorizationDecision, restriction) (any, error)

type feedFinalCall struct {
	ctx      context.Context
	subject  readSubject
	action   feedFinalAction
	response PostResponse
	err      error
	solo     bool
}

// The queue owns only the not-yet-sealed group. Sealed groups execute in
// parallel, bounded by the existing read admission slots and database pool.
type feedFinalQueue struct {
	mu   sync.Mutex
	open *feedFinalGroup
}

type feedFinalGroup struct {
	owner   *Community
	members []*feedFinalCall
	started time.Time
	ready   chan struct{}
	done    chan struct{}
}

func (g *feedFinalGroup) deadline() time.Time {
	if len(g.members) == 1 {
		return g.started.Add(feedFinalWindow)
	}
	// Once half a batch arrived inside the short window, allow three more
	// milliseconds to fill it. All deadlines are relative to the first call.
	if len(g.members) >= feedFinalMaxMembers/2 {
		return g.started.Add(feedFinalBusyWindow)
	}
	return g.started.Add(feedFinalExtendedWindow)
}

func (g *feedFinalGroup) accepts(c *Community, call *feedFinalCall) bool {
	if g.owner != c || g.members[0].subject.decision.Generation != call.subject.decision.Generation {
		return false
	}
	for _, member := range g.members {
		if member.subject.account == call.subject.account {
			return false
		}
	}
	return true
}

func (r *feedFinalCall) individually(c *Community) (PostResponse, error) {
	if r.ctx.Err() != nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	s := r.subject
	return c.withPostSessionAtPreparedShared(r.ctx, s.token, s.account, s.decision, &s.generation, nil, r.bind(r.ctx))
}

func (r *feedFinalCall) bind(ctx context.Context) postSessionAction {
	return func(tx pgx.Tx, a uuid.UUID, d AuthorizationDecision, m restriction) (any, error) {
		return r.action(ctx, tx, a, d, m)
	}
}

// sealOpen detaches the current group and wakes its leader. The caller holds q.mu.
func (q *feedFinalQueue) sealOpen() {
	close(q.open.ready)
	q.open = nil
}

// enqueue runs under q.mu. Check the deadline here as well as in the timer
// path so a late arrival cannot extend a batch whose leader has not woken yet.
func (q *feedFinalQueue) enqueue(c *Community, call *feedFinalCall, now time.Time) (*feedFinalGroup, bool) {
	if q.open != nil && !now.Before(q.open.deadline()) {
		q.sealOpen()
	}
	g := q.open
	if g != nil && !g.accepts(c, call) {
		return nil, false
	}
	first := g == nil
	if first {
		g = &feedFinalGroup{owner: c, started: now, ready: make(chan struct{}), done: make(chan struct{})}
		q.open = g
	}
	g.members = append(g.members, call)
	if len(g.members) == feedFinalMaxMembers {
		q.sealOpen()
	}
	return g, first
}

func (q *feedFinalQueue) waitUntilSealed(g *feedFinalGroup) {
	timer := time.NewTimer(time.Until(g.started.Add(feedFinalWindow)))
	defer timer.Stop()
	for {
		select {
		case <-g.ready:
			return
		case <-timer.C:
		}
		q.mu.Lock()
		if q.open != g {
			q.mu.Unlock()
			return
		}
		remaining := time.Until(g.deadline())
		if remaining <= 0 {
			q.sealOpen()
			q.mu.Unlock()
			return
		}
		timer.Reset(remaining)
		q.mu.Unlock()
	}
}

func (q *feedFinalQueue) submit(c *Community, call *feedFinalCall) (PostResponse, error) {
	q.mu.Lock()
	g, first := q.enqueue(c, call, time.Now())
	q.mu.Unlock()
	if g == nil {
		return call.individually(c)
	}

	wait := readtiming.Span(call.ctx, "final_batch_round_trip")
	if first {
		func() {
			defer close(g.done)
			q.waitUntilSealed(g)
			if len(g.members) == 1 {
				call.solo = true
				return
			}
			c.commitFeedGroup(g.members)
		}()
	} else {
		// The caller owns the prepared page. Even a cancelled caller must
		// wait until the group releases every reference to that private plan.
		<-g.done
	}
	wait()
	if call.solo {
		return call.individually(c)
	}
	return call.response, call.err
}

type feedFinalLocks struct {
	account                                credentialAccount
	session                                credentialSession
	mute                                   restriction
	hasAccount, hasRestriction, hasSession bool
}

// Three ordered lock sets and the final Gate row share a single round trip.
// Each account appears once, and each session must match its own token digest.
func lockFeedGroup(ctx context.Context, tx pgx.Tx, calls []*feedFinalCall, gate *preparedGateLock) ([]feedFinalLocks, error) {
	ids := make([]uuid.UUID, len(calls))
	tokens := make([][]byte, len(calls))
	byAccount := make(map[uuid.UUID]int, len(calls))
	locks := make([]feedFinalLocks, len(calls))
	for i, r := range calls {
		id := r.subject.account
		ids[i], tokens[i] = id, r.subject.token[:]
		byAccount[id] = i
		locks[i].account.account, locks[i].session.token = id, r.subject.token
	}
	b := &pgx.Batch{}
	b.Queue("SELECT account_id,state,session_generation FROM c_auth.accounts WHERE account_id=ANY($1::uuid[]) ORDER BY account_id FOR UPDATE", ids).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var a credentialAccount
			if err := rows.Scan(&a.account, &a.state, &a.generation); err != nil {
				return err
			}
			member := &locks[byAccount[a.account]]
			member.account, member.hasAccount = a, true
		}
		return rows.Err()
	})
	b.Queue("SELECT account_id,ban_state,ban_ends_at,mute_state,mute_ends_at FROM c_auth.account_restrictions WHERE account_id=ANY($1::uuid[]) ORDER BY account_id FOR UPDATE", ids).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id uuid.UUID
			var ban, mute restriction
			if err := rows.Scan(&id, &ban.state, &ban.ends, &mute.state, &mute.ends); err != nil {
				return err
			}
			member := &locks[byAccount[id]]
			member.account.ban, member.mute, member.hasRestriction = ban, mute, true
		}
		return rows.Err()
	})
	b.Queue(`SELECT s.account_id,s.session_generation,s.authorization_generation,s.expires_at,s.last_activity_at,s.revoked_at,s.revocation_reason
 FROM unnest($1::uuid[], $2::bytea[]) AS wanted(account_id,token_digest)
 JOIN c_auth.sessions s USING (account_id,token_digest) ORDER BY s.account_id FOR UPDATE OF s`, ids, tokens).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id uuid.UUID
			var s credentialSession
			if err := rows.Scan(&id, &s.generation, &s.authGeneration, &s.expires, &s.lastActivity, &s.revoked, &s.reason); err != nil {
				return err
			}
			i := byAccount[id]
			s.token = calls[i].subject.token
			locks[i].session, locks[i].hasSession = s, true
		}
		return rows.Err()
	})
	if gate.queue(b) {
		b.QueuedQueries[len(b.QueuedQueries)-1].QueryRow(func(row pgx.Row) error { return gate.scan(ctx, tx, row) })
	}
	defer readtiming.Span(ctx, "gate_session_batch")()
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return nil, err
	}
	return locks, nil
}

func (c *Community) commitFeedGroup(calls []*feedFinalCall) {
	for _, r := range calls {
		r.err = ErrAuthorizationUnavailable
	}
	// Use a bounded group context; an unrelated member cancelling cannot
	// cancel the physical COMMIT. Its own context still guards its work.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(calls[0].ctx), 10*time.Second)
	defer cancel()
	tx, err := begin(ctx, c.pool)
	if err != nil {
		return
	}
	g := c.gate.(*PostgresAuthorizationGate)
	finished := false
	defer func() {
		if !finished {
			observedAuthorizationAbort(ctx, g, tx)
		}
	}()
	lockedGate := g.preparedReadGateLock(ctx)
	locked, err := lockFeedGroup(ctx, tx, calls, lockedGate)
	var lockFailure *pgconn.PgError
	retryLocks := errors.As(err, &lockFailure) && (lockFailure.Code == "55P03" || lockFailure.Code == "40P01")
	var failed *feedFinalCall
	out := make([]PostResponse, len(calls))
	if err == nil {
		_, err = lockedGate.commit(ctx, tx, calls[0].subject.decision.Generation, func(final AuthorizationDecision) error {
			f := postSessionFinalizer{community: c, tx: tx}
			for i, r := range calls {
				failed = r
				l := locked[i]
				if r.ctx.Err() != nil || r.subject.decision.Generation != final.Generation || !l.hasAccount || !l.hasRestriction {
					return ErrAuthorizationUnavailable
				}
				if !l.hasSession {
					return ErrSessionInvalid
				}
				// A client cancellation must not close the shared PG connection.
				// Keep this caller's context values, use the group's deadline for
				// I/O, and check the original cancellation again before commit.
				deadline, _ := ctx.Deadline()
				memberCtx, stop := context.WithDeadline(context.WithoutCancel(r.ctx), deadline)
				var e error
				out[i], e = f.finalize(memberCtx, l.account, l.session, l.mute, &r.subject.generation, final, r.bind(memberCtx))
				stop()
				if e != nil {
					return e
				}
			}
			for _, r := range calls {
				if r.ctx.Err() != nil {
					failed = r
					return ErrAuthorizationUnavailable
				}
			}
			// From here the Gate may publish a checkpoint or try COMMIT.
			// Those errors are group-wide and may never be replayed.
			failed = nil
			return nil
		})
	}
	if err != nil {
		abortErr := g.Abort(ctx, tx)
		finished = true
		if errors.Is(err, errPostProtocolIntegrity) {
			c.freezePostProtocol(ctx)
			return
		}
		if (failed != nil || retryLocks) && abortErr == nil {
			if failed != nil {
				failed.err = err
			}
			for _, r := range calls {
				if r != failed {
					readtiming.Span(r.ctx, "final_batch_retry_single")()
					r.solo = true
				}
			}
		}
		return
	}
	finished = true
	readtiming.Span(ctx, "final_batch_commit")()
	label := [...]string{
		2: "final_batch_size_2", 3: "final_batch_size_3", 4: "final_batch_size_4",
		5: "final_batch_size_5", 6: "final_batch_size_6", 7: "final_batch_size_7", 8: "final_batch_size_8",
	}[len(calls)]
	for i, r := range calls {
		readtiming.Span(r.ctx, label)()
		r.response, r.err = out[i], nil
	}
}
