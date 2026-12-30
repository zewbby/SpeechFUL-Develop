// hotrankctl is an explicit operator tool for the Hot Rank v2 PostgreSQL
// layer. It never starts a daemon, never writes Redis, and never migrates or
// resets a schema. Configuration follows the private operator-file pattern of
// ratelimitctl: a small JSON file plus a separate private password file.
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
	DatabaseURL          string          `json:"databaseUrl"`
	DatabasePasswordFile string          `json:"databasePasswordFile"`
	Policy               *hotrank.Policy `json:"policy,omitempty"`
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

func loadOperatorConfig(path string) (*pgxpool.Config, hotrank.Policy, error) {
	policy := hotrank.DefaultPolicy()
	if path == "" {
		return nil, policy, errors.New("private operator configuration required")
	}
	raw, err := privateFile(path, 32768)
	if err != nil {
		return nil, policy, err
	}
	var cfg configuration
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cfg) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, policy, errors.New("invalid private operator configuration")
	}
	if cfg.DatabaseURL == "" || cfg.DatabasePasswordFile == "" {
		return nil, policy, errors.New("invalid private operator configuration")
	}
	if cfg.Policy != nil {
		policy = *cfg.Policy
	}
	if err := policy.Validate(); err != nil {
		return nil, policy, err
	}
	passwordPath := cfg.DatabasePasswordFile
	if !filepath.IsAbs(passwordPath) {
		passwordPath = filepath.Join(filepath.Dir(path), passwordPath)
	}
	password, err := privateFile(passwordPath, 1024)
	if err != nil {
		return nil, policy, err
	}
	dbConfig, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil || dbConfig.ConnConfig.Password != "" {
		return nil, policy, errors.New("database credentials must use a separate private file")
	}
	dbConfig.ConnConfig.Password = strings.TrimSpace(string(password))
	if dbConfig.ConnConfig.Password == "" {
		return nil, policy, errors.New("database credentials unavailable")
	}
	dbConfig.MaxConns = 2
	return dbConfig, policy, nil
}

func connect(ctx context.Context, path string) (*hotrank.Store, hotrank.Policy, *pgxpool.Pool, error) {
	dbConfig, policy, err := loadOperatorConfig(path)
	if err != nil {
		return nil, policy, nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, dbConfig)
	if err != nil {
		return nil, policy, nil, errors.New("database unavailable")
	}
	if err = pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, policy, nil, errors.New("database unavailable")
	}
	store, err := hotrank.NewStore(pool)
	if err != nil {
		pool.Close()
		return nil, policy, nil, err
	}
	return store, policy, pool, nil
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: hotrankctl refresh|inspect|purge [flags]")
	}
	switch args[0] {
	case "refresh":
		return runRefresh(args[1:], stdout, stderr)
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
	store, policy, pool, err := connect(ctx, *configPath)
	if err != nil {
		return err
	}
	defer pool.Close()
	bucketUnix, err := resolveBucket(ctx, store, *bucket)
	if err != nil {
		return err
	}
	result, err := store.Refresh(ctx, bucketUnix, policy)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "version=%s\n", result.Version)
	fmt.Fprintf(stdout, "outcome=%s\n", result.Outcome)
	fmt.Fprintf(stdout, "bucket_unix=%d\n", result.BucketUnix)
	fmt.Fprintf(stdout, "elapsed_ms=%d\n", result.Elapsed.Milliseconds())
	fmt.Fprintf(stdout, "items=%d\n", result.Items)
	printChannelCounts(stdout, result.ChannelCounts)
	return nil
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
	store, policy, pool, err := connect(ctx, *configPath)
	if err != nil {
		return err
	}
	defer pool.Close()
	policyHash := policy.PolicyHash()
	snapshot, err := store.Latest(ctx, policyHash)
	if errors.Is(err, hotrank.ErrNoSnapshot) {
		fmt.Fprintf(stdout, "no snapshot found for policy_hash=%s\n", policyHash)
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
	store, _, pool, err := connect(ctx, *configPath)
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
