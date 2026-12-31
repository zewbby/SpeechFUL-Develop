package authprivacy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/hotrank"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

const (
	HotRankSourcePG    = "pg"
	HotRankSourceRedis = "redis"

	hotRankDefaultLimit     = 20
	hotRankMaxLimit         = 50
	hotRankCursorMaxAge     = int64(1800)
	hotRankCursorMaxEncoded = 256
	hotRankProjectionLimit  = hotrank.MaxCandidateLimit
)

// HotRankQuery is the private online read request. Channel defaults to "all"
// and Limit defaults to 20 when zero.
type HotRankQuery struct {
	Channel string
	Limit   int
	Cursor  string
}

// HotRankItem is one authorized public row. Rank is the immutable snapshot
// rank; filtered candidates leave gaps rather than renumbering.
type HotRankItem struct {
	Rank   int    `json:"rank"`
	PostID string `json:"postId"`
	Title  string `json:"title"`
	Views  int64  `json:"views"`
}

// HotRankPage is the public response DTO. No score, policy or formula field
// is exposed.
type HotRankPage struct {
	Version    string        `json:"version"`
	BucketAt   string        `json:"bucketAt"`
	ChannelID  string        `json:"channelId"`
	Items      []HotRankItem `json:"items"`
	NextCursor *string       `json:"nextCursor"`
}

// HotRankCache is the Redis candidate source used only before the final
// authorization transaction. *hotrank.Cache implements it.
type HotRankCache interface {
	Read(ctx context.Context, policyHash string, asOfUnix int64, channel string) (hotrank.Active, []hotrank.Candidate, error)
	Active(ctx context.Context) (hotrank.Active, error)
	Candidates(ctx context.Context, active hotrank.Active, channel string) ([]hotrank.Candidate, error)
}

// HotRankConfig installs the online read dependencies. Source is "pg" or
// "redis"; Cache is required only for "redis".
type HotRankConfig struct {
	Source string
	Store  *hotrank.Store
	Cache  HotRankCache
	Policy hotrank.Policy
}

type hotRankServices struct {
	source     string
	store      *hotrank.Store
	cache      HotRankCache
	policy     hotrank.Policy
	policyHash string
}

type hotRankCursor struct {
	Version  string `json:"version"`
	LastRank int    `json:"last_rank"`
}

var errHotRankCursorInvalid = errors.New("invalid hot rank cursor")

// WithHotRank validates the schema/runtime grants and returns a Community
// clone with online Hot Rank reads enabled. It never starts a worker.
func (c *Community) WithHotRank(ctx context.Context, config HotRankConfig) (*Community, error) {
	if c == nil || !c.PostsEnabled() || config.Store == nil {
		return nil, errors.New("hot rank requires posts and a PostgreSQL store")
	}
	if config.Source != HotRankSourcePG && config.Source != HotRankSourceRedis {
		return nil, errors.New("invalid hot rank source")
	}
	if config.Source == HotRankSourceRedis && config.Cache == nil {
		return nil, errors.New("hot rank redis source requires a cache")
	}
	if err := config.Policy.Validate(); err != nil {
		return nil, err
	}
	policyHash := config.Policy.PolicyHash()
	if policyHash == "" {
		return nil, errors.New("hot rank policy hash unavailable")
	}
	var ready bool
	if err := c.pool.QueryRow(ctx, `
SELECT to_regclass('c_posts.hot_rank_snapshots') IS NOT NULL
   AND to_regclass('c_posts.hot_rank_items') IS NOT NULL
   AND has_table_privilege('c_posts.hot_rank_snapshots','SELECT')
   AND has_table_privilege('c_posts.hot_rank_items','SELECT')`).Scan(&ready); err != nil || !ready {
		return nil, errors.New("hot rank schema or runtime grants are unavailable")
	}
	clone := *c
	clone.hotRank = &hotRankServices{
		source:     config.Source,
		store:      config.Store,
		cache:      config.Cache,
		policy:     config.Policy,
		policyHash: policyHash,
	}
	return &clone, nil
}

func hotRankUnavailable() error {
	return &PostError{Code: "HOT_RANK_UNAVAILABLE", Status: 503, RetryAfter: 5}
}

func hotRankBadRequest() error {
	return &PostError{Code: "HOT_RANK_BAD_REQUEST", Status: 400}
}

func hotRankCursorInvalid() error {
	return &PostError{Code: "HOT_RANK_CURSOR_INVALID", Status: 400}
}

