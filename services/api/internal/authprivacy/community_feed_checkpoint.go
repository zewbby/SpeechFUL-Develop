package authprivacy

import (
	"context"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

type feedCheckpointContextKey struct{}

// The checkpoint has its own transaction, so a pending exclusive Gate lock
// cannot retain any Feed account, restriction or session lock.
func (g *PostgresAuthorizationGate) startFeedCheckpoint(expected uint64) <-chan struct{} {
	if !g.feedCheckpoint.CompareAndSwap(false, true) {
		return nil
	}
	if !g.readCommitDue() {
		g.feedCheckpoint.Store(false)
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer g.feedCheckpoint.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tx, err := begin(ctx, g.pool)
		if err != nil {
			return
		}
		committed := false
		defer func() {
			if !committed {
				_ = g.Abort(ctx, tx)
			}
		}()
		_, err = g.CommitAuthorized(ctx, tx, expected)
		committed = err == nil
	}()
	return done
}

func (c *Community) preparedFeedCheckpoint(ctx context.Context, decision AuthorizationDecision) context.Context {
	g := c.gate.(*PostgresAuthorizationGate)
	if g.pool != c.pool {
		return ctx
	}
	if _, ok := g.evidence.(*FileAuthorizationEvidenceProvider); !ok {
		return ctx
	}
	if g.startFeedCheckpoint(decision.Generation) != nil {
		readtiming.Span(ctx, "feed_checkpoint_scheduled")()
	}
	return context.WithValue(ctx, feedCheckpointContextKey{}, g)
}

func (g *PostgresAuthorizationGate) preparedReadGateLock(ctx context.Context) *preparedGateLock {
	managed, _ := ctx.Value(feedCheckpointContextKey{}).(*PostgresAuthorizationGate)
	return &preparedGateLock{gate: g, leader: managed != g && g.readCommitDue()}
}
