-- +goose Up
-- Phase-two search storage: versioned campus dictionary, triggered alias /
-- pinyin index projection, anonymized feedback events and extended audit
-- actions. No external HTTP is performed in SQL.
-- +goose StatementBegin
CREATE TABLE c_posts.post_search_pinyin_chars (
    ch text PRIMARY KEY CHECK (length(ch)=1),
    py text NOT NULL CHECK (length(py) BETWEEN 1 AND 32 AND py ~ '^[a-z]+$')
);

CREATE TABLE c_posts.post_search_dictionary_entries (
    entry_id text PRIMARY KEY CHECK (length(entry_id) BETWEEN 1 AND 64),
    standard text NOT NULL CHECK (length(standard) BETWEEN 1 AND 128),
    aliases text[] NOT NULL DEFAULT '{}'::text[],
    pinyin text[] NOT NULL DEFAULT '{}'::text[],
    initials text[] NOT NULL DEFAULT '{}'::text[],
    course_code text NOT NULL DEFAULT '' CHECK (length(course_code)<=32),
    category text NOT NULL DEFAULT '' CHECK (length(category)<=64),
    enabled boolean NOT NULL DEFAULT true,
    version bigint NOT NULL CHECK (version>0),
    updated_by uuid NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE c_posts.post_search_dictionary_versions (
    version bigint PRIMARY KEY CHECK (version>0),
    description text NOT NULL DEFAULT '' CHECK (length(description)<=512),
    entry_count integer NOT NULL DEFAULT 0 CHECK (entry_count>=0),
    published_by uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE SEQUENCE c_posts.post_search_dictionary_version_seq START WITH 1;

CREATE TABLE c_posts.post_search_alias_document_state (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    ready boolean NOT NULL DEFAULT false,
    last_post_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000'
);
INSERT INTO c_posts.post_search_alias_document_state(singleton,ready)
VALUES(true, NOT EXISTS(SELECT 1 FROM c_posts.posts));

CREATE TABLE c_posts.post_search_alias_documents (
    post_id uuid PRIMARY KEY REFERENCES c_posts.posts(post_id) ON DELETE CASCADE,
    source_version integer NOT NULL,
    content_revision uuid NOT NULL,
    title_pinyin text NOT NULL DEFAULT '',
    body_pinyin text NOT NULL DEFAULT '',
    tags_pinyin text NOT NULL DEFAULT '',
    title_initials text NOT NULL DEFAULT '',
    body_initials text NOT NULL DEFAULT '',
    tags_initials text NOT NULL DEFAULT '',
    alias_text text NOT NULL DEFAULT '',
    alias_key text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX post_search_alias_documents_pinyin_trgm_idx ON c_posts.post_search_alias_documents
    USING gin ((title_pinyin || ' ' || body_pinyin || ' ' || tags_pinyin) public.gin_trgm_ops);
CREATE INDEX post_search_alias_documents_initials_trgm_idx ON c_posts.post_search_alias_documents
    USING gin ((title_initials || ' ' || body_initials || ' ' || tags_initials) public.gin_trgm_ops);
CREATE INDEX post_search_alias_documents_alias_trgm_idx ON c_posts.post_search_alias_documents
    USING gin (alias_text public.gin_trgm_ops);
CREATE INDEX post_search_alias_documents_alias_key_trgm_idx ON c_posts.post_search_alias_documents
    USING gin (alias_key public.gin_trgm_ops);

CREATE TABLE c_posts.post_search_feedback_events (
    id bigserial PRIMARY KEY,
    event_type text NOT NULL CHECK (event_type IN ('search','click','dwell','page')),
    query_sha256 text NOT NULL CHECK (length(query_sha256)=64),
    query_len integer NOT NULL DEFAULT 0 CHECK (query_len>=0),
    mode text NOT NULL DEFAULT '',
    route text NOT NULL DEFAULT '',
    experiment_group text NOT NULL DEFAULT '',
    rerank_status text NOT NULL DEFAULT '',
    result_count integer NOT NULL DEFAULT 0 CHECK (result_count>=0),
    page_continuation boolean NOT NULL DEFAULT false,
    re_search boolean NOT NULL DEFAULT false,
    post_id uuid,
    position integer CHECK (position IS NULL OR position>=0),
    dwell_ms integer CHECK (dwell_ms IS NULL OR dwell_ms>=0),
    latency_ms double precision CHECK (latency_ms IS NULL OR latency_ms>=0),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX post_search_feedback_events_created_idx ON c_posts.post_search_feedback_events(created_at);
CREATE INDEX post_search_feedback_events_type_created_idx ON c_posts.post_search_feedback_events(event_type, created_at);
CREATE INDEX post_search_feedback_events_query_idx ON c_posts.post_search_feedback_events(query_sha256);

ALTER TABLE c_posts.post_search_debug_audit DROP CONSTRAINT post_search_debug_audit_action_check;
ALTER TABLE c_posts.post_search_debug_audit
    ADD CONSTRAINT post_search_debug_audit_action_check
    CHECK (action IN ('debug_search','set_rollout','set_experiment','dictionary_upsert','dictionary_publish','feedback_view'));

-- Mirrors searchrelevance.PinyinFull/PinyinInitials exactly: Han characters
-- in the static table map to syllables (full or first letter); unknown Han
-- characters fall back to the original rune for full pinyin and are skipped
-- for initials; ASCII letters/digits are retained; other runes are skipped.
CREATE FUNCTION c_posts.post_search_pinyin(input text, initial_only boolean)
RETURNS text LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
SELECT COALESCE(string_agg(
    CASE
        WHEN p.py IS NOT NULL THEN CASE WHEN initial_only THEN left(p.py, 1) ELSE p.py END
        WHEN c.ch ~ '^[a-z0-9]$' THEN c.ch
        WHEN NOT initial_only AND char_length(c.ch) = 1
             AND c.ch COLLATE "C" >= '一' AND c.ch COLLATE "C" <= '鿿' THEN c.ch
        ELSE NULL
    END, '' ORDER BY c.ord), '')
FROM unnest(regexp_split_to_array(lower(COALESCE(input, '')), '')) WITH ORDINALITY AS c(ch, ord)
LEFT JOIN c_posts.post_search_pinyin_chars p ON p.ch = c.ch
WHERE c.ch <> '' AND (
    p.ch IS NOT NULL
    OR c.ch ~ '^[a-z0-9]$'
    OR (NOT initial_only AND char_length(c.ch) = 1
        AND c.ch COLLATE "C" >= '一' AND c.ch COLLATE "C" <= '鿿')
)
$$;

CREATE FUNCTION c_posts.refresh_post_search_alias_document(selected uuid) RETURNS void
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE
    doc record;
    alias_terms text := '';
BEGIN
    PERFORM 1 FROM c_posts.posts WHERE post_id=selected FOR NO KEY UPDATE;
    SELECT * INTO doc FROM c_posts.current_post_search_documents(selected);
    IF NOT FOUND THEN
        DELETE FROM c_posts.post_search_alias_documents WHERE post_id=selected;
        RETURN;
    END IF;
    SELECT COALESCE(string_agg(DISTINCT term, ' ' ORDER BY term), '') INTO alias_terms
    FROM c_posts.post_search_dictionary_entries e
    CROSS JOIN LATERAL unnest(array_prepend(e.standard, e.aliases)) AS term
    WHERE e.enabled AND (
        strpos(doc.title_norm || ' ' || doc.body_norm, term) > 0
        OR term = ANY(doc.tags_norm)
    );
    INSERT INTO c_posts.post_search_alias_documents(
        post_id, source_version, content_revision,
        title_pinyin, body_pinyin, tags_pinyin,
        title_initials, body_initials, tags_initials, alias_text, alias_key, updated_at)
    VALUES(
        selected, doc.source_version, doc.content_revision,
        c_posts.post_search_pinyin(doc.title_norm, false),
        c_posts.post_search_pinyin(doc.body_norm, false),
        c_posts.post_search_pinyin(array_to_string(doc.tags_norm, ' '), false),
        c_posts.post_search_pinyin(doc.title_norm, true),
        c_posts.post_search_pinyin(doc.body_norm, true),
        c_posts.post_search_pinyin(array_to_string(doc.tags_norm, ' '), true),
        alias_terms, encode(convert_to(alias_terms, 'UTF8'), 'hex'), now())
    ON CONFLICT(post_id) DO UPDATE SET
        source_version=EXCLUDED.source_version, content_revision=EXCLUDED.content_revision,
        title_pinyin=EXCLUDED.title_pinyin, body_pinyin=EXCLUDED.body_pinyin,
        tags_pinyin=EXCLUDED.tags_pinyin, title_initials=EXCLUDED.title_initials,
        body_initials=EXCLUDED.body_initials, tags_initials=EXCLUDED.tags_initials,
        alias_text=EXCLUDED.alias_text, alias_key=EXCLUDED.alias_key, updated_at=now()
    WHERE (post_search_alias_documents.source_version, post_search_alias_documents.content_revision,
           post_search_alias_documents.title_pinyin, post_search_alias_documents.body_pinyin,
           post_search_alias_documents.tags_pinyin, post_search_alias_documents.title_initials,
           post_search_alias_documents.body_initials, post_search_alias_documents.tags_initials,
           post_search_alias_documents.alias_text)
      IS DISTINCT FROM
          (EXCLUDED.source_version, EXCLUDED.content_revision,
           EXCLUDED.title_pinyin, EXCLUDED.body_pinyin, EXCLUDED.tags_pinyin,
           EXCLUDED.title_initials, EXCLUDED.body_initials, EXCLUDED.tags_initials,
           EXCLUDED.alias_text);
END
$$;

CREATE FUNCTION c_posts.sync_post_search_alias_document() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE selected uuid;
BEGIN
    IF TG_TABLE_NAME='posts' THEN
        IF TG_OP='DELETE' THEN selected := OLD.post_id;
        ELSE
            IF TG_OP='UPDATE' AND
               (NEW.visibility,NEW.moderation_hidden,NEW.published_attempt_version,NEW.edit_revision,
                NEW.edited_title,NEW.edited_body,NEW.tags,NEW.channel_id,NEW.published_at,NEW.publication_ordinal)
               IS NOT DISTINCT FROM
               (OLD.visibility,OLD.moderation_hidden,OLD.published_attempt_version,OLD.edit_revision,
                OLD.edited_title,OLD.edited_body,OLD.tags,OLD.channel_id,OLD.published_at,OLD.publication_ordinal)
            THEN RETURN NULL; END IF;
            selected := NEW.post_id;
        END IF;
    ELSE
        SELECT p.post_id INTO selected FROM c_posts.publication_tasks t
        JOIN c_posts.posts p ON p.post_id=t.post_id
        WHERE t.task_id=NEW.task_id AND p.published_attempt_version=NEW.version;
    END IF;
    IF selected IS NOT NULL THEN PERFORM c_posts.refresh_post_search_alias_document(selected); END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER post_search_alias_document_post AFTER INSERT OR DELETE OR UPDATE OF
    visibility,moderation_hidden,published_attempt_version,edit_revision,edited_title,edited_body,tags,channel_id,published_at,publication_ordinal
    ON c_posts.posts FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_alias_document();
CREATE TRIGGER post_search_alias_document_content AFTER INSERT OR UPDATE OF title,body,erased_at
    ON c_posts.attempt_contents FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_alias_document();

CREATE FUNCTION c_posts.backfill_post_search_alias_documents(batch_size integer DEFAULT 500) RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE last_id uuid; selected uuid; processed integer := 0; complete boolean;
BEGIN
    IF batch_size IS NULL OR batch_size NOT BETWEEN 1 AND 10000 THEN RAISE EXCEPTION 'invalid alias backfill batch'; END IF;
    SELECT last_post_id, ready INTO STRICT last_id, complete
      FROM c_posts.post_search_alias_document_state WHERE singleton FOR UPDATE;
    IF complete THEN RETURN 0; END IF;
    FOR selected IN SELECT post_id FROM c_posts.posts WHERE post_id>last_id ORDER BY post_id LIMIT batch_size LOOP
        PERFORM 1 FROM c_posts.posts WHERE post_id=selected FOR NO KEY UPDATE SKIP LOCKED;
        IF NOT FOUND THEN
            -- A locked row must never be skipped permanently or mark the
            -- projection ready: keep the cursor at the last processed row.
            UPDATE c_posts.post_search_alias_document_state
               SET last_post_id=last_id, ready=false WHERE singleton;
            RETURN -1;
        END IF;
        PERFORM c_posts.refresh_post_search_alias_document(selected);
        last_id := selected;
        processed := processed+1;
    END LOOP;
    -- The loop scanned fewer than batch_size rows, which means the end of the
    -- posts table was reached. If a full batch was processed stay not-ready so
    -- the next call can verify the tail/end instead of assuming completion.
    UPDATE c_posts.post_search_alias_document_state
       SET last_post_id=last_id, ready=(processed < batch_size) WHERE singleton;
    RETURN processed;
END
$$;

CREATE FUNCTION c_posts.reset_post_search_alias_document_state() RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog AS $$
    UPDATE c_posts.post_search_alias_document_state
       SET ready=false, last_post_id='00000000-0000-0000-0000-000000000000'
     WHERE singleton
$$;

REVOKE ALL ON c_posts.post_search_pinyin_chars,c_posts.post_search_dictionary_entries,
    c_posts.post_search_dictionary_versions,c_posts.post_search_alias_documents,
    c_posts.post_search_alias_document_state,c_posts.post_search_feedback_events FROM PUBLIC;
REVOKE ALL ON SEQUENCE c_posts.post_search_dictionary_version_seq,c_posts.post_search_feedback_events_id_seq FROM PUBLIC;
REVOKE ALL ON FUNCTION c_posts.post_search_pinyin(text,boolean),
    c_posts.refresh_post_search_alias_document(uuid),c_posts.sync_post_search_alias_document(),
    c_posts.backfill_post_search_alias_documents(integer),
    c_posts.reset_post_search_alias_document_state() FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['hnuhole_c_runtime','hnuhole_c_recovery','hnuhole_business'] LOOP
        IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON c_posts.post_search_pinyin_chars,c_posts.post_search_dictionary_entries,c_posts.post_search_dictionary_versions,c_posts.post_search_alias_documents,c_posts.post_search_alias_document_state,c_posts.post_search_feedback_events FROM %I', role_name);
            EXECUTE format('REVOKE ALL ON SEQUENCE c_posts.post_search_dictionary_version_seq,c_posts.post_search_feedback_events_id_seq FROM %I', role_name);
            EXECUTE format('REVOKE ALL ON FUNCTION c_posts.post_search_pinyin(text,boolean),c_posts.refresh_post_search_alias_document(uuid),c_posts.sync_post_search_alias_document(),c_posts.backfill_post_search_alias_documents(integer),c_posts.reset_post_search_alias_document_state() FROM %I', role_name);
        END IF;
    END LOOP;
END $$;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
        GRANT SELECT ON c_posts.post_search_pinyin_chars,c_posts.post_search_alias_documents,c_posts.post_search_alias_document_state,c_posts.post_search_dictionary_versions TO hnuhole_c_runtime;
        GRANT SELECT,INSERT,UPDATE ON c_posts.post_search_dictionary_entries TO hnuhole_c_runtime;
        GRANT SELECT,INSERT ON c_posts.post_search_dictionary_versions TO hnuhole_c_runtime;
        GRANT SELECT,INSERT,DELETE ON c_posts.post_search_feedback_events TO hnuhole_c_runtime;
        GRANT USAGE,SELECT ON SEQUENCE c_posts.post_search_dictionary_version_seq,c_posts.post_search_feedback_events_id_seq TO hnuhole_c_runtime;
        GRANT EXECUTE ON FUNCTION c_posts.backfill_post_search_alias_documents(integer),
            c_posts.reset_post_search_alias_document_state() TO hnuhole_c_runtime;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'disable phase-two search; keep state until reviewed retirement'; END $$;
-- +goose StatementEnd
