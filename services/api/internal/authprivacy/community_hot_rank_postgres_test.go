package authprivacy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/hotrank"
)

func newHotRankLab(t *testing.T) (*gateControl, *lab) {
	t.Helper()
	control := newGateControl(t)
	l := control.lab
	enablePostLab(t, l)
	l.c = withRankingTestComments(t, l.c)
	return control, l
}

func hotRankPublishPost(t *testing.T, l *lab, author SignupResult, identity uuid.UUID) (string, string, time.Time) {
	t.Helper()
	intent := postTestIntent(t, l, identity)
	postID := postTestCommand(t, l, author.SessionToken, postTestKey(t), intent).PostID
	postTestPublish(t, l)
	var channel string
	var publishedAt time.Time
	if err := l.cp.QueryRow(context.Background(),
		`SELECT channel_id::text,published_at FROM c_posts.posts WHERE post_id=$1`, postID).
		Scan(&channel, &publishedAt); err != nil {
		t.Fatal(err)
	}
	return postID, channel, publishedAt.UTC()
}

func hotRankMakeOldAccount(t *testing.T, l *lab, account uuid.UUID) {
	t.Helper()
	if _, err := l.cp.Exec(context.Background(),
		`UPDATE c_auth.accounts SET registered_at=to_timestamp($2) WHERE account_id=$1`,
		account, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Unix()); err != nil {
		t.Fatal(err)
	}
}

func TestHotRankRefreshIdempotentPostgres(t *testing.T) {
	_, l := newHotRankLab(t)
	ctx := context.Background()
	author := sessionTestAccount(t, l, "hotrank_author")
	identity := identityChange(t, l.c, author.SessionToken, "CREATE", uuid.Nil, "热榜作者").IdentityID
	postID, channel, publishedAt := hotRankPublishPost(t, l, author, identity)
	hotRankMakeOldAccount(t, l, author.AccountID)
	names := []string{"hotrank_liker", "hotrank_fav1", "hotrank_fav2", "hotrank_fav3", "hotrank_banned"}
	actors := make([]SignupResult, len(names))
	for i, name := range names {
		actors[i] = sessionTestAccount(t, l, name)
		hotRankMakeOldAccount(t, l, actors[i].AccountID)
	}
	if _, err := l.cp.Exec(ctx, `UPDATE c_auth.account_restrictions SET ban_state='BANNED',ban_ends_at=NULL,version=version+1 WHERE account_id=$1`, actors[4].AccountID); err != nil {
		t.Fatal(err)
	}
	bucket := publishedAt.Unix() - publishedAt.Unix()%hotrank.BucketSeconds + hotrank.BucketSeconds + 48*3600
	// One like at T, three favorites at T-48h (each weight 2 * 2^-1 = 1),
	// plus excluded self and banned-account likes:
	// W = 1 + 3 = 4; n = 4; S = 4 * 4 / (4 + 20) = 2/3 = 0.66666667.
	mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`, actors[0].AccountID, postID, bucket)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`, author.AccountID, postID, bucket)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`, actors[4].AccountID, postID, bucket)
	for i := 1; i <= 3; i++ {
		mustExec(t, l.cp, `INSERT INTO c_posts.post_favorites(account_id,post_id,saved_at) VALUES($1,$2,to_timestamp($3))`,
			actors[i].AccountID, postID, bucket-48*3600)
	}

	store, err := hotrank.NewStore(l.cp)
	if err != nil {
		t.Fatal(err)
	}
	policy := hotrank.DefaultPolicy()
	worker, err := hotrank.NewWorker(store, policy)
	if err != nil {
		t.Fatal(err)
	}
	worker.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	result, err := worker.Refresh(ctx, bucket)
	if err != nil {
		t.Fatal(err)
	}
	wantVersion := hotrank.Version(bucket, policy.PolicyHash())
	if result.Outcome != hotrank.OutcomeCreated || result.Version != wantVersion || result.BucketUnix != bucket ||
		result.Items != 2 || len(result.ChannelCounts) != 2 || result.ChannelCounts[channel] != 1 || result.ChannelCounts["all"] != 1 {
		t.Fatalf("unexpected refresh result: %+v", result)
	}
	for _, selected := range []string{channel, "all"} {
		items, itemErr := store.GetItems(ctx, wantVersion, selected)
		if itemErr != nil {
			t.Fatal(itemErr)
		}
		want := hotrank.Item{ChannelID: selected, Rank: 1, PostID: postID, HotScore: "0.66666667", LikeCount: 1, FavCount: 3, CommentCount: 0}
		if len(items) != 1 || items[0] != want {
			t.Fatalf("%s items = %+v, want %+v", selected, items, want)
		}
	}
	var computedAt time.Time
	var policyHash, state string
	var bucketUnix int64
	var candidateLimit int
	var likeWeight string
	if err = l.cp.QueryRow(ctx, `
