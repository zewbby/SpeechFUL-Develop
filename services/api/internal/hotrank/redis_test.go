package hotrank

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	testRedisEnvironment = "test"
	testRedisUser        = "community_hot_rank_v2"
	testRedisPassword    = "fixture-only-hot-rank-password"
)

func validRedisConfig(addr string) RedisConfig {
	return RedisConfig{
		Address:              addr,
		Username:             testRedisUser,
		PasswordFile:         "unused-password-file",
		Namespace:            RedisNamespacePrefix + testRedisEnvironment + ":",
		DeadlineMilliseconds: 500,
		PoolSize:             4,
	}
}

func TestRedisConfigValidation(t *testing.T) {
	valid := []RedisConfig{
		validRedisConfig("127.0.0.1:16383"),
		func() RedisConfig {
			cfg := validRedisConfig("[::1]:16383")
			cfg.DeadlineMilliseconds = 10
			cfg.PoolSize = 1
			return cfg
		}(),
		func() RedisConfig {
			cfg := validRedisConfig("127.0.0.1:1")
			cfg.DeadlineMilliseconds = 1000
			cfg.PoolSize = 64
			return cfg
		}(),
	}
	for i, cfg := range valid {
		if err := cfg.Validate(testRedisEnvironment); err != nil {
			t.Fatalf("valid config %d rejected: %v", i, err)
		}
		if err := cfg.Validate(""); err != nil {
			t.Fatalf("valid config %d rejected without environment binding: %v", i, err)
		}
	}
	cases := []struct {
		name   string
		change func(*RedisConfig)
		env    string
	}{
		{"non_loopback", func(c *RedisConfig) { c.Address = "10.0.0.1:16383" }, testRedisEnvironment},
		{"loopback_alias", func(c *RedisConfig) { c.Address = "127.0.0.2:16383" }, testRedisEnvironment},
		{"missing_port", func(c *RedisConfig) { c.Address = "127.0.0.1" }, testRedisEnvironment},
		{"zero_port", func(c *RedisConfig) { c.Address = "127.0.0.1:0" }, testRedisEnvironment},
		{"address_space", func(c *RedisConfig) { c.Address = "127.0.0.1:16383 " }, testRedisEnvironment},
		{"empty_username", func(c *RedisConfig) { c.Username = "" }, testRedisEnvironment},
		{"username_space", func(c *RedisConfig) { c.Username = "bad user" }, testRedisEnvironment},
		{"empty_password_file", func(c *RedisConfig) { c.PasswordFile = "" }, testRedisEnvironment},
		{"bad_namespace_prefix", func(c *RedisConfig) { c.Namespace = "hnuhole:hot-rank:v1:test:" }, testRedisEnvironment},
		{"missing_trailing_colon", func(c *RedisConfig) { c.Namespace = "hnuhole:hot-rank:v2:test" }, testRedisEnvironment},
		{"environment_mismatch", func(c *RedisConfig) { c.Namespace = "hnuhole:hot-rank:v2:prod:" }, testRedisEnvironment},
		{"invalid_environment", func(c *RedisConfig) { c.Namespace = "hnuhole:hot-rank:v2:Bad:" }, ""},
		{"deadline_low", func(c *RedisConfig) { c.DeadlineMilliseconds = 9 }, testRedisEnvironment},
		{"deadline_high", func(c *RedisConfig) { c.DeadlineMilliseconds = 1001 }, testRedisEnvironment},
		{"pool_zero", func(c *RedisConfig) { c.PoolSize = 0 }, testRedisEnvironment},
		{"pool_high", func(c *RedisConfig) { c.PoolSize = 65 }, testRedisEnvironment},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validRedisConfig("127.0.0.1:16383")
			tc.change(&cfg)
			if err := cfg.Validate(tc.env); !errors.Is(err, ErrInvalidRedisConfig) {
				t.Fatalf("invalid config accepted: %v", err)
			}
		})
	}
	if _, err := NewCache(validRedisConfig("127.0.0.1:1"), ""); !errors.Is(err, ErrInvalidRedisConfig) {
		t.Fatalf("empty redis password accepted: %v", err)
	}
}

