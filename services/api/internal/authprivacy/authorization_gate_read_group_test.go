package authprivacy

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

func gateRowForTest(t *testing.T, c *gateControl) gateRow {
	t.Helper()
	var r gateRow
	e := c.lab.cp.QueryRow(context.Background(), `SELECT gate_state,authorization_generation,trusted_high_watermark,evidence_version,COALESCE(checkpoint_id::text,'')
		FROM c_auth.authorization_gate WHERE singleton_id=1`).Scan(&r.state, &r.generation, &r.highwater, &r.version, &r.checkpoint)
	if e != nil {
		t.Fatal(e)
	}
	return r
}

// holdReadGroupWindow makes subsequent reads followers without sleeping.
func holdReadGroupWindow(c *gateControl) {
	c.gate.readCommit.Store(c.clock.now().UnixNano())
}

func beginReadForTest(t *testing.T, c *gateControl) pgx.Tx {
	t.Helper()
	tx, e := begin(context.Background(), c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	return tx
}

func commitReadForTest(t *testing.T, c *gateControl, generation uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	t.Helper()
	ctx := context.Background()
	tx := beginReadForTest(t, c)
	decision, e := c.gate.CommitAuthorizedRead(ctx, tx, generation, validate...)
	if e != nil {
		_ = tx.Rollback(ctx)
	}
	return decision, e
}

func TestGateReadGroupLeaderAdvancesAndFollowerDoesNotPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	before := gateRowForTest(t, c)
	c.clock.set(c.clock.now().Add(2 * time.Second))
	leaderCtx, leaderTrace := readtiming.Start(ctx)
	tx := beginReadForTest(t, c)
	if _, e = c.gate.CommitAuthorizedRead(leaderCtx, tx, base.Generation); e != nil {
		t.Fatal(e)
	}
	if leaderTrace.Snapshot().Stages["anchor_write"].Calls != 1 {
		t.Fatal("group leader did not publish the durable checkpoint")
	}
	afterLeader := gateRowForTest(t, c)
	if !afterLeader.highwater.After(before.highwater) || afterLeader.checkpoint == before.checkpoint {
		t.Fatal("group leader did not advance the checkpoint", before, afterLeader)
	}
	// A second read in the same window must validate under shared locks and
	// leave the checkpoint untouched.
	holdReadGroupWindow(c)
	followerCtx, followerTrace := readtiming.Start(ctx)
	tx2 := beginReadForTest(t, c)
	follower, e := c.gate.CommitAuthorizedRead(followerCtx, tx2, base.Generation)
	if e != nil {
		t.Fatal(e)
	}
	if followerTrace.Snapshot().Stages["anchor_write"].Calls != 0 {
		t.Fatal("group follower published a checkpoint")
	}
	afterFollower := gateRowForTest(t, c)
	if !afterFollower.highwater.Equal(afterLeader.highwater) || afterFollower.checkpoint != afterLeader.checkpoint {
		t.Fatal("group follower changed the checkpoint", afterLeader, afterFollower)
	}
	if follower.TrustedAt.Before(afterLeader.highwater) {
		t.Fatal("follower trusted a time before the durable checkpoint", follower.TrustedAt, afterLeader.highwater)
	}
	// A stale generation fails closed under the shared path too.
	if _, e = commitReadForTest(t, c, base.Generation+1); !errors.Is(e, ErrAuthorizationUnavailable) {
		t.Fatal("shared read accepted a stale generation", e)
	}
}

func TestGateReadLeaderBusyFallsBackToFollowerPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	before := gateRowForTest(t, c)
	hold, e := begin(ctx, c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = hold.Exec(ctx, `SELECT 1 FROM c_auth.authorization_gate WHERE singleton_id=1 FOR SHARE`); e != nil {
		t.Fatal(e)
	}
	// The elected leader must not queue an exclusive checkpoint behind the
	// shared holder: it becomes a follower and commits under shared locks.
	c.clock.set(c.clock.now().Add(2 * time.Second))
	start := time.Now()
	leaderCtx, leaderTrace := readtiming.Start(ctx)
	tx := beginReadForTest(t, c)
	if _, e = c.gate.CommitAuthorizedRead(leaderCtx, tx, base.Generation); e != nil {
		_ = tx.Rollback(ctx)
		t.Fatal("busy read leader did not fall back:", e)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("busy read leader blocked the read for %s", elapsed)
	}
	if leaderTrace.Snapshot().Stages["anchor_write"].Calls != 0 {
		t.Fatal("busy read leader advanced the checkpoint")
	}
	after := gateRowForTest(t, c)
	if !after.highwater.Equal(before.highwater) || after.checkpoint != before.checkpoint {
		t.Fatal("busy read leader changed the checkpoint", before, after)
	}
	if e = hold.Rollback(ctx); e != nil {
		t.Fatal(e)
	}
	// A free row still lets the next elected leader advance the checkpoint.
	c.clock.set(c.clock.now().Add(2 * time.Second))
	finalCtx, finalTrace := readtiming.Start(ctx)
	tx2 := beginReadForTest(t, c)
	if _, e = c.gate.CommitAuthorizedRead(finalCtx, tx2, base.Generation); e != nil {
		_ = tx2.Rollback(ctx)
		t.Fatal(e)
	}
	if finalTrace.Snapshot().Stages["anchor_write"].Calls != 1 {
		t.Fatal("free read leader did not advance the checkpoint")
	}
}