SELECT policy_hash,state,candidate_limit,computed_at,bucket_unix,(policy->>'like')||':'||(policy->>'compression')||':'||(policy->>'newAccountWeight')
FROM c_posts.hot_rank_snapshots WHERE version=$1`, wantVersion).
		Scan(&policyHash, &state, &candidateLimit, &computedAt, &bucketUnix, &likeWeight); err != nil {
		t.Fatal(err)
	}
	if policyHash != policy.PolicyHash() || state != "READY" || candidateLimit != policy.CandidateLimit ||
		computedAt.IsZero() || bucketUnix != bucket || likeWeight != "1:none:0.3" {
		t.Fatalf("unexpected snapshot metadata: hash=%s state=%s limit=%d bucket=%d policy=%s", policyHash, state, candidateLimit, bucketUnix, likeWeight)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_snapshots`) != 1 || count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_items`) != 2 {
		t.Fatal("unexpected snapshot or item count after first refresh")
	}

	again, err := store.Refresh(ctx, bucket, policy)
	if err != nil {
		t.Fatal(err)
	}
	if again.Outcome != hotrank.OutcomeExisting || again.Version != wantVersion || again.Items != 2 ||
		again.ChannelCounts[channel] != 1 || again.ChannelCounts["all"] != 1 {
		t.Fatalf("unexpected idempotent refresh result: %+v", again)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_snapshots`) != 1 || count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_items`) != 2 {
		t.Fatal("idempotent refresh duplicated snapshot rows")
	}
	var computedAfter time.Time
	if err = l.cp.QueryRow(ctx, `SELECT computed_at FROM c_posts.hot_rank_snapshots WHERE version=$1`, wantVersion).Scan(&computedAfter); err != nil {
		t.Fatal(err)
	}
	if !computedAfter.Equal(computedAt) {
		t.Fatal("existing snapshot was recomputed")
	}

	// A different policy is a distinct (bucket, policy_hash) snapshot; ln and
	// smoothingK=0 are evaluated by SQL numeric math: S = ln(1+4) = 1.6094379124.
	lnPolicy := policy
	lnPolicy.Compression = "ln"
	lnPolicy.SmoothingK = 0
	lnResult, err := store.Refresh(ctx, bucket, lnPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if lnResult.Outcome != hotrank.OutcomeCreated || lnResult.Version == wantVersion ||
		lnResult.PolicyHash == policy.PolicyHash() || lnResult.Items != 2 {
		t.Fatalf("unexpected ln policy refresh result: %+v", lnResult)
	}
	lnItems, err := store.GetItems(ctx, lnResult.Version, "all")
	if err != nil {
		t.Fatal(err)
	}
	wantLn := hotrank.Item{ChannelID: "all", Rank: 1, PostID: postID, HotScore: "1.60943791", LikeCount: 1, FavCount: 3}
	if len(lnItems) != 1 || lnItems[0] != wantLn {
		t.Fatalf("ln items = %+v, want %+v", lnItems, wantLn)
	}
}

func TestHotRankScoreSQLParityPostgres(t *testing.T) {
	control, l := newHotRankLab(t)
	ctx := context.Background()
	now := control.clock.now()
	aligned := time.Unix(now.Unix()-now.Unix()%hotrank.BucketSeconds+hotrank.BucketSeconds, 0).UTC()
	advanceClosureClock(t, control, aligned)
	author := sessionTestAccount(t, l, "hotrank_sql_author")
	authorIdentity := identityChange(t, l.c, author.SessionToken, "CREATE", uuid.Nil, "榜作者").IdentityID
	postID := postTestCommand(t, l, author.SessionToken, postTestKey(t), postTestIntent(t, l, authorIdentity)).PostID
	postTestPublish(t, l)
	var publishedAt time.Time
	if err := l.cp.QueryRow(ctx, `SELECT published_at FROM c_posts.posts WHERE post_id=$1`, postID).Scan(&publishedAt); err != nil {
		t.Fatal(err)
	}
	if !publishedAt.UTC().Equal(aligned) {
		t.Fatalf("published_at = %v, want %v", publishedAt.UTC(), aligned)
	}
	liker := sessionTestAccount(t, l, "hotrank_sql_liker")
	favoriter := sessionTestAccount(t, l, "hotrank_sql_favoriter")
	banned := sessionTestAccount(t, l, "hotrank_sql_banned")
	oldCommenter := sessionTestAccount(t, l, "hotrank_sql_commenter")
	newCommenter := sessionTestAccount(t, l, "hotrank_sql_new")
	for _, account := range []uuid.UUID{author.AccountID, liker.AccountID, favoriter.AccountID, banned.AccountID, oldCommenter.AccountID} {
		hotRankMakeOldAccount(t, l, account)
	}
	// newCommenter keeps its fresh registered_at, becoming a 0.3-weight account
	// relative to T = aligned + 48h.
	if _, err := l.cp.Exec(ctx, `UPDATE c_auth.account_restrictions SET ban_state='BANNED',ban_ends_at=NULL,version=version+1 WHERE account_id=$1`, banned.AccountID); err != nil {
		t.Fatal(err)
	}
	oldIdentity := identityChange(t, l.c, oldCommenter.SessionToken, "CREATE", uuid.Nil, "老评论者").IdentityID
	newIdentity := identityChange(t, l.c, newCommenter.SessionToken, "CREATE", uuid.Nil, "新评论者").IdentityID
	comment := func(token [32]byte, identity uuid.UUID, body string) {
		t.Helper()
		receipt := commentTextSend(t, l, token, postTestKey(t), comments.Intent{
			Operation: comments.Create, TaskID: uuid.NewString(), PostID: postID, IdentityID: identity.String(), Body: body,
		})
		commentTextPublish(t, l)
		task := commentTextOwn(t, l, token, receipt.TaskID)
		if task.PublishedCommentID == nil {
			t.Fatal("comment fixture was not published")
		}
	}
	comment(oldCommenter.SessionToken, oldIdentity, "第一条")
	comment(oldCommenter.SessionToken, oldIdentity, "第二条")
	comment(newCommenter.SessionToken, newIdentity, "新账号评论")
	bucket := aligned.Unix() + 48*3600
	// Old liker at T: 1; old favoriter at T-48h = aligned: 2 * 2^-1 = 1;
	// old commenter twice at aligned (one distinct commenter): 3 * 2^-1 = 1.5;
	// new commenter once at aligned: 3 * 0.3 * 2^-1 = 0.45.
	// W = 3.95; n = 4; S = 3.95 * 4 / 24 = 0.6583333333 -> 0.65833333.
	mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`, liker.AccountID, postID, bucket)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`, author.AccountID, postID, bucket)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`, banned.AccountID, postID, bucket)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_favorites(account_id,post_id,saved_at) VALUES($1,$2,to_timestamp($3))`, favoriter.AccountID, postID, aligned.Unix())

	store, err := hotrank.NewStore(l.cp)
	if err != nil {
		t.Fatal(err)
	}
	policy := hotrank.DefaultPolicy()
	result, err := store.Refresh(ctx, bucket, policy)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != hotrank.OutcomeCreated || result.Items != 2 {
		t.Fatalf("unexpected result: %+v", result)
	}
	items, err := store.GetItems(ctx, result.Version, "all")
	if err != nil {
		t.Fatal(err)
	}
	want := hotrank.Item{ChannelID: "all", Rank: 1, PostID: postID, HotScore: "0.65833333", LikeCount: 1, FavCount: 1, CommentCount: 2}
	if len(items) != 1 || items[0] != want {
		t.Fatalf("sql score items = %+v, want %+v", items, want)
	}
}

func TestHotRankRefreshConcurrencyAndSkipPostgres(t *testing.T) {
	_, l := newHotRankLab(t)
	ctx := context.Background()
	author := sessionTestAccount(t, l, "hotrank_conc_author")
	identity := identityChange(t, l.c, author.SessionToken, "CREATE", uuid.Nil, "并发作者").IdentityID
	postID, _, publishedAt := hotRankPublishPost(t, l, author, identity)
	hotRankMakeOldAccount(t, l, author.AccountID)
	actor := sessionTestAccount(t, l, "hotrank_conc_actor")
	hotRankMakeOldAccount(t, l, actor.AccountID)
	bucket := publishedAt.Unix() - publishedAt.Unix()%hotrank.BucketSeconds + hotrank.BucketSeconds
	mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`, actor.AccountID, postID, bucket)

	store, err := hotrank.NewStore(l.cp)
	if err != nil {
		t.Fatal(err)
	}
	policy := hotrank.DefaultPolicy()

	tx, err := l.cp.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('c_posts.hot_rank_v2'))`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	skipped, err := store.Refresh(ctx, bucket, policy)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if skipped.Outcome != hotrank.OutcomeSkipped {
		_ = tx.Rollback(ctx)
		t.Fatalf("locked refresh outcome = %q, want skipped", skipped.Outcome)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_snapshots WHERE bucket_unix=$1`, bucket) != 0 {
		t.Fatal("skipped refresh created a snapshot")
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	const workers = 4
	results := make([]hotrank.RefreshResult, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = store.Refresh(ctx, bucket, policy)
		}(i)
	}
	close(start)
	wg.Wait()
	created := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("worker %d refresh: %v", i, errs[i])
		}
		switch results[i].Outcome {
		case hotrank.OutcomeCreated:
			created++
		case hotrank.OutcomeExisting, hotrank.OutcomeSkipped:
		default:
			t.Fatalf("worker %d unexpected outcome %q", i, results[i].Outcome)
		}
	}
	if created != 1 {
		t.Fatalf("created outcomes = %d, want 1", created)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_snapshots WHERE bucket_unix=$1`, bucket) != 1 ||
		count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_items WHERE version=$1`, hotrank.Version(bucket, policy.PolicyHash())) != 2 {
		t.Fatal("concurrent refresh produced duplicate or missing rows")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = store.Refresh(canceled, bucket+300, policy); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled refresh error = %v", err)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_snapshots WHERE bucket_unix=$1`, bucket+300) != 0 {
		t.Fatal("canceled refresh created a snapshot")
	}
}