func validHotRankChannel(channel string) bool {
	if channel == "all" {
		return true
	}
	_, err := posts.ParseResourceID(channel)
	return err == nil
}

func encodeHotRankCursor(version string, lastRank int) string {
	data, _ := json.Marshal(hotRankCursor{Version: version, LastRank: lastRank})
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeHotRankCursor(raw, policyHash string) (hotRankCursor, error) {
	var cursor hotRankCursor
	if len(raw) < 1 || len(raw) > hotRankCursorMaxEncoded {
		return cursor, errHotRankCursorInvalid
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(decoded) == 0 || len(decoded) > 128 ||
		base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return cursor, errHotRankCursorInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&cursor); err != nil || decoder.Decode(new(any)) != io.EOF {
		return cursor, errHotRankCursorInvalid
	}
	if len(cursor.Version) != 21 || cursor.Version[12] != ':' ||
		cursor.LastRank < 1 || cursor.LastRank > hotRankProjectionLimit {
		return cursor, errHotRankCursorInvalid
	}
	bucketUnix, err := strconv.ParseInt(cursor.Version[:12], 10, 64)
	if err != nil || bucketUnix <= 0 || hotrank.Version(bucketUnix, policyHash) != cursor.Version {
		return cursor, errHotRankCursorInvalid
	}
	return cursor, nil
}

func hotRankCursorBucket(version string) int64 {
	value, _ := strconv.ParseInt(version[:12], 10, 64)
	return value
}

// HotRankCursorMatches reports whether an encoded cursor is canonical and
// binds exactly version and lastRank. It is used by strict response validation.
func HotRankCursorMatches(raw, version string, lastRank int) bool {
	if len(raw) < 1 || len(raw) > hotRankCursorMaxEncoded {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(decoded) == 0 || len(decoded) > 128 ||
		base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return false
	}
	var cursor hotRankCursor
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&cursor); err != nil || decoder.Decode(new(any)) != io.EOF {
		return false
	}
	return cursor.Version == version && cursor.LastRank == lastRank
}

