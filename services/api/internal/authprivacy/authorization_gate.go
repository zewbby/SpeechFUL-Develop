package authprivacy

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
	"math"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const authorizationSkew = 5 * time.Second
const authorizationEvidenceTTL = 5 * time.Minute

// authorizationReadCommitInterval limits attempts to advance the durable
// checkpoint on read traffic. It stays well inside authorizationSkew.
const authorizationReadCommitInterval = time.Second

// authorizationWriteCommitInterval bounds how often content writes advance the
// independent checkpoint. A window elects one writer to publish the checkpoint
// after its business transaction commits, so the burst group-commits its WAL
// flushes instead of serializing every write. The bounded lag stays well inside
// authorizationSkew.
const authorizationWriteCommitInterval = 20 * time.Millisecond

// authorizationWriteRefreshWindow bounds one detached checkpoint refresh,
// including its retries. The business transaction is already durable, so the
// refresh never delays or fails a caller; a later window elects a new attempt.
const authorizationWriteRefreshWindow = 200 * time.Millisecond

// authorizationWriteRefreshRetry spaces non-blocking attempts at the exclusive
// Gate row lock. A NOWAIT request never queues behind shared writers, so a busy
// row neither stalls them nor holds a pool connection while it is retried.
const authorizationWriteRefreshRetry = 2 * time.Millisecond

var ErrAuthorizationUnavailable = errors.New("authorization safety gate unavailable")

// unavailableCause keeps the caller-visible text and errors.Is contract of
// ErrAuthorizationUnavailable while preserving the database cause. A lock
// contention failure such as 40P01 must still read as an unavailable Gate at the
// API boundary, but write paths that retry deadlock victims need the original
// SQLSTATE to classify it.
type unavailableCause struct{ cause error }

func (e unavailableCause) Error() string   { return ErrAuthorizationUnavailable.Error() }
func (e unavailableCause) Unwrap() []error { return []error{ErrAuthorizationUnavailable, e.cause} }

func markUnavailable(err error) error {
	if err == nil {
		return ErrAuthorizationUnavailable
	}
	return unavailableCause{cause: err}
}

// errSharedAuthorizationUnavailable means a read could not validate under the
// shared locks, for example because the independent checkpoint is ahead of SQL.
// The caller must abort; the abort path replays or fences that divergence.
var errSharedAuthorizationUnavailable = errors.New("shared authorization commit unavailable")

// AuthorizationDecision is valid only for its operation and generation.
// Callers must recheck at the final transaction boundary before trusting it.
type AuthorizationDecision struct {
	TrustedAt  time.Time
	Generation uint64
}

type AuthorizationGate interface {
	Snapshot(context.Context) (AuthorizationDecision, error)
	RecheckForCommit(context.Context, pgx.Tx, uint64) (AuthorizationDecision, error)
	// A nil error means tx is committed. Abort is required on failed or
	// panicked paths, including when the transaction is already closed.
	CommitAuthorized(context.Context, pgx.Tx, uint64, ...func(AuthorizationDecision) error) (AuthorizationDecision, error)
	Abort(context.Context, pgx.Tx) error
}

type AuthorizationGateConfig struct {
	Pool *pgxpool.Pool
	// Schema selects the party's independent gate. Empty preserves the C default.
	// Only c_auth and v_auth are accepted because the value becomes an SQL identifier.
	Schema              string
	Domain              string
	Evidence            AuthorizationEvidenceProvider
	EvidencePublicKey   ed25519.PublicKey
	RecoveryPublicKey   ed25519.PublicKey
	BreakGlassPublicKey ed25519.PublicKey
	Anchor              *FileAuthorizationAnchorStore
	Clock               func() time.Time
}

type PostgresAuthorizationGate struct {
	pool                *pgxpool.Pool
	schema              string
	domain              string
	evidence            AuthorizationEvidenceProvider
	evidencePublicKey   ed25519.PublicKey
	recoveryPublicKey   ed25519.PublicKey
	breakGlassPublicKey ed25519.PublicKey
	anchor              *FileAuthorizationAnchorStore
	clock               func() time.Time
	signatures          *authorizationSignatureMemo
	readCommit          *atomic.Int64
	writeCommit         *atomic.Int64
	writeRefresh        atomic.Bool
	feedCheckpoint      *atomic.Bool
	readCandidates      *candidateReadGroup
}

func NewPostgresAuthorizationGate(c AuthorizationGateConfig) (*PostgresAuthorizationGate, error) {
	if c.Schema == "" {
		c.Schema = "c_auth"
	}
	if c.Schema != "c_auth" && c.Schema != "v_auth" {
		return nil, errors.New("invalid authorization gate schema")
	}
	if c.Pool == nil || c.Domain == "" || len(c.Domain) > 128 || c.Evidence == nil || c.Anchor == nil ||
		len(c.EvidencePublicKey) != ed25519.PublicKeySize || len(c.RecoveryPublicKey) != ed25519.PublicKeySize ||
		len(c.BreakGlassPublicKey) != ed25519.PublicKeySize || c.Clock == nil {
		return nil, errors.New("invalid authorization gate configuration")
	}
	return &PostgresAuthorizationGate{
		pool: c.Pool, schema: c.Schema, domain: c.Domain, evidence: c.Evidence,
		evidencePublicKey:   append(ed25519.PublicKey(nil), c.EvidencePublicKey...),
		recoveryPublicKey:   append(ed25519.PublicKey(nil), c.RecoveryPublicKey...),
		breakGlassPublicKey: append(ed25519.PublicKey(nil), c.BreakGlassPublicKey...),
		anchor:              c.Anchor, clock: c.Clock, signatures: &authorizationSignatureMemo{},
		readCommit:     new(atomic.Int64),
		writeCommit:    new(atomic.Int64),
		feedCheckpoint: new(atomic.Bool),
		readCandidates: &candidateReadGroup{yielded: make(chan struct{}, maxYieldedFeedGateWaiters)},
	}, nil
}

