package authprivacyruntime

import (
	"context"
	"testing"
)

func TestOptionalSearchCacheRedisStartupFailureFallsBackToLRU(t *testing.T) {
	cfg := &SearchRedisConfig{Address: "127.0.0.1:1", PasswordFile: "unused", Database: 0}
	cache, closeCache := optionalSearchCache(context.Background(), cfg, "", 1024, 64)
	if cache != nil || closeCache != nil {
		t.Fatal("unreachable Redis startup should degrade to nil cache (community uses LRU fallback)")
	}
	if cache, closeCache := optionalSearchCache(context.Background(), nil, "", 1024, 64); cache != nil || closeCache != nil {
		t.Fatal("nil config must not build a cache")
	}
}
