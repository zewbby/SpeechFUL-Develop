package searchrelevance

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// VectorCache stores encoded query vectors. Implementations must return
// (nil, false, err) on misses; callers treat any error or corrupt value as a
// miss and never fail the search.
type VectorCache interface {
	Get(ctx context.Context, key string) ([]float32, bool, error)
	Set(ctx context.Context, key string, vector []float32, ttl time.Duration) error
}

// LRUVectorCache is the in-process fallback when Redis is not configured.
type LRUVectorCache struct {
	mu       sync.Mutex
	capacity int
	now      func() time.Time
	items    map[string]*list.Element
	order    *list.List
}

type lruEntry struct {
	key     string
	value   []byte
	expires time.Time
}

func NewLRUVectorCache(capacity int) *LRUVectorCache {
	if capacity <= 0 {
		capacity = 4096
	}
	return &LRUVectorCache{capacity: capacity, now: time.Now, items: make(map[string]*list.Element, capacity), order: list.New()}
}

func (l *LRUVectorCache) Get(_ context.Context, key string) ([]float32, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	el, ok := l.items[key]
	if !ok {
		return nil, false, nil
	}
	entry := el.Value.(*lruEntry)
	if !entry.expires.IsZero() && !l.now().Before(entry.expires) {
		l.order.Remove(el)
		delete(l.items, key)
		return nil, false, nil
	}
	l.order.MoveToFront(el)
	vec, err := DecodeVector(entry.value, vectorDimensionFromBytes(entry.value))
	if err != nil {
		l.order.Remove(el)
		delete(l.items, key)
		return nil, false, nil
	}
	return vec, true, nil
}

// Clear removes every in-process cache entry (used by tests/ops diagnostics).
func (l *LRUVectorCache) Clear() {
	l.mu.Lock()
	l.items = make(map[string]*list.Element)
	l.order = list.New()
	l.mu.Unlock()
}

func (l *LRUVectorCache) Set(_ context.Context, key string, vector []float32, ttl time.Duration) error {
	data, err := EncodeVector(vector, len(vector))
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	expires := time.Time{}
	if ttl > 0 {
		expires = l.now().Add(ttl)
	}
	if el, ok := l.items[key]; ok {
		el.Value.(*lruEntry).value = data
		el.Value.(*lruEntry).expires = expires
		l.order.MoveToFront(el)
		return nil
	}
	if l.order.Len() >= l.capacity {
		old := l.order.Back()
		if old != nil {
			l.order.Remove(old)
			delete(l.items, old.Value.(*lruEntry).key)
		}
	}
	el := l.order.PushFront(&lruEntry{key: key, value: data, expires: expires})
	l.items[key] = el
	return nil
}

// vectorDimensionFromBytes is used only after a value was stored by this
// process; corrupt or truncated bytes are rejected by DecodeVector.
func vectorDimensionFromBytes(data []byte) int { return len(data) / 4 }

// RedisVectorCache stores little-endian float32 raw bytes under emb:v1 keys.
// Errors and corrupt values are reported as misses, never as search failures.
type RedisVectorCache struct {
	client redis.Cmdable
	dim    int
	now    func() time.Time
}

func NewRedisVectorCache(client redis.Cmdable, dimension int) *RedisVectorCache {
	return &RedisVectorCache{client: client, dim: dimension, now: time.Now}
}

func (r *RedisVectorCache) Get(ctx context.Context, key string) ([]float32, bool, error) {
	if r == nil || r.client == nil {
		return nil, false, nil
	}
	raw, err := r.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if len(raw) != 4*r.dim {
		return nil, false, errors.New("corrupt cached vector length")
	}
	v, err := DecodeVector(raw, r.dim)
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

func (r *RedisVectorCache) Set(ctx context.Context, key string, vector []float32, ttl time.Duration) error {
	if r == nil || r.client == nil {
		return nil
	}
	data, err := EncodeVector(vector, r.dim)
	if err != nil {
		return err
	}
	return r.client.Set(ctx, key, data, ttl).Err()
}

// CachedVectorCache wraps Redis when available and falls back to LRU when
// Redis is absent. When Redis is configured but fails, the error is swallowed
// as a miss and the search degrades without failing.
type CachedVectorCache struct {
	redis VectorCache
	lru   VectorCache
}

func NewCachedVectorCache(redisCache VectorCache, lru *LRUVectorCache) *CachedVectorCache {
	if lru == nil {
		lru = NewLRUVectorCache(4096)
	}
	return &CachedVectorCache{redis: redisCache, lru: lru}
}

func (c *CachedVectorCache) Get(ctx context.Context, key string) ([]float32, bool, error) {
	if c.redis != nil {
		v, ok, err := c.redis.Get(ctx, key)
		if err == nil && ok {
			return v, true, nil
		}
		// On Redis error/miss, still use the local cache as a discardable hint.
		if v, ok, e := c.lru.Get(ctx, key); e == nil && ok {
			return v, true, nil
		}
		return nil, false, err
	}
	return c.lru.Get(ctx, key)
}

func (c *CachedVectorCache) Clear() {
	if clearer, ok := c.lru.(interface{ Clear() }); ok {
		clearer.Clear()
	}
}

func (c *CachedVectorCache) Set(ctx context.Context, key string, vector []float32, ttl time.Duration) error {
	_ = c.lru.Set(ctx, key, vector, ttl)
	if c.redis != nil {
		return c.redis.Set(ctx, key, vector, ttl)
	}
	return nil
}