type gateRow struct {
	state      string
	generation int64
	highwater  time.Time
	version    int64
	checkpoint string
}

func (g *PostgresAuthorizationGate) gateRowSQL() string {
	return `SELECT gate_state,authorization_generation,trusted_high_watermark,evidence_version,COALESCE(checkpoint_id::text,'')
        FROM ` + g.schema + `.authorization_gate WHERE singleton_id=1`
}

func scanGateRow(row pgx.Row) (gateRow, error) {
	var r gateRow
	err := row.Scan(&r.state, &r.generation, &r.highwater, &r.version, &r.checkpoint)
	return r, err
}

func (g *PostgresAuthorizationGate) readGateRow(ctx context.Context, tx pgx.Tx) (gateRow, error) {
	return readLockedGateRow(ctx, tx, g.gateRowSQL()+" FOR UPDATE")
}

func (g *PostgresAuthorizationGate) readGateRowShared(ctx context.Context, tx pgx.Tx) (gateRow, error) {
	return readLockedGateRow(ctx, tx, g.gateRowSQL()+" FOR SHARE")
}

// readGateRowNoWait takes the Gate row exclusively without queueing. A busy row
// returns SQLSTATE 55P03 instead of placing the refresh ahead of shared writers.
func (g *PostgresAuthorizationGate) readGateRowNoWait(ctx context.Context, tx pgx.Tx) (gateRow, error) {
	return readLockedGateRow(ctx, tx, g.gateRowSQL()+" FOR UPDATE NOWAIT")
}

func readLockedGateRow(ctx context.Context, tx pgx.Tx, sql string) (gateRow, error) {
	defer readtiming.Span(ctx, "gate_row_lock")()
	r, err := scanGateRow(tx.QueryRow(ctx, sql))
	if err == nil {
		observeGateRowAcquired(ctx, tx)
	}
	return r, err
}

func (g *PostgresAuthorizationGate) verifyEvidence(s SignedAuthorizationEvidence, at time.Time, key ed25519.PublicKey) (AuthorizationEvidence, error) {
	return g.verifyEvidenceAt(s, at, key, false)
}

func (g *PostgresAuthorizationGate) verifyEvidenceAt(s SignedAuthorizationEvidence, at time.Time, key ed25519.PublicKey, allowExpired bool) (AuthorizationEvidence, error) {
	e := s.Evidence
	message, err := json.Marshal(e)
	if err != nil || !g.signatures.verify(key, message, s.Signature) || e.Domain != g.domain ||
		e.Version == 0 || e.Generation == 0 || e.Version > math.MaxInt64 || e.Generation > math.MaxInt64 ||
		e.IssuedAt.IsZero() || e.TrustedAt.IsZero() || e.ValidUntil.IsZero() ||
		!e.ValidUntil.After(e.IssuedAt) || e.ValidUntil.Sub(e.IssuedAt) > authorizationEvidenceTTL ||
		e.TrustedAt.Before(e.IssuedAt) || e.TrustedAt.After(e.ValidUntil) ||
		e.TrustedAt.After(at.Add(authorizationSkew)) || e.IssuedAt.After(at.Add(authorizationSkew)) ||
		(!allowExpired && at.After(e.ValidUntil)) {
		return AuthorizationEvidence{}, ErrAuthorizationUnavailable
	}
	return e, nil
}

