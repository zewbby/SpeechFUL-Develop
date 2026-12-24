package authprivacyruntime

import (
	"context"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// optionalSearchCache builds the optional Redis-backed vector cache. A Redis
// outage at startup must not prevent the service from starting (or from
// serving hybrid search when enabled): it logs a warning and returns nil so
// the community falls back to its bounded in-process LRU cache.
func optionalSearchCache(ctx context.Context, cfg *SearchRedisConfig, password string, dimension, capacity int) (searchrelevance.VectorCache, func()) {
	if cfg == nil {
		return nil, nil
	}
	client := redis.NewClient(&redis.Options{
		Addr: cfg.Address, Username: cfg.Username, Password: password, DB: cfg.Database,
		MaxRetries: -1, PoolSize: 2, ContextTimeoutEnabled: true,
		DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second,
	})
	probe, cancelProbe := context.WithTimeout(ctx, 2*time.Second)
	err := client.Ping(probe).Err()
	cancelProbe()
	if err != nil {
		_ = client.Close()
		slog.Warn("search_redis_unavailable_fallback_lru", "reason", "startup_ping_failed")
		return nil, nil
	}
	cache := searchrelevance.NewCachedVectorCache(
		searchrelevance.NewRedisVectorCache(client, dimension),
		searchrelevance.NewLRUVectorCache(capacity))
	return cache, func() { _ = client.Close() }
}