func TestActiveJSONKeysAndFreshnessBounds(t *testing.T) {
	policy := DefaultPolicy()
	hash := policy.PolicyHash()
	bucket := int64(1798656000)
	channelID := uuid.MustParse("11111111-1111-4111-8111-111111111111").String()
	snapshot := Snapshot{
		Version: Version(bucket, hash), BucketUnix: bucket,
		BucketAt: time.Unix(bucket, 0).UTC(), PolicyHash: hash,
		CandidateLimit: policy.CandidateLimit, State: "READY",
	}
	active, err := BuildActive(snapshot, map[string]int{channelID: 2, "all": 4})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(active)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":"001798656000:` + hash[:8] + `","bucket_unix":1798656000,"bucket_at":"2026-12-30T18:40:00Z","policy_hash":"` + hash + `","channels":[{"id":"` + channelID + `","count":2},{"id":"all","count":4}],"total":6}`
	if string(encoded) != want {
		t.Fatalf("active JSON = %s\nwant = %s", encoded, want)
	}
	cache := &Cache{namespace: RedisNamespacePrefix + testRedisEnvironment + ":"}
	if cache.activeKey() != "hnuhole:hot-rank:v2:test:active" {
		t.Fatalf("active key = %s", cache.activeKey())
	}
	key, err := cache.zsetKey(snapshot.Version, "all")
	if err != nil || key != "hnuhole:hot-rank:v2:test:001798656000:"+hash[:8]+":all" {
		t.Fatalf("zset key = %s, %v", key, err)
	}
	if _, err = cache.zsetKey("bad", "all"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("bad version accepted: %v", err)
	}
	if _, err = cache.zsetKey(snapshot.Version, "not-a-channel"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("bad channel accepted: %v", err)
	}

	// Inclusive 900 second boundary: bucket <= asOf and asOf-bucket <= 900.
	if err = active.ValidateFor(hash, bucket, 900); err != nil {
		t.Fatalf("same-bucket snapshot rejected: %v", err)
	}
	if err = active.ValidateFor(hash, bucket+900, 900); err != nil {
		t.Fatalf("900s boundary rejected: %v", err)
	}
	if err = active.ValidateFor(hash, bucket+901, 900); !errors.Is(err, ErrCacheStale) {
		t.Fatalf("901s snapshot accepted: %v", err)
	}
	if err = active.ValidateFor(hash, bucket-1, 900); !errors.Is(err, ErrCacheStale) {
		t.Fatalf("future snapshot accepted: %v", err)
	}
	if err = active.ValidateFor(strings.Repeat("0", 64), bucket, 900); !errors.Is(err, ErrCacheStale) {
		t.Fatalf("policy mismatch accepted: %v", err)
	}

	corruptCases := []struct {
		name   string
		change func(*Active)
	}{
		{"bucket_unaligned", func(a *Active) {
			a.BucketUnix = 1798656001
			a.BucketAt = "2026-12-31T00:00:01Z"
			a.Version = Version(a.BucketUnix, a.PolicyHash)
		}},
		{"bucket_at_mismatch", func(a *Active) { a.BucketAt = "2026-12-31T00:00:01Z" }},
		{"version_mismatch", func(a *Active) { a.Version = "001798656000:00000000" }},
		{"policy_hash_invalid", func(a *Active) { a.PolicyHash = "xyz" }},
		{"count_negative", func(a *Active) { a.Channels[0].Count = -1; a.Total = 5 }},
		{"count_over_limit", func(a *Active) { a.Channels[0].Count = 101; a.Total = 103 }},
		{"channel_invalid", func(a *Active) { a.Channels[0].ID = "bad"; a.Total = 6 }},
		{"channel_duplicate", func(a *Active) { a.Channels[0].ID = "all"; a.Total = 6 }},
		{"total_mismatch", func(a *Active) { a.Total = 7 }},
	}
	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := active
			candidate.Channels = append([]ActiveChannel(nil), active.Channels...)
			tc.change(&candidate)
			if err := validateActive(candidate); !errors.Is(err, ErrCacheCorrupt) {
				t.Fatalf("corrupt active accepted: %v", err)
			}
		})
	}
}