// inspect runs while the database gate row and external file lock are held.
// A restored database row is accepted only if it matches the independent
// checkpoint exactly; a fresh evidence version may then advance both.
func (g *PostgresAuthorizationGate) inspect(ctx context.Context, row gateRow, anchor authorizationAnchor, exists bool) (AuthorizationDecision, AuthorizationEvidence, bool, string) {
	if row.state != "OPEN" || row.generation <= 0 || row.version <= 0 {
		return AuthorizationDecision{}, AuthorizationEvidence{}, false, "FROZEN"
	}
	if !exists || anchor.Domain != g.domain || anchor.Frozen ||
		anchor.Generation != uint64(row.generation) || anchor.Version != uint64(row.version) ||
		!anchor.Highwater.Equal(row.highwater) || anchor.CheckpointID != row.checkpoint {
		return AuthorizationDecision{}, AuthorizationEvidence{}, false, "SNAPSHOT_OR_ANCHOR_MISMATCH"
	}
	now := g.clock().UTC()
	if now.Before(row.highwater.Add(-authorizationSkew)) {
		return AuthorizationDecision{}, AuthorizationEvidence{}, false, "TIME_ROLLBACK"
	}
	signed, err := g.evidence.Current(ctx)
	key := g.evidencePublicKey
	offline := false
	if err != nil {
		if anchor.OfflineEvidence == nil {
			return AuthorizationDecision{}, AuthorizationEvidence{}, false, "EVIDENCE_UNAVAILABLE"
		}
		signed, key, offline = *anchor.OfflineEvidence, g.breakGlassPublicKey, true
	}
	// Evidence retrieval can wait on its provider. Re-sample after that wait;
	// neither its elapsed time nor a rollback may inherit the pre-call clock.
	now = g.clock().UTC()
	if now.Before(row.highwater.Add(-authorizationSkew)) {
		return AuthorizationDecision{}, AuthorizationEvidence{}, false, "TIME_ROLLBACK"
	}
	e, err := g.verifyEvidenceAt(signed, now, key, true)
	if err != nil || e.Generation != uint64(row.generation) || e.Version < uint64(row.version) {
		return AuthorizationDecision{}, AuthorizationEvidence{}, false, "EVIDENCE_INVALID"
	}
	if now.After(e.ValidUntil) {
		return AuthorizationDecision{}, AuthorizationEvidence{}, false, "EVIDENCE_EXPIRED"
	}
	at := now
	if at.Before(row.highwater) {
		at = row.highwater
	}
	if at.Before(e.TrustedAt) {
		at = e.TrustedAt
	}
	if at.After(e.ValidUntil) {
		return AuthorizationDecision{}, AuthorizationEvidence{}, false, "EVIDENCE_EXPIRED"
	}
	// PostgreSQL persists timestamptz at microsecond precision. Round the
	// authority point up once for both SQL and the independent checkpoint;
	// keep the raw clock above for skew and evidence-expiry checks.
	at = authorizationStoredTime(at)
	if at.After(e.ValidUntil) {
		return AuthorizationDecision{}, AuthorizationEvidence{}, false, "EVIDENCE_EXPIRED"
	}
	return AuthorizationDecision{TrustedAt: at, Generation: uint64(row.generation)}, e, offline, ""
}

