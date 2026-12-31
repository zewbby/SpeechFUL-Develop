package authprivacy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/hotrank"
)

const (
	hotRankTestUser     = "community_hot_rank_v2"
	hotRankTestPassword = "fixture-only-hot-rank-password"
)

func startHotRankTestRedis(t *testing.T, environment string) (string, *redis.Client, *hotrank.Cache) {
	t.Helper()
	binary := os.Getenv("HOTRANK_REDIS_SERVER")
	if binary == "" {
		t.Skip("owned Redis binary not supplied; not real-Redis acceptance")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	dir := t.TempDir()
	command := exec.Command(binary, "--bind", "127.0.0.1", "--port", strconv.Itoa(port),
		"--save", "", "--appendonly", "no", "--maxmemory", "64mb", "--maxmemory-policy", "noeviction",
		"--dir", dir, "--logfile", filepath.Join(dir, "redis.log"))
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	if err = command.Start(); err != nil {
		t.Fatal("owned Redis cannot start:", err)
	}
	t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	admin := redis.NewClient(&redis.Options{Addr: address, PoolSize: 4, MaxRetries: -1,
		DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	t.Cleanup(func() { _ = admin.Close() })
	ctx := context.Background()
	ready := false
	for i := 0; i < 100; i++ {
		if err = admin.Ping(ctx).Err(); err == nil {
			ready = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("owned Redis did not start")
	}
	namespace := hotrank.RedisNamespacePrefix + environment + ":"
	if err = admin.Do(ctx, "ACL", "SETUSER", hotRankTestUser, "reset", "on", ">"+hotRankTestPassword,
		"~"+namespace+"*",
		"+get", "+set", "+zadd", "+zrange", "+expire", "+pttl", "+time",
		"+evalsha", "+eval", "+ping", "+hello", "+client|setname",
		"+multi", "+exec", "+discard").Err(); err != nil {
		t.Fatal("set Redis ACL fixture:", err)
	}
	config := hotrank.RedisConfig{
		Address: address, Username: hotRankTestUser, PasswordFile: "unused-password-file",
		Namespace: namespace, DeadlineMilliseconds: 300, PoolSize: 4,
	}
	cache, err := hotrank.NewCache(config, hotRankTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	if err = cache.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	return address, admin, cache
}

func hotRankSeedPost(t *testing.T, l *lab, author SignupResult, identity uuid.UUID, channelID, title string) string {
	t.Helper()
	intent := postTestIntent(t, l, identity)
	intent.ChannelID = channelID
	intent.Title = title
	intent.Body = "隔离正文 " + title
	return postTestCommand(t, l, author.SessionToken, postTestKey(t), intent).PostID
}

func hotRankChannels(t *testing.T, l *lab) (string, string) {
	t.Helper()
	var first, second string
	rows, err := l.cp.Query(context.Background(), `SELECT id::text FROM public.channels ORDER BY display_order, id LIMIT 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("missing channel catalog")
	}
	if err = rows.Scan(&first); err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("second channel missing")
	}
	if err = rows.Scan(&second); err != nil {
		t.Fatal(err)
	}
	return first, second
}

func publishHotRankFixture(t *testing.T, l *lab, cache *hotrank.Cache, bucket int64, policy hotrank.Policy, allOrder []string, byChannel map[string][]string) hotrank.Snapshot {
	t.Helper()
	ctx := context.Background()
	hash := policy.PolicyHash()
	version := hotrank.Version(bucket, hash)
	policyJSON, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, l.cp, `INSERT INTO c_posts.hot_rank_snapshots(version,bucket_unix,bucket_at,policy_hash,policy,candidate_limit,state)
VALUES($1,$2,to_timestamp($2::bigint),$3,($4::text)::jsonb,$5,'READY')`, version, bucket, hash, string(policyJSON), policy.CandidateLimit)
	var items []hotrank.Item
	for rank, postID := range allOrder {
		items = append(items, hotrank.Item{ChannelID: "all", Rank: rank + 1, PostID: postID})
		mustExec(t, l.cp, `INSERT INTO c_posts.hot_rank_items(version,channel_id,rank,post_id,hot_score,like_count,fav_count,comment_count)
VALUES($1,'all',$2,$3::uuid,0.5,0,0,0)`, version, rank+1, postID)
	}
	for channelID, postIDs := range byChannel {
		for rank, postID := range postIDs {
			items = append(items, hotrank.Item{ChannelID: channelID, Rank: rank + 1, PostID: postID})
			mustExec(t, l.cp, `INSERT INTO c_posts.hot_rank_items(version,channel_id,rank,post_id,hot_score,like_count,fav_count,comment_count)
VALUES($1,$2,$3,$4::uuid,0.5,0,0,0)`, version, channelID, rank+1, postID)
		}
	}
	snapshot := hotrank.Snapshot{
		Version: version, BucketUnix: bucket, BucketAt: time.Unix(bucket, 0).UTC(),
		PolicyHash: hash, CandidateLimit: policy.CandidateLimit, State: "READY",
	}
	if published, err := cache.PublishSnapshot(ctx, snapshot, items); err != nil || !published {
		t.Fatalf("fixture publish = %v, %v", published, err)
	}
	return snapshot
}

func TestHotRankWorkerPublishAndOnlineReadPostgres(t *testing.T) {
	control, l := newHotRankLab(t)
	ctx := context.Background()
	_, _, cache := startHotRankTestRedis(t, "lab")
	now := control.clock.now().UTC()
	aligned := time.Unix(now.Unix()-now.Unix()%hotrank.BucketSeconds+hotrank.BucketSeconds, 0).UTC()
	advanceClosureClock(t, control, aligned)

	author := sessionTestAccount(t, l, "hotrank_p2_author")
	hotRankMakeOldAccount(t, l, author.AccountID)
	identity := identityChange(t, l.c, author.SessionToken, "CREATE", uuid.Nil, "热榜作者二").IdentityID
	var postIDs []string
	var channelID string
	for i := 0; i < 3; i++ {
		intent := postTestIntent(t, l, identity)
		channelID = intent.ChannelID
		intent.Title = fmt.Sprintf("热榜联调 %d", i)
		postIDs = append(postIDs, postTestCommand(t, l, author.SessionToken, postTestKey(t), intent).PostID)
	}
	postTestPublish(t, l)
	for i, postID := range postIDs {
		liker := sessionTestAccount(t, l, fmt.Sprintf("hotrank_p2_liker_%d", i))
		hotRankMakeOldAccount(t, l, liker.AccountID)
		mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`,
			liker.AccountID, postID, aligned.Unix())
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
	worker.Cache = cache
	result, err := worker.Refresh(ctx, aligned.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != hotrank.OutcomeCreated || result.PublishOutcome != hotrank.PublishOutcomePublished ||
		result.Version != hotrank.Version(aligned.Unix(), policy.PolicyHash()) || result.Items != 6 {
		t.Fatalf("worker refresh result = %+v", result)
	}
	active, err := cache.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Version != result.Version || active.BucketUnix != aligned.Unix() || active.PolicyHash != policy.PolicyHash() || active.Total != 6 {
		t.Fatalf("active snapshot = %+v", active)
	}
	expectedAll, err := store.GetItems(ctx, result.Version, "all")
	if err != nil || len(expectedAll) != 3 {
		t.Fatalf("expected all items = %+v, %v", expectedAll, err)
	}
	_, candidates, err := cache.Read(ctx, policy.PolicyHash(), aligned.Unix(), "all")
	if err != nil || len(candidates) != 3 || candidates[0].PostID != expectedAll[0].PostID || candidates[2].PostID != expectedAll[2].PostID {
		t.Fatalf("redis candidates = %+v, %v", candidates, err)
	}
	again, err := worker.Refresh(ctx, aligned.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if again.Outcome != hotrank.OutcomeExisting || again.PublishOutcome != hotrank.PublishOutcomeSkipped {
		t.Fatalf("idempotent worker refresh = %+v", again)
	}
	// Redis publication failure never undoes the committed PG snapshot and
	// logs aggregate fields only.
	closedConfig := hotrank.RedisConfig{
		Address: "127.0.0.1:1", Username: hotRankTestUser, PasswordFile: "unused",
		Namespace: "hnuhole:hot-rank:v2:lab:", DeadlineMilliseconds: 50, PoolSize: 1,
	}
	closedCache, err := hotrank.NewCache(closedConfig, hotRankTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closedCache.Close() })
	var publishLog bytes.Buffer
	brokenWorker, err := hotrank.NewWorker(store, policy)
	if err != nil {
		t.Fatal(err)
	}
	brokenWorker.Logger = slog.New(slog.NewJSONHandler(&publishLog, nil))
	brokenWorker.Cache = closedCache
	failed, err := brokenWorker.Refresh(ctx, aligned.Unix())
	if err != nil || failed.Outcome != hotrank.OutcomeExisting || failed.PublishOutcome != hotrank.PublishOutcomeFailed {
		t.Fatalf("worker publish failure = %+v, %v", failed, err)
	}
	if itemsAfter, err := store.GetItems(ctx, result.Version, "all"); err != nil || len(itemsAfter) != 3 {
		t.Fatalf("PG snapshot changed after publish failure: %+v, %v", itemsAfter, err)
	}
	logText := publishLog.String()
	if !strings.Contains(logText, `"msg":"hot_rank_publish"`) || !strings.Contains(logText, `"outcome":"failed"`) {
		t.Fatalf("missing aggregate publish failure log: %s", logText)
	}
	for _, postID := range postIDs {
		if strings.Contains(logText, postID) {
			t.Fatalf("worker publish log leaked post id: %s", logText)
		}
	}

	community, err := l.c.WithHotRank(ctx, HotRankConfig{Source: HotRankSourceRedis, Store: store, Cache: cache, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	reader := sessionTestAccount(t, l, "hotrank_p2_reader")
	first, err := community.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	page := first.Value.(HotRankPage)
	if page.Version != result.Version || page.ChannelID != "all" || page.BucketAt != aligned.Format(time.RFC3339) ||
		len(page.Items) != 2 || page.Items[0].Rank != 1 || page.Items[1].Rank != 2 ||
		page.Items[0].PostID != expectedAll[0].PostID || page.Items[1].PostID != expectedAll[1].PostID ||
		page.NextCursor == nil {
		t.Fatalf("unexpected first hot rank page: %+v", page)
	}
	// Title was set explicitly by the fixture, so compare against the stored post title.
	var firstTitle string
	if err := l.cp.QueryRow(ctx, `SELECT COALESCE(p.edited_title,body.title) FROM c_posts.posts p JOIN c_posts.publication_tasks pt ON pt.post_id=p.post_id JOIN c_posts.attempt_contents body ON body.task_id=pt.task_id AND body.version=p.published_attempt_version WHERE p.post_id=$1`, page.Items[0].PostID).Scan(&firstTitle); err != nil {
		t.Fatal(err)
	}
	if page.Items[0].Title != firstTitle || page.Items[0].Views != 0 {
		t.Fatalf("unexpected first item projection: %+v want title %q", page.Items[0], firstTitle)
	}
	second, err := community.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{Limit: 2, Cursor: *page.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	page2 := second.Value.(HotRankPage)
	if len(page2.Items) != 1 || page2.Items[0].Rank != 3 || page2.Items[0].PostID != expectedAll[2].PostID || page2.NextCursor != nil {
		t.Fatalf("unexpected second hot rank page: %+v", page2)
	}
	channelPage, err := community.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{Channel: channelID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if items := channelPage.Value.(HotRankPage).Items; len(items) != 3 || items[0].Rank != 1 || items[2].Rank != 3 {
		t.Fatalf("channel page = %+v", items)
	}
	if _, err = community.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{Cursor: "not-a-cursor"}); err == nil {
		t.Fatal("invalid cursor accepted")
	} else {
		var failure *PostError
		if !errors.As(err, &failure) || failure.Code != "HOT_RANK_CURSOR_INVALID" || failure.Status != 400 {
			t.Fatalf("invalid cursor error = %v", err)
		}
	}
	// Policy change invalidates the old active snapshot and leaves no PG fallback.
	changed := policy
	changed.Like = 2
	changedCommunity, err := l.c.WithHotRank(ctx, HotRankConfig{Source: HotRankSourceRedis, Store: store, Cache: cache, Policy: changed})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = changedCommunity.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{}); err == nil {
		t.Fatal("changed policy read accepted old snapshot")
	} else {
		var failure *PostError
		if !errors.As(err, &failure) || failure.Code != "HOT_RANK_UNAVAILABLE" || failure.Status != 503 || failure.RetryAfter != 5 {
			t.Fatalf("changed policy error = %v", err)
		}
	}
	// Closed Redis must fall back to PostgreSQL LatestValid without failing.
	if err = cache.Close(); err != nil {
		t.Fatal(err)
	}
	fallback, err := community.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if items := fallback.Value.(HotRankPage).Items; len(items) != 3 || items[0].Rank != 1 || items[2].PostID != expectedAll[2].PostID {
		t.Fatalf("PG fallback page = %+v", items)
	}
}

func TestHotRankFinalAuthorizationBackfillCursorAndFailureMatrixPostgres(t *testing.T) {
	control, l := newHotRankLab(t)
	ctx := context.Background()
	_, admin, cache := startHotRankTestRedis(t, "lab")
	channelA, channelB := hotRankChannels(t, l)

	ownerA := sessionTestAccount(t, l, "hotrank_filter_owner_a")
	ownerB := sessionTestAccount(t, l, "hotrank_filter_owner_b")
	ownerC := sessionTestAccount(t, l, "hotrank_filter_owner_c")
	reader := sessionTestAccount(t, l, "hotrank_filter_reader")
	identityA := identityChange(t, l.c, ownerA.SessionToken, "CREATE", uuid.Nil, "甲作者").IdentityID
	identityB := identityChange(t, l.c, ownerB.SessionToken, "CREATE", uuid.Nil, "乙作者").IdentityID
	identityC := identityChange(t, l.c, ownerC.SessionToken, "CREATE", uuid.Nil, "丙作者").IdentityID

	var published []string
	for i := 0; i < 9; i++ {
		owner, identity, channelID := ownerA, identityA, channelA
		switch {
		case i == 3:
			owner, identity = ownerB, identityB
		case i == 6:
			owner, identity, channelID = ownerC, identityC, channelB
		case i >= 5:
			owner, identity, channelID = ownerB, identityB, channelB
		}
		title := fmt.Sprintf("过滤用例 %d", i)
		postID := hotRankSeedPost(t, l, owner, identity, channelID, title)
		published = append(published, postID)
	}
	postTestPublish(t, l)
	// p5 is accepted but intentionally left unpublished.
	unpublished := hotRankSeedPost(t, l, ownerA, identityA, channelA, "未发布用例")
	p1, p4 := published[0], published[3]
	p6, p7, p8, p9 := published[5], published[6], published[7], published[8]
	p10 := published[4]
	// p2 deleted, p3 moderation hidden, p4 deleted with erased body (the schema
	// only permits public content erasure together with deletion).
	mustExec(t, l.cp, `UPDATE c_posts.posts SET visibility='DELETED',deleted_at=GREATEST(now(),published_at) WHERE post_id=$1`, published[1])
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=true WHERE post_id=$1`, published[2])
	txErase, err := l.cp.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = txErase.Exec(ctx, `UPDATE c_posts.attempt_contents SET title=NULL,body=NULL,erased_at=now() WHERE task_id=(SELECT task_id FROM c_posts.publication_tasks WHERE post_id=$1)`, published[3]); err != nil {
		_ = txErase.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err = txErase.Exec(ctx, `UPDATE c_posts.posts SET visibility='DELETED',deleted_at=GREATEST(now(),published_at) WHERE post_id=$1`, published[3]); err != nil {
		_ = txErase.Rollback(ctx)
		t.Fatal(err)
	}
	if err = txErase.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// p6 hidden by the reader.
	mustExec(t, l.cp, `INSERT INTO c_posts.hidden_posts(account_id,post_id,hidden,version) VALUES($1,$2,true,$3)`, reader.AccountID, published[5], uuid.New())
	// p7 author blocked by the reader (symmetric predicate).
	mustExec(t, l.cp, `INSERT INTO c_posts.blocked_authors(block_id,account_id,author_account_id,author_state,nickname,avatar,short_code,created_at)
VALUES($1,$2,$3,'ACTIVE','x','default-v1','x',now())`, uuid.New(), reader.AccountID, ownerC.AccountID)
	// Give p1 a view count.
	mustExec(t, l.cp, `INSERT INTO c_posts.post_view_totals(post_id,view_count) VALUES($1,7)`, p1)

	_ = p4
	allOrder := []string{p1, published[1], published[2], published[3], unpublished, p6, p7, p8, p9, p10}
	channelAOrder := []string{p1, published[1], published[2], published[3], unpublished, p10}
	channelBOrder := []string{p6, p7, p8, p9}
	policy := hotrank.DefaultPolicy()
	bucket := control.clock.now().Unix() - control.clock.now().Unix()%hotrank.BucketSeconds
	snapshot := publishHotRankFixture(t, l, cache, bucket, policy, allOrder, map[string][]string{
		channelA: channelAOrder, channelB: channelBOrder,
	})
	store, err := hotrank.NewStore(l.cp)
	if err != nil {
		t.Fatal(err)
	}
	community, err := l.c.WithHotRank(ctx, HotRankConfig{Source: HotRankSourceRedis, Store: store, Cache: cache, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	read := func(c *Community, query HotRankQuery) HotRankPage {
		t.Helper()
		response, err := c.ReadHotRank(ctx, reader.SessionToken, query)
		if err != nil {
			t.Fatal(err)
		}
		return response.Value.(HotRankPage)
	}
	page := read(community, HotRankQuery{Limit: 20})
	if page.Version != snapshot.Version || len(page.Items) != 4 || page.NextCursor != nil {
		t.Fatalf("filtered page = %+v", page)
	}
	wantRanks := []int{1, 8, 9, 10}
	wantIDs := []string{p1, p8, p9, p10}
	for i, item := range page.Items {
		if item.Rank != wantRanks[i] || item.PostID != wantIDs[i] {
			t.Fatalf("filtered item %d = %+v, want rank %d id %s", i, item, wantRanks[i], wantIDs[i])
		}
	}
	if page.Items[0].Title != "过滤用例 0" || page.Items[0].Views != 7 {
		t.Fatalf("visible projection changed: %+v", page.Items[0])
	}
	// Paging starts at rank 1 and fills without duplicating across the gap.
	first := read(community, HotRankQuery{Limit: 2})
	if len(first.Items) != 2 || first.Items[0].Rank != 1 || first.Items[1].Rank != 8 || first.NextCursor == nil {
		t.Fatalf("first paged result = %+v", first)
	}
	decoded, err := decodeHotRankCursor(*first.NextCursor, policy.PolicyHash())
	if err != nil || decoded.LastRank != 8 || decoded.Version != snapshot.Version {
		t.Fatalf("next cursor = %+v, %v", decoded, err)
	}
	second := read(community, HotRankQuery{Limit: 2, Cursor: *first.NextCursor})
	if len(second.Items) != 2 || second.Items[0].Rank != 9 || second.Items[1].Rank != 10 || second.NextCursor != nil {
		t.Fatalf("second paged result = %+v", second)
	}
	// Channel-specific request uses that channel's original ranks.
	channelPage := read(community, HotRankQuery{Channel: channelB, Limit: 20})
	if len(channelPage.Items) != 2 || channelPage.Items[0].Rank != 3 || channelPage.Items[1].Rank != 4 ||
		channelPage.Items[0].PostID != p8 || channelPage.Items[1].PostID != p9 {
		t.Fatalf("channel B filtered page = %+v", channelPage)
	}
	// Blocking channel B removes all of its candidates; channel A still backfills.
	mustExec(t, l.cp, `INSERT INTO c_posts.feed_preferences(account_id,blocked_channel_ids,revision) VALUES($1,ARRAY[$2::uuid],1)`, reader.AccountID, channelB)
	if blocked := read(community, HotRankQuery{Limit: 20}); len(blocked.Items) != 2 || blocked.Items[0].Rank != 1 || blocked.Items[1].Rank != 10 {
		t.Fatalf("blocked channel page = %+v", blocked)
	}
	mustExec(t, l.cp, `DELETE FROM c_posts.feed_preferences WHERE account_id=$1`, reader.AccountID)
	// Non-existent canonical channel and invalid limit are bad requests.
	var channelExists bool
	_ = l.cp.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.channels WHERE id=$1)`, channelA).Scan(&channelExists)
	missingChannel := uuid.NewString()
	if _, err = community.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{Channel: missingChannel}); err == nil {
		t.Fatal("missing channel accepted")
	} else {
		var failure *PostError
		if !errors.As(err, &failure) || failure.Code != "HOT_RANK_BAD_REQUEST" || failure.Status != 400 {
			t.Fatalf("missing channel error = %v", err)
		}
	}
	for _, query := range []HotRankQuery{{Limit: 51}, {Limit: -1}, {Channel: "bad"}, {Cursor: "not_base64!"}} {
		if _, err = community.ReadHotRank(ctx, reader.SessionToken, query); err == nil {
			t.Fatalf("invalid query accepted: %+v", query)
		}
	}
	// Forged/unknown/expired/policy-mismatched cursors are cursor-invalid.
	hash := policy.PolicyHash()
	expiredBucket := bucket - 2100
	for name, cursor := range map[string]string{
		"unknown_version": encodeHotRankCursor(hotrank.Version(bucket-300, hash), 1),
		"expired_version": encodeHotRankCursor(hotrank.Version(expiredBucket, hash), 1),
		"policy_changed":  encodeHotRankCursor(hotrank.Version(bucket, changedPolicyHash(policy)), 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := community.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{Cursor: cursor})
			var failure *PostError
			if !errors.As(err, &failure) || failure.Code != "HOT_RANK_CURSOR_INVALID" || failure.Status != 400 {
				t.Fatalf("cursor error = %v", err)
			}
		})
	}

	// Failure matrix: every Redis failure falls back to PostgreSQL.
	expectedVersion := snapshot.Version
	activeKey := "hnuhole:hot-rank:v2:lab:active"
	zsetKey := "hnuhole:hot-rank:v2:lab:" + snapshot.Version + ":all"
	cleanupRedis := func() {
		t.Helper()
		if _, err := cache.PublishSnapshot(ctx, snapshot, hotRankFixtureItems(snapshot, allOrder, map[string][]string{
			channelA: channelAOrder, channelB: channelBOrder,
		})); err != nil {
			t.Fatal(err)
		}
	}
	failures := []struct {
		name    string
		corrupt func()
	}{
		{"active_missing", func() { _ = admin.Del(ctx, activeKey).Err() }},
		{"zset_missing", func() { _ = admin.Del(ctx, zsetKey).Err() }},
		{"score_corrupt", func() {
			_ = admin.ZAdd(ctx, zsetKey, redis.Z{Score: 99, Member: p1}).Err()
		}},
		{"partial_publish", func() { _ = admin.ZRem(ctx, zsetKey, p1).Err() }},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			cleanupRedis()
			tc.corrupt()
			page := read(community, HotRankQuery{Limit: 20})
			if page.Version != expectedVersion || len(page.Items) != 4 || page.Items[0].PostID != p1 {
				t.Fatalf("fallback page = %+v", page)
			}
		})
	}
	// Closed Redis port: cache unavailable, PG fallback still succeeds.
	closedConfig := hotrank.RedisConfig{
		Address: "127.0.0.1:1", Username: hotRankTestUser, PasswordFile: "unused",
		Namespace: "hnuhole:hot-rank:v2:lab:", DeadlineMilliseconds: 50, PoolSize: 1,
	}
	closedCache, err := hotrank.NewCache(closedConfig, hotRankTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closedCache.Close() })
	closedCommunity, err := l.c.WithHotRank(ctx, HotRankConfig{Source: HotRankSourceRedis, Store: store, Cache: closedCache, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	if page := read(closedCommunity, HotRankQuery{Limit: 20}); len(page.Items) != 4 {
		t.Fatalf("closed redis fallback = %+v", page)
	}
	// Redis stale/missing plus no PG snapshot for the configured policy -> 503.
	_ = admin.Del(ctx, activeKey).Err()
	emptyPolicy := policy
	emptyPolicy.Favorite = 5
	noSnapshotCommunity, err := l.c.WithHotRank(ctx, HotRankConfig{Source: HotRankSourceRedis, Store: store, Cache: cache, Policy: emptyPolicy})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = noSnapshotCommunity.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{}); err == nil {
		t.Fatal("missing snapshot read accepted")
	} else {
		var failure *PostError
		if !errors.As(err, &failure) || failure.Code != "HOT_RANK_UNAVAILABLE" || failure.Status != 503 || failure.RetryAfter != 5 {
			t.Fatalf("missing snapshot error = %v", err)
		}
	}
	// Redis must never be called while the final authorization transaction is open.
	cleanupRedis()
	violated := atomic.Bool{}
	inFinal := atomic.Bool{}
	guardedCache := &guardHotRankCache{HotRankCache: cache, inFinal: &inFinal, violated: &violated}
	guardedCommunity, err := l.c.WithHotRank(ctx, HotRankConfig{Source: HotRankSourceRedis, Store: store, Cache: guardedCache, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	guardedCommunity.gate = &finalFlagGate{AuthorizationGate: l.gate, inFinal: &inFinal}
	if page := read(guardedCommunity, HotRankQuery{Limit: 20}); len(page.Items) != 4 {
		t.Fatalf("guarded read = %+v", page)
	}
	if violated.Load() {
		t.Fatal("Redis was called inside the final authorization transaction")
	}
	// Revoked session is still rejected before a missing board error.
	tokenDigest := sha256.Sum256(reader.SessionToken[:])
	mustExec(t, l.cp, `UPDATE c_auth.sessions SET revoked_at=now() WHERE token_digest=$1`, tokenDigest[:])
	if _, err = community.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{}); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("revoked session error = %v", err)
	}
}

func changedPolicyHash(policy hotrank.Policy) string {
	changed := policy
	changed.Discussion = policy.Discussion + 1
	return changed.PolicyHash()
}

func hotRankFixtureItems(snapshot hotrank.Snapshot, allOrder []string, byChannel map[string][]string) []hotrank.Item {
	var items []hotrank.Item
	for rank, postID := range allOrder {
		items = append(items, hotrank.Item{ChannelID: "all", Rank: rank + 1, PostID: postID})
	}
	for channelID, postIDs := range byChannel {
		for rank, postID := range postIDs {
			items = append(items, hotrank.Item{ChannelID: channelID, Rank: rank + 1, PostID: postID})
		}
	}
	return items
}

type guardHotRankCache struct {
	HotRankCache
	inFinal  *atomic.Bool
	violated *atomic.Bool
}

func (g *guardHotRankCache) guard() error {
	if g.inFinal.Load() {
		g.violated.Store(true)
		return errors.New("redis call inside final transaction")
	}
	return nil
}

func (g *guardHotRankCache) Read(ctx context.Context, policyHash string, asOfUnix int64, channel string) (hotrank.Active, []hotrank.Candidate, error) {
	if err := g.guard(); err != nil {
		return hotrank.Active{}, nil, err
	}
	return g.HotRankCache.Read(ctx, policyHash, asOfUnix, channel)
}

func (g *guardHotRankCache) Active(ctx context.Context) (hotrank.Active, error) {
	if err := g.guard(); err != nil {
		return hotrank.Active{}, err
	}
	return g.HotRankCache.Active(ctx)
}

func (g *guardHotRankCache) Candidates(ctx context.Context, active hotrank.Active, channel string) ([]hotrank.Candidate, error) {
	if err := g.guard(); err != nil {
		return nil, err
	}
	return g.HotRankCache.Candidates(ctx, active, channel)
}

type finalFlagGate struct {
	AuthorizationGate
	inFinal *atomic.Bool
}

func (g *finalFlagGate) CommitAuthorized(ctx context.Context, tx pgx.Tx, expected uint64, validate ...func(AuthorizationDecision) error) (AuthorizationDecision, error) {
	g.inFinal.Store(true)
	defer g.inFinal.Store(false)
	return g.AuthorizationGate.CommitAuthorized(ctx, tx, expected, validate...)
}

func TestHotRankConcurrentRefreshAndReadPostgres(t *testing.T) {
	control, l := newHotRankLab(t)
	ctx := context.Background()
	_, _, cache := startHotRankTestRedis(t, "lab")
	now := control.clock.now().UTC()
	aligned := time.Unix(now.Unix()-now.Unix()%hotrank.BucketSeconds+hotrank.BucketSeconds, 0).UTC()
	advanceClosureClock(t, control, aligned)

	author := sessionTestAccount(t, l, "hotrank_conc_author")
	hotRankMakeOldAccount(t, l, author.AccountID)
	identity := identityChange(t, l.c, author.SessionToken, "CREATE", uuid.Nil, "并发作者").IdentityID
	channelID, _ := hotRankChannels(t, l)
	var postIDs []string
	for i := 0; i < 4; i++ {
		postIDs = append(postIDs, hotRankSeedPost(t, l, author, identity, channelID, fmt.Sprintf("并发热榜 %d", i)))
	}
	postTestPublish(t, l)
	for i, postID := range postIDs {
		liker := sessionTestAccount(t, l, fmt.Sprintf("hotrank_cl_%d", i))
		hotRankMakeOldAccount(t, l, liker.AccountID)
		mustExec(t, l.cp, `INSERT INTO c_posts.post_likes(account_id,post_id,liked_at) VALUES($1,$2,to_timestamp($3))`,
			liker.AccountID, postID, aligned.Unix())
	}
	store, err := hotrank.NewStore(l.cp)
	if err != nil {
		t.Fatal(err)
	}
	policy := hotrank.DefaultPolicy()
	workerOne, err := hotrank.NewWorker(store, policy)
	if err != nil {
		t.Fatal(err)
	}
	workerOne.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	workerOne.Cache = cache
	workerTwo, err := hotrank.NewWorker(store, policy)
	if err != nil {
		t.Fatal(err)
	}
	workerTwo.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	workerTwo.Cache = cache
	initial, err := workerOne.Refresh(ctx, aligned.Unix())
	if err != nil || initial.PublishOutcome != hotrank.PublishOutcomePublished {
		t.Fatalf("initial concurrent fixture refresh = %+v, %v", initial, err)
	}
	communityOne, err := l.c.WithHotRank(ctx, HotRankConfig{Source: HotRankSourceRedis, Store: store, Cache: cache, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	communityTwo, err := l.c.WithHotRank(ctx, HotRankConfig{Source: HotRankSourceRedis, Store: store, Cache: cache, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	reader := sessionTestAccount(t, l, "hotrank_conc_reader")
	check := func(c *Community) error {
		response, err := c.ReadHotRank(ctx, reader.SessionToken, HotRankQuery{Limit: 20})
		if err != nil {
			return err
		}
		page := response.Value.(HotRankPage)
		if len(page.Items) != 4 || page.Items[0].Rank != 1 || page.Items[3].Rank != 4 || page.NextCursor != nil {
			return fmt.Errorf("unexpected concurrent page: %+v", page)
		}
		return nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for _, worker := range []*hotrank.Worker{workerOne, workerTwo} {
		wg.Add(1)
		go func(w *hotrank.Worker) {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				result, err := w.Refresh(ctx, aligned.Unix())
				if err != nil {
					errs <- err
					return
				}
				if result.Outcome != hotrank.OutcomeExisting && result.Outcome != hotrank.OutcomeSkipped {
					errs <- fmt.Errorf("unexpected refresh outcome %q", result.Outcome)
					return
				}
				if result.PublishOutcome != "" && result.PublishOutcome != hotrank.PublishOutcomeSkipped {
					errs <- fmt.Errorf("unexpected publish outcome %q", result.PublishOutcome)
					return
				}
			}
		}(worker)
	}
	for _, community := range []*Community{communityOne, communityTwo} {
		wg.Add(1)
		go func(c *Community) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if err := check(c); err != nil {
					errs <- err
					return
				}
			}
		}(community)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if err := check(communityOne); err != nil {
		t.Fatal(err)
	}
}
