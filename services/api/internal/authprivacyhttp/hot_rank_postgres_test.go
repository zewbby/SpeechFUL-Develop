package authprivacyhttp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/hotrank"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

func startHotRankHTTPRedis(t *testing.T) (string, *redis.Client, *hotrank.Cache) {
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
	const user = "community_hot_rank_v2"
	const password = "fixture-only-hot-rank-password"
	if err = admin.Do(ctx, "ACL", "SETUSER", user, "reset", "on", ">"+password,
		"~hnuhole:hot-rank:v2:lab:*",
		"+get", "+set", "+zadd", "+zrange", "+expire", "+pttl", "+time",
		"+evalsha", "+eval", "+ping", "+hello", "+client|setname",
		"+multi", "+exec", "+discard").Err(); err != nil {
		t.Fatal("set Redis ACL fixture:", err)
	}
	config := hotrank.RedisConfig{
		Address: address, Username: user, PasswordFile: "unused-password-file",
		Namespace: "hnuhole:hot-rank:v2:lab:", DeadlineMilliseconds: 300, PoolSize: 4,
	}
	cache, err := hotrank.NewCache(config, password)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	if err = cache.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	return address, admin, cache
}

func hotRankHTTP(t *testing.T, s *e2eServices, path, token string) (int, http.Header, map[string]any) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, s.cPublic.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := s.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 262144))
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err = json.Unmarshal(data, &body); err != nil {
		t.Fatalf("hot rank response malformed JSON: %s", data)
	}
	return response.StatusCode, response.Header.Clone(), body
}

