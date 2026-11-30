-- +goose Up
INSERT INTO public.channels (id, code, name, initially_visible, display_order)
VALUES ('5f6f4f88-8f64-4bb2-9d34-000000000011', 'daily_sharing', '日常分享', false, 110);

INSERT INTO c_posts.ranking_inputs (channel_id)
VALUES ('5f6f4f88-8f64-4bb2-9d34-000000000011');

ALTER TABLE c_posts.feed_preferences
    DROP CONSTRAINT feed_preferences_blocked_channel_ids_check,
    ADD CONSTRAINT feed_preferences_blocked_channel_ids_check
        CHECK (cardinality(blocked_channel_ids) <= 11);
ALTER TABLE c_posts.ranking_snapshots
    DROP CONSTRAINT ranking_snapshots_channel_ids_check,
    ADD CONSTRAINT ranking_snapshots_channel_ids_check
        CHECK (cardinality(channel_ids) BETWEEN 1 AND 11);
ALTER TABLE c_posts.hot_snapshots
    DROP CONSTRAINT hot_snapshots_channel_ids_check,
    ADD CONSTRAINT hot_snapshots_channel_ids_check
        CHECK (cardinality(channel_ids) BETWEEN 1 AND 11);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'Daily sharing may contain posts and preferences; freeze and forward repair instead';
END $$;
-- +goose StatementEnd