func TestCandidateRowsValidation(t *testing.T) {
	first := uuid.NewString()
	second := uuid.NewString()
	rows := []redis.Z{
		{Score: 1, Member: first},
		{Score: 2, Member: second},
	}
	candidates, err := validateCandidateRows(2, rows)
	if err != nil || len(candidates) != 2 || candidates[0] != (Candidate{Rank: 1, PostID: first}) || candidates[1] != (Candidate{Rank: 2, PostID: second}) {
		t.Fatalf("candidates = %+v, %v", candidates, err)
	}
	bad := []struct {
		name  string
		count int
		rows  []redis.Z
	}{
		{"count_short", 2, rows[:1]},
		{"count_extra", 1, rows},
		{"score_wrong", 2, []redis.Z{{Score: 2, Member: first}, {Score: 1, Member: second}}},
		{"score_gap", 2, []redis.Z{{Score: 1, Member: first}, {Score: 3, Member: second}}},
		{"invalid_post_id", 1, []redis.Z{{Score: 1, Member: "not-a-uuid"}}},
		{"duplicate_post_id", 2, []redis.Z{{Score: 1, Member: first}, {Score: 2, Member: first}}},
		{"non_string_member", 1, []redis.Z{{Score: 1, Member: 42}}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := validateCandidateRows(tc.count, tc.rows); !errors.Is(err, ErrCacheCorrupt) {
				t.Fatalf("corrupt candidate rows accepted: %v", err)
			}
		})
	}
}

func startOwnedRedis(t *testing.T) (string, *redis.Client) {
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
	if err = admin.Do(ctx, "ACL", "SETUSER", testRedisUser, "reset", "on", ">"+testRedisPassword,
		"~"+RedisNamespacePrefix+testRedisEnvironment+":*",
		"+get", "+set", "+zadd", "+zrange", "+expire", "+pttl", "+time",
		"+evalsha", "+eval", "+ping", "+hello", "+client|setname",
		"+multi", "+exec", "+discard").Err(); err != nil {
		t.Fatal("set Redis ACL fixture:", err)
	}
	return address, admin
}

func testSnapshot(bucket int64, policy Policy) Snapshot {
	hash := policy.PolicyHash()
	return Snapshot{
		Version: Version(bucket, hash), BucketUnix: bucket,
		BucketAt: time.Unix(bucket, 0).UTC(), PolicyHash: hash,
		CandidateLimit: policy.CandidateLimit, State: "READY",
	}
}

