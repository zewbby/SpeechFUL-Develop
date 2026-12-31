package hotrank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Redis layout constants. The namespace is always
// "hnuhole:hot-rank:v2:<environment>:"; ZSET keys append "<version>:<channel>"
// and the active pointer is "<namespace>active".
const (
	RedisNamespacePrefix   = "hnuhole:hot-rank:v2:"
	RedisActiveTTLSeconds  = 1800
	RedisZSetTTLSeconds    = 2100
	redisActiveName        = "active"
	redisMaxActiveBytes    = 8192
	redisStageBatch        = 100
	redisProbeTimeout      = 2 * time.Second
	redisMinDeadlineMillis = 10
	redisMaxDeadlineMillis = 1000
	redisMinPoolSize       = 1
	redisMaxPoolSize       = 64
)

var (
	// ErrInvalidRedisConfig marks malformed or unsafe Redis configuration.
	ErrInvalidRedisConfig = errors.New("invalid hot rank redis configuration")
	// ErrCacheMiss means the active snapshot pointer does not exist.
	ErrCacheMiss = errors.New("hot rank active snapshot missing")
	// ErrCacheStale means the snapshot is outside the accepted freshness window
	// or belongs to another policy.
	ErrCacheStale = errors.New("hot rank snapshot stale")
	// ErrCacheCorrupt means metadata or candidate rows failed integrity checks.
	ErrCacheCorrupt = errors.New("hot rank snapshot corrupt")
	// ErrCacheUnavailable means Redis could not be reached or failed a command.
	ErrCacheUnavailable = errors.New("hot rank redis unavailable")
)

var (
	hotRankNamespacePattern = regexp.MustCompile(`^hnuhole:hot-rank:v2:[a-z][a-z0-9_-]{0,47}:$`)
	hotRankVersionPattern   = regexp.MustCompile(`^[0-9]{12}:[0-9a-f]{8}$`)
)

// RedisConfig is the complete Redis publication and read configuration. The
// password itself is never part of JSON or logs; PasswordFile names a
// separately permissioned file read at runtime.
type RedisConfig struct {
	Address              string `json:"address"`
	Username             string `json:"username"`
	PasswordFile         string `json:"passwordFile"`
	Namespace            string `json:"namespace"`
	DeadlineMilliseconds int    `json:"deadlineMilliseconds"`
	PoolSize             int    `json:"poolSize"`
}

// Validate checks loopback binding, strict namespace shape and bounded runtime
// resources. A non-empty environment additionally requires the exact
// environment-bound namespace.
func (c RedisConfig) Validate(environment string) error {
	if environment != "" {
		if len(environment) > 48 || strings.ContainsAny(environment, ": \t\r\n") {
			return fmt.Errorf("%w: invalid environment", ErrInvalidRedisConfig)
		}
		want := RedisNamespacePrefix + environment + ":"
		if c.Namespace != want {
			return fmt.Errorf("%w: namespace must be %q", ErrInvalidRedisConfig, want)
		}
	} else if !hotRankNamespacePattern.MatchString(c.Namespace) {
		return fmt.Errorf("%w: namespace must match %s<environment>:", ErrInvalidRedisConfig, RedisNamespacePrefix)
	}
	address, err := netip.ParseAddrPort(c.Address)
	if err != nil || strings.ContainsAny(c.Address, " \t\r\n") || address.Port() == 0 {
		return fmt.Errorf("%w: address must be a literal loopback address with port", ErrInvalidRedisConfig)
	}
	addr := address.Addr()
	if !addr.IsLoopback() || (addr != netip.MustParseAddr("127.0.0.1") && addr != netip.MustParseAddr("::1")) {
		return fmt.Errorf("%w: address must be 127.0.0.1 or ::1", ErrInvalidRedisConfig)
	}
	if c.Username == "" || len(c.Username) > 128 || strings.ContainsAny(c.Username, " \t\r\n:") {
		return fmt.Errorf("%w: username is required", ErrInvalidRedisConfig)
	}
	if c.PasswordFile == "" {
		return fmt.Errorf("%w: passwordFile is required", ErrInvalidRedisConfig)
	}
	if c.DeadlineMilliseconds < redisMinDeadlineMillis || c.DeadlineMilliseconds > redisMaxDeadlineMillis {
		return fmt.Errorf("%w: deadlineMilliseconds must be between %d and %d", ErrInvalidRedisConfig, redisMinDeadlineMillis, redisMaxDeadlineMillis)
	}
	if c.PoolSize < redisMinPoolSize || c.PoolSize > redisMaxPoolSize {
		return fmt.Errorf("%w: poolSize must be between %d and %d", ErrInvalidRedisConfig, redisMinPoolSize, redisMaxPoolSize)
	}
	return nil
}

