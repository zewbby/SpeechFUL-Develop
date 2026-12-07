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

// holdWriteGroupWindow makes subsequent writes followers without sleeping.
func holdWriteGroupWindow(c *gateControl) {
	c.gate.writeCommit.Store(c.clock.now().UnixNano())
}

// waitWriteCheckpoint waits for the detached refresh of an elected write to
// publish the independent checkpoint.
func waitWriteCheckpoint(t *testing.T, c *gateControl, before gateRow) gateRow {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		row := gateRowForTest(t, c)
		if row.highwater.After(before.highwater) && row.checkpoint != before.checkpoint {
			return row
		}
		if time.Now().After(deadline) {
			t.Fatalf("write group did not advance the checkpoint: before=%+v after=%+v", before, row)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitTraceCalls(t *testing.T, trace *readtiming.Trace, name string, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := trace.Snapshot().Stages[name].Calls; got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("trace stage %q calls = %d, want %d: %v", name, trace.Snapshot().Stages[name].Calls, want, trace.Snapshot().Stages)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func commitWriteForTest(t *testing.T, c *gateControl, generation uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	t.Helper()
	ctx := context.Background()
	tx, e := begin(ctx, c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	decision, e := c.gate.CommitAuthorizedWrite(ctx, tx, generation, validate...)
	if e != nil {
		_ = tx.Rollback(ctx)
	}
	return decision, e
}

func TestGateWriteGroupLeaderAdvancesAndFollowerDoesNotPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	before := gateRowForTest(t, c)
	c.clock.set(c.clock.now().Add(2 * time.Second))
	leaderCtx, leaderTrace := readtiming.Start(ctx)
	tx, e := begin(ctx, c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.gate.CommitAuthorizedWrite(leaderCtx, tx, base.Generation); e != nil {
		t.Fatal(e)
	}
	waitTraceCalls(t, leaderTrace, "anchor_write", 1)
	afterLeader := waitWriteCheckpoint(t, c, before)
	if leaderTrace.Snapshot().Stages["anchor_write"].Calls != 1 {
		t.Fatal("write leader did not publish the durable checkpoint")
	}
	if !afterLeader.highwater.After(before.highwater) || afterLeader.checkpoint == before.checkpoint {
		t.Fatal("write leader did not advance the checkpoint", before, afterLeader)
	}
	// A second write in the same window must validate under shared locks and
	// leave the checkpoint untouched.
	holdWriteGroupWindow(c)
	followerCtx, followerTrace := readtiming.Start(ctx)
	tx2, e := begin(ctx, c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	follower, e := c.gate.CommitAuthorizedWrite(followerCtx, tx2, base.Generation)
	if e != nil {
		t.Fatal(e)
	}
	if followerTrace.Snapshot().Stages["anchor_write"].Calls != 0 {
		t.Fatal("write follower published a checkpoint")
	}
	afterFollower := gateRowForTest(t, c)
	if !afterFollower.highwater.Equal(afterLeader.highwater) || afterFollower.checkpoint != afterLeader.checkpoint {
		t.Fatal("write follower changed the checkpoint", afterLeader, afterFollower)
	}
	if follower.TrustedAt.Before(afterLeader.highwater) {
		t.Fatal("follower trusted a time before the durable checkpoint", follower.TrustedAt, afterLeader.highwater)
	}
	// A stale generation fails closed under the shared path too.
	if _, e = commitWriteForTest(t, c, base.Generation+1); !errors.Is(e, ErrAuthorizationUnavailable) {
		t.Fatal("shared write accepted a stale generation", e)
	}
}

func TestGateWriteGroupSharedWritersCommitConcurrentlyPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	holdWriteGroupWindow(c)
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
			_, e = c.gate.CommitAuthorizedWrite(ctx, tx, base.Generation, func(AuthorizationDecision) error {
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
			t.Fatal("shared writes serialized inside the Gate")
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

func TestGateWriteGroupFreezeWaitsForValidatedWritePostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	holdWriteGroupWindow(c)
	tx, e := begin(ctx, c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	writeErr := make(chan error, 1)
	go func() {
		_, e := c.gate.CommitAuthorizedWrite(ctx, tx, base.Generation, func(AuthorizationDecision) error {
			close(entered)
			<-release
			return nil
		})
		if e != nil {
			_ = tx.Rollback(ctx)
		}
		writeErr <- e
	}()
	<-entered
	frozen := make(chan error, 1)
	go func() { frozen <- c.gate.Freeze(context.Background(), "write group interleave") }()
	select {
	case e := <-frozen:
		close(release)
		<-writeErr
		t.Fatal("freeze interleaved with a validated write", e)
	case <-time.After(250 * time.Millisecond):
	}
	close(release)
	if e = <-writeErr; e != nil {
		t.Fatal(e)
	}
	select {
	case e := <-frozen:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("freeze did not proceed after the write committed")
	}
	if _, e = commitWriteForTest(t, c, base.Generation); !errors.Is(e, ErrAuthorizationUnavailable) {
		t.Fatal("frozen gate authorized a shared write", e)
	}
}

func TestGateWriteGroupPendingAdvanceFallsBackExclusivePostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	// Simulate a leader that published the independent checkpoint and then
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
	holdWriteGroupWindow(c)
	txCtx, trace := readtiming.Start(ctx)
	tx, e := begin(ctx, c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.gate.CommitAuthorizedWrite(txCtx, tx, base.Generation); e != nil {
		t.Fatal("write follower did not fall back to the exclusive path", e)
	}
	if trace.Snapshot().Stages["anchor_write"].Calls != 1 {
		t.Fatal("fallback did not publish a checkpoint", fmt.Sprint(trace.Snapshot().Stages))
	}
	row := gateRowForTest(t, c)
	if row.state != "OPEN" || row.checkpoint == advance.ReadAdvance.PreviousID || row.highwater.Before(advance.Highwater) {
		t.Fatal("fallback did not replay the pending advance", row, advance)
	}
	// The shared path works again once SQL and the anchor agree.
	if _, e = commitWriteForTest(t, c, base.Generation); e != nil {
		t.Fatal("shared write failed after the checkpoint was replayed", e)
	}
}

func TestGateWriteGroupLeaderFailureRetriesNextWindowPostgres(t *testing.T) {
	c := newGateControl(t)
	ctx := context.Background()
	base, e := c.gate.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	before := gateRowForTest(t, c)
	conflict := errors.New("validation conflict")
	tx, e := begin(ctx, c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.gate.CommitAuthorizedWrite(ctx, tx, base.Generation, func(AuthorizationDecision) error { return conflict }); !errors.Is(e, conflict) {
		t.Fatal("write leader did not return its validation error", e)
	}
	if e = tx.Rollback(ctx); e != nil && !errors.Is(e, pgx.ErrTxClosed) {
		t.Fatal(e)
	}
	if row := gateRowForTest(t, c); !row.highwater.Equal(before.highwater) || row.checkpoint != before.checkpoint {
		t.Fatal("failed write leader changed the checkpoint", row)
	}
	// The next window elects a new leader that publishes the checkpoint.
	c.clock.set(c.clock.now().Add(2 * time.Second))
	txCtx, trace := readtiming.Start(ctx)
	tx2, e := begin(ctx, c.lab.cp)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.gate.CommitAuthorizedWrite(txCtx, tx2, base.Generation); e != nil {
		t.Fatal(e)
	}
	waitTraceCalls(t, trace, "anchor_write", 1)
	after := waitWriteCheckpoint(t, c, before)
	if !after.highwater.After(before.highwater) {
		t.Fatal("retried write leader did not advance the checkpoint")
	}
}
