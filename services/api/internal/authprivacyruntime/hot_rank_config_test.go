package authprivacyruntime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacyhttp"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/commentsnapshot"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/hotrank"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postthumbnailcache"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/ratelimit"
)

func hotRankTestConfig(t *testing.T) (Config, string) {
	t.Helper()
	dir := t.TempDir()
	password := filepath.Join(dir, "hot-rank-redis.password")
	if err := os.WriteFile(password, []byte("fixture-only-redis-password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Environment: "dev",
		Posts:       &PostsConfig{CommandKeyFile: "command", FingerprintKeyFile: "fingerprint", CursorKeyFile: "cursor"},
		HotRank: &HotRankConfig{
			Source: "redis",
			Redis: &hotrank.RedisConfig{
				Address:              "127.0.0.1:16383",
				Username:             "community_hot_rank_v2",
				PasswordFile:         password,
				Namespace:            "hnuhole:hot-rank:v2:dev:",
				DeadlineMilliseconds: 100,
				PoolSize:             8,
			},
		},
		base: dir,
	}
	return cfg, password
}

func TestHotRankConfigDefaultsOffWithoutChangingOldConfig(t *testing.T) {
	if err := (Config{}).validateHotRank(authprivacyhttp.CommunityService); err != nil {
		t.Fatalf("omitted hotRank rejected: %v", err)
	}
	for _, source := range []string{"", "off"} {
		cfg := Config{HotRank: &HotRankConfig{Source: source}}
		if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err != nil {
			t.Fatalf("hotRank source %q rejected: %v", source, err)
		}
	}
	// source=off does not require Posts, policy, Redis or credentials.
	cfg := Config{Environment: "prod", HotRank: &HotRankConfig{Source: "off", Policy: &hotrank.Policy{Like: 0}}}
	if err := cfg.validateHotRank(authprivacyhttp.VerifierService); err != nil {
		t.Fatalf("off hotRank constrained old configuration: %v", err)
	}
}

func TestHotRankConfigSourceAndPolicyValidation(t *testing.T) {
	cfg, _ := hotRankTestConfig(t)
	cfg.HotRank.Source = "legacy"
	if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err == nil {
		t.Fatal("unknown source accepted")
	}
	cfg.HotRank.Source = "pg"
	cfg.HotRank.Redis = nil
	if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err != nil {
		t.Fatalf("pg source rejected: %v", err)
	}
	if err := cfg.validateHotRank(authprivacyhttp.VerifierService); err == nil {
		t.Fatal("V service accepted hot rank")
	}
	cfg.Posts = nil
	if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err == nil {
		t.Fatal("pg source without posts accepted")
	}
	cfg, _ = hotRankTestConfig(t)
	invalid := hotrank.DefaultPolicy()
	invalid.Like = 0
	cfg.HotRank.Policy = &invalid
	if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err == nil {
		t.Fatal("invalid policy accepted")
	}
	cfg, _ = hotRankTestConfig(t)
	cfg.HotRank.Source = "pg"
	cfg.HotRank.Redis = &hotrank.RedisConfig{Address: "127.0.0.1:16383"}
	if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err == nil {
		t.Fatal("pg source with redis config accepted")
	}
}

func TestHotRankRedisRequiresEnvironmentBoundIsolatedConfiguration(t *testing.T) {
	cfg, _ := hotRankTestConfig(t)
	if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err != nil {
		t.Fatalf("valid redis config rejected: %v", err)
	}
	checks := []struct {
		name   string
		change func(*Config)
	}{
		{"missing_redis", func(c *Config) { c.HotRank.Redis = nil }},
		{"environment_mismatch", func(c *Config) { c.HotRank.Redis.Namespace = "hnuhole:hot-rank:v2:prod:" }},
		{"bad_prefix", func(c *Config) { c.HotRank.Redis.Namespace = "hnuhole:hot-rank:v3:dev:" }},
		{"non_loopback", func(c *Config) { c.HotRank.Redis.Address = "192.0.2.1:16383" }},
		{"deadline_low", func(c *Config) { c.HotRank.Redis.DeadlineMilliseconds = 9 }},
		{"pool_high", func(c *Config) { c.HotRank.Redis.PoolSize = 65 }},
		{"missing_password", func(c *Config) { c.HotRank.Redis.PasswordFile = filepath.Join(t.TempDir(), "absent") }},
		{"world_readable_password", func(c *Config) {
			if err := os.Chmod(c.HotRank.Redis.PasswordFile, 0644); err != nil {
				t.Fatal(err)
			}
		}},
		{"shared_rate_limit", func(c *Config) {
			c.SharedRateLimit = &SharedRateConfig{Policy: ratelimit.Config{Address: "127.0.0.1:16383"}}
		}},
		{"comment_snapshot", func(c *Config) {
			snapshots := commentsnapshot.DefaultConfig()
			snapshots.Redis.Address = "127.0.0.1:16383"
			c.Comments = &CommentsConfig{Snapshots: &snapshots}
		}},
		{"rankings", func(c *Config) { c.Rankings = &RankingsConfig{RedisAddress: "127.0.0.1:16383"} }},
		{"search_redis", func(c *Config) { c.SearchRedis = &SearchRedisConfig{Address: "127.0.0.1:16383"} }},
		{"thumbnail_redis", func(c *Config) {
			c.PostImages = &PostImagesConfig{ThumbnailRedis: &postthumbnailcache.Config{Address: "127.0.0.1:16383"}}
		}},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := hotRankTestConfig(t)
			tc.change(&cfg)
			if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err == nil {
				t.Fatal("invalid hot rank configuration accepted")
			}
		})
	}
	// A different port on loopback is independent.
	cfg, _ = hotRankTestConfig(t)
	cfg.SharedRateLimit = &SharedRateConfig{Policy: ratelimit.Config{Address: "127.0.0.1:16384"}}
	if err := cfg.validateHotRank(authprivacyhttp.CommunityService); err != nil {
		t.Fatalf("independent loopback port rejected: %v", err)
	}
}

func TestHotRankExampleConfigurationsParse(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "community.config.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var community Config
	if err = json.Unmarshal(raw, &community); err != nil {
		t.Fatal(err)
	}
	if community.HotRank == nil || community.HotRank.Source != "off" || community.HotRank.Policy != nil || community.HotRank.Redis != nil {
		t.Fatal("standard community example must default hotRank off")
	}
	raw, err = os.ReadFile(filepath.Join("..", "..", "..", "..", "infra", "hotrank", "community-hotrank.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var enabled struct {
		Environment string         `json:"environment"`
		HotRank     *HotRankConfig `json:"hotRank"`
	}
	if err = json.Unmarshal(raw, &enabled); err != nil {
		t.Fatal(err)
	}
	if enabled.HotRank == nil || enabled.HotRank.Source != "redis" || enabled.HotRank.Redis == nil {
		t.Fatal("hotrank redis example incomplete")
	}
	if err = enabled.HotRank.Redis.Validate(enabled.Environment); err != nil {
		t.Fatalf("hotrank redis example invalid: %v", err)
	}
}