// ActiveChannel is one channel candidate count in the active pointer JSON.
type ActiveChannel struct {
	ID    string `json:"id"`
	Count int    `json:"count"`
}

// Active is the JSON value stored at "<namespace>active". Field order and
// snake_case names are part of the Redis contract.
type Active struct {
	Version    string          `json:"version"`
	BucketUnix int64           `json:"bucket_unix"`
	BucketAt   string          `json:"bucket_at"`
	PolicyHash string          `json:"policy_hash"`
	Channels   []ActiveChannel `json:"channels"`
	Total      int             `json:"total"`
}

// Candidate is one ranked candidate returned from a channel ZSET.
type Candidate struct {
	Rank   int
	PostID string
}

// Cache owns the dedicated Hot Rank Redis instance. It never authorizes a
// result: callers must still run the final PostgreSQL authorization Gate.
type Cache struct {
	client    *redis.Client
	namespace string
}

// NewCache validates config, opens a bounded client and returns a Cache.
// Password is supplied separately so it never enters JSON or logs.
func NewCache(config RedisConfig, password string) (*Cache, error) {
	if err := config.Validate(""); err != nil {
		return nil, err
	}
	if strings.TrimSpace(password) == "" {
		return nil, fmt.Errorf("%w: password is required", ErrInvalidRedisConfig)
	}
	deadline := time.Duration(config.DeadlineMilliseconds) * time.Millisecond
	client := redis.NewClient(&redis.Options{
		Addr:                  config.Address,
		Username:              config.Username,
		Password:              password,
		PoolSize:              config.PoolSize,
		MaxRetries:            -1,
		DisableIdentity:       true,
		ContextTimeoutEnabled: true,
		DialTimeout:           deadline,
		ReadTimeout:           deadline,
		WriteTimeout:          deadline,
		PoolTimeout:           deadline,
	})
	return &Cache{client: client, namespace: config.Namespace}, nil
}

// Close releases the Redis client.
func (c *Cache) Close() error {
	if c == nil || c.client == nil {
		return nil
	}
	return c.client.Close()
}

// Probe fails closed unless the configured endpoint answers PING, TIME and a
// harmless Lua script. Startup uses this before serving or starting workers.
func (c *Cache) Probe(ctx context.Context) error {
	if c == nil || c.client == nil {
		return errors.New("hot rank redis cache unavailable")
	}
	probeCtx, cancel := context.WithTimeout(ctx, redisProbeTimeout)
	defer cancel()
	if err := c.client.Ping(probeCtx).Err(); err != nil {
		return fmt.Errorf("hot rank redis ping failed: %w", err)
	}
	if _, err := c.client.Do(probeCtx, "TIME").Result(); err != nil {
		return fmt.Errorf("hot rank redis time failed: %w", err)
	}
	if err := c.client.Eval(probeCtx, "return 1", nil).Err(); err != nil {
		return fmt.Errorf("hot rank redis script failed: %w", err)
	}
	return nil
}

func (c *Cache) activeKey() string {
	return c.namespace + redisActiveName
}

func (c *Cache) zsetKey(version, channel string) (string, error) {
	if !validHotRankVersion(version) || !validHotRankChannel(channel) {
		return "", fmt.Errorf("%w: invalid hot rank key component", ErrInvalidArgument)
	}
	return c.namespace + version + ":" + channel, nil
}

func validHotRankVersion(version string) bool {
	return hotRankVersionPattern.MatchString(version) && version[:12] != "000000000000"
}

func validHotRankChannel(channel string) bool {
	if channel == "all" {
		return true
	}
	return validHotRankPostID(channel)
}

func validHotRankPostID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func validPolicyHash(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		ch := hash[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return false
		}
	}
	return true
}