func TestGateReadGroupSharedReadersValidateConcurrentlyPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	holdReadGroupWindow(c)
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, e := begin(ctx, c.lab.cp)
			if e != nil {
				errs <- e
				return
			}
			_, e = c.gate.CommitAuthorizedRead(ctx, tx, base.Generation, func(AuthorizationDecision) error {
				arrived <- struct{}{}
				<-release
				return nil
			})
			if e != nil {
				_ = tx.Rollback(ctx)
			}
			errs <- e
		}()
	}
	deadline := time.After(5 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case <-arrived:
		case <-deadline:
			close(release)
			wg.Wait()
			t.Fatal("shared reads serialized inside the Gate")
		}
	}
	close(release)
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
}

func TestGateReadGroupFreezeWaitsForValidatedReadPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	holdReadGroupWindow(c)
	tx := beginReadForTest(t, c)
	entered := make(chan struct{})
	release := make(chan struct{})
	readErr := make(chan error, 1)
	go func() {
		_, e := c.gate.CommitAuthorizedRead(ctx, tx, base.Generation, func(AuthorizationDecision) error {
			close(entered)
			<-release
			return nil
		})
		if e != nil {
			_ = tx.Rollback(ctx)
		}
		readErr <- e
	}()
	<-entered
	frozen := make(chan error, 1)
	go func() { frozen <- c.gate.Freeze(context.Background(), "read group interleave") }()
	select {
	case e := <-frozen:
		close(release)
		<-readErr
		t.Fatal("freeze interleaved with a validated read", e)
	case <-time.After(250 * time.Millisecond):
	}
	close(release)
	if e = <-readErr; e != nil {
		t.Fatal(e)
	}
	select {
	case e := <-frozen:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("freeze did not proceed after the read committed")
	}
	if _, e = commitReadForTest(t, c, base.Generation); !errors.Is(e, ErrAuthorizationUnavailable) {
		t.Fatal("frozen gate authorized a shared read", e)
	}
}

func TestGateReadGroupPendingAdvanceFailsClosedAndAbortReplaysPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	// Simulate a Snapshot that published the independent checkpoint and then
	// failed before its SQL commit: the anchor is ahead with a pending advance.
	var advance authorizationAnchor
	e = c.gate.anchor.withLocked(func(a *authorizationAnchor, exists bool) error {
		if !exists {
			return errors.New("anchor missing")
		}
		advance = *a
		at := a.Highwater.Add(time.Millisecond)
		advance.Highwater, advance.CheckpointID = at, uuid.NewString()
		advance.ReadAdvance = &authorizationReadAdvance{
			PreviousID: a.CheckpointID, PreviousVersion: a.Version, PreviousHighwater: a.Highwater,
			IssuedAt: a.Highwater, ValidUntil: a.Highwater.Add(authorizationEvidenceTTL),
		}
		return c.gate.anchor.writeLocked(advance)
	})
	if e != nil {
		t.Fatal(e)
	}
	holdReadGroupWindow(c)
	tx := beginReadForTest(t, c)
	if _, e = c.gate.CommitAuthorizedRead(ctx, tx, base.Generation); !errors.Is(e, ErrAuthorizationUnavailable) {
		_ = tx.Rollback(ctx)
		t.Fatal("shared read accepted a pending checkpoint advance", e)
	}
	if e = c.gate.Abort(ctx, tx); e != nil {
		t.Fatal(e)
	}
	row := gateRowForTest(t, c)
	if row.state != "OPEN" || row.checkpoint != advance.CheckpointID || !row.highwater.Equal(advance.Highwater) {
		t.Fatal("abort did not replay the independent checkpoint", row, advance)
	}
	if _, e = commitReadForTest(t, c, base.Generation); e != nil {
		t.Fatal("shared read failed after the checkpoint was replayed", e)
	}
}

func TestGateReadGroupLeaderFailureRetriesNextWindowPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	before := gateRowForTest(t, c)
	conflict := errors.New("validation conflict")
	tx := beginReadForTest(t, c)
	if _, e = c.gate.CommitAuthorizedRead(ctx, tx, base.Generation, func(AuthorizationDecision) error { return conflict }); !errors.Is(e, conflict) {
		t.Fatal("leader did not return its validation error", e)
	}
	if e = tx.Rollback(ctx); e != nil && !errors.Is(e, pgx.ErrTxClosed) {
		t.Fatal(e)
	}
	if row := gateRowForTest(t, c); !row.highwater.Equal(before.highwater) || row.checkpoint != before.checkpoint {
		t.Fatal("failed leader changed the checkpoint", row)
	}
	// The next window elects a new leader that publishes the checkpoint.
	c.clock.set(c.clock.now().Add(2 * time.Second))
	txCtx, trace := readtiming.Start(ctx)
	tx2 := beginReadForTest(t, c)
	if _, e = c.gate.CommitAuthorizedRead(txCtx, tx2, base.Generation); e != nil {
		t.Fatal(e)
	}
	if trace.Snapshot().Stages["anchor_write"].Calls != 1 {
		t.Fatal("next window did not elect a new leader", fmt.Sprint(trace.Snapshot().Stages))
	}
	if row := gateRowForTest(t, c); !row.highwater.After(before.highwater) {
		t.Fatal("retried leader did not advance the checkpoint")
	}
}
