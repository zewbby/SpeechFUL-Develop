// hotrankctl is an explicit operator tool for Hot Rank v2. It never starts a
// daemon and never migrates or resets a schema. Configuration follows the
// private operator-file pattern of ratelimitctl: a small JSON file plus
// separate private password files. Redis publication only updates the
// dedicated hot-rank instance and is idempotent.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/hotrank"
)

const commandTimeout = 25 * time.Second

type configuration struct {
	DatabaseURL          string               `json:"databaseUrl"`
	DatabasePasswordFile string               `json:"databasePasswordFile"`
	Policy               *hotrank.Policy      `json:"policy,omitempty"`
	Environment          string               `json:"environment,omitempty"`
	Redis                *hotrank.RedisConfig `json:"redis,omitempty"`
}

type operatorSettings struct {
	dbConfig      *pgxpool.Config
	policy        hotrank.Policy
	redis         *hotrank.RedisConfig
	redisPassword string
}

func privateFile(path string, max int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() < 1 || info.Size() > int64(max) {
		return nil, errors.New("private configuration material unavailable")
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > max {
		return nil, errors.New("private configuration material unavailable")
	}
	return data, nil
}

func resolvePrivatePath(configPath, raw string) string {
	if filepath.IsAbs(raw) {
		return raw
	}
	return filepath.Join(filepath.Dir(configPath), raw)
}

func parseOperatorConfig(path string) (operatorSettings, error) {
	settings := operatorSettings{policy: hotrank.DefaultPolicy()}
	if path == "" {
		return settings, errors.New("private operator configuration required")
	}
	raw, err := privateFile(path, 32768)
	if err != nil {
		return settings, err
	}
	var cfg configuration
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cfg) != nil || decoder.Decode(new(any)) != io.EOF {
		return settings, errors.New("invalid private operator configuration")
	}
	if cfg.DatabaseURL == "" || cfg.DatabasePasswordFile == "" {
		return settings, errors.New("invalid private operator configuration")
	}
	if cfg.Policy != nil {
		settings.policy = *cfg.Policy
	}
	if err := settings.policy.Validate(); err != nil {
		return settings, err
	}
	passwordPath := resolvePrivatePath(path, cfg.DatabasePasswordFile)
	password, err := privateFile(passwordPath, 1024)
	if err != nil {
		return settings, err
	}
	dbConfig, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil || dbConfig.ConnConfig.Password != "" {
		return settings, errors.New("database credentials must use a separate private file")
	}
	dbConfig.ConnConfig.Password = strings.TrimSpace(string(password))
	if dbConfig.ConnConfig.Password == "" {
		return settings, errors.New("database credentials unavailable")
	}
	dbConfig.MaxConns = 2
	settings.dbConfig = dbConfig
	if cfg.Redis != nil {
		if err = cfg.Redis.Validate(cfg.Environment); err != nil {
			return settings, errors.New("invalid hot rank redis configuration")
		}
		redisPassword, readErr := privateFile(resolvePrivatePath(path, cfg.Redis.PasswordFile), 1024)
		if readErr != nil {
			return settings, errors.New("redis credentials unavailable")
		}
		settings.redisPassword = strings.TrimSpace(string(redisPassword))
		if settings.redisPassword == "" {
			return settings, errors.New("redis credentials unavailable")
		}
		redisConfig := *cfg.Redis
		settings.redis = &redisConfig
	}
	return settings, nil
}

// loadOperatorConfig keeps the original three-value helper used by existing
// tests and callers while parsing the optional Redis section.
func loadOperatorConfig(path string) (*pgxpool.Config, hotrank.Policy, error) {
	settings, err := parseOperatorConfig(path)
	if err != nil {
		return nil, hotrank.DefaultPolicy(), err
	}
	return settings.dbConfig, settings.policy, nil
}

