-- +goose Up
-- Hot Rank v2 immutable snapshots and ranked candidates. Independent of the
-- legacy hot_snapshots/hot_blocks tables; no old reader or writer changes.
-- +goose StatementBegin
CREATE TABLE c_posts.hot_rank_snapshots (
    version         text PRIMARY KEY,
    bucket_unix     bigint NOT NULL,
    bucket_at       timestamptz NOT NULL,
    policy_hash     text NOT NULL,
    policy          jsonb NOT NULL,
    computed_at     timestamptz NOT NULL DEFAULT now(),
    candidate_limit integer NOT NULL,
    state           text NOT NULL DEFAULT 'READY' CHECK (state IN ('READY')),
    UNIQUE (bucket_unix, policy_hash)
);

CREATE TABLE c_posts.hot_rank_items (
    version        text NOT NULL REFERENCES c_posts.hot_rank_snapshots(version) ON DELETE CASCADE,
    channel_id     text NOT NULL,
    rank           integer NOT NULL CHECK (rank >= 1),
    post_id        uuid NOT NULL,
    hot_score      numeric(24,8) NOT NULL,
    like_count     integer NOT NULL DEFAULT 0,
    fav_count      integer NOT NULL DEFAULT 0,
    comment_count  integer NOT NULL DEFAULT 0,
    PRIMARY KEY (version, channel_id, rank),
    UNIQUE (version, channel_id, post_id)
);
CREATE INDEX hot_rank_items_version_post_idx ON c_posts.hot_rank_items (version, post_id);

REVOKE ALL ON c_posts.hot_rank_snapshots,c_posts.hot_rank_items FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['hnuhole_c_runtime','hnuhole_c_recovery','hnuhole_business'] LOOP
        IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON c_posts.hot_rank_snapshots,c_posts.hot_rank_items FROM %I', role_name);
        END IF;
    END LOOP;
END $$;
-- Snapshots are immutable derived state; retention cascades from the snapshot
-- FK, so the runtime writes new rows and reads ranks but never updates them.
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
        GRANT SELECT,INSERT,DELETE ON c_posts.hot_rank_snapshots TO hnuhole_c_runtime;
        GRANT SELECT,INSERT ON c_posts.hot_rank_items TO hnuhole_c_runtime;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'hot rank snapshots contain derived ranking state; keep and repair forward'; END $$;
-- +goose StatementEnd
