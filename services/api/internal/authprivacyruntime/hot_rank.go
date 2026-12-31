package authprivacyruntime

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacyhttp"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/hotrank"
)

// HotRankConfig enables the Hot Rank v2 computation/publication worker and
// online read path. Source defaults to off; omitting the object keeps the
// legacy behavior unchanged.
type HotRankConfig struct {
	Source string               `json:"source"`
	Policy *hotrank.Policy      `json:"policy,omitempty"`
	Redis  *hotrank.RedisConfig `json:"redis,omitempty"`
}

func (c Config) hotRankPolicy() hotrank.Policy {
	if c.HotRank != nil && c.HotRank.Policy != nil {
		return *c.HotRank.Policy
	}
	return hotrank.DefaultPolicy()
}

func (c Config) validateHotRank(service authprivacyhttp.Service) error {
	if c.HotRank == nil {
		return nil
	}
	source := c.HotRank.Source
	if source == "" || source == "off" {
		return nil
	}
	if source != authprivacy.HotRankSourcePG && source != authprivacy.HotRankSourceRedis {
		return errors.New("invalid hot rank source")
	}
	if service != authprivacyhttp.CommunityService || c.Posts == nil {
		return errors.New("hot rank requires explicit C posts")
	}
	if err := c.hotRankPolicy().Validate(); err != nil {
		return errors.New("invalid hot rank policy")
	}
	if source == authprivacy.HotRankSourcePG {
		if c.HotRank.Redis != nil {
			return errors.New("hot rank redis configuration requires redis source")
		}
		return nil
	}
	if c.HotRank.Redis == nil {
		return errors.New("hot rank redis source requires redis configuration")
	}
	config := c.HotRank.Redis
	if err := config.Validate(c.Environment); err != nil {
		return errors.New("invalid hot rank redis configuration")
	}
	address, err := netip.ParseAddrPort(config.Address)
	if err != nil {
		return errors.New("invalid hot rank redis configuration")
	}
	// Match the existing rankings isolation rule: a different service Redis
	// must not share the same port on the loopback host.
	same := func(raw string) bool {
		other, err := netip.ParseAddrPort(raw)
		return err == nil && address.Port() == other.Port()
	}
	switch {
	case c.SharedRateLimit != nil && same(c.SharedRateLimit.Policy.Address):
		return errors.New("hot rank must not share the admission Redis")
	case c.Comments != nil && c.Comments.Snapshots != nil && same(c.Comments.Snapshots.Redis.Address):
		return errors.New("hot rank must not share the comment snapshot Redis")
	case c.Rankings != nil && same(c.Rankings.RedisAddress):
		return errors.New("hot rank must not share the rankings Redis")
	case c.SearchRedis != nil && same(c.SearchRedis.Address):
		return errors.New("hot rank must not share the search Redis")
	case c.PostImages != nil && c.PostImages.ThumbnailRedis != nil && same(c.PostImages.ThumbnailRedis.Address):
		return errors.New("hot rank must not share the thumbnail redis")
	}
	if _, err := c.Read(config.PasswordFile, true, 1024); err != nil {
		return errors.New("hot rank redis credentials unavailable")
	}
	return nil
}

// openHotRankRuntime creates the read store on the main runtime pool, a
// separate bounded worker pool, the optional Redis cache (probed before
// startup) and the background worker. Callers own closing the returned cache
// and worker pool before returning from Run.
func (c Config) openHotRankRuntime(ctx context.Context, mainPool *pgxpool.Pool, base *pgxpool.Config) (*hotrank.Store, *hotrank.Cache, *hotrank.Worker, *pgxpool.Pool, error) {
	policy := c.hotRankPolicy()
	readStore, err := hotrank.NewStore(mainPool)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	workerConfig := base.Copy()
	workerConfig.MaxConns = 2
	workerConfig.MinConns = 0
	workerConfig.ConnConfig.RuntimeParams["max_parallel_workers_per_gather"] = "0"
	workerPool, err := pgxpool.NewWithConfig(ctx, workerConfig)
	if err != nil {
		return nil, nil, nil, nil, errors.New("create hot rank worker database pool failed")
	}
	workerStore, err := hotrank.NewStore(workerPool)
	if err != nil {
		workerPool.Close()
		return nil, nil, nil, nil, err
	}
	var cache *hotrank.Cache
	if c.HotRank.Source == authprivacy.HotRankSourceRedis {
		raw, readErr := c.Read(c.HotRank.Redis.PasswordFile, true, 1024)
		password := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		if readErr != nil || password == "" {
			workerPool.Close()
			return nil, nil, nil, nil, errors.New("hot rank redis credentials unavailable")
		}
		cache, err = hotrank.NewCache(*c.HotRank.Redis, password)
		if err != nil {
			workerPool.Close()
			return nil, nil, nil, nil, errors.New("create hot rank redis cache failed")
		}
		if err = cache.Probe(ctx); err != nil {
			_ = cache.Close()
			workerPool.Close()
			return nil, nil, nil, nil, fmt.Errorf("hot rank redis probe failed: %w", err)
		}
	}
	worker, err := hotrank.NewWorker(workerStore, policy)
	if err != nil {
		if cache != nil {
			_ = cache.Close()
		}
		workerPool.Close()
		return nil, nil, nil, nil, err
	}
	if cache != nil {
		worker.Cache = cache
	}
	return readStore, cache, worker, workerPool, nil
}