func validateActive(active Active) error {
	if active.BucketUnix <= 0 || active.BucketUnix%BucketSeconds != 0 {
		return fmt.Errorf("%w: invalid bucket_unix", ErrCacheCorrupt)
	}
	if !validPolicyHash(active.PolicyHash) {
		return fmt.Errorf("%w: invalid policy_hash", ErrCacheCorrupt)
	}
	if active.Version != Version(active.BucketUnix, active.PolicyHash) || !validHotRankVersion(active.Version) {
		return fmt.Errorf("%w: version does not match bucket and policy", ErrCacheCorrupt)
	}
	if active.BucketAt != time.Unix(active.BucketUnix, 0).UTC().Format(time.RFC3339) {
		return fmt.Errorf("%w: bucket_at does not match bucket_unix", ErrCacheCorrupt)
	}
	seen := make(map[string]bool, len(active.Channels))
	total := 0
	for _, channel := range active.Channels {
		if !validHotRankChannel(channel.ID) || seen[channel.ID] || channel.Count < 0 || channel.Count > MaxCandidateLimit {
			return fmt.Errorf("%w: invalid channel count", ErrCacheCorrupt)
		}
		seen[channel.ID] = true
		total += channel.Count
	}
	if active.Total != total {
		return fmt.Errorf("%w: total does not match channel counts", ErrCacheCorrupt)
	}
	return nil
}

// ValidateFor checks structure, policy binding and the inclusive freshness
// window: bucket_unix <= asOfUnix && asOfUnix-bucket_unix <= maxAgeSeconds.
func (a Active) ValidateFor(policyHash string, asOfUnix, maxAgeSeconds int64) error {
	if err := validateActive(a); err != nil {
		return err
	}
	if !validPolicyHash(policyHash) || a.PolicyHash != policyHash {
		return fmt.Errorf("%w: policy_hash mismatch", ErrCacheStale)
	}
	if asOfUnix <= 0 || maxAgeSeconds <= 0 {
		return fmt.Errorf("%w: invalid as-of window", ErrCacheStale)
	}
	if a.BucketUnix > asOfUnix {
		return fmt.Errorf("%w: snapshot bucket is in the future", ErrCacheStale)
	}
	if asOfUnix-a.BucketUnix > maxAgeSeconds {
		return fmt.Errorf("%w: snapshot is older than %d seconds", ErrCacheStale, maxAgeSeconds)
	}
	return nil
}

// BuildActive creates the active pointer payload from PG snapshot metadata and
// per-channel counts. Zero counts are omitted; channels are sorted by ID.
func BuildActive(snapshot Snapshot, counts map[string]int) (Active, error) {
	if snapshot.BucketUnix <= 0 || snapshot.BucketUnix%BucketSeconds != 0 {
		return Active{}, fmt.Errorf("%w: invalid snapshot bucket", ErrInvalidArgument)
	}
	if !validPolicyHash(snapshot.PolicyHash) {
		return Active{}, fmt.Errorf("%w: invalid snapshot policy hash", ErrInvalidArgument)
	}
	if snapshot.Version != Version(snapshot.BucketUnix, snapshot.PolicyHash) {
		return Active{}, fmt.Errorf("%w: snapshot version mismatch", ErrInvalidArgument)
	}
	channels := make([]ActiveChannel, 0, len(counts))
	total := 0
	for channel, count := range counts {
		if !validHotRankChannel(channel) || count < 0 || count > MaxCandidateLimit {
			return Active{}, fmt.Errorf("%w: invalid channel count", ErrInvalidArgument)
		}
		if count == 0 {
			continue
		}
		channels = append(channels, ActiveChannel{ID: channel, Count: count})
		total += count
	}
	sort.Slice(channels, func(i, j int) bool { return channels[i].ID < channels[j].ID })
	active := Active{
		Version:    snapshot.Version,
		BucketUnix: snapshot.BucketUnix,
		BucketAt:   time.Unix(snapshot.BucketUnix, 0).UTC().Format(time.RFC3339),
		PolicyHash: snapshot.PolicyHash,
		Channels:   channels,
		Total:      total,
	}
	if err := validateActive(active); err != nil {
		return Active{}, err
	}
	return active, nil
}

// Active reads and validates the active pointer structure without applying a
// policy or freshness window.
func (c *Cache) Active(ctx context.Context) (Active, error) {
	if c == nil || c.client == nil {
		return Active{}, ErrCacheUnavailable
	}
	raw, err := c.client.Get(ctx, c.activeKey()).Bytes()
	if errors.Is(err, redis.Nil) {
		return Active{}, ErrCacheMiss
	}
	if err != nil {
		return Active{}, fmt.Errorf("%w: %w", ErrCacheUnavailable, err)
	}
	if len(raw) == 0 || len(raw) > redisMaxActiveBytes {
		return Active{}, fmt.Errorf("%w: invalid active size", ErrCacheCorrupt)
	}
	var active Active
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&active); err != nil {
		return Active{}, fmt.Errorf("%w: invalid active json", ErrCacheCorrupt)
	}
	if err = decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return Active{}, fmt.Errorf("%w: trailing active json", ErrCacheCorrupt)
	}
	if err = validateActive(active); err != nil {
		return Active{}, err
	}
	return active, nil
}

