package hotrank

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Refresh outcomes reported by Store.Refresh and the worker log.
const (
	OutcomeCreated  = "created"
	OutcomeExisting = "existing"
	OutcomeSkipped  = "skipped"
)

const (
	// DefaultCleanupOlderThan is the retention window for snapshots.
	DefaultCleanupOlderThan = 24 * time.Hour
	// DefaultCleanupBatch is the per-statement deletion batch size.
	DefaultCleanupBatch = 50
	maxCleanupBatches   = 100
	maxCleanupBatch     = 1000
)

var (
	// ErrNoSnapshot reports that no snapshot matched the lookup.
	ErrNoSnapshot = errors.New("hot rank snapshot not found")
	// ErrInvalidArgument reports a malformed bucket, hash, or retention argument.
	ErrInvalidArgument = errors.New("invalid hot rank argument")
)

// Store owns PostgreSQL persistence for Hot Rank v2 snapshots.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore validates the pool and returns a Store.
func NewStore(pool *pgxpool.Pool) (*Store, error) {
	if pool == nil {
		return nil, fmt.Errorf("%w: nil pool", ErrInvalidArgument)
	}
	return &Store{pool: pool}, nil
}

// Snapshot is one immutable snapshot metadata row.
type Snapshot struct {
	Version        string
	BucketUnix     int64
	BucketAt       time.Time
	PolicyHash     string
	Policy         json.RawMessage
	ComputedAt     time.Time
	CandidateLimit int
	State          string
}

// Item is one ranked candidate row.
type Item struct {
	ChannelID    string
	Rank         int
	PostID       string
	HotScore     string
	LikeCount    int
	FavCount     int
	CommentCount int
}

// RefreshResult describes one refresh attempt.
type RefreshResult struct {
	Version        string
	BucketUnix     int64
	PolicyHash     string
	Outcome        string
	ChannelCounts  map[string]int
	Items          int
	Elapsed        time.Duration
	PublishOutcome string
}

// CleanupResult describes one bounded cleanup call.
type CleanupResult struct {
	Snapshots int
	Batches   int
	Truncated bool
}