func TestRealHTTPSHotRankPostgres(t *testing.T) {
	if os.Getenv("AUTHLAB_C_DSN") == "" {
		t.Skip("real PostgreSQL lab DSNs absent; HTTPS/database integration not executed")
	}
	ctx := context.Background()
	_, admin, cache := startHotRankHTTPRedis(t)
	extraPool, err := pgxpool.New(ctx, os.Getenv("AUTHLAB_C_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(extraPool.Close)
	store, err := hotrank.NewStore(extraPool)
	if err != nil {
		t.Fatal(err)
	}
	policy := hotrank.DefaultPolicy()
	s := e2eNewServices(t, func(c *authprivacy.Community) *authprivacy.Community {
		withRank, err := c.WithHotRank(ctx, authprivacy.HotRankConfig{
			Source: authprivacy.HotRankSourceRedis, Store: store, Cache: cache, Policy: policy,
		})
		if err != nil {
			t.Fatal(err)
		}
		return withRank
	})
	ownerToken, _ := e2ePrivacySignup(t, s, "hotrank_http_owner")
	readerToken, _ := e2ePrivacySignup(t, s, "hotrank_http_reader")
	channelID := postHTTPSChannel(t, s, ownerToken)
	identity := postHTTPSIdentity(t, s, ownerToken, "榜单HTTP作者", 77)
	var postIDs []string
	for i := 0; i < 2; i++ {
		created := postHTTPSJSON(t, s, "PUT", "/api/v1/post-commands/"+httpTestEncoding(16, byte(120+i)), ownerToken, "", posts.CreatePostInput{
			ChannelID: channelID, IdentityID: identity, Title: "热榜 HTTP " + string(rune('A'+i)), Body: "隔离正文",
		}, 202)
		postIDs = append(postIDs, created["postId"].(string))
	}
	if _, err = s.c.PublishAcceptedPosts(ctx, 100); err != nil {
		t.Fatal(err)
	}
	bucket := time.Now().Unix() - time.Now().Unix()%hotrank.BucketSeconds
	hash := policy.PolicyHash()
	version := hotrank.Version(bucket, hash)
	policyJSON, _ := json.Marshal(policy)
	if _, err = s.cp.Exec(ctx, `INSERT INTO c_posts.hot_rank_snapshots(version,bucket_unix,bucket_at,policy_hash,policy,candidate_limit,state)
VALUES($1,$2,to_timestamp($2::bigint),$3,($4::text)::jsonb,$5,'READY')`, version, bucket, hash, string(policyJSON), policy.CandidateLimit); err != nil {
		t.Fatal(err)
	}
	items := []hotrank.Item{
		{ChannelID: "all", Rank: 1, PostID: postIDs[0]},
		{ChannelID: "all", Rank: 2, PostID: postIDs[1]},
		{ChannelID: channelID, Rank: 1, PostID: postIDs[0]},
		{ChannelID: channelID, Rank: 2, PostID: postIDs[1]},
	}
	for _, item := range items {
		if _, err = s.cp.Exec(ctx, `INSERT INTO c_posts.hot_rank_items(version,channel_id,rank,post_id,hot_score,like_count,fav_count,comment_count)
VALUES($1,$2,$3,$4::uuid,0.5,0,0,0)`, version, item.ChannelID, item.Rank, item.PostID); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := hotrank.Snapshot{Version: version, BucketUnix: bucket, BucketAt: time.Unix(bucket, 0).UTC(),
		PolicyHash: hash, CandidateLimit: policy.CandidateLimit, State: "READY"}
	if published, err := cache.PublishSnapshot(ctx, snapshot, items); err != nil || !published {
		t.Fatalf("publish fixture = %v, %v", published, err)
	}

	status, header, body := hotRankHTTP(t, s, "/api/v1/feed/hot?limit=1", readerToken)
	if status != 200 || header.Get("Cache-Control") != "private, no-store" ||
		header.Get("X-Hot-Rank-Version") != version {
		t.Fatalf("hot rank success status=%d headers=%v body=%v", status, header, body)
	}
	if header.Get("Session-Expires-At") == "" || header.Get("Server-Time") == "" {
		t.Fatal("hot rank success missing authority headers")
	}
	if len(body) != 5 || body["version"] != version || body["channelId"] != "all" ||
		body["bucketAt"] != time.Unix(bucket, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("unexpected hot rank page envelope: %v", body)
	}
	pageItems := body["items"].([]any)
	if len(pageItems) != 1 {
		t.Fatalf("hot rank items = %v", pageItems)
	}
	firstItem := pageItems[0].(map[string]any)
	if len(firstItem) != 4 || firstItem["rank"] != float64(1) || firstItem["postId"] != postIDs[0] ||
		firstItem["title"] != "热榜 HTTP A" || firstItem["views"] != float64(0) {
		t.Fatalf("unexpected hot rank item: %v", firstItem)
	}
	next, ok := body["nextCursor"].(string)
	if !ok || next == "" {
		t.Fatalf("missing next cursor: %v", body)
	}
	status, header, body = hotRankHTTP(t, s, "/api/v1/feed/hot?limit=1&cursor="+next, readerToken)
	if status != 200 || header.Get("X-Hot-Rank-Version") != version {
		t.Fatalf("second page status=%d headers=%v body=%v", status, header, body)
	}
	pageItems = body["items"].([]any)
	if len(pageItems) != 1 || pageItems[0].(map[string]any)["rank"] != float64(2) ||
		pageItems[0].(map[string]any)["postId"] != postIDs[1] || body["nextCursor"] != nil {
		t.Fatalf("unexpected second page: %v", body)
	}
	status, _, body = hotRankHTTP(t, s, "/api/v1/feed/hot?channel="+channelID+"&limit=50", readerToken)
	if status != 200 || body["channelId"] != channelID || len(body["items"].([]any)) != 2 {
		t.Fatalf("channel page status=%d body=%v", status, body)
	}
	for _, tc := range []struct {
		path   string
		code   string
		status int
	}{
		{"/api/v1/feed/hot?channel=bad", "HOT_RANK_BAD_REQUEST", 400},
		{"/api/v1/feed/hot?limit=0", "HOT_RANK_BAD_REQUEST", 400},
		{"/api/v1/feed/hot?limit=51", "HOT_RANK_BAD_REQUEST", 400},
		{"/api/v1/feed/hot?unexpected=true", "HOT_RANK_BAD_REQUEST", 400},
		{"/api/v1/feed/hot?cursor=not-a-cursor", "HOT_RANK_CURSOR_INVALID", 400},
		{"/api/v1/feed/hot?", "HOT_RANK_BAD_REQUEST", 400},
	} {
		status, header, body = hotRankHTTP(t, s, tc.path, readerToken)
		errorBody, _ := body["error"].(map[string]any)
		if status != tc.status || errorBody["code"] != tc.code ||
			header.Get("Cache-Control") != "private, no-store" || header.Get("X-Hot-Rank-Version") != "" {
			t.Fatalf("error path %s status=%d headers=%v body=%v", tc.path, status, header, body)
		}
	}
	if status, _, body = hotRankHTTP(t, s, "/api/v1/feed/hot", ""); status != 401 {
		t.Fatalf("anonymous hot rank status=%d body=%v", status, body)
	}
	if status, _, body = hotRankHTTP(t, s, "/api/v1/feed/hot", httpTestEncoding(32, 9)); status != 401 {
		t.Fatalf("invalid token hot rank status=%d body=%v", status, body)
	}
	// Both Redis and PostgreSQL unavailable after final authority -> 503 with Retry-After.
	if err = admin.Del(ctx, "hnuhole:hot-rank:v2:lab:active").Err(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.cp.Exec(ctx, `DELETE FROM c_posts.hot_rank_items`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.cp.Exec(ctx, `DELETE FROM c_posts.hot_rank_snapshots`); err != nil {
		t.Fatal(err)
	}
	status, header, body = hotRankHTTP(t, s, "/api/v1/feed/hot", readerToken)
	errorBody := body["error"].(map[string]any)
	if status != 503 || errorBody["code"] != "HOT_RANK_UNAVAILABLE" || header.Get("Retry-After") != "5" ||
		header.Get("Cache-Control") != "private, no-store" || !strings.HasPrefix(header.Get("Retry-After"), "5") {
		t.Fatalf("unavailable hot rank status=%d headers=%v body=%v", status, header, body)
	}
}