func connectPool(ctx context.Context, settings operatorSettings) (*hotrank.Store, *pgxpool.Pool, error) {
	pool, err := pgxpool.NewWithConfig(ctx, settings.dbConfig)
	if err != nil {
		return nil, nil, errors.New("database unavailable")
	}
	if err = pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, nil, errors.New("database unavailable")
	}
	store, err := hotrank.NewStore(pool)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	return store, pool, nil
}

func connectCache(ctx context.Context, settings operatorSettings) (*hotrank.Cache, error) {
	if settings.redis == nil {
		return nil, nil
	}
	cache, err := hotrank.NewCache(*settings.redis, settings.redisPassword)
	if err != nil {
		return nil, errors.New("redis configuration unavailable")
	}
	if err = cache.Probe(ctx); err != nil {
		_ = cache.Close()
		return nil, errors.New("redis unavailable")
	}
	return cache, nil
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: hotrankctl refresh|publish|inspect|purge [flags]")
	}
	switch args[0] {
	case "refresh":
		return runRefresh(args[1:], stdout, stderr)
	case "publish":
		return runPublish(args[1:], stdout, stderr)
	case "inspect":
		return runInspect(args[1:], stdout, stderr)
	case "purge":
		return runPurge(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown hotrankctl command %q", args[0])
	}
}