func (g *PostgresAuthorizationGate) Snapshot(ctx context.Context) (AuthorizationDecision, error) {
	defer readtiming.Span(ctx, "gate_snapshot")()
	tx, err := begin(ctx, g.pool)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	defer tx.Rollback(ctx)
	row, err := g.readGateRow(ctx, tx)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	var decision AuthorizationDecision
	// A replay remains inside this SQL transaction. Retain the original durable
	// predecessor if this new read is itself interrupted before SQL commits.
	predecessor := row
	var reason string
	var finish context.Context
	var finishCancel context.CancelFunc
	defer func() {
		if finishCancel != nil {
			finishCancel()
		}
	}()
	err = g.observedAnchorLock(ctx, func(a *authorizationAnchor, exists bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var e AuthorizationEvidence
		var offline bool
		if err := g.reconcileReadCheckpoint(ctx, tx, &row, *a, exists); err != nil {
			return err
		}
		decision, e, offline, reason = g.inspect(ctx, row, *a, exists)
		// A cancelled caller is not evidence of a failed authority source.
		if err := ctx.Err(); err != nil {
			return err
		}
		// Publishing the independent checkpoint starts a bounded finalization.
		// Caller cancellation must not strand it ahead of an otherwise healthy SQL row.
		if temporaryEvidenceReason(reason) {
			return nil
		}
		finish, finishCancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if reason != "" {
			if exists && !a.Frozen {
				a.Frozen = true
				if err := g.anchor.writeLocked(*a); err != nil {
					return err
				}
			}
			return nil
		}
		updated := nextReadCheckpoint(*a, predecessor, e, decision.TrustedAt, offline)
		if err := g.observedAnchorWrite(ctx, updated); err != nil {
			reason = "ANCHOR_WRITE_FAILURE"
			return err
		}
		_, err := tx.Exec(finish, `UPDATE `+g.schema+`.authorization_gate SET trusted_high_watermark=$1,
			evidence_version=$2,evidence_issued_at=$3,evidence_valid_until=$4,checkpoint_id=$5
			WHERE singleton_id=1`, decision.TrustedAt, int64(e.Version), e.IssuedAt, e.ValidUntil, updated.CheckpointID)
		return err
	})
	if err != nil {
		fallback, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = tx.Rollback(fallback)
		_ = g.persistExternalFreeze(fallback)
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if temporaryEvidenceReason(reason) {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if reason != "" {
		if row.state == "OPEN" {
			if err = g.freezeGateRow(finish, tx, row, reason, g.clock().UTC()); err != nil {
				return AuthorizationDecision{}, ErrAuthorizationUnavailable
			}
		}
		if err = observedAuthorizationCommit(finish, tx); err != nil {
			return AuthorizationDecision{}, ErrAuthorizationUnavailable
		}
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if err = observedAuthorizationCommit(finish, tx); err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return decision, nil
}

func (g *PostgresAuthorizationGate) freezeGateRow(ctx context.Context, tx pgx.Tx, row gateRow, reason string, at time.Time) error {
	if row.state == "FROZEN" {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE `+g.schema+`.authorization_gate SET gate_state='FROZEN',freeze_reason=$1,frozen_at=$2 WHERE singleton_id=1`, reason, at); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO `+g.schema+`.authorization_gate_audit(event_kind,authorization_generation,evidence_version,actor,reason,operation_id,recorded_at)
		VALUES('FREEZE',$1,$2,'authorization-gate',$3,$4,$5)`, row.generation, row.version, reason, uuid.NewString(), at)
	return err
}

// RecheckForCommit locks the shared row until its caller commits or aborts.
// It intentionally does not advance the external checkpoint: ordinary
// validation errors following a read-only recheck must not force recovery.
func (g *PostgresAuthorizationGate) RecheckForCommit(ctx context.Context, tx pgx.Tx, expected uint64) (AuthorizationDecision, error) {
	row, err := g.readGateRow(ctx, tx)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if expected == 0 || row.generation < 0 || uint64(row.generation) != expected {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return g.recheckLockedGateRow(ctx, tx, row)
}

// The native private-read precheck already obtained this row FOR UPDATE. Reuse
// that exact row; a final commit still requires the caller's expected generation.
func (g *PostgresAuthorizationGate) recheckLockedGateRow(ctx context.Context, tx pgx.Tx, row gateRow) (AuthorizationDecision, error) {
	if row.generation <= 0 {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	var decision AuthorizationDecision
	var reason string
	err := g.observedAnchorLock(ctx, func(a *authorizationAnchor, exists bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := g.reconcileReadCheckpoint(ctx, tx, &row, *a, exists); err != nil {
			return err
		}
		decision, _, _, reason = g.inspect(ctx, row, *a, exists)
		if err := ctx.Err(); err != nil {
			return err
		}
		if reason != "" && !temporaryEvidenceReason(reason) && exists && !a.Frozen {
			a.Frozen = true
			return g.anchor.writeLocked(*a)
		}
		return nil
	})
	if err != nil || reason != "" {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return decision, nil
}

// recheckSharedGateRow verifies a candidate using the supplied SQL row and a
// shared cross-process anchor lock. It never writes; if the anchor is ahead of
// SQL or any check fails, it returns unavailable so the caller can fall back to
// the exclusive precheck, which owns checkpoint replay and freeze persistence.
func (g *PostgresAuthorizationGate) recheckSharedGateRow(ctx context.Context, row gateRow) (AuthorizationDecision, error) {
	if row.generation <= 0 {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	var decision AuthorizationDecision
	var reason string
	err := g.observedSharedAnchorRead(ctx, func(a *authorizationAnchor, exists bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Reconciliation updates the SQL row and belongs to the write path.
		if pendingReadAdvance(row, *a) {
			return ErrAuthorizationUnavailable
		}
		decision, _, _, reason = g.inspect(ctx, row, *a, exists)
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	})
	if err != nil || reason != "" {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return decision, nil
}

// CommitAuthorized is the final authority point. Validation and any final
// timestamp writes run after locking the gate, then the independent checkpoint
// is durably advanced before the SQL commit. Once publication starts, a bounded
// context completes it independently of caller cancellation. If SQL fails, the
// next request detects the ahead checkpoint and requires explicit recovery.
func (g *PostgresAuthorizationGate) CommitAuthorized(ctx context.Context, tx pgx.Tx, expected uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	defer readtiming.Span(ctx, "gate_commit_authorized")()
	row, err := g.readGateRow(ctx, tx)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return g.commitAuthorizedWithGateRow(ctx, tx, row, expected, validate...)
}

// The caller must hold the Gate row FOR UPDATE in tx.
func (g *PostgresAuthorizationGate) commitAuthorizedWithGateRow(ctx context.Context, tx pgx.Tx, row gateRow, expected uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	if expected == 0 || row.generation <= 0 || uint64(row.generation) != expected {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	var decision AuthorizationDecision
	var reason string
	var finish context.Context
	var finishCancel context.CancelFunc
	defer func() {
		if finishCancel != nil {
			finishCancel()
		}
	}()
	err := g.observedAnchorLock(ctx, func(a *authorizationAnchor, exists bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var e AuthorizationEvidence
		var offline bool
		if err := g.reconcileReadCheckpoint(ctx, tx, &row, *a, exists); err != nil {
			return err
		}
		decision, e, offline, reason = g.inspect(ctx, row, *a, exists)
		if err := ctx.Err(); err != nil {
			return err
		}
		if reason != "" {
			if !temporaryEvidenceReason(reason) && exists && !a.Frozen {
				a.Frozen = true
				return g.anchor.writeLocked(*a)
			}
			return nil
		}
		for _, check := range validate {
			if check == nil {
				return errors.New("nil final authorization validation")
			}
			if err := check(decision); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		finish, finishCancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		updated := *a
		updated.Highwater = decision.TrustedAt
		updated.Version = e.Version
		updated.CheckpointID = uuid.NewString()
		updated.ReadAdvance = nil
		if !offline {
			updated.OfflineEvidence = nil
		}
		if err := g.observedBusinessAnchorWrite(ctx, updated); err != nil {
			reason = "ANCHOR_WRITE_FAILURE"
			return err
		}
		// Protected reads defer local synchronous commit. A checkpoint commit
		// must stay durable, so restore it before the row update and commit.
		if _, err := tx.Exec(finish, `SET LOCAL synchronous_commit = on`); err != nil {
			return err
		}
		_, err := tx.Exec(finish, `UPDATE `+g.schema+`.authorization_gate SET trusted_high_watermark=$1,
			evidence_version=$2,evidence_issued_at=$3,evidence_valid_until=$4,checkpoint_id=$5 WHERE singleton_id=1`,
			decision.TrustedAt, int64(e.Version), e.IssuedAt, e.ValidUntil, updated.CheckpointID)
		return err
	})
	if err != nil {
		return AuthorizationDecision{}, err
	}
	if reason != "" {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if err = observedAuthorizationCommit(finish, tx); err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return decision, nil
}

// readCommitDue elects one caller per interval as the durable commit leader for
// reads. Followers validate under shared locks without writing the checkpoint.
// A backwards clock also elects a leader so the exclusive path can detect and
// freeze the rollback.
func (g *PostgresAuthorizationGate) readCommitDue() bool {
	now := g.clock().UnixNano()
	for {
		last := g.readCommit.Load()
		if delta := now - last; delta >= 0 && delta < int64(authorizationReadCommitInterval) {
			return false
		}
		if g.readCommit.CompareAndSwap(last, now) {
			return true
		}
	}
}

// authorizationReadLeaderLockTimeout bounds the elected read checkpoint's wait
// for the exclusive Gate row. Under content write load the shared writers keep
// the row busy, so an unbounded FOR UPDATE would park an exclusive request in
// front of every newly arriving shared reader and writer. On timeout the
// elected read validates as an ordinary follower instead; the next window may
// retry the checkpoint.
const authorizationReadLeaderLockTimeout = 5 * time.Millisecond

var errReadLeaderBusy = errors.New("read checkpoint leader row busy")

// CommitAuthorizedRead is the final authority check for protected reads. One
// elected read per interval attempts the durable checkpoint without queueing:
// it asks for the Gate row FOR UPDATE with a bounded lock timeout and, when the
// row is busy, falls back to the shared follower path instead of placing an
// exclusive request ahead of concurrent readers and writers. Successful
// leaders advance the independent checkpoint; failed attempts are not durable
// progress and the next window may retry. All other reads validate under
// the Gate row and anchor shared locks and commit without writing the
// checkpoint; PostgreSQL group-commits their concurrent WAL flushes. Freeze,
// recovery and writes take the row exclusively, so none of them can interleave
// with a validated read before its commit.
func (g *PostgresAuthorizationGate) CommitAuthorizedRead(ctx context.Context, tx pgx.Tx, expected uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	if g.readCommitDue() {
		readtiming.Span(ctx, "gate_read_leader_attempt")()
		decision, err, leader := g.commitAuthorizedReadLeader(ctx, tx, expected, validate...)
		observeReadLeaderResult(ctx, err)
		if leader {
			return decision, err
		}
	}
	readtiming.Span(ctx, "gate_read_follower")()
	defer readtiming.Span(ctx, "gate_commit_authorized")()
	row, err := g.readGateRowShared(ctx, tx)
	if err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return g.commitAuthorizedReadFollower(ctx, tx, row, expected, validate...)
}

// commitAuthorizedReadLeader attempts the exclusive checkpoint only while the
// Gate row can be taken within authorizationReadLeaderLockTimeout. A timeout
// rolls back to a savepoint and reports leader=false so the caller continues
// on the shared path in the same transaction; PostgreSQL aborts a transaction
// after any failed statement, which is why the attempt needs the savepoint.
func (g *PostgresAuthorizationGate) commitAuthorizedReadLeader(ctx context.Context, tx pgx.Tx, expected uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error, bool) {
	if _, err := tx.Exec(ctx, "SAVEPOINT gate_read_leader"); err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable, true
	}
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5ms'"); err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable, true
	}
	row, err := g.readGateRow(ctx, tx)
	if err != nil {
		if !isGateRowBusy(err) {
			return AuthorizationDecision{}, ErrAuthorizationUnavailable, true
		}
		if _, e := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT gate_read_leader"); e != nil {
			return AuthorizationDecision{}, ErrAuthorizationUnavailable, true
		}
		// Restore the transaction-local value installed by transactionLocalTimeouts.
		if _, e := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); e != nil {
			return AuthorizationDecision{}, ErrAuthorizationUnavailable, true
		}
		return AuthorizationDecision{}, errReadLeaderBusy, false
	}
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable, true
	}
	decision, err := g.commitAuthorizedWithGateRow(ctx, tx, row, expected, validate...)
	return decision, err, true
}

// CommitAuthorizedWrite is the final authority check for content writes. Every
// content write validates under the Gate row and anchor shared locks and commits
// without writing the checkpoint, so PostgreSQL group-commits their concurrent
// WAL flushes. One elected writer per interval publishes the independent
// checkpoint afterwards in its own short transaction; business work never runs
// under the exclusive Gate lock. A follower that finds the anchor and SQL row
// diverged falls back to the exclusive path, which owns checkpoint replay and
// freeze persistence.
func (g *PostgresAuthorizationGate) CommitAuthorizedWrite(ctx context.Context, tx pgx.Tx, expected uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	leader := g.writeCommitDue()
	readtiming.Span(ctx, "gate_write_follower")()
	defer readtiming.Span(ctx, "gate_commit_authorized")()
	row, err := g.readGateRowShared(ctx, tx)
	if err != nil {
		return AuthorizationDecision{}, markUnavailable(err)
	}
	decision, err := g.commitAuthorizedSharedFollower(ctx, tx, row, expected, "UNCERTAIN_SHARED_WRITE_COMMIT", validate...)
	if errors.Is(err, errSharedAuthorizationUnavailable) {
		// The exclusive path owns replay and freeze persistence. Upgrade the
		// shared row lock and re-read, because the earlier row may be stale.
		readtiming.Span(ctx, "gate_write_fallback_exclusive")()
		row, e := g.readGateRow(ctx, tx)
		if e != nil {
			return AuthorizationDecision{}, markUnavailable(e)
		}
		return g.commitAuthorizedWithGateRow(ctx, tx, row, expected, validate...)
	}
	if err != nil {
		return decision, err
	}
	if leader {
		// The business transaction is durable. Advance the independent checkpoint
		// separately so the exclusive Gate lock never spans business work and a
		// busy row never delays the caller.
		g.scheduleWriteRefresh(ctx, expected)
	}
	return decision, nil
}

var errWriteRefreshBusy = errors.New("authorization gate row busy")

// scheduleWriteRefresh starts at most one detached checkpoint refresh. The
// elected caller only signals; the goroutine retries a non-blocking exclusive
// row lock until it publishes the checkpoint or its window expires. A busy Gate
// row therefore never delays a committed business write, and queued refreshes
// never stand in front of shared writers.
func (g *PostgresAuthorizationGate) scheduleWriteRefresh(ctx context.Context, expected uint64) {
	if !g.writeRefresh.CompareAndSwap(false, true) {
		return
	}
	base := context.WithoutCancel(ctx)
	go func() {
		defer g.writeRefresh.Store(false)
		refreshCtx, cancel := context.WithTimeout(base, authorizationWriteRefreshWindow)
		defer cancel()
		g.refreshWriteCheckpoint(refreshCtx, expected)
	}()
}

// refreshWriteCheckpoint publishes the independent checkpoint after an elected
// content write committed as a shared follower. It is best effort: the write is
// already durable, so a failed or timed-out refresh is left to a later window
// and never turns a committed write into a caller-visible failure.
func (g *PostgresAuthorizationGate) refreshWriteCheckpoint(ctx context.Context, expected uint64) {
	for {
		err := g.refreshWriteCheckpointOnce(ctx, expected)
		if !errors.Is(err, errWriteRefreshBusy) {
			observeWriteRefreshResult(ctx, err)
			return
		}
		select {
		case <-ctx.Done():
			observeWriteRefreshResult(ctx, ctx.Err())
			return
		case <-time.After(authorizationWriteRefreshRetry):
		}
	}
}

func (g *PostgresAuthorizationGate) refreshWriteCheckpointOnce(ctx context.Context, expected uint64) error {
	tx, err := begin(ctx, g.pool)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	row, err := g.readGateRowNoWait(ctx, tx)
	if err != nil {
		if isGateRowBusy(err) {
			return errWriteRefreshBusy
		}
		return err
	}
	_, err = g.commitAuthorizedWithGateRow(ctx, tx, row, expected)
	return err
}

func isGateRowBusy(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

// writeCommitDue elects one caller per interval to publish the durable commit
// checkpoint for content writes. Every caller validates under shared locks
// without writing the checkpoint; the elected one refreshes it after commit. A
// backwards clock also elects a caller so the exclusive path can detect and
// freeze the rollback.
func (g *PostgresAuthorizationGate) writeCommitDue() bool {
	now := g.clock().UnixNano()
	for {
		last := g.writeCommit.Load()
		if delta := now - last; delta >= 0 && delta < int64(authorizationWriteCommitInterval) {
			return false
		}
		if g.writeCommit.CompareAndSwap(last, now) {
			return true
		}
	}
}

func observeWriteRefreshResult(ctx context.Context, err error) {
	if err == nil {
		readtiming.Span(ctx, "gate_write_refresh_success")()
	} else {
		readtiming.Span(ctx, "gate_write_refresh_failure")()
	}
}

func observeReadLeaderResult(ctx context.Context, err error) {
	if err == nil {
		readtiming.Span(ctx, "gate_read_leader_success")()
	} else {
		readtiming.Span(ctx, "gate_read_leader_failure")()
	}
}

// commitAuthorizedReadFollower is the read wrapper: a divergence fails closed
// and is replayed or fenced by the caller's abort path.
func (g *PostgresAuthorizationGate) commitAuthorizedReadFollower(ctx context.Context, tx pgx.Tx, row gateRow, expected uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	decision, err := g.commitAuthorizedSharedFollower(ctx, tx, row, expected, "UNCERTAIN_SHARED_READ_COMMIT", validate...)
	if errors.Is(err, errSharedAuthorizationUnavailable) {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return decision, err
}

// commitAuthorizedSharedFollower validates under the Gate row and anchor shared
// locks and commits without advancing the checkpoint. The caller must hold the
// Gate row FOR SHARE in tx. It returns errSharedAuthorizationUnavailable before
// the commit attempt when the anchor and SQL row diverge, so a writer can fall
// back to the exclusive path.
func (g *PostgresAuthorizationGate) commitAuthorizedSharedFollower(ctx context.Context, tx pgx.Tx, row gateRow, expected uint64, freezeReason string, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	if expected == 0 || row.generation <= 0 || uint64(row.generation) != expected {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	var decision AuthorizationDecision
	var reason string
	var validateErr error
	err := g.observedSharedAnchorRead(ctx, func(a *authorizationAnchor, exists bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Shared committers never reconcile or write. A pending read advance or
		// any anchor/SQL divergence must go through the exclusive path, which
		// replays or fences it.
		if !exists || pendingReadAdvance(row, *a) || a.CheckpointID != row.checkpoint {
			return errSharedAuthorizationUnavailable
		}
		decision, _, _, reason = g.inspect(ctx, row, *a, exists)
		if err := ctx.Err(); err != nil {
			return err
		}
		if reason != "" {
			return errSharedAuthorizationUnavailable
		}
		for _, check := range validate {
			if check == nil {
				return errors.New("nil final authorization validation")
			}
			if e := check(decision); e != nil {
				validateErr = e
				return e
			}
		}
		return nil
	})
	if err != nil {
		if validateErr != nil {
			return AuthorizationDecision{}, validateErr
		}
		if errors.Is(err, errSharedAuthorizationUnavailable) {
			return AuthorizationDecision{}, errSharedAuthorizationUnavailable
		}
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	if reason != "" {
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	finish, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer finishCancel()
	if err = observedAuthorizationCommit(finish, tx); err != nil {
		// Shared committers never advance the checkpoint, so an uncertain commit
		// leaves no anchor divergence for Abort to detect. Freeze explicitly:
		// an ambiguous business outcome must remain fail closed.
		// A commit timeout exhausts finish itself. Give the freeze its own
		// bounded opportunity to persist the unknown outcome.
		freeze, cancelFreeze := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelFreeze()
		_ = g.Freeze(freeze, freezeReason)
		return AuthorizationDecision{}, ErrAuthorizationUnavailable
	}
	return decision, nil
}

// Abort must be called after every failed authorization transaction, even
// when the request context was cancelled. It persists an external freeze in a
// separate transaction so the business rollback cannot erase it.
func (g *PostgresAuthorizationGate) Abort(_ context.Context, tx pgx.Tx) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return err
	}
	return g.persistExternalFreeze(ctx)
}

func (g *PostgresAuthorizationGate) persistExternalFreeze(ctx context.Context) error {
	tx, err := begin(ctx, g.pool)
	if err != nil {
		return ErrAuthorizationUnavailable
	}
	defer tx.Rollback(ctx)
	row, err := g.readGateRow(ctx, tx)
	if err != nil {
		return ErrAuthorizationUnavailable
	}
	var frozen bool
	err = g.observedAnchorLock(ctx, func(a *authorizationAnchor, exists bool) error {
		if err := g.reconcileReadCheckpoint(ctx, tx, &row, *a, exists); err != nil {
			return err
		}
		frozen = !exists || a.Frozen || a.Domain != g.domain ||
			a.Generation != uint64(row.generation) || a.Version != uint64(row.version) ||
			!a.Highwater.Equal(row.highwater) || a.CheckpointID != row.checkpoint
		return nil
	})
	if err != nil {
		frozen = true
	}
	if !frozen {
		return tx.Commit(ctx)
	}
	if err = g.freezeGateRow(ctx, tx, row, "INDEPENDENT_ANCHOR_FROZEN", g.clock().UTC()); err != nil {
		return ErrAuthorizationUnavailable
	}
	return tx.Commit(ctx)
}

// Freeze is an explicit security event. Only Recover can reopen the gate.
func (g *PostgresAuthorizationGate) Freeze(ctx context.Context, reason string) error {
	if reason == "" || len(reason) > 160 {
		return errors.New("invalid freeze reason")
	}
	tx, err := begin(ctx, g.pool)
	if err != nil {
		return ErrAuthorizationUnavailable
	}
	defer tx.Rollback(ctx)
	row, err := g.readGateRow(ctx, tx)
	if err != nil {
		return ErrAuthorizationUnavailable
	}
	if err = g.observedAnchorLock(ctx, func(a *authorizationAnchor, exists bool) error {
		if exists && !a.Frozen {
			a.Frozen = true
			return g.anchor.writeLocked(*a)
		}
		return nil
	}); err != nil {
		return ErrAuthorizationUnavailable
	}
	if err = g.freezeGateRow(ctx, tx, row, reason, g.clock().UTC()); err != nil {
		return ErrAuthorizationUnavailable
	}
	return tx.Commit(ctx)
}

type AuthorizationRecoveryMode string

const (
	AuthorizationRecoveryNormal     AuthorizationRecoveryMode = "NORMAL"
	AuthorizationRecoveryBreakGlass AuthorizationRecoveryMode = "BREAK_GLASS"
)

type AuthorizationRecoveryRequest struct {
	Role        string                      `json:"role"`
	Actor       string                      `json:"actor"`
	Reason      string                      `json:"reason"`
	OperationID string                      `json:"operationId"`
	Mode        AuthorizationRecoveryMode   `json:"mode"`
	Evidence    SignedAuthorizationEvidence `json:"evidence"`
	Signature   []byte                      `json:"signature"`
}

func recoveryMessage(r AuthorizationRecoveryRequest) ([]byte, error) {
	r.Signature = nil
	return json.Marshal(r)
}

func SignAuthorizationRecovery(key ed25519.PrivateKey, r AuthorizationRecoveryRequest) (AuthorizationRecoveryRequest, error) {
	if len(key) != ed25519.PrivateKeySize {
		return AuthorizationRecoveryRequest{}, errors.New("invalid recovery signer")
	}
	message, err := recoveryMessage(r)
	if err != nil {
		return AuthorizationRecoveryRequest{}, err
	}
	r.Signature = ed25519.Sign(key, message)
	return r, nil
}

// Recover requires an offline signed role command. The ordinary API instance
// has only public recovery keys. Break-glass uses a distinct pre-held key and
// a signed offline sample when the online evidence provider is unavailable.
func (g *PostgresAuthorizationGate) Recover(ctx context.Context, request AuthorizationRecoveryRequest) error {
	if request.Role != "authorization-recovery" || request.Actor == "" || request.Reason == "" ||
		request.OperationID == "" || len(request.Actor) > 128 || len(request.Reason) > 256 || len(request.OperationID) > 128 {
		return ErrAuthorizationUnavailable
	}
	key, evidenceKey := g.recoveryPublicKey, g.evidencePublicKey
	if request.Mode == AuthorizationRecoveryBreakGlass {
		key, evidenceKey = g.breakGlassPublicKey, g.breakGlassPublicKey
	} else if request.Mode != AuthorizationRecoveryNormal {
		return ErrAuthorizationUnavailable
	}
	message, err := recoveryMessage(request)
	if err != nil || !ed25519.Verify(key, message, request.Signature) {
		return ErrAuthorizationUnavailable
	}
	now := g.clock().UTC()
	e, err := g.verifyEvidence(request.Evidence, now, evidenceKey)
	if err != nil {
		return ErrAuthorizationUnavailable
	}
	if request.Mode == AuthorizationRecoveryNormal {
		current, err := g.evidence.Current(ctx)
		if err != nil || !equalSignedAuthorizationEvidence(current, request.Evidence) {
			return ErrAuthorizationUnavailable
		}
	}
	tx, err := begin(ctx, g.pool)
	if err != nil {
		return ErrAuthorizationUnavailable
	}
	defer tx.Rollback(ctx)
	row, err := g.readGateRow(ctx, tx)
	if err != nil {
		return ErrAuthorizationUnavailable
	}
	err = g.observedAnchorLock(ctx, func(a *authorizationAnchor, exists bool) error {
		// Recovery may have waited for the shared row or the independent lock.
		// A pre-lock sample cannot authorize reopening after its evidence expires.
		if request.Mode == AuthorizationRecoveryNormal {
			current, currentErr := g.evidence.Current(ctx)
			if currentErr != nil || !equalSignedAuthorizationEvidence(current, request.Evidence) {
				return ErrAuthorizationUnavailable
			}
		}
		now = g.clock().UTC()
		e, err = g.verifyEvidence(request.Evidence, now, evidenceKey)
		if err != nil {
			return ErrAuthorizationUnavailable
		}
		if !exists && row.generation != 0 && request.Mode != AuthorizationRecoveryBreakGlass {
			return ErrAuthorizationUnavailable
		}
		generation, version, highwater := uint64(row.generation), uint64(row.version), row.highwater
		if exists {
			if a.Domain != g.domain {
				return ErrAuthorizationUnavailable
			}
			if a.Generation > generation {
				generation = a.Generation
			}
			if a.Version > version {
				version = a.Version
			}
			if a.Highwater.After(highwater) {
				highwater = a.Highwater
			}
		}
		if e.Generation != generation+1 || e.Version <= version || e.TrustedAt.Before(highwater.Add(-authorizationSkew)) {
			return ErrAuthorizationUnavailable
		}
		if row.state == "OPEN" {
			if err := g.freezeGateRow(ctx, tx, row, "RECOVERY_REQUIRES_FENCE", now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+g.schema+`.authorization_gate_audit
			(event_kind,authorization_generation,evidence_version,actor,reason,operation_id,mode,recorded_at)
			VALUES('RECOVER',$1,$2,$3,$4,$5,$6,$7)`, int64(e.Generation), int64(e.Version), request.Actor,
			request.Reason, request.OperationID, string(request.Mode), now); err != nil {
			return err
		}
		newHighwater := now
		if e.TrustedAt.After(newHighwater) {
			newHighwater = e.TrustedAt
		}
		if highwater.After(newHighwater) {
			newHighwater = highwater
		}
		newHighwater = authorizationStoredTime(newHighwater)
		if newHighwater.After(e.ValidUntil) {
			return ErrAuthorizationUnavailable
		}
		updated := authorizationAnchor{Domain: g.domain, Generation: e.Generation, Version: e.Version, Highwater: newHighwater, CheckpointID: uuid.NewString()}
		if request.Mode == AuthorizationRecoveryBreakGlass {
			proof := request.Evidence
			updated.OfflineEvidence = &proof
		}
		if err := g.observedAnchorWrite(ctx, updated); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE `+g.schema+`.authorization_gate SET gate_state='OPEN',authorization_generation=$1,
			trusted_high_watermark=$2,evidence_version=$3,evidence_issued_at=$4,evidence_valid_until=$5,
			freeze_reason=NULL,opened_at=$6,checkpoint_id=$7 WHERE singleton_id=1`, int64(e.Generation), newHighwater,
			int64(e.Version), e.IssuedAt, e.ValidUntil, now, updated.CheckpointID)
		return err
	})
	if err != nil {
		return fmt.Errorf("recovery rejected: %w", ErrAuthorizationUnavailable)
	}
	if err = tx.Commit(ctx); err != nil {
		return ErrAuthorizationUnavailable
	}
	return nil
}

// authorizationStoredTime uses the same exact timestamp in PostgreSQL and the
// signed anchor even on platforms whose wall clock exposes nanoseconds.
func authorizationStoredTime(at time.Time) time.Time {
	value := at.UTC().Truncate(time.Microsecond)
	if value.Before(at) {
		value = value.Add(time.Microsecond)
	}
	return value
}