// ReadHotRank reads one authorized Hot Rank page. Redis (or the PostgreSQL
// fallback) supplies only private candidate IDs before the final Gate
// transaction. Visibility, blocking, moderation and body-erasure filters and
// backfill all execute inside that final PostgreSQL transaction; Redis is
// never called while it is open.
func (c *Community) ReadHotRank(ctx context.Context, bearer [32]byte, query HotRankQuery) (PostResponse, error) {
	if c == nil || c.hotRank == nil || !c.PostsEnabled() {
		return PostResponse{}, hotRankUnavailable()
	}
	channel := query.Channel
	if channel == "" {
		channel = "all"
	}
	if !validHotRankChannel(channel) {
		return PostResponse{}, hotRankBadRequest()
	}
	limit := query.Limit
	if limit == 0 {
		limit = hotRankDefaultLimit
	}
	if limit < 1 || limit > hotRankMaxLimit {
		return PostResponse{}, hotRankBadRequest()
	}
	var cursor *hotRankCursor
	if query.Cursor != "" {
		parsed, err := decodeHotRankCursor(query.Cursor, c.hotRank.policyHash)
		if err != nil {
			return PostResponse{}, hotRankCursorInvalid()
		}
		cursor = &parsed
	}

	token := sha256.Sum256(bearer[:])
	var account uuid.UUID
	var generation int64
	var decision AuthorizationDecision
	err := c.pool.QueryRow(ctx, `
SELECT s.account_id,s.session_generation,g.authorization_generation,g.trusted_high_watermark
FROM c_auth.sessions s CROSS JOIN c_auth.authorization_gate g
WHERE s.token_digest=$1 AND g.singleton_id=1`, token[:]).
		Scan(&account, &generation, &decision.Generation, &decision.TrustedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PostResponse{}, ErrSessionInvalid
	}
	if err != nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	asOfUnix := decision.TrustedAt.Unix()

	state := hotRankCandidateState{}
	if cursor == nil {
		state = c.loadHotRankFirstPage(ctx, asOfUnix, channel)
	} else {
		state = c.loadHotRankCursorPage(ctx, asOfUnix, channel, *cursor)
	}

	action := func(tx pgx.Tx, account uuid.UUID, final AuthorizationDecision, _ restriction) (any, error) {
		if channel != "all" {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.channels WHERE id=$1)`, channel).Scan(&exists); err != nil {
				return nil, err
			}
			if !exists {
				return nil, hotRankBadRequest()
			}
		}
		finalUnix := final.TrustedAt.Unix()
		if cursor != nil {
			if state.cursorInvalid {
				return nil, hotRankCursorInvalid()
			}
			if state.unavailable || !state.available {
				return nil, hotRankUnavailable()
			}
			if state.bucketUnix > finalUnix || finalUnix-state.bucketUnix > hotRankCursorMaxAge {
				return nil, hotRankCursorInvalid()
			}
		} else {
			if state.unavailable || !state.available {
				return nil, hotRankUnavailable()
			}
			if state.bucketUnix > finalUnix || finalUnix-state.bucketUnix > hotrank.DefaultFreshnessSeconds {
				return nil, hotRankUnavailable()
			}
		}

		preferences, _, err := readFeedPreferences(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		blocked := effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs)
		page := HotRankPage{
			Version:   state.version,
			BucketAt:  time.Unix(state.bucketUnix, 0).UTC().Format(time.RFC3339),
			ChannelID: channel,
			Items:     []HotRankItem{},
		}
		startRank := 0
		if cursor != nil {
			startRank = cursor.LastRank
		}
		remaining := make([]hotrank.Candidate, 0, len(state.candidates))
		for _, candidate := range state.candidates {
			if candidate.Rank > startRank {
				remaining = append(remaining, candidate)
			}
		}
		if len(remaining) == 0 {
			return page, nil
		}
		ids := make([]string, len(remaining))
		rankByID := make(map[string]int, len(remaining))
		for i, candidate := range remaining {
			ids[i] = candidate.PostID
			rankByID[candidate.PostID] = candidate.Rank
		}
		querySQL := hotRankProjectionSQL
		args := []any{ids, blocked, final.TrustedAt, account}
		if c.posts.hiddenPostsEnabled {
			querySQL = strings.Replace(querySQL, rankedPostVisibleSQL, rankedPostVisibleSQL+` AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)`, 1)
			args = append(args, account)
		}
		rows, err := tx.Query(ctx, querySQL, args...)
		if err != nil {
			return nil, err
		}
		type liveHotRankRow struct {
			postID string
			title  string
			views  int64
		}
		live, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (liveHotRankRow, error) {
			var item liveHotRankRow
			err := row.Scan(&item.postID, &item.title, &item.views)
			return item, err
		})
		if err != nil {
			return nil, err
		}
		returned := live
		if len(returned) > limit {
			returned = returned[:limit]
		}
		for _, row := range returned {
			rank, ok := rankByID[row.postID]
			if !ok {
				return nil, errors.New("invalid hot rank projection candidate")
			}
			page.Items = append(page.Items, HotRankItem{Rank: rank, PostID: row.postID, Title: row.title, Views: row.views})
		}
		if len(live) > limit {
			last := returned[len(returned)-1]
			next := encodeHotRankCursor(state.version, rankByID[last.postID])
			page.NextCursor = &next
		}
		return page, nil
	}
	return c.withPostSessionAt(ctx, token, account, decision, &generation, action)
}

type hotRankCandidateState struct {
	available     bool
	unavailable   bool
	cursorInvalid bool
	version       string
	bucketUnix    int64
	candidates    []hotrank.Candidate
}

func candidatesFromItems(items []hotrank.Item, channel string) ([]hotrank.Candidate, bool) {
	if len(items) > hotRankProjectionLimit {
		return nil, false
	}
	candidates := make([]hotrank.Candidate, len(items))
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		if item.Rank != i+1 || item.ChannelID != channel || !validHotRankPostID(item.PostID) || seen[item.PostID] {
			return nil, false
		}
		seen[item.PostID] = true
		candidates[i] = hotrank.Candidate{Rank: i + 1, PostID: item.PostID}
	}
	return candidates, true
}

func validHotRankPostID(value string) bool {
	_, err := posts.ParseResourceID(value)
	return err == nil
}

func validHotRankSnapshot(snapshot hotrank.Snapshot, policyHash string, asOfUnix, maxAge int64) bool {
	if snapshot.BucketUnix <= 0 || snapshot.PolicyHash != policyHash ||
		snapshot.Version != hotrank.Version(snapshot.BucketUnix, snapshot.PolicyHash) ||
		snapshot.BucketUnix > asOfUnix || asOfUnix-snapshot.BucketUnix > maxAge {
		return false
	}
	return true
}

func (c *Community) loadHotRankFirstPage(ctx context.Context, asOfUnix int64, channel string) hotRankCandidateState {
	state := hotRankCandidateState{}
	services := c.hotRank
	if services.source == HotRankSourceRedis && services.cache != nil {
		active, candidates, err := services.cache.Read(ctx, services.policyHash, asOfUnix, channel)
		if err == nil {
			return hotRankCandidateState{
				available: true, version: active.Version, bucketUnix: active.BucketUnix, candidates: candidates,
			}
		}
		// Any Redis miss, staleness, corruption or availability failure falls
		// back to the authoritative PostgreSQL snapshot.
	}
	snapshot, err := services.store.LatestValid(ctx, services.policyHash, asOfUnix, hotrank.DefaultFreshnessSeconds)
	if err != nil || !validHotRankSnapshot(snapshot, services.policyHash, asOfUnix, hotrank.DefaultFreshnessSeconds) {
		state.unavailable = true
		return state
	}
	items, err := services.store.GetItems(ctx, snapshot.Version, channel)
	if err != nil {
		state.unavailable = true
		return state
	}
	candidates, ok := candidatesFromItems(items, channel)
	if !ok {
		state.unavailable = true
		return state
	}
	return hotRankCandidateState{
		available: true, version: snapshot.Version, bucketUnix: snapshot.BucketUnix, candidates: candidates,
	}
}

func (c *Community) loadHotRankCursorPage(ctx context.Context, asOfUnix int64, channel string, cursor hotRankCursor) hotRankCandidateState {
	services := c.hotRank
	bucketUnix := hotRankCursorBucket(cursor.Version)
	state := hotRankCandidateState{version: cursor.Version, bucketUnix: bucketUnix}
	if cursor.Version != hotrank.Version(bucketUnix, services.policyHash) {
		state.cursorInvalid = true
		return state
	}
	if bucketUnix > asOfUnix || asOfUnix-bucketUnix > hotRankCursorMaxAge {
		state.cursorInvalid = true
		return state
	}
	if services.source == HotRankSourceRedis && services.cache != nil {
		active, err := services.cache.Active(ctx)
		if err == nil && active.Version == cursor.Version && active.PolicyHash == services.policyHash &&
			active.BucketUnix == bucketUnix &&
			active.ValidateFor(services.policyHash, asOfUnix, hotRankCursorMaxAge) == nil {
			if candidates, candidateErr := services.cache.Candidates(ctx, active, channel); candidateErr == nil {
				return hotRankCandidateState{
					available: true, version: active.Version, bucketUnix: active.BucketUnix, candidates: candidates,
				}
			}
		}
		// A newer active pointer or a damaged Redis version falls through to
		// the immutable PostgreSQL snapshot pinned by the cursor.
	}
	snapshot, err := services.store.GetSnapshot(ctx, cursor.Version)
	if errors.Is(err, hotrank.ErrNoSnapshot) {
		state.cursorInvalid = true
		return state
	}
	if err != nil {
		state.unavailable = true
		return state
	}
	if snapshot.Version != cursor.Version || snapshot.PolicyHash != services.policyHash ||
		snapshot.BucketUnix != bucketUnix ||
		!validHotRankSnapshot(snapshot, services.policyHash, asOfUnix, hotRankCursorMaxAge) {
		state.cursorInvalid = true
		return state
	}
	items, err := services.store.GetItems(ctx, snapshot.Version, channel)
	if err != nil {
		state.unavailable = true
		return state
	}
	candidates, ok := candidatesFromItems(items, channel)
	if !ok {
		state.unavailable = true
		return state
	}
	return hotRankCandidateState{
		available: true, version: snapshot.Version, bucketUnix: snapshot.BucketUnix, candidates: candidates,
	}
}

const hotRankProjectionSQL = `
WITH live AS (
    SELECT p.post_id, COALESCE(p.edited_title, body.title) AS title,
           COALESCE(v.view_count,0) AS views, candidate.position
    FROM unnest($1::uuid[]) WITH ORDINALITY candidate(id, position)
    JOIN c_posts.posts p ON p.post_id=candidate.id
    JOIN c_posts.publication_tasks pt ON pt.post_id=p.post_id
    JOIN c_posts.attempt_contents body ON body.task_id=pt.task_id AND body.version=p.published_attempt_version
    LEFT JOIN c_posts.post_view_totals v ON v.post_id=p.post_id
    WHERE ` + rankedPostVisibleSQL + `
)
SELECT live.post_id::text,live.title,live.views
FROM live ORDER BY live.position`