func runRefresh(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("refresh", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "private operator config JSON")
	bucket := flags.String("bucket", "", "bucket unix seconds or current")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *configPath == "" || *bucket == "" {
		return errors.New("refresh requires --config and --bucket <unix|current>")
	}
	if *bucket != "current" {
		value, err := strconv.ParseInt(*bucket, 10, 64)
		if err != nil || value <= 0 {
			return errors.New("--bucket must be a positive Unix time or current")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	settings, err := parseOperatorConfig(*configPath)
	if err != nil {
		return err
	}
	store, pool, err := connectPool(ctx, settings)
	if err != nil {
		return err
	}
	defer pool.Close()
	bucketUnix, err := resolveBucket(ctx, store, *bucket)
	if err != nil {
		return err
	}
	result, err := store.Refresh(ctx, bucketUnix, settings.policy)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "version=%s\n", result.Version)
	fmt.Fprintf(stdout, "outcome=%s\n", result.Outcome)
	fmt.Fprintf(stdout, "bucket_unix=%d\n", result.BucketUnix)
	fmt.Fprintf(stdout, "elapsed_ms=%d\n", result.Elapsed.Milliseconds())
	fmt.Fprintf(stdout, "items=%d\n", result.Items)
	printChannelCounts(stdout, result.ChannelCounts)
	if settings.redis != nil && (result.Outcome == hotrank.OutcomeCreated || result.Outcome == hotrank.OutcomeExisting) {
		// PG snapshot is already committed; a Redis failure only reports a
		// failed publication and leaves the snapshot for an idempotent retry.
		cache, cacheErr := connectCache(ctx, settings)
		if cacheErr != nil {
			fmt.Fprintln(stdout, "redis_publish=failed")
			return errors.New("redis publish failed")
		}
		defer cache.Close()
		snapshot := hotrank.Snapshot{
			Version: result.Version, BucketUnix: result.BucketUnix,
			BucketAt: time.Unix(result.BucketUnix, 0).UTC(), PolicyHash: result.PolicyHash,
			CandidateLimit: settings.policy.CandidateLimit, State: "READY",
		}
		published, publishErr := publishSnapshot(ctx, store, cache, snapshot)
		if publishErr != nil {
			fmt.Fprintln(stdout, "redis_publish=failed")
			return errors.New("redis publish failed")
		}
		if published {
			fmt.Fprintln(stdout, "redis_publish=published")
		} else {
			fmt.Fprintln(stdout, "redis_publish=skipped")
		}
	}
	return nil
}

func runPublish(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("publish", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "private operator config JSON")
	bucket := flags.String("bucket", "current", "bucket unix seconds or current")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *configPath == "" || *bucket == "" {
		return errors.New("publish requires --config and --bucket current|<unix>")
	}
	if *bucket != "current" {
		value, err := strconv.ParseInt(*bucket, 10, 64)
		if err != nil || value <= 0 {
			return errors.New("--bucket must be a positive Unix time or current")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	settings, err := parseOperatorConfig(*configPath)
	if err != nil {
		return err
	}
	if settings.redis == nil {
		return errors.New("publish requires a redis configuration")
	}
	store, pool, err := connectPool(ctx, settings)
	if err != nil {
		return err
	}
	defer pool.Close()
	cache, err := connectCache(ctx, settings)
	if err != nil {
		return err
	}
	defer cache.Close()
	bucketUnix, err := resolveBucket(ctx, store, *bucket)
	if err != nil {
		return err
	}
	snapshot, err := store.SnapshotAt(ctx, bucketUnix, settings.policy.PolicyHash())
	if errors.Is(err, hotrank.ErrNoSnapshot) {
		return errors.New("no snapshot found for requested bucket and policy")
	}
	if err != nil {
		return errors.New("snapshot lookup failed")
	}
	items, err := store.GetAllItems(ctx, snapshot.Version)
	if err != nil {
		return errors.New("snapshot items unavailable")
	}
	published, err := cache.PublishSnapshot(ctx, snapshot, items)
	if err != nil {
		return errors.New("redis publish failed")
	}
	fmt.Fprintf(stdout, "version=%s\n", snapshot.Version)
	fmt.Fprintf(stdout, "bucket_unix=%d\n", snapshot.BucketUnix)
	fmt.Fprintf(stdout, "items=%d\n", len(items))
	counts := make(map[string]int)
	for _, item := range items {
		counts[item.ChannelID]++
	}
	printChannelCounts(stdout, counts)
	if published {
		fmt.Fprintln(stdout, "redis_publish=published")
	} else {
		fmt.Fprintln(stdout, "redis_publish=skipped")
	}
	return nil
}

func publishSnapshot(ctx context.Context, store *hotrank.Store, cache *hotrank.Cache, snapshot hotrank.Snapshot) (bool, error) {
	items, err := store.GetAllItems(ctx, snapshot.Version)
	if err != nil {
		return false, errors.New("snapshot items unavailable")
	}
	published, err := cache.PublishSnapshot(ctx, snapshot, items)
	if err != nil {
		return false, errors.New("redis publish failed")
	}
	return published, nil
}

func printRedisActive(ctx context.Context, w io.Writer, cache *hotrank.Cache, snapshot *hotrank.Snapshot) {
	if cache == nil {
		return
	}
	active, err := cache.Active(ctx)
	switch {
	case errors.Is(err, hotrank.ErrCacheMiss):
		fmt.Fprintln(w, "redis_active=none")
		fmt.Fprintln(w, "redis_active_matches_latest=false")
		return
	case err != nil:
		fmt.Fprintln(w, "redis_active=invalid")
		fmt.Fprintln(w, "redis_active_matches_latest=false")
		return
	}
	fmt.Fprintf(w, "redis_active_version=%s\n", active.Version)
	fmt.Fprintf(w, "redis_active_bucket_unix=%d\n", active.BucketUnix)
	fmt.Fprintf(w, "redis_active_policy_hash=%s\n", active.PolicyHash)
	matches := snapshot != nil && active.Version == snapshot.Version &&
		active.BucketUnix == snapshot.BucketUnix && active.PolicyHash == snapshot.PolicyHash
	fmt.Fprintf(w, "redis_active_matches_latest=%t\n", matches)
}

func runInspect(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("inspect", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "private operator config JSON")
	limit := flags.Int("limit", 5, "number of all-channel rows to summarize (1..100)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *configPath == "" || *limit < 1 || *limit > 100 {
		return errors.New("inspect requires --config and --limit between 1 and 100")
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	settings, err := parseOperatorConfig(*configPath)
	if err != nil {
		return err
	}
	store, pool, err := connectPool(ctx, settings)
	if err != nil {
		return err
	}
	defer pool.Close()
	cache, err := connectCache(ctx, settings)
	if err != nil {
		return err
	}
	if cache != nil {
		defer cache.Close()
	}
	policyHash := settings.policy.PolicyHash()
	snapshot, err := store.Latest(ctx, policyHash)
	if errors.Is(err, hotrank.ErrNoSnapshot) {
		fmt.Fprintf(stdout, "no snapshot found for policy_hash=%s\n", policyHash)
		printRedisActive(ctx, stdout, cache, nil)
		return nil
	}
	if err != nil {
		return err
	}
	var fresh bool
	if current, bucketErr := store.CurrentBucket(ctx); bucketErr == nil {
		_, validErr := store.LatestValid(ctx, policyHash, current)
		fresh = validErr == nil
	}
	fmt.Fprintf(stdout, "version=%s\n", snapshot.Version)
	fmt.Fprintf(stdout, "bucket_unix=%d\n", snapshot.BucketUnix)
	fmt.Fprintf(stdout, "bucket_at=%s\n", snapshot.BucketAt.Format(time.RFC3339))
	fmt.Fprintf(stdout, "policy_hash=%s\n", snapshot.PolicyHash)
	fmt.Fprintf(stdout, "computed_at=%s\n", snapshot.ComputedAt.Format(time.RFC3339))
	fmt.Fprintf(stdout, "candidate_limit=%d\n", snapshot.CandidateLimit)
	fmt.Fprintf(stdout, "state=%s\n", snapshot.State)
	fmt.Fprintf(stdout, "fresh=%t\n", fresh)
	counts, err := store.ChannelCounts(ctx, snapshot.Version)
	if err != nil {
		return err
	}
	printChannelCounts(stdout, counts)
	items, err := store.GetItems(ctx, snapshot.Version, "all")
	if err != nil {
		return err
	}
	if *limit > len(items) {
		*limit = len(items)
	}
	// Operator output intentionally omits post IDs.
	for _, item := range items[:*limit] {
		fmt.Fprintf(stdout, "top rank=%d score=%s likes=%d favs=%d comments=%d\n",
			item.Rank, item.HotScore, item.LikeCount, item.FavCount, item.CommentCount)
	}
	printRedisActive(ctx, stdout, cache, &snapshot)
	return nil
}

func runPurge(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("purge", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "private operator config JSON")
	beforeHours := flags.Int("before-hours", 24, "delete snapshots older than this many hours")
	batch := flags.Int("batch", hotrank.DefaultCleanupBatch, "deletion batch size (1..1000)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *configPath == "" || *beforeHours <= 0 || *batch < 1 || *batch > 1000 {
		return errors.New("purge requires --config, a positive --before-hours and --batch between 1 and 1000")
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	settings, err := parseOperatorConfig(*configPath)
	if err != nil {
		return err
	}
	store, pool, err := connectPool(ctx, settings)
	if err != nil {
		return err
	}
	defer pool.Close()
	result, err := store.Cleanup(ctx, time.Duration(*beforeHours)*time.Hour, *batch)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "snapshots_deleted=%d\n", result.Snapshots)
	fmt.Fprintf(stdout, "batches=%d\n", result.Batches)
	fmt.Fprintf(stdout, "truncated=%t\n", result.Truncated)
	return nil
}

func resolveBucket(ctx context.Context, store *hotrank.Store, raw string) (int64, error) {
	if raw == "current" {
		return store.CurrentBucket(ctx)
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, errors.New("--bucket must be a positive Unix time or current")
	}
	return value - value%hotrank.BucketSeconds, nil
}

func printChannelCounts(w io.Writer, counts map[string]int) {
	channels := make([]string, 0, len(counts))
	for channel := range counts {
		channels = append(channels, channel)
	}
	sort.Strings(channels)
	for _, channel := range channels {
		fmt.Fprintf(w, "channel %s=%d\n", channel, counts[channel])
	}
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "hotrankctl:", err)
		os.Exit(1)
	}
}
