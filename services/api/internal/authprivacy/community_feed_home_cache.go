package authprivacy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/channels"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

// One immutable public first page per catalog and image-size variant. No caller,
// session, cursors, per-viewer proof, counters or authorization result.
type homeFeedCache struct {
	current homeFeedVariants
	legacy  homeFeedVariants
}

type homeFeedVariants struct {
	plain     atomic.Pointer[homeFeedPage]
	withSizes atomic.Pointer[homeFeedPage]
}

type homeFeedPage struct {
	generation uint64
	ceiling    int64
	version    [32]byte
	ids        []string // includes the lookahead
	rows       []publicListRow
}

func cloneHomeRows(rows []publicListRow) []publicListRow {
	out := slices.Clone(rows)
	for i := range out {
		p := &out[i].post
		p.Tags = slices.Clone(p.Tags)
		p.ImageSizes = slices.Clone(p.ImageSizes)
		if p.EditedAt != nil {
			at := *p.EditedAt
			p.EditedAt = &at
		}
	}
	return out
}

// Public revisions cover the complete channel order, each candidate (including
// the lookahead), its identity and its owner's display state. The viewer may
// also be an owner; keep that owner's projection but exclude viewer visibility.
// The full viewer proof is returned separately and stays request-local.
const homeFeedVersionsSQL = feedReadFactsSQL + feedReadFactsResultSQL + `,
 coalesce(string_agg(pg_catalog.int4send(kind)||pg_catalog.uuid_send(id)||pg_catalog.int8send(revision)||
   pg_catalog.int8send(CASE WHEN kind=0 THEN secondary ELSE 0 END),''::bytea ORDER BY kind,id)
   FILTER (WHERE kind IN (0,1,2) OR (kind=3 AND id IN (SELECT owner_account_id FROM sources))),''::bytea),
 NOT EXISTS (SELECT 1 FROM c_posts.blocked_authors WHERE account_id=$1)
 AND NOT EXISTS (SELECT 1 FROM c_posts.blocked_authors WHERE author_account_id=$1)`

func (c *Community) homeFeedVersions(ctx context.Context, tx pgx.Tx, account uuid.UUID, ids []string) (full, public []byte, shareable bool, err error) {
	sql := homeFeedVersionsSQL
	if c.posts.hiddenPostsEnabled {
		sql += ` AND NOT EXISTS (SELECT 1 FROM c_posts.hidden_posts WHERE account_id=$1 AND hidden)`
	}
	var intact bool
	err = tx.QueryRow(ctx, sql+" FROM facts", account, ids, nil, true).Scan(&full, &intact, &public, &shareable)
	// Cached IDs may no longer be candidates for this viewer. On a missing
	// dependency, let the authoritative list select and check its own IDs.
	shareable = shareable && intact
	return
}

func (c *Community) publicListPageRows(ctx context.Context, tx pgx.Tx, account uuid.UUID, q PostQuery, p posts.CursorPosition, blocked []string, refresh *posts.FeedRefreshPosition, proof *feedReadProof) ([]string, []publicListRow, error) {
	var slot *atomic.Pointer[homeFeedPage]
	if c.posts.homePage != nil && proof != nil && q.Kind == PostFeed && q.ID == "" && q.Cursor == "" && refresh == nil &&
		q.Limit == 10 && q.deferViewCounts && slices.Equal(blocked, effectiveFeedBlocks(ctx, nil)) {
		variant := &c.posts.homePage.current
		if channels.UsesLegacyCatalog(ctx) {
			variant = &c.posts.homePage.legacy
		}
		slot = &variant.plain
		if q.ImageSizes {
			slot = &variant.withSizes
		}
	}
	if slot != nil {
		cached := slot.Load()
		if cached != nil && (cached.generation != proof.generation || cached.ceiling != p.Ceiling) {
			slot.CompareAndSwap(cached, nil)
		} else if cached != nil {
			full, public, shareable, err := c.homeFeedVersions(ctx, tx, account, cached.ids)
			if err != nil {
				return nil, nil, err
			}
			if !shareable {
				slot = nil
			} else if cached.version == sha256.Sum256(public) {
				readtiming.Span(ctx, "home_cache_hit")()
				proof.ids, proof.versions, proof.prepared = slices.Clone(cached.ids), full, true
				return proof.ids, cloneHomeRows(cached.rows), nil
			} else {
				slot.CompareAndSwap(cached, nil)
			}
		}
	}
	ids, err := c.publicListCandidates(ctx, tx, account, q, p, blocked, refresh)
	if err != nil {
		return nil, nil, err
	}
	if proof != nil {
		proof.ids = slices.Clone(ids)
	}
	pageIDs := ids[:min(len(ids), q.Limit)]
	rows, err := c.publicListProjection(ctx, tx, account, pageIDs, q, proof)
	if err != nil || slot == nil || len(rows) == 0 {
		return ids, rows, err
	}
	full, public, shareable, err := c.homeFeedVersions(ctx, tx, account, ids)
	if err != nil {
		return nil, nil, err
	}
	if shareable && proof.prepared && bytes.Equal(proof.versions, full) {
		slot.Store(&homeFeedPage{generation: proof.generation, ceiling: p.Ceiling,
			version: sha256.Sum256(public), ids: slices.Clone(ids), rows: cloneHomeRows(rows)})
		readtiming.Span(ctx, "home_cache_fill")()
	}
	return ids, rows, nil
}