// Stage writes one channel's ranked candidates and refreshes the ZSET TTL in a
// single transaction pipeline. Batches are bounded to 100 members.
func (c *Cache) Stage(ctx context.Context, version, channel string, items []Item) error {
	if c == nil || c.client == nil {
		return ErrCacheUnavailable
	}
	key, err := c.zsetKey(version, channel)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) > MaxCandidateLimit {
		return fmt.Errorf("%w: too many hot rank items", ErrInvalidArgument)
	}
	ordered := make([]Item, len(items))
	copy(ordered, items)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Rank < ordered[j].Rank })
	seenPostIDs := make(map[string]bool, len(ordered))
	seenRanks := make(map[int]bool, len(ordered))
	for i, item := range ordered {
		if item.Rank < 1 || item.Rank > len(ordered) || seenRanks[item.Rank] || !validHotRankPostID(item.PostID) || seenPostIDs[item.PostID] {
			return fmt.Errorf("%w: invalid hot rank item", ErrInvalidArgument)
		}
		seenRanks[item.Rank] = true
		seenPostIDs[item.PostID] = true
		if item.Rank != i+1 {
			return fmt.Errorf("%w: hot rank ranks must be contiguous from 1", ErrInvalidArgument)
		}
	}
	chunks := make([][]Item, 0, (len(ordered)+redisStageBatch-1)/redisStageBatch)
	for start := 0; start < len(ordered); start += redisStageBatch {
		end := min(start+redisStageBatch, len(ordered))
		chunks = append(chunks, ordered[start:end])
	}
	_, err = c.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, chunk := range chunks {
			members := make([]redis.Z, len(chunk))
			for i, item := range chunk {
				members[i] = redis.Z{Score: float64(item.Rank), Member: item.PostID}
			}
			pipe.ZAdd(ctx, key, members...)
		}
		pipe.Expire(ctx, key, time.Duration(RedisZSetTTLSeconds)*time.Second)
		return nil
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCacheUnavailable, err)
	}
	return nil
}

var hotRankPublishScript = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if raw then
  local ok, old = pcall(cjson.decode, raw)
  if ok and type(old)=='table' then
    local ob = tonumber(old.bucket_unix) or 0
    local nb = tonumber(ARGV[1])
    if ob > nb then return 0 end
    if ob == nb and old.policy_hash == ARGV[2] then return 0 end
  end