// Refresh idempotently computes and stores the snapshot for bucketUnix and
// policy. It holds a transaction-scoped advisory lock; a concurrent refresh
// returns OutcomeSkipped, and an existing (bucket_unix, policy_hash) snapshot
// returns OutcomeExisting without recomputing.
func (s *Store) Refresh(ctx context.Context, bucketUnix int64, policy Policy) (result RefreshResult, err error) {
	started := time.Now()
	defer func() { result.Elapsed = time.Since(started) }()
	if bucketUnix <= 0 {
		return result, fmt.Errorf("%w: bucket_unix must be positive", ErrInvalidArgument)
	}
	if err = policy.Validate(); err != nil {
		return result, err
	}
	policyJSON, err := json.Marshal(policy)
	if err != nil {
		return result, fmt.Errorf("encode hot rank policy: %w", err)
	}
	policyHash := policy.PolicyHash()
	if policyHash == "" {
		return result, fmt.Errorf("%w: policy hash unavailable", ErrInvalidPolicy)
	}
	result = RefreshResult{
		Version:    Version(bucketUnix, policyHash),
		BucketUnix: bucketUnix,
		PolicyHash: policyHash,
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return result, fmt.Errorf("begin hot rank refresh: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var locked bool
	if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('c_posts.hot_rank_v2'))`).Scan(&locked); err != nil {
		return result, fmt.Errorf("acquire hot rank lock: %w", err)
	}
	if !locked {
		result.Outcome = OutcomeSkipped
		return result, nil
	}

	var existingVersion string
	err = tx.QueryRow(ctx, `SELECT version FROM c_posts.hot_rank_snapshots WHERE bucket_unix=$1 AND policy_hash=$2`,
		bucketUnix, policyHash).Scan(&existingVersion)
	if err == nil {
		counts, countErr := channelCounts(ctx, tx, existingVersion)
		if countErr != nil {
			return result, countErr
		}
		result.Version = existingVersion
		result.Outcome = OutcomeExisting
		result.ChannelCounts = counts
		result.Items = sumCounts(counts)
		return result, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return result, fmt.Errorf("lookup hot rank snapshot: %w", err)
	}

	items, err := computeItems(ctx, tx, bucketUnix, policy)
	if err != nil {
		return result, err
	}
	if _, err = tx.Exec(ctx, `
INSERT INTO c_posts.hot_rank_snapshots(version,bucket_unix,bucket_at,policy_hash,policy,candidate_limit,state)
VALUES($1,$2,to_timestamp($2::bigint),$3,($4::text)::jsonb,$5,'READY')`,
		result.Version, bucketUnix, policyHash, string(policyJSON), policy.CandidateLimit); err != nil {
		return result, fmt.Errorf("insert hot rank snapshot: %w", err)
	}
	if len(items) > 0 {
		channelIDs := make([]string, len(items))
		ranks := make([]int32, len(items))
		postIDs := make([]string, len(items))
		scores := make([]string, len(items))
		likeCounts := make([]int32, len(items))
		favCounts := make([]int32, len(items))
		commentCounts := make([]int32, len(items))
		counts := make(map[string]int)
		for i, item := range items {
			channelIDs[i] = item.ChannelID
			ranks[i] = int32(item.Rank)
			postIDs[i] = item.PostID
			scores[i] = item.HotScore
			likeCounts[i] = int32(item.LikeCount)
			favCounts[i] = int32(item.FavCount)
			commentCounts[i] = int32(item.CommentCount)
			counts[item.ChannelID]++
		}
		if _, err = tx.Exec(ctx, `
INSERT INTO c_posts.hot_rank_items(version,channel_id,rank,post_id,hot_score,like_count,fav_count,comment_count)
SELECT $1,u.channel_id,u.rank,u.post_id::uuid,u.hot_score::numeric,u.like_count,u.fav_count,u.comment_count
FROM unnest($2::text[],$3::integer[],$4::text[],$5::text[],$6::integer[],$7::integer[],$8::integer[])
    AS u(channel_id,rank,post_id,hot_score,like_count,fav_count,comment_count)`,
			result.Version, channelIDs, ranks, postIDs, scores, likeCounts, favCounts, commentCounts); err != nil {
			return result, fmt.Errorf("insert hot rank items: %w", err)
		}
		result.ChannelCounts = counts
	}
	result.Outcome = OutcomeCreated
	result.Items = len(items)
	if err = tx.Commit(ctx); err != nil {
		return result, fmt.Errorf("commit hot rank refresh: %w", err)
	}
	return result, nil
}

// LatestValid returns the newest snapshot for policyHash no newer than
// bucketUnix and no older than freshnessSeconds (default 900s).
func (s *Store) LatestValid(ctx context.Context, policyHash string, bucketUnix int64, freshnessSeconds ...int64) (Snapshot, error) {
	if policyHash == "" || bucketUnix <= 0 {
		return Snapshot{}, fmt.Errorf("%w: policy_hash and bucket_unix are required", ErrInvalidArgument)
	}
	freshness := DefaultFreshnessSeconds
	if len(freshnessSeconds) > 1 {
		return Snapshot{}, fmt.Errorf("%w: at most one freshness value", ErrInvalidArgument)
	}
	if len(freshnessSeconds) == 1 {
		freshness = freshnessSeconds[0]
	}
	if freshness <= 0 {
		return Snapshot{}, fmt.Errorf("%w: freshnessSeconds must be positive", ErrInvalidArgument)
	}
	row := s.pool.QueryRow(ctx, `
SELECT version,bucket_unix,bucket_at,policy_hash,policy::text,computed_at,candidate_limit,state
FROM c_posts.hot_rank_snapshots
WHERE policy_hash=$1 AND bucket_unix BETWEEN $2::bigint - $3::bigint AND $2::bigint
ORDER BY bucket_unix DESC LIMIT 1`, policyHash, bucketUnix, freshness)
	snapshot, err := scanSnapshot(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrNoSnapshot
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read latest valid hot rank snapshot: %w", err)
	}
	return snapshot, nil
}

// Latest returns the newest snapshot for policyHash regardless of age. It is
// intended for operator inspection; online reads must use LatestValid.
func (s *Store) Latest(ctx context.Context, policyHash string) (Snapshot, error) {
	if policyHash == "" {
		return Snapshot{}, fmt.Errorf("%w: policy_hash is required", ErrInvalidArgument)
	}
	row := s.pool.QueryRow(ctx, `
SELECT version,bucket_unix,bucket_at,policy_hash,policy::text,computed_at,candidate_limit,state
FROM c_posts.hot_rank_snapshots
WHERE policy_hash=$1
ORDER BY bucket_unix DESC LIMIT 1`, policyHash)
	snapshot, err := scanSnapshot(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrNoSnapshot
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read latest hot rank snapshot: %w", err)
	}
	return snapshot, nil
}

// CurrentBucket returns floor(DB now / 300) * 300, the trusted 5-minute bucket.
func (s *Store) CurrentBucket(ctx context.Context) (int64, error) {
	var bucket int64
	if err := s.pool.QueryRow(ctx, `SELECT (floor(extract(epoch FROM now())/300)::bigint * 300)`).Scan(&bucket); err != nil {
		return 0, fmt.Errorf("read database trusted bucket: %w", err)
	}
	return bucket, nil
}

// GetItems returns one channel's ranked items ordered by rank.
func (s *Store) GetItems(ctx context.Context, version, channel string) ([]Item, error) {
	if version == "" || channel == "" {
		return nil, fmt.Errorf("%w: version and channel are required", ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
SELECT channel_id,rank,post_id::text,hot_score::text,like_count,fav_count,comment_count
FROM c_posts.hot_rank_items
WHERE version=$1 AND channel_id=$2
ORDER BY rank`, version, channel)
	if err != nil {
		return nil, fmt.Errorf("read hot rank items: %w", err)
	}
	defer rows.Close()
	return scanItems(rows)
}

