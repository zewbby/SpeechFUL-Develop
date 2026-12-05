package authprivacy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	rw "github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/recommendation/transport"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postmedia"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

// PostConfig 的三份用途密钥独立于认证材料；只在启动时装配。
type PostConfig struct {
	Environment                           string
	KeyKey, FingerprintKey, CursorKey     [32]byte
	PreparedFeedReads, PreparedMediaReads bool
	LegacyListReads                       bool
	SearchDocuments                       bool
}
type postServices struct {
	homePage                   *homeFeedCache
	feedFinals                 *feedFinalQueue
	commands                   *posts.CommandCodec
	cursors                    *posts.CursorCodec
	commandTag, fingerprintTag [32]byte
	editEnabled                bool
	tagsEnabled                bool
	typedSearchEnabled         bool
	searchDocuments            bool
	hiddenPostsEnabled         bool
	preparedFeedReads          bool
	preparedMediaReads         bool
	batchListReads             bool
}
type PostResponse struct {
	Recommendation        *rw.Capability `json:"-"`
	Value                 any
	ExpiresAt, ServerTime time.Time
	InteractionVersion    string
}
type PostError struct {
	Code               string
	Status, RetryAfter int
}

func (e *PostError) Error() string            { return "post request rejected" }
func postError(code string, status int) error { return &PostError{Code: code, Status: status} }

var errPostRejectionRecorded = errors.New("post rejection recorded")
var errPostProtocolIntegrity = errors.New("post protocol key integrity unavailable")