func TestCacheRealRedisPublishGuardAndReadValidation(t *testing.T) {
	address, admin := startOwnedRedis(t)
	ctx := context.Background()
	config := validRedisConfig(address)
	cache, err := NewCache(config, testRedisPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	if err = cache.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	secondCache, err := NewCache(config, testRedisPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = secondCache.Close() })

	policy := DefaultPolicy()
	hash := policy.PolicyHash()
	bucket := int64(1798656000)
	snapshot := testSnapshot(bucket, policy)
	channel := uuid.MustParse("11111111-1111-4111-8111-111111111111").String()
	posts := []string{
		uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa").String(),
		uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb").String(),
	}
	items := []Item{
		{ChannelID: channel, Rank: 1, PostID: posts[0]},
		{ChannelID: channel, Rank: 2, PostID: posts[1]},
		{ChannelID: "all", Rank: 1, PostID: posts[0]},
		{ChannelID: "all", Rank: 2, PostID: posts[1]},
	}
	published, err := cache.PublishSnapshot(ctx, snapshot, items)
	if err != nil || !published {
		t.Fatalf("first publish = %v, %v", published, err)
	}

	raw, err := admin.Get(ctx, "hnuhole:hot-rank:v2:test:active").Result()
	if err != nil {
		t.Fatal(err)
	}
	active, err := cache.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Version != snapshot.Version || active.BucketUnix != bucket || active.PolicyHash != hash ||
		active.Total != 4 || len(active.Channels) != 2 || active.Channels[0].ID != channel || active.Channels[0].Count != 2 ||
		active.Channels[1].ID != "all" || active.Channels[1].Count != 2 ||
		!strings.Contains(raw, `"bucket_unix":1798656000`) || !strings.Contains(raw, `"policy_hash":"`+hash+`"`) {
		t.Fatalf("unexpected active snapshot: %s / %+v", raw, active)
	}
	if ttl, err := admin.PTTL(ctx, "hnuhole:hot-rank:v2:test:active").Result(); err != nil || ttl <= 1700*time.Second || ttl > 1800*time.Second {
		t.Fatalf("active ttl = %v, %v", ttl, err)
	}
	zsetKey := "hnuhole:hot-rank:v2:test:" + snapshot.Version + ":all"
	rows, err := admin.ZRangeWithScores(ctx, zsetKey, 0, -1).Result()
	if err != nil || len(rows) != 2 || rows[0].Member != posts[0] || rows[0].Score != 1 ||
		rows[1].Member != posts[1] || rows[1].Score != 2 {
		t.Fatalf("unexpected zset rows: %+v %v", rows, err)
	}
	if ttl, err := admin.PTTL(ctx, zsetKey).Result(); err != nil || ttl <= 2000*time.Second || ttl > 2100*time.Second {
		t.Fatalf("zset ttl = %v, %v", ttl, err)
	}

	// Same bucket and policy is idempotent; TTL was already refreshed by Stage.
	if again, err := cache.PublishSnapshot(ctx, snapshot, items); err != nil || again {
		t.Fatalf("idempotent publish = %v, %v", again, err)
	}

	// Both readers and both channels agree on ordered candidates.
	for _, reader := range []*Cache{cache, secondCache} {
		for _, selected := range []string{"all", channel} {
			got, err := reader.Candidates(ctx, active, selected)
			if err != nil || len(got) != 2 || got[0] != (Candidate{Rank: 1, PostID: posts[0]}) || got[1] != (Candidate{Rank: 2, PostID: posts[1]}) {
				t.Fatalf("candidates %s = %+v, %v", selected, got, err)
			}
		}
	}
	// Empty/unknown channel is an empty valid list.
	if got, err := cache.Candidates(ctx, active, "all"); err != nil || len(got) != 2 {
		t.Fatalf("all candidates = %+v, %v", got, err)
	}

	// Read freshness boundary: 900 accepted, 901 stale, futures rejected.
	if _, _, err = cache.Read(ctx, hash, bucket+900, "all"); err != nil {
		t.Fatalf("900s read rejected: %v", err)
	}
	if _, _, err = cache.Read(ctx, hash, bucket+901, "all"); !errors.Is(err, ErrCacheStale) {
		t.Fatalf("901s read accepted: %v", err)
	}
	if _, _, err = cache.Read(ctx, hash, bucket-1, "all"); !errors.Is(err, ErrCacheStale) {
		t.Fatalf("future read accepted: %v", err)
	}

	// A delayed old worker cannot replace the newer active pointer.
	older := testSnapshot(bucket-BucketSeconds, policy)
	oldItems := []Item{{ChannelID: "all", Rank: 1, PostID: posts[1]}}
	if replaced, err := cache.PublishSnapshot(ctx, older, oldItems); err != nil || replaced {
		t.Fatalf("older publish = %v, %v", replaced, err)
	}
	if current, err := cache.Active(ctx); err != nil || current.Version != snapshot.Version {
		t.Fatalf("older publish replaced active: %+v, %v", current, err)
	}

	// Same bucket, different policy hash is allowed by the Lua guard.
	otherPolicy := policy
	otherPolicy.Like = 7
	otherSnapshot := testSnapshot(bucket, otherPolicy)
	if replaced, err := cache.PublishSnapshot(ctx, otherSnapshot, []Item{{ChannelID: "all", Rank: 1, PostID: posts[0]}}); err != nil || !replaced {
		t.Fatalf("different policy publish = %v, %v", replaced, err)
	}
	current, err := cache.Active(ctx)
	if err != nil || current.PolicyHash != otherPolicy.PolicyHash() {
		t.Fatalf("policy switch failed: %+v, %v", current, err)
	}
	// Old policy now falls back as stale.
	if _, _, err = cache.Read(ctx, hash, bucket, "all"); !errors.Is(err, ErrCacheStale) {
		t.Fatalf("old policy read accepted: %v", err)
	}

	// Corrupt active metadata is classified corrupt and may be replaced.
	if err = admin.Set(ctx, "hnuhole:hot-rank:v2:test:active", "not-json", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err = cache.Active(ctx); !errors.Is(err, ErrCacheCorrupt) {
		t.Fatalf("corrupt active error = %v", err)
	}
	if replaced, err := cache.PublishSnapshot(ctx, snapshot, items); err != nil || !replaced {
		t.Fatalf("repair publish = %v, %v", replaced, err)
	}

	// Candidate corruption matrix on the active version.
	if err = admin.ZAdd(ctx, "hnuhole:hot-rank:v2:test:"+snapshot.Version+":all", redis.Z{Score: 9, Member: posts[0]}).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err = cache.Candidates(ctx, active, "all"); !errors.Is(err, ErrCacheCorrupt) {
		t.Fatalf("score corruption accepted: %v", err)
	}
	// Re-stage repairs the key, then remove one member to test count mismatch.
	if err = cache.Stage(ctx, snapshot.Version, "all", items[2:]); err != nil {
		t.Fatal(err)
	}
	if err = admin.ZRem(ctx, "hnuhole:hot-rank:v2:test:"+snapshot.Version+":all", posts[1]).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err = cache.Candidates(ctx, active, "all"); !errors.Is(err, ErrCacheCorrupt) {
		t.Fatalf("missing member accepted: %v", err)
	}
	// Missing ZSET key entirely.
	if err = admin.Del(ctx, "hnuhole:hot-rank:v2:test:"+snapshot.Version+":all").Err(); err != nil {
		t.Fatal(err)
	}
	if _, err = cache.Candidates(ctx, active, "all"); !errors.Is(err, ErrCacheCorrupt) {
		t.Fatalf("missing zset accepted: %v", err)
	}
	// Invalid post ID injected directly into the expected shape.
	if err = admin.ZAdd(ctx, "hnuhole:hot-rank:v2:test:"+snapshot.Version+":all",
		redis.Z{Score: 1, Member: "not-a-uuid"}, redis.Z{Score: 2, Member: posts[1]}).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err = cache.Candidates(ctx, active, "all"); !errors.Is(err, ErrCacheCorrupt) {
		t.Fatalf("invalid post id accepted: %v", err)
	}

	// Missing active pointer is a miss.
	if err = admin.Del(ctx, "hnuhole:hot-rank:v2:test:active").Err(); err != nil {
		t.Fatal(err)
	}
	if _, err = cache.Active(ctx); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("missing active error = %v", err)
	}
	// Stage validation is explicit and does not hit Redis.
	for _, badItems := range [][]Item{
		{{ChannelID: "all", Rank: 2, PostID: posts[0]}},
		{{ChannelID: "all", Rank: 1, PostID: posts[0]}, {ChannelID: "all", Rank: 1, PostID: posts[1]}},
		{{ChannelID: "all", Rank: 1, PostID: "bad"}},
	} {
		if err = cache.Stage(ctx, snapshot.Version, "all", badItems); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("invalid stage items accepted: %v", err)
		}
	}
}