func TestHotRankLatestValidFreshnessBoundaryPostgres(t *testing.T) {
	_, l := newHotRankLab(t)
	ctx := context.Background()
	author := sessionTestAccount(t, l, "hotrank_valid_author")
	identity := identityChange(t, l.c, author.SessionToken, "CREATE", uuid.Nil, "有效作者").IdentityID
	postID, channel, publishedAt := hotRankPublishPost(t, l, author, identity)
	hotRankMakeOldAccount(t, l, author.AccountID)
	actor := sessionTestAccount(t, l, "hotrank_valid_actor")
	hotRankMakeOldAccount(t, l, actor.AccountID)
	firstBucket := publishedAt.Unix() - publishedAt.Unix()%hotrank.BucketSeconds + hotrank.BucketSeconds
	mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`, actor.AccountID, postID, firstBucket)

	store, err := hotrank.NewStore(l.cp)
	if err != nil {
		t.Fatal(err)
	}
	policy := hotrank.DefaultPolicy()
	policyHash := policy.PolicyHash()
	for i := int64(0); i < 3; i++ {
		result, refreshErr := store.Refresh(ctx, firstBucket+i*hotrank.BucketSeconds, policy)
		if refreshErr != nil {
			t.Fatal(refreshErr)
		}
		if result.Outcome != hotrank.OutcomeCreated {
			t.Fatalf("refresh %d outcome = %q", i, result.Outcome)
		}
	}
	b1 := firstBucket + hotrank.BucketSeconds
	b2 := firstBucket + 2*hotrank.BucketSeconds
	cases := []struct {
		name       string
		policyHash string
		asOf       int64
		freshness  []int64
		wantBucket int64
		wantErr    error
	}{
		{name: "exact_latest", policyHash: policyHash, asOf: b2, freshness: []int64{900}, wantBucket: b2},
		{name: "default_freshness", policyHash: policyHash, asOf: b2 + 150, wantBucket: b2},
		{name: "age_exactly_900_valid", policyHash: policyHash, asOf: b2 + 900, freshness: []int64{900}, wantBucket: b2},
		{name: "age_901_stale", policyHash: policyHash, asOf: b2 + 901, freshness: []int64{900}, wantErr: hotrank.ErrNoSnapshot},
		{name: "future_snapshot_excluded", policyHash: policyHash, asOf: b1 + 299, freshness: []int64{900}, wantBucket: b1},
		{name: "before_first", policyHash: policyHash, asOf: firstBucket - 1, freshness: []int64{900}, wantErr: hotrank.ErrNoSnapshot},
		{name: "custom_age_300", policyHash: policyHash, asOf: b2 + 300, freshness: []int64{300}, wantBucket: b2},
		{name: "custom_age_301", policyHash: policyHash, asOf: b2 + 301, freshness: []int64{300}, wantErr: hotrank.ErrNoSnapshot},
		{name: "policy_mismatch", policyHash: strings.Repeat("0", 64), asOf: b2, freshness: []int64{900}, wantErr: hotrank.ErrNoSnapshot},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := store.LatestValid(ctx, tc.policyHash, tc.asOf, tc.freshness...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("LatestValid() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.BucketUnix != tc.wantBucket || snapshot.PolicyHash != policyHash ||
				snapshot.Version != hotrank.Version(tc.wantBucket, policyHash) ||
				!snapshot.BucketAt.Equal(time.Unix(tc.wantBucket, 0)) || snapshot.State != "READY" ||
				snapshot.CandidateLimit != policy.CandidateLimit || len(snapshot.Policy) == 0 {
				t.Fatalf("unexpected snapshot: %+v", snapshot)
			}
		})
	}
	if _, err = store.LatestValid(ctx, policyHash, 0); !errors.Is(err, hotrank.ErrInvalidArgument) {
		t.Fatalf("zero bucket error = %v", err)
	}
	if _, err = store.LatestValid(ctx, policyHash, b2, 0); !errors.Is(err, hotrank.ErrInvalidArgument) {
		t.Fatalf("zero freshness error = %v", err)
	}
	if _, err = store.LatestValid(ctx, policyHash, b2, 900, 900); !errors.Is(err, hotrank.ErrInvalidArgument) {
		t.Fatalf("duplicate freshness error = %v", err)
	}
	latest, err := store.Latest(ctx, policyHash)
	if err != nil || latest.BucketUnix != b2 {
		t.Fatalf("Latest() = %+v, %v", latest, err)
	}
	counts, err := store.ChannelCounts(ctx, latest.Version)
	if err != nil || counts[channel] != 1 || counts["all"] != 1 || len(counts) != 2 {
		t.Fatalf("ChannelCounts() = %v, %v", counts, err)
	}
	if items, err := store.GetItems(ctx, latest.Version, "missing-channel"); err != nil || len(items) != 0 {
		t.Fatalf("missing channel items = %v, %v", items, err)
	}
	if _, err = store.GetItems(ctx, "", "all"); !errors.Is(err, hotrank.ErrInvalidArgument) {
		t.Fatalf("empty version error = %v", err)
	}
}

func insertHotRankSnapshotForTest(t *testing.T, pool *pgxpool.Pool, version string, bucketUnix int64) {
	t.Helper()
	mustExec(t, pool, `INSERT INTO c_posts.hot_rank_snapshots(version,bucket_unix,bucket_at,policy_hash,policy,candidate_limit,state)
VALUES($1,$2,to_timestamp($2::bigint),$3,'{}'::jsonb,100,'READY')`, version, bucketUnix, "hash-"+version)
	for _, channel := range []string{"all", "00000000-0000-4000-8000-000000000001"} {
		mustExec(t, pool, `INSERT INTO c_posts.hot_rank_items(version,channel_id,rank,post_id,hot_score,like_count,fav_count,comment_count)
VALUES($1,$2,1,$3,0.5,1,0,0)`, version, channel, uuid.NewString())
	}
}

func TestHotRankCleanupCascadeAndBatchPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	store, err := hotrank.NewStore(l.cp)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	old := []string{"old-1", "old-2", "old-3"}
	for i, version := range old {
		insertHotRankSnapshotForTest(t, l.cp, version, now-int64(48-i*6)*3600)
	}
	fresh := []string{"fresh-1", "fresh-2"}
	for i, version := range fresh {
		insertHotRankSnapshotForTest(t, l.cp, version, now-int64(60-i*50)*60)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_snapshots`) != 5 || count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_items`) != 10 {
		t.Fatal("cleanup fixture not inserted")
	}
	result, err := store.Cleanup(ctx, 24*time.Hour, 2)
	if err != nil {
		t.Fatal(err)
	}
	if result.Snapshots != 3 || result.Batches != 2 || result.Truncated {
		t.Fatalf("cleanup result = %+v", result)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_snapshots`) != 2 ||
		count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_snapshots WHERE version=ANY($1::text[])`, fresh) != 2 ||
		count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_items`) != 4 ||
		count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_items WHERE version=ANY($1::text[])`, old) != 0 {
		t.Fatal("cleanup did not cascade old snapshots and items")
	}
	for i, version := range []string{"old-4", "old-5", "old-6"} {
		insertHotRankSnapshotForTest(t, l.cp, version, now-int64(48-i)*3600)
	}
	result, err = store.Cleanup(ctx, 24*time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	if result.Snapshots != 3 || result.Batches != 3 || result.Truncated {
		t.Fatalf("batch=1 cleanup result = %+v", result)
	}
	result, err = store.Cleanup(ctx, 24*time.Hour, 2)
	if err != nil || result.Snapshots != 0 || result.Batches != 0 {
		t.Fatalf("empty cleanup result = %+v, %v", result, err)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_items WHERE version=ANY($1::text[])`, fresh) != 4 {
		t.Fatal("fresh items changed")
	}
	if _, err = store.Cleanup(ctx, -time.Second, 50); !errors.Is(err, hotrank.ErrInvalidArgument) {
		t.Fatalf("negative olderThan error = %v", err)
	}
	if _, err = store.Cleanup(ctx, time.Hour, 0); !errors.Is(err, hotrank.ErrInvalidArgument) {
		t.Fatalf("zero batch error = %v", err)
	}
	if _, err = store.Cleanup(ctx, time.Hour, 1001); !errors.Is(err, hotrank.ErrInvalidArgument) {
		t.Fatalf("high batch error = %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = store.Cleanup(canceled, 24*time.Hour, 50); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cleanup error = %v", err)
	}

	if dsn := os.Getenv("AUTHLAB_POSTS_RUNTIME_DSN"); dsn != "" {
		mustExec(t, l.cp, `CREATE TABLE IF NOT EXISTS public.goose_db_version(version_id bigint,is_applied boolean)`)
		grants, err := os.ReadFile("../../../../infra/postgres/grant-community.sql")
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, l.cp, string(grants))
		insertHotRankSnapshotForTest(t, l.cp, "runtime-old", now-48*3600)
		runtimePool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer runtimePool.Close()
		runtimeStore, err := hotrank.NewStore(runtimePool)
		if err != nil {
			t.Fatal(err)
		}
		result, err = runtimeStore.Cleanup(ctx, 24*time.Hour, 50)
		if err != nil || result.Snapshots != 1 {
			t.Fatalf("runtime cleanup = %+v, %v", result, err)
		}
		if count(t, l.cp, `SELECT count(*) FROM c_posts.hot_rank_items WHERE version='runtime-old'`) != 0 {
			t.Fatal("runtime cleanup left cascaded items")
		}
	}
}

