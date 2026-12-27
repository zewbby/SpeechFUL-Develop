-- +goose Up
-- Phase-three feedback operations storage. Only normalized query terms and
-- aggregate counts are kept; no account, session, post body or per-user
-- history is stored. Recording is opt-in via feedbackOpsEnabled /
-- suggestionsEnabled and every capability defaults off.
-- +goose StatementBegin
CREATE TABLE c_posts.post_search_query_trends (
    query_sha256 text NOT NULL CHECK (length(query_sha256)=64),
    term text NOT NULL CHECK (length(term) BETWEEN 1 AND 100),
    day date NOT NULL,
    search_count bigint NOT NULL DEFAULT 0 CHECK (search_count>=0),
    zero_count bigint NOT NULL DEFAULT 0 CHECK (zero_count>=0),
    research_count bigint NOT NULL DEFAULT 0 CHECK (research_count>=0),
    page_count bigint NOT NULL DEFAULT 0 CHECK (page_count>=0),
    PRIMARY KEY (query_sha256, day)
);
CREATE INDEX post_search_query_trends_day_idx ON c_posts.post_search_query_trends(day);
CREATE INDEX post_search_query_trends_term_prefix_idx ON c_posts.post_search_query_trends(lower(term) text_pattern_ops);

CREATE TABLE c_posts.post_search_query_candidates (
    query_sha256 text PRIMARY KEY CHECK (length(query_sha256)=64),
    term text NOT NULL CHECK (length(term) BETWEEN 1 AND 100),
    total_count bigint NOT NULL DEFAULT 0 CHECK (total_count>=0),
    zero_count bigint NOT NULL DEFAULT 0 CHECK (zero_count>=0),
    research_count bigint NOT NULL DEFAULT 0 CHECK (research_count>=0),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected','published')),
    review_note text NOT NULL DEFAULT '' CHECK (length(review_note)<=512),
    reviewed_by uuid,
    reviewed_at timestamptz,
    published_version bigint,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((status IN ('pending') AND reviewed_at IS NULL) OR (status<>'pending' AND reviewed_at IS NOT NULL))
);
CREATE INDEX post_search_query_candidates_status_idx ON c_posts.post_search_query_candidates(status,total_count DESC,last_seen_at DESC);

ALTER TABLE c_posts.post_search_debug_audit DROP CONSTRAINT post_search_debug_audit_action_check;
ALTER TABLE c_posts.post_search_debug_audit
    ADD CONSTRAINT post_search_debug_audit_action_check
    CHECK (action IN ('debug_search','set_rollout','set_experiment','dictionary_upsert','dictionary_publish',
        'feedback_view','insights_view','candidate_review','candidate_promote','export_eval',
        'comment_search_view','ocr_correct','ocr_reprocess','ocr_view','export_diagnostics',
        'index_shadow_eval','index_switch','index_rollback','index_export','index_import'));

REVOKE ALL ON c_posts.post_search_query_trends,c_posts.post_search_query_candidates FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['hnuhole_c_runtime','hnuhole_c_recovery','hnuhole_business'] LOOP
        IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON c_posts.post_search_query_trends,c_posts.post_search_query_candidates FROM %I', role_name);
        END IF;
    END LOOP;
END $$;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
        GRANT SELECT,INSERT,UPDATE,DELETE ON c_posts.post_search_query_trends TO hnuhole_c_runtime;
        GRANT SELECT,INSERT,UPDATE,DELETE ON c_posts.post_search_query_candidates TO hnuhole_c_runtime;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'disable phase-three search operations; keep aggregate/candidate state until reviewed retirement'; END $$;
-- +goose StatementEnd