end
redis.call('SET', KEYS[1], ARGV[3], 'EX', tonumber(ARGV[4]))
return 1
`)

// Publish atomically switches the active pointer when the new snapshot is not
// older than the stored one. It returns false when an identical bucket/policy
// pointer already exists and true when the pointer was written.
func (c *Cache) Publish(ctx context.Context, active Active) (bool, error) {
	if c == nil || c.client == nil {
		return false, ErrCacheUnavailable
	}
	if err := validateActive(active); err != nil {
		return false, err
	}
	encoded, err := json.Marshal(active)
	if err != nil {
		return false, fmt.Errorf("encode hot rank active snapshot: %w", err)
	}
	result, err := hotRankPublishScript.Run(ctx, c.client, []string{c.activeKey()},
		active.BucketUnix, active.PolicyHash, string(encoded), RedisActiveTTLSeconds).Int64()
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrCacheUnavailable, err)
	}
	switch result {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("%w: unexpected publish result %d", ErrCacheCorrupt, result)
	}
}

// Candidates reads one channel's complete ranked candidate list and verifies
// count, scores and canonical post IDs. A channel absent from active metadata
// has zero candidates.
func (c *Cache) Candidates(ctx context.Context, active Active, channel string) ([]Candidate, error) {
	if c == nil || c.client == nil {
		return nil, ErrCacheUnavailable
	}
	if !validHotRankChannel(channel) {
		return nil, fmt.Errorf("%w: invalid channel", ErrInvalidArgument)
	}
	if err := validateActive(active); err != nil {
		return nil, err
	}
	count := 0
	for _, entry := range active.Channels {
		if entry.ID == channel {
			count = entry.Count
			break
		}
	}
	if count == 0 {
		return []Candidate{}, nil
	}
	key, err := c.zsetKey(active.Version, channel)
	if err != nil {
		return nil, err
	}
	rows, err := c.client.ZRangeWithScores(ctx, key, 0, int64(count)-1).Result()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCacheUnavailable, err)
	}
	return validateCandidateRows(count, rows)
}

func validateCandidateRows(count int, rows []redis.Z) ([]Candidate, error) {
	if count < 0 || count > MaxCandidateLimit || len(rows) != count {
		return nil, fmt.Errorf("%w: candidate count mismatch", ErrCacheCorrupt)
	}
	candidates := make([]Candidate, len(rows))
	seen := make(map[string]bool, len(rows))
	for i, row := range rows {
		member, ok := row.Member.(string)
		if !ok || !validHotRankPostID(member) || seen[member] || row.Score != float64(i+1) {
			return nil, fmt.Errorf("%w: invalid candidate order", ErrCacheCorrupt)
		}
		seen[member] = true
		candidates[i] = Candidate{Rank: i + 1, PostID: member}
	}
	return candidates, nil
}

// Read loads the active pointer for policyHash at asOfUnix, enforces the
// freshness window and returns validated candidates for channel.
func (c *Cache) Read(ctx context.Context, policyHash string, asOfUnix int64, channel string) (Active, []Candidate, error) {
	return c.ReadWithin(ctx, policyHash, asOfUnix, channel, DefaultFreshnessSeconds)
}

// ReadWithin is Read with an explicit inclusive max age in seconds. Cursor
// pagination uses 1800; first pages use 900.
func (c *Cache) ReadWithin(ctx context.Context, policyHash string, asOfUnix int64, channel string, maxAgeSeconds int64) (Active, []Candidate, error) {
	active, err := c.Active(ctx)
	if err != nil {
		return Active{}, nil, err
	}
	if err = active.ValidateFor(policyHash, asOfUnix, maxAgeSeconds); err != nil {
		return active, nil, err
	}
	candidates, err := c.Candidates(ctx, active, channel)
	if err != nil {
		return active, nil, err
	}
	return active, candidates, nil
}

// PublishSnapshot stages every channel present in items (sorted by channel ID)
// and only then switches the active pointer. Re-publishing an identical
// bucket/policy is idempotent and returns false.
func (c *Cache) PublishSnapshot(ctx context.Context, snapshot Snapshot, items []Item) (bool, error) {
	if c == nil || c.client == nil {
		return false, ErrCacheUnavailable
	}
	if snapshot.BucketUnix <= 0 || snapshot.BucketUnix%BucketSeconds != 0 ||
		!validPolicyHash(snapshot.PolicyHash) ||
		snapshot.Version != Version(snapshot.BucketUnix, snapshot.PolicyHash) {
		return false, fmt.Errorf("%w: invalid snapshot metadata", ErrInvalidArgument)
	}
	grouped := make(map[string][]Item)
	seenByChannel := make(map[string]map[string]bool)
	for _, item := range items {
		if !validHotRankChannel(item.ChannelID) || item.Rank < 1 || item.Rank > MaxCandidateLimit || !validHotRankPostID(item.PostID) {
			return false, fmt.Errorf("%w: invalid snapshot item", ErrInvalidArgument)
		}
		if seenByChannel[item.ChannelID] == nil {
			seenByChannel[item.ChannelID] = make(map[string]bool)
		}
		if seenByChannel[item.ChannelID][item.PostID] {
			return false, fmt.Errorf("%w: duplicate snapshot item", ErrInvalidArgument)
		}
		seenByChannel[item.ChannelID][item.PostID] = true
		grouped[item.ChannelID] = append(grouped[item.ChannelID], item)
	}
	channels := make([]string, 0, len(grouped))
	for channel := range grouped {
		channels = append(channels, channel)
	}
	sort.Strings(channels)
	counts := make(map[string]int, len(channels))
	for _, channel := range channels {
		group := grouped[channel]
		if len(group) > MaxCandidateLimit {
			return false, fmt.Errorf("%w: too many snapshot items", ErrInvalidArgument)
		}
		if snapshot.CandidateLimit > 0 && len(group) > snapshot.CandidateLimit {
			return false, fmt.Errorf("%w: snapshot exceeds candidate limit", ErrInvalidArgument)
		}
		if err := c.Stage(ctx, snapshot.Version, channel, group); err != nil {
			return false, err
		}
		counts[channel] = len(group)
	}
	active, err := BuildActive(snapshot, counts)
	if err != nil {
		return false, err
	}
	return c.Publish(ctx, active)
}