func TestHotRankSchemaPrivilegesAndPrivacyAuditPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	var rolesReady bool
	if err := l.cp.QueryRow(ctx, `SELECT to_regrole('hnuhole_c_runtime') IS NOT NULL
		AND to_regrole('hnuhole_c_recovery') IS NOT NULL
		AND to_regrole('hnuhole_business') IS NOT NULL`).Scan(&rolesReady); err != nil {
		t.Fatal(err)
	}
	if !rolesReady {
		t.Skip("isolated operational role fixture absent")
	}
	// Migrations grant runtime directly when the role exists; grant-community
	// must keep the same least-privilege contract for fresh resets.
	checkPrivileges := func(label string) {
		t.Helper()
		var valid bool
		if err := l.cp.QueryRow(ctx, `
SELECT bool_and(has_table_privilege('hnuhole_c_runtime','c_posts.hot_rank_snapshots',p)) FROM unnest(ARRAY['SELECT','INSERT','DELETE']) p`).Scan(&valid); err != nil || !valid {
			t.Fatalf("%s: snapshot runtime SELECT/INSERT/DELETE missing: %v", label, err)
		}
		if err := l.cp.QueryRow(ctx, `
SELECT bool_and(has_table_privilege('hnuhole_c_runtime','c_posts.hot_rank_items',p)) FROM unnest(ARRAY['SELECT','INSERT']) p`).Scan(&valid); err != nil || !valid {
			t.Fatalf("%s: item runtime SELECT/INSERT missing: %v", label, err)
		}
		if err := l.cp.QueryRow(ctx, `
SELECT NOT has_table_privilege('hnuhole_c_runtime','c_posts.hot_rank_snapshots','UPDATE')
   AND NOT has_table_privilege('hnuhole_c_runtime','c_posts.hot_rank_items','UPDATE')
   AND NOT has_table_privilege('hnuhole_c_runtime','c_posts.hot_rank_items','DELETE')
   AND NOT has_table_privilege('hnuhole_c_recovery','c_posts.hot_rank_snapshots','SELECT')
   AND NOT has_table_privilege('hnuhole_c_recovery','c_posts.hot_rank_items','SELECT')
   AND NOT has_table_privilege('hnuhole_business','c_posts.hot_rank_snapshots','SELECT')
   AND NOT has_table_privilege('hnuhole_business','c_posts.hot_rank_items','SELECT')`).Scan(&valid); err != nil || !valid {
			t.Fatalf("%s: least privilege expanded: %v", label, err)
		}
	}
	checkPrivileges("migration")
	mustExec(t, l.cp, `REVOKE CREATE,TEMP ON DATABASE hnuhole_c FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business`)
	mustExec(t, l.cp, `CREATE TABLE IF NOT EXISTS public.goose_db_version(version_id bigint,is_applied boolean)`)
	grants, err := os.ReadFile("../../../../infra/postgres/grant-community.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, l.cp, string(grants))
	checkPrivileges("grant-community")
	audit, err := os.ReadFile("../../authlab/privacy-role-audit.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.cp.Exec(ctx, strings.Replace(strings.Replace(string(audit), ":'party'", "'c'", 1), "RAISE EXCEPTION 'operational role acquired noncontract table privilege';", "RAISE EXCEPTION 'operational role acquired noncontract table privilege: % %.% %',audit_role,relation.nspname,relation.relname,privilege;", 1)); err != nil {
		t.Fatalf("privacy role audit: %v", err)
	}
}