func TestCacheConcurrentReadersAndPublishersRealRedis(t *testing.T) {
	address, _ := startOwnedRedis(t)
	ctx := context.Background()
	config := validRedisConfig(address)
	publisher, err := NewCache(config, testRedisPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = publisher.Close() })
	readers := make([]*Cache, 3)
	for i := range readers {
		readers[i], err = NewCache(config, testRedisPassword)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = readers[i].Close() })
	}
	policy := DefaultPolicy()
	hash := policy.PolicyHash()
	bucket := int64(1798656000)
	post := uuid.NewString()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(offset int64) {
			defer wg.Done()
			snapshot := testSnapshot(bucket+offset*BucketSeconds, policy)
			for j := 0; j < 10; j++ {
				if _, err := publisher.PublishSnapshot(ctx, snapshot, []Item{{ChannelID: "all", Rank: 1, PostID: post}}); err != nil {
					errs <- err
					return
				}
			}
		}(int64(i))
	}
	for _, reader := range readers {
		wg.Add(1)
		go func(c *Cache) {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				_, candidates, err := c.ReadWithin(ctx, hash, bucket+3*BucketSeconds, "all", 3600)
				if err != nil {
					if errors.Is(err, ErrCacheMiss) || errors.Is(err, ErrCacheStale) {
						continue
					}
					errs <- err
					return
				}
				if len(candidates) != 1 || candidates[0].PostID != post || candidates[0].Rank != 1 {
					errs <- errors.New("unexpected concurrent candidates")
					return
				}
			}
		}(reader)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	active, err := publisher.Active(ctx)
	if err != nil || active.BucketUnix != bucket+BucketSeconds {
		t.Fatalf("newest active = %+v, %v", active, err)
	}
}