func (c *Community) WithPosts(ctx context.Context, config PostConfig) (*Community, error) {
	if c == nil || config.KeyKey == c.requestKey || config.FingerprintKey == c.requestKey || config.CursorKey == c.requestKey || config.CursorKey == config.KeyKey || config.CursorKey == config.FingerprintKey {
		return nil, ErrIntentInvalid
	}
	commands, err := posts.NewCommandCodec(config.KeyKey[:], config.FingerprintKey[:])
	if err != nil {
		return nil, err
	}
	cursors, err := posts.NewCursorCodec(config.CursorKey[:], config.Environment)
	if err != nil {
		return nil, err
	}
	if err = c.CheckPostSchema(ctx); err != nil {
		return nil, err
	}
	if config.PreparedFeedReads {
		if err = c.checkPreparedFeedReadSchema(ctx); err != nil {
			return nil, err
		}
	}
	if config.PreparedMediaReads {
		if err = c.checkPreparedMediaReadSchema(ctx); err != nil {
			return nil, err
		}
	}
	if config.SearchDocuments {
		if err = c.checkPostSearchDocumentSchema(ctx); err != nil {
			return nil, err
		}
	}
	clone := *c
	clone.posts = &postServices{commands: commands, cursors: cursors,
		preparedFeedReads: config.PreparedFeedReads, preparedMediaReads: config.PreparedMediaReads,
		searchDocuments: config.SearchDocuments}
	if err = c.pool.QueryRow(ctx, `SELECT to_regclass('c_posts.hidden_posts') IS NOT NULL`).Scan(&clone.posts.hiddenPostsEnabled); err != nil {
		return nil, err
	}
	if err = c.pool.QueryRow(ctx, `SELECT to_regclass('c_posts.post_edit_receipts') IS NOT NULL`).Scan(&clone.posts.editEnabled); err != nil {
		return nil, err
	}
	if err = c.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid='c_posts.posts'::regclass AND attname='tags' AND NOT attisdropped)`).Scan(&clone.posts.tagsEnabled); err != nil {
		return nil, err
	}
	// Older deployments can lack edit/tag columns. Only parse direct-column
	// search SQL after checking every required column and type at startup.
	if err = c.pool.QueryRow(ctx, postSearchColumnsSQL).Scan(&clone.posts.typedSearchEnabled); err != nil {
		return nil, err
	}
	clone.posts.batchListReads = clone.posts.typedSearchEnabled && !config.LegacyListReads
	if clone.posts.batchListReads && config.PreparedFeedReads {
		clone.posts.homePage = &homeFeedCache{}
		clone.posts.feedFinals = &feedFinalQueue{}
	}
	clone.posts.commandTag = postKeyCommitment("HNUHOLE/POST-COMMAND-KEY-COMMITMENT/V1", config.KeyKey)
	clone.posts.fingerprintTag = postKeyCommitment("HNUHOLE/POST-FINGERPRINT-KEY-COMMITMENT/V1", config.FingerprintKey)
	if err = clone.checkPostProtocolKeys(ctx, nil); err != nil {
		if errors.Is(err, errPostProtocolIntegrity) {
			return nil, clone.freezePostProtocol(ctx)
		}
		return nil, err
	}
	return &clone, nil
}
func (c *Community) PostsEnabled() bool { return c != nil && c.posts != nil }

func postKeyCommitment(domain string, key [32]byte) [32]byte {
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte(domain))
	var tag [32]byte
	copy(tag[:], mac.Sum(nil))
	return tag
}
func (c *Community) freezePostProtocol(ctx context.Context) error {
	if gate, ok := c.gate.(interface {
		Freeze(context.Context, string) error
	}); ok {
		_ = gate.Freeze(ctx, "post protocol key integrity unavailable")
	}
	return ErrAuthorizationUnavailable
}

// 启动只校验材料；全新空库可在FROZEN启动。首次合法访问在最终Gate事务
// 固定两份永久密钥承诺，之后每次最终事务重新核对。丢失历史承诺只能冻结。
func (c *Community) checkPostProtocolKeys(ctx context.Context, tx pgx.Tx) error {
	defer readtiming.Span(ctx, "protocol_keys")()
	var db interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	} = c.pool
	if tx != nil {
		db = tx
	}
	var storedCommand, storedFingerprint []byte
	err := db.QueryRow(ctx, `SELECT command_tag,fingerprint_tag FROM c_posts.protocol_keys WHERE singleton_id=1`).Scan(&storedCommand, &storedFingerprint)
	if err == nil {
		if !hmac.Equal(storedCommand, c.posts.commandTag[:]) || !hmac.Equal(storedFingerprint, c.posts.fingerprintTag[:]) {
			return errPostProtocolIntegrity
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return ErrAuthorizationUnavailable
	}
	var historical bool
	if err = db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM c_posts.command_receipts) OR EXISTS(SELECT 1 FROM c_posts.posts)`).Scan(&historical); err != nil {
		return ErrAuthorizationUnavailable
	}
	if historical {
		return errPostProtocolIntegrity
	}
	if tx == nil {
		return nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO c_posts.protocol_keys(singleton_id,version,command_tag,fingerprint_tag) VALUES(1,1,$1,$2)`, c.posts.commandTag[:], c.posts.fingerprintTag[:])
	return err
}

type postSessionAction func(pgx.Tx, uuid.UUID, AuthorizationDecision, restriction) (any, error)

// postSessionPrepare runs inside the final transaction after the caller row is
// locked but before the Gate row is taken. A write that references another
// account must lock that account here: taking the Gate first and then waiting
// for a row lock that the other account's request takes before its own Gate
// wait closes a lock cycle.
//
// prepare runs before the final session check. It must not return business
// outcomes such as an unknown anchor or a self-block rejection, because those
// would stay visible to a revoked token; store them and return them from the
// action, which runs only after the Gate has validated the session.
type postSessionPrepare func(context.Context, pgx.Tx, uuid.UUID) error

func (c *Community) withPostSession(ctx context.Context, bearer [32]byte, action postSessionAction) (PostResponse, error) {
	return c.withPostSessionMode(ctx, bearer, nil, action, false)
}

// withPostSessionRead is the protected-read variant. Read-only post queries
// validate in the Gate read group instead of the exclusive final commit.
func (c *Community) withPostSessionRead(ctx context.Context, bearer [32]byte, action postSessionAction) (PostResponse, error) {
	return c.withPostSessionMode(ctx, bearer, nil, action, true)
}

func (c *Community) withPostSessionPrepared(ctx context.Context, bearer [32]byte, prepare postSessionPrepare, action postSessionAction) (PostResponse, error) {
	return c.withPostSessionMode(ctx, bearer, prepare, action, false)
}

func (c *Community) withPostSessionMode(ctx context.Context, bearer [32]byte, prepare postSessionPrepare, action postSessionAction, sharedRead bool) (PostResponse, error) {
	var result PostResponse
	if !c.PostsEnabled() {
		return result, ErrAuthorizationUnavailable
	}
	if c.rankings != nil {
		finishForeground := c.rankings.ForegroundStarted()
		defer finishForeground()
	}
	var decision AuthorizationDecision
	var err error
	if sharedRead {
		release, e := c.enterListRead(ctx)
		if e != nil {
			return result, e
		}
		defer release()
		decision, err = c.postReadCandidateDecision(ctx)
	} else {
		decision, err = c.postCandidateDecision(ctx, c.pool)
	}
	if err != nil {
		return result, err
	}
	token := sha256.Sum256(bearer[:])
	var account uuid.UUID
	err = c.pool.QueryRow(ctx, `SELECT account_id FROM c_auth.sessions WHERE token_digest=$1`, token[:]).Scan(&account)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, ErrAuthorizationUnavailable
	}
	if sharedRead {
		return c.withPostSessionAtPreparedShared(ctx, token, account, decision, nil, prepare, action)
	}
	return c.withPostSessionAtPreparedBatched(ctx, token, account, decision, nil, prepare, action)
}

// Lock the caller before the Gate. Only the final transaction may release
// protected results, record business effects or renew the session.
func (c *Community) withPostSessionAt(ctx context.Context, token [32]byte, account uuid.UUID, decision AuthorizationDecision, expectedSessionGeneration *int64, action postSessionAction) (PostResponse, error) {
	return c.withPostSessionAtPrepared(ctx, token, account, decision, expectedSessionGeneration, nil, action)
}

func (c *Community) withPostSessionAtPrepared(ctx context.Context, token [32]byte, account uuid.UUID, decision AuthorizationDecision, expectedSessionGeneration *int64, prepare postSessionPrepare, action postSessionAction) (PostResponse, error) {
	return c.withPostSessionAtPreparedMode(ctx, token, account, decision, expectedSessionGeneration, prepare, action, false, false)
}

// withPostSessionAtPreparedBatched is the content-write variant. Its final Gate
// check joins the write group: one writer per interval advances the durable
// checkpoint, the rest validate under shared locks and group-commit their WAL.
func (c *Community) withPostSessionAtPreparedBatched(ctx context.Context, token [32]byte, account uuid.UUID, decision AuthorizationDecision, expectedSessionGeneration *int64, prepare postSessionPrepare, action postSessionAction) (PostResponse, error) {
	return c.withPostSessionAtPreparedMode(ctx, token, account, decision, expectedSessionGeneration, prepare, action, false, true)
}

// commitContentWrite is the final authority commit for content writes,
// including asynchronous post and comment publication. Authors join the write
// group when the Gate supports it; security-sensitive account, credential and
// recovery paths keep the exclusive commit.
func (c *Community) commitContentWrite(ctx context.Context, tx pgx.Tx, expected uint64, validate ...func(AuthorizationDecision) error) error {
	if gate, ok := c.gate.(*PostgresAuthorizationGate); ok && gate.schema == "c_auth" {
		_, err := gate.CommitAuthorizedWrite(ctx, tx, expected, validate...)
		return err
	}
	_, err := c.gate.CommitAuthorized(ctx, tx, expected, validate...)
	return err
}

// withPostSessionAtPreparedShared is the prepared-read variant. Its final Gate
// check takes shared locks and leaves the checkpoint to writers and the
// periodic refresh, so protected reads no longer serialize on one durable
// commit. Content writes use withPostSessionAtPreparedBatched and its write
// group; security-sensitive callers keep withPostSessionAtPrepared's exclusive
// commit.
func (c *Community) withPostSessionAtPreparedShared(ctx context.Context, token [32]byte, account uuid.UUID, decision AuthorizationDecision, expectedSessionGeneration *int64, prepare postSessionPrepare, action postSessionAction) (PostResponse, error) {
	return c.withPostSessionAtPreparedMode(ctx, token, account, decision, expectedSessionGeneration, prepare, action, true, false)
}

func (c *Community) withPostSessionAtPreparedMode(ctx context.Context, token [32]byte, account uuid.UUID, decision AuthorizationDecision, expectedSessionGeneration *int64, prepare postSessionPrepare, action postSessionAction, sharedRead, batchedWrite bool) (PostResponse, error) {
	var result PostResponse
	start := begin
	if sharedRead {
		start = beginRead
	}
	tx, err := start(ctx, c.pool)
	if err != nil {
		return result, ErrAuthorizationUnavailable
	}
	committed := false
	defer func() {
		if !committed {
			observedAuthorizationAbort(ctx, c.gate, tx)
		}
	}()
	a := credentialAccount{account: account}
	var session credentialSession
	var mute restriction
	var lockedGate *preparedGateLock
	if account != uuid.Nil && (sharedRead || expectedSessionGeneration != nil) && c.nativePreparedReads() {
		if gate, ok := c.gate.(*PostgresAuthorizationGate); sharedRead && ok && prepare == nil {
			lockedGate = gate.preparedReadGateLock(ctx)
		}
		if lockedGate != nil {
			a, session, mute, err = lockPreparedPostSessionWithGate(ctx, tx, account, token, lockedGate)
		} else {
			a, session, mute, err = lockPreparedPostSession(ctx, tx, account, token)
		}
		if err != nil && !errors.Is(err, ErrSessionInvalid) {
			return result, ErrAuthorizationUnavailable
		}
	} else if account != uuid.Nil {
		if err = tx.QueryRow(ctx, `SELECT state,session_generation FROM c_auth.accounts WHERE account_id=$1 FOR UPDATE`, account).Scan(&a.state, &a.generation); err != nil {
			return result, ErrAuthorizationUnavailable
		}
		// Ban and mute are fields of the same locked restriction row. Read
		// them together while preserving account -> restrictions -> session.
		if err = tx.QueryRow(ctx, `SELECT ban_state,ban_ends_at,mute_state,mute_ends_at FROM c_auth.account_restrictions WHERE account_id=$1 FOR UPDATE`, account).Scan(&a.ban.state, &a.ban.ends, &mute.state, &mute.ends); err != nil {
			return result, ErrAuthorizationUnavailable
		}
		session, err = lockCredentialSession(ctx, tx, a, token)
		if err != nil && !errors.Is(err, ErrSessionInvalid) {
			return result, ErrAuthorizationUnavailable
		}
	}
	if prepare != nil {
		if err = prepare(ctx, tx, account); err != nil {
			return result, err
		}
	}
	finalize := func(final AuthorizationDecision) error {
		var e error
		f := postSessionFinalizer{community: c, tx: tx}
		result, e = f.finalize(ctx, a, session, mute, expectedSessionGeneration, final, action)
		return e
	}
	if lockedGate != nil {
		_, err = lockedGate.commit(ctx, tx, decision.Generation, finalize)
	} else if sharedRead {
		if gate, ok := c.gate.(*PostgresAuthorizationGate); ok && gate.schema == "c_auth" {
			_, err = gate.CommitAuthorizedRead(ctx, tx, decision.Generation, finalize)
		} else {
			// Custom authorities retain their original final-commit contract.
			_, err = c.gate.CommitAuthorized(ctx, tx, decision.Generation, finalize)
		}
	} else if batchedWrite {
		err = c.commitContentWrite(ctx, tx, decision.Generation, finalize)
	} else {
		_, err = c.gate.CommitAuthorized(ctx, tx, decision.Generation, finalize)
	}
	if err != nil {
		if errors.Is(err, errPostProtocolIntegrity) {
			_ = c.gate.Abort(ctx, tx)
			return PostResponse{}, c.freezePostProtocol(ctx)
		}
		return PostResponse{}, err
	}
	// A successful final authority call has already durably committed. Abort
	// would open another transaction and contend on the same global Gate row.
	// Failed and panicked paths still persist any independent safety freeze.
	committed = true
	result.ExpiresAt = result.ExpiresAt.UTC()
	return result, nil
}

// One finalizer belongs to one final SQL transaction. The protocol commitments
// are immutable after binding and common to its members. Each member still
// validates its own session, generation and resource proof before renewal.
type postSessionFinalizer struct {
	community            *Community
	tx                   pgx.Tx
	protocolKeysVerified bool
}

func (f *postSessionFinalizer) finalize(ctx context.Context, a credentialAccount, session credentialSession, mute restriction, expectedGeneration *int64, final AuthorizationDecision, action postSessionAction) (PostResponse, error) {
	if a.account == uuid.Nil {
		return PostResponse{}, ErrSessionInvalid
	}
	if err := session.validate(a, final); err != nil {
		return PostResponse{}, err
	}
	if expectedGeneration != nil && session.generation != *expectedGeneration {
		return PostResponse{}, ErrSessionInvalid
	}
	if !f.protocolKeysVerified {
		if err := f.community.checkPostProtocolKeys(ctx, f.tx); err != nil {
			return PostResponse{}, err
		}
		f.protocolKeysVerified = true
	}
	value, err := action(f.tx, a.account, final, mute)
	r := PostResponse{ServerTime: final.TrustedAt.UTC(), Value: value}
	if errors.Is(err, errPostRejectionRecorded) {
		r.ExpiresAt = session.expires.UTC()
		return r, nil
	}
	if err != nil {
		return PostResponse{}, err
	}
	expires, err := session.renew(ctx, f.tx, final.TrustedAt)
	r.ExpiresAt = expires.UTC()
	return r, err
}
func mutedAt(r restriction, at time.Time) bool {
	return r.state == "MUTED" && (r.ends == nil || at.Before(*r.ends))
}

func readPostReceipt(ctx context.Context, tx pgx.Tx, key [32]byte) (posts.CommandResult, []byte, bool, error) {
	var r posts.CommandResult
	var fingerprint []byte
	var task, post *uuid.UUID
	var version *int32
	var state, code *string
	err := tx.QueryRow(ctx, `SELECT outcome,operation,task_id,post_id,attempt_version,task_state,error_code,intent_fingerprint FROM c_posts.command_receipts WHERE key_digest=$1`, key[:]).Scan(&r.State, &r.Operation, &task, &post, &version, &state, &code, &fingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil, false, nil
	}
	if err != nil {
		return r, nil, false, ErrAuthorizationUnavailable
	}
	if task != nil {
		r.TaskID = task.String()
	}
	if post != nil {
		r.PostID = post.String()
	}
	if version != nil {
		r.AttemptVersion = *version
	}
	if state != nil {
		r.TaskState = posts.TaskState(*state)
	}
	if code != nil {
		r.ErrorCode = *code
	}
	if r.State == "NOT_ACCEPTED" {
		r.Reason = r.ErrorCode
		r.ErrorCode = ""
	}
	return r, fingerprint, true, nil
}
func nullablePostID(id string) any {
	if id == "" {
		return nil
	}
	return id
}
func writePostReceipt(ctx context.Context, tx pgx.Tx, account uuid.UUID, key, fingerprint [32]byte, r posts.CommandResult, at time.Time) error {
	var version any
	if r.AttemptVersion > 0 {
		version = r.AttemptVersion
	}
	var taskState, errorCode any
	if r.State == "ACCEPTED" {
		taskState = string(posts.Accepted)
	} else if r.TaskState != "" {
		taskState = string(r.TaskState)
	}
	if r.ErrorCode != "" {
		errorCode = r.ErrorCode
	}
	if r.Reason != "" {
		errorCode = r.Reason
	}
	_, err := tx.Exec(ctx, `INSERT INTO c_posts.command_receipts(key_digest,owner_account_id,operation,intent_fingerprint,outcome,task_id,post_id,attempt_version,task_state,error_code,committed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, key[:], account, string(r.Operation), fingerprint[:], r.State, nullablePostID(r.TaskID), nullablePostID(r.PostID), version, taskState, errorCode, at)
	if err == nil {
		err = completeRateAdmission(ctx, tx)
	}
	return err
}
func postReceiptReplay(r posts.CommandResult, fingerprint []byte, expected [32]byte) error {
	if !hmac.Equal(fingerprint, expected[:]) {
		return postError("COMMAND_CONFLICT", 409)
	}
	if r.State == "NOT_ACCEPTED" {
		return postError("COMMAND_SEALED", 409)
	}
	if r.State == "RESULT_EXPIRED" {
		return postError("RESULT_EXPIRED", 409)
	}
	return nil
}
func postCommandBudget(ctx context.Context, tx pgx.Tx, account uuid.UUID, at time.Time) error {
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM c_posts.command_receipts WHERE owner_account_id=$1 AND committed_at>$2`, account, at.Add(-time.Minute)).Scan(&count); err != nil {
		return ErrAuthorizationUnavailable
	}
	if count >= 120 {
		return &PostError{Code: "RATE_LIMITED", Status: 429, RetryAfter: 60}
	}
	return nil
}
func postLiveBudget(ctx context.Context, tx pgx.Tx, account uuid.UUID) error {
	var count int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM c_posts.publication_tasks t JOIN c_posts.publication_attempts a ON a.task_id=t.task_id AND a.version=t.latest_attempt_version WHERE t.owner_account_id=$1 AND t.owner_visible AND a.state IN ('ACCEPTED','FAILED')`, account).Scan(&count)
	if err != nil {
		return ErrAuthorizationUnavailable
	}
	if count >= 128 {
		return &PostError{Code: "RATE_LIMITED", Status: 429, RetryAfter: 60}
	}
	return nil
}
func (c *Community) GetPostCommand(ctx context.Context, bearer [32]byte, command string) (PostResponse, error) {
	if _, err := posts.ParseCommandKey(command); err != nil {
		return PostResponse{}, err
	}
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, d AuthorizationDecision, _ restriction) (any, error) {
		key, e := c.posts.commands.KeyDigest(account.String(), command)
		if e != nil {
			return nil, e
		}
		if e = c.resolveExpiredAdmission(ctx, tx, account, "post", key, d.TrustedAt); e != nil {
			return nil, e
		}
		r, _, found, e := readPostReceipt(ctx, tx, key)
		if e != nil {
			return nil, e
		}
		if !found {
			r = posts.CommandResult{State: "UNKNOWN_NOT_OBSERVED"}
		}
		return r, nil
	})
}
func (c *Community) SealPostCommand(ctx context.Context, bearer [32]byte, command string, input posts.SealInput) (PostResponse, error) {
	if _, err := posts.ParseCommandKey(command); err != nil {
		return PostResponse{}, err
	}
	if !input.Operation.Valid() {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	digest, err := posts.ParseRequestDigest(input.RequestDigest)
	if err != nil {
		return PostResponse{}, err
	}
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, final AuthorizationDecision, _ restriction) (any, error) {
		key, e := c.posts.commands.KeyDigest(account.String(), command)
		if e != nil {
			return nil, e
		}
		fp := c.posts.commands.IntentFingerprint(digest)
		r, stored, found, e := readPostReceipt(ctx, tx, key)
		if e != nil {
			return nil, e
		}
		if found {
			if !hmac.Equal(stored, fp[:]) || r.Operation != input.Operation {
				return nil, postError("COMMAND_CONFLICT", 409)
			}
			return r, nil
		}
		if e = postCommandBudget(ctx, tx, account, final.TrustedAt); e != nil {
			return nil, e
		}
		r = posts.CommandResult{State: "NOT_ACCEPTED", Operation: input.Operation, Reason: "COMMAND_SEALED"}
		return r, writePostReceipt(ctx, tx, account, key, fp, r, final.TrustedAt)
	})
}
func (c *Community) executePostCommandOnce(ctx context.Context, bearer [32]byte, command string, intent posts.Intent) (PostResponse, error) {
	if len(intent.Tags) > 0 && (c.posts == nil || !c.posts.tagsEnabled) {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if len(intent.Images) > 0 && !c.PostImagesEnabled() {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if _, err := posts.ParseCommandKey(command); err != nil {
		return PostResponse{}, err
	}
	digest, err := posts.RequestDigest(intent)
	if err != nil {
		return PostResponse{}, err
	}
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, final AuthorizationDecision, mute restriction) (any, error) {
		key, e := c.posts.commands.KeyDigest(account.String(), command)
		if e != nil {
			return nil, e
		}
		fp := c.posts.commands.IntentFingerprint(digest)
		r, stored, found, e := readPostReceipt(ctx, tx, key)
		if e != nil {
			return nil, e
		}
		if found {
			if e = postReceiptReplay(r, stored, fp); e != nil {
				return nil, e
			}
			if r.State == "REJECTED" {
				return r, errPostRejectionRecorded
			}
			return r, nil
		}
		if e = requireRateAdmission(ctx, tx, account, final.TrustedAt); e != nil {
			return nil, e
		}
		if e = postCommandBudget(ctx, tx, account, final.TrustedAt); e != nil {
			return nil, e
		}
		reject := func(code string) (any, error) {
			r = posts.CommandResult{State: "REJECTED", Operation: intent.Operation, ErrorCode: code}
			if e = writePostReceipt(ctx, tx, account, key, fp, r, final.TrustedAt); e != nil {
				return nil, e
			}
			return r, errPostRejectionRecorded
		}
		if e = materializePostStops(ctx, tx, account); e != nil {
			return nil, e
		}
		var generation int64
		if e = tx.QueryRow(ctx, `SELECT stop_generation FROM c_posts.account_publication_control WHERE account_id=$1`, account).Scan(&generation); e != nil {
			return nil, e
		}
		switch intent.Operation {
		case posts.Create:
			if mutedAt(mute, final.TrustedAt) {
				return reject("POSTING_RESTRICTED")
			}
			if len(intent.Images) > postmedia.MaxImages || posts.ValidateContentWithImages(intent.Title, intent.Body, len(intent.Images)) != nil {
				return reject("POST_CONTENT_INVALID")
			}
			var active bool
			if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.community_identities WHERE account_id=$1 AND identity_id=$2 AND deleted_at IS NULL)`, account, intent.IdentityID).Scan(&active); e != nil {
				return nil, e
			}
			if !active {
				return reject("POST_IDENTITY_UNAVAILABLE")
			}
			if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.channels WHERE id=$1)`, intent.ChannelID).Scan(&active); e != nil {
				return nil, e
			}
			if !active {
				return reject("POST_CHANNEL_UNAVAILABLE")
			}
			if e = postLiveBudget(ctx, tx, account); e != nil {
				return nil, e
			}
			postID, e := uuid.NewRandom()
			if e != nil {
				return nil, e
			}
			taskID, e := uuid.NewRandom()
			if e != nil {
				return nil, e
			}
			if _, e = tx.Exec(ctx, `INSERT INTO c_posts.posts(post_id,owner_account_id,channel_id) VALUES($1,$2,$3)`, postID, account, intent.ChannelID); e != nil {
				return nil, e
			}
			if _, e = tx.Exec(ctx, `INSERT INTO c_posts.post_identity_bindings(account_id,post_id,identity_id,bound_at) VALUES($1,$2,$3,$4)`, account, postID, intent.IdentityID, final.TrustedAt); e != nil {
				return nil, e
			}
			if _, e = tx.Exec(ctx, `INSERT INTO c_posts.publication_tasks(task_id,post_id,owner_account_id,identity_id,channel_id,latest_attempt_version) VALUES($1,$2,$3,$4,$5,1)`, taskID, postID, account, intent.IdentityID, intent.ChannelID); e != nil {
				return nil, e
			}
			if e = writePostAttempt(ctx, tx, taskID.String(), 1, generation, intent, digest, final.TrustedAt); e != nil {
				return nil, e
			}
			if e = writePostImages(ctx, tx, taskID.String(), 1, intent.Images); e != nil {
				return nil, e
			}
			r = posts.CommandResult{State: "ACCEPTED", Operation: posts.Create, TaskID: taskID.String(), PostID: postID.String(), AttemptVersion: 1, TaskState: posts.Accepted}
		case posts.Retry, posts.Cancel, posts.HideTask:
			task, e := readOwnPostTask(ctx, tx, account, intent.TaskID, final.TrustedAt, mute)
			if errors.Is(e, pgx.ErrNoRows) {
				return reject("TASK_NOT_FOUND")
			}
			if e != nil {
				return nil, e
			}
			if task.Task.AttemptVersion != intent.ExpectedAttemptVersion {
				return reject("TASK_VERSION_CONFLICT")
			}
			switch intent.Operation {
			case posts.Retry:
				if mutedAt(mute, final.TrustedAt) {
					return reject("POSTING_RESTRICTED")
				}
				if !task.Task.CanRetry || task.Task.AttemptVersion == math.MaxInt32 {
					return reject("TASK_NOT_RETRYABLE")
				}
				if len(intent.Images) > postmedia.MaxImages || posts.ValidateContentWithImages(intent.Title, intent.Body, len(intent.Images)) != nil {
					return reject("POST_CONTENT_INVALID")
				}
				version := task.Task.AttemptVersion + 1
				if _, e = tx.Exec(ctx, `UPDATE c_posts.publication_tasks SET latest_attempt_version=$2 WHERE task_id=$1`, intent.TaskID, version); e != nil {
					return nil, e
				}
				if e = writePostAttempt(ctx, tx, intent.TaskID, version, generation, intent, digest, final.TrustedAt); e != nil {
					return nil, e
				}
				if e = writePostImages(ctx, tx, intent.TaskID, version, intent.Images); e != nil {
					return nil, e
				}
				if e = enqueuePostErase(ctx, tx, intent.TaskID, task.Task.AttemptVersion, "RETRIED", final.TrustedAt); e != nil {
					return nil, e
				}
				r = posts.CommandResult{State: "ACCEPTED", Operation: posts.Retry, TaskID: intent.TaskID, PostID: task.Task.PostID, AttemptVersion: version, TaskState: posts.Accepted}
			case posts.Cancel:
				state := task.Task.State
				if state == posts.Accepted {
					if _, e = tx.Exec(ctx, `UPDATE c_posts.publication_attempts SET state='CANCELLED',terminal_at=$3 WHERE task_id=$1 AND version=$2 AND state='ACCEPTED'`, intent.TaskID, task.Task.AttemptVersion, final.TrustedAt); e != nil {
						return nil, e
					}
					if e = enqueuePostErase(ctx, tx, intent.TaskID, task.Task.AttemptVersion, "CANCELLED", final.TrustedAt); e != nil {
						return nil, e
					}
					state = posts.Cancelled
				}
				r = posts.CommandResult{State: "COMMITTED", Operation: posts.Cancel, TaskID: intent.TaskID, AttemptVersion: task.Task.AttemptVersion, TaskState: state}
			case posts.HideTask:
				if !task.Task.CanHide {
					return reject("TASK_NOT_HIDEABLE")
				}
				if _, e = tx.Exec(ctx, `UPDATE c_posts.publication_tasks SET owner_visible=false WHERE task_id=$1`, intent.TaskID); e != nil {
					return nil, e
				}
				if e = enqueuePostErase(ctx, tx, intent.TaskID, task.Task.AttemptVersion, "HIDDEN", final.TrustedAt); e != nil {
					return nil, e
				}
				r = posts.CommandResult{State: "COMMITTED", Operation: posts.HideTask, TaskID: intent.TaskID, AttemptVersion: task.Task.AttemptVersion}
			}
		case posts.DeletePost:
			var visibility string
			var task string
			var version int32
			e = tx.QueryRow(ctx, `SELECT p.visibility,t.task_id,t.latest_attempt_version FROM c_posts.posts p JOIN c_posts.publication_tasks t ON t.post_id=p.post_id WHERE p.post_id=$1 AND p.owner_account_id=$2 AND p.visibility IN ('PUBLISHED','DELETED')`, intent.PostID, account).Scan(&visibility, &task, &version)
			if errors.Is(e, pgx.ErrNoRows) {
				return reject("POST_NOT_FOUND")
			}
			if e != nil {
				return nil, e
			}
			if visibility == "PUBLISHED" {
				if _, e = tx.Exec(ctx, `UPDATE c_posts.posts SET visibility='DELETED',deleted_at=$2 WHERE post_id=$1`, intent.PostID, final.TrustedAt); e != nil {
					return nil, e
				}
				if e = enqueuePostErase(ctx, tx, task, version, "POST_DELETED", final.TrustedAt); e != nil {
					return nil, e
				}
			}
			r = posts.CommandResult{State: "COMMITTED", Operation: posts.DeletePost, PostID: intent.PostID}
		default:
			return nil, posts.ErrInvalidIntent
		}
		return r, writePostReceipt(ctx, tx, account, key, fp, r, final.TrustedAt)
	})
}
func writePostAttempt(ctx context.Context, tx pgx.Tx, task string, version int32, generation int64, intent posts.Intent, digest [32]byte, at time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO c_posts.publication_attempts(task_id,version,accepted_stop_generation,state,accepted_at,acceptance_ordinal) VALUES($1,$2,$3,'ACCEPTED',$4,nextval('c_posts.acceptance_ordinal_seq'))`, task, version, generation, at); err != nil {
		return err
	}
	if len(intent.Tags) > 0 {
		_, err := tx.Exec(ctx, `INSERT INTO c_posts.attempt_contents(task_id,version,title,body,request_digest,image_count,tags) VALUES($1,$2,$3,$4,$5,$6,$7)`, task, version, intent.Title, intent.Body, digest[:], len(intent.Images), intent.Tags)
		return err
	}
	if len(intent.Images) > 0 {
		_, err := tx.Exec(ctx, `INSERT INTO c_posts.attempt_contents(task_id,version,title,body,request_digest,image_count) VALUES($1,$2,$3,$4,$5,$6)`, task, version, intent.Title, intent.Body, digest[:], len(intent.Images))
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO c_posts.attempt_contents(task_id,version,title,body,request_digest) VALUES($1,$2,$3,$4,$5)`, task, version, intent.Title, intent.Body, digest[:])
	return err
}