// GetAllItems returns every ranked item for version ordered by channel and
// rank. It is used to stage Redis publications from an existing snapshot.
func (s *Store) GetAllItems(ctx context.Context, version string) ([]Item, error) {
	if version == "" {
		return nil, fmt.Errorf("%w: version is required", ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
SELECT channel_id,rank,post_id::text,hot_score::text,like_count,fav_count,comment_count
FROM c_posts.hot_rank_items
WHERE version=$1
ORDER BY channel_id,rank`, version)
	if err != nil {
		return nil, fmt.Errorf("read all hot rank items: %w", err)
	}
	defer rows.Close()
	return scanItems(rows)
}

// GetSnapshot returns one immutable snapshot metadata row by exact version.
func (s *Store) GetSnapshot(ctx context.Context, version string) (Snapshot, error) {
	if version == "" {
		return Snapshot{}, fmt.Errorf("%w: version is required", ErrInvalidArgument)
	}
	snapshot, err := scanSnapshot(s.pool.QueryRow(ctx, `
SELECT version,bucket_unix,bucket_at,policy_hash,policy::text,computed_at,candidate_limit,state
FROM c_posts.hot_rank_snapshots
WHERE version=$1`, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrNoSnapshot
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read hot rank snapshot: %w", err)
	}
	return snapshot, nil
}

// SnapshotAt returns the snapshot for one exact bucket and policy hash.
func (s *Store) SnapshotAt(ctx context.Context, bucketUnix int64, policyHash string) (Snapshot, error) {
	if bucketUnix <= 0 || policyHash == "" {
		return Snapshot{}, fmt.Errorf("%w: bucket_unix and policy_hash are required", ErrInvalidArgument)
	}
	snapshot, err := scanSnapshot(s.pool.QueryRow(ctx, `
SELECT version,bucket_unix,bucket_at,policy_hash,policy::text,computed_at,candidate_limit,state
FROM c_posts.hot_rank_snapshots
WHERE bucket_unix=$1 AND policy_hash=$2`, bucketUnix, policyHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrNoSnapshot
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read hot rank snapshot at bucket: %w", err)
	}
	return snapshot, nil
}

func scanItems(rows pgx.Rows) ([]Item, error) {
	items := make([]Item, 0)
	for rows.Next() {
		var item Item
		if err := rows.Scan(&item.ChannelID, &item.Rank, &item.PostID, &item.HotScore, &item.LikeCount, &item.FavCount, &item.CommentCount); err != nil {
			return nil, fmt.Errorf("scan hot rank item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hot rank items: %w", err)
	}
	return items, nil
}

// ChannelCounts returns item counts per channel for a snapshot.
func (s *Store) ChannelCounts(ctx context.Context, version string) (map[string]int, error) {
	if version == "" {
		return nil, fmt.Errorf("%w: version is required", ErrInvalidArgument)
	}
	return channelCounts(ctx, s.pool, version)
}

// Cleanup deletes snapshots with bucket_at before now()-olderThan in bounded
// batches, relying on the snapshot FK to cascade items.
func (s *Store) Cleanup(ctx context.Context, olderThan time.Duration, batch int) (CleanupResult, error) {
	if olderThan < 0 {
		return CleanupResult{}, fmt.Errorf("%w: olderThan must not be negative", ErrInvalidArgument)
	}
	if batch < 1 || batch > maxCleanupBatch {
		return CleanupResult{}, fmt.Errorf("%w: batch must be between 1 and %d", ErrInvalidArgument, maxCleanupBatch)
	}
	var result CleanupResult
	for i := 0; i < maxCleanupBatches; i++ {
		tag, err := s.pool.Exec(ctx, `
DELETE FROM c_posts.hot_rank_snapshots
WHERE version IN (
    SELECT version FROM c_posts.hot_rank_snapshots
    WHERE bucket_at < now() - make_interval(secs => $1::double precision)
    ORDER BY bucket_at, version
    LIMIT $2::integer
)`, olderThan.Seconds(), batch)
		if err != nil {
			return result, fmt.Errorf("cleanup hot rank snapshots: %w", err)
		}
		deleted := int(tag.RowsAffected())
		if deleted == 0 {
			return result, nil
		}
		result.Snapshots += deleted
		result.Batches++
		if deleted < batch {
			return result, nil
		}
		if i == maxCleanupBatches-1 {
			result.Truncated = true
		}
	}
	return result, nil
}

func computeItems(ctx context.Context, tx pgx.Tx, bucketUnix int64, policy Policy) ([]Item, error) {
	rows, err := tx.Query(ctx, scoreSQL,
		bucketUnix,
		policy.WindowHours,
		policy.HalfLifeHours,
		policy.NewAccountDays,
		strconv.FormatFloat(policy.NewAccountWeight, 'f', -1, 64),
		policy.Compression,
		policy.SmoothingK,
		policy.Like,
		policy.Favorite,
		policy.Discussion,
		policy.CandidateLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("compute hot rank scores: %w", err)
	}
	defer rows.Close()
	items := make([]Item, 0)
	for rows.Next() {
		var item Item
		if err = rows.Scan(&item.ChannelID, &item.Rank, &item.PostID, &item.HotScore,
			&item.LikeCount, &item.FavCount, &item.CommentCount); err != nil {
			return nil, fmt.Errorf("scan hot rank score: %w", err)
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hot rank scores: %w", err)
	}
	return items, nil
}

func channelCounts(ctx context.Context, query interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, version string) (map[string]int, error) {
	rows, err := query.Query(ctx, `
SELECT channel_id,count(*)::integer
FROM c_posts.hot_rank_items
WHERE version=$1
GROUP BY channel_id`, version)
	if err != nil {
		return nil, fmt.Errorf("read hot rank channel counts: %w", err)
	}
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var channel string
		var count int
		if err = rows.Scan(&channel, &count); err != nil {
			return nil, fmt.Errorf("scan hot rank channel count: %w", err)
		}
		counts[channel] = count
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hot rank channel counts: %w", err)
	}
	return counts, nil
}

func scanSnapshot(row pgx.Row) (Snapshot, error) {
	var snapshot Snapshot
	var policy string
	if err := row.Scan(&snapshot.Version, &snapshot.BucketUnix, &snapshot.BucketAt,
		&snapshot.PolicyHash, &policy, &snapshot.ComputedAt, &snapshot.CandidateLimit, &snapshot.State); err != nil {
		return Snapshot{}, err
	}
	snapshot.BucketAt = snapshot.BucketAt.UTC()
	snapshot.ComputedAt = snapshot.ComputedAt.UTC()
	snapshot.Policy = json.RawMessage(append([]byte(nil), policy...))
	return snapshot, nil
}

func sumCounts(counts map[string]int) int {
	total := 0
	for _, count := range counts {
		total += count
	}
	return total
}
