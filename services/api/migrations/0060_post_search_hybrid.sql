-- +goose Up
-- Phase-one hybrid search storage: canonical vector content hash, valid
-- embedding vectors, durable vector tasks and an auditable admin debug log.
-- All writes caused by post edits happen in the same transaction through
-- triggers; no external HTTP is ever performed in SQL.
-- +goose StatementBegin
CREATE TABLE c_posts.post_search_vector_settings (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    format_version text NOT NULL CHECK (length(format_version) BETWEEN 1 AND 32),
    embedding_model text NOT NULL CHECK (length(embedding_model) BETWEEN 1 AND 256),
    dimension integer NOT NULL CHECK (dimension BETWEEN 1 AND 8192),
    max_code_points integer NOT NULL DEFAULT 2000 CHECK (max_code_points BETWEEN 1 AND 100000),
    configured boolean NOT NULL DEFAULT false,
    index_revision bigint NOT NULL DEFAULT 1 CHECK (index_revision > 0),
    updated_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO c_posts.post_search_vector_settings(singleton,format_version,embedding_model,dimension,max_code_points,index_revision)
VALUES (true,'v1','BAAI/bge-m3',1024,2000,1);

CREATE SEQUENCE c_posts.post_search_index_revision_seq START WITH 1;

CREATE TABLE c_posts.post_search_embedding_state (
    post_id uuid PRIMARY KEY REFERENCES c_posts.posts(post_id) ON DELETE CASCADE,
    content_hash text NOT NULL CHECK (length(content_hash)=64),
    format_version text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE c_posts.post_search_embeddings (
    post_id uuid PRIMARY KEY REFERENCES c_posts.posts(post_id) ON DELETE CASCADE,
    content_hash text NOT NULL CHECK (length(content_hash)=64),
    embedding_model text NOT NULL,
    dimension integer NOT NULL CHECK (dimension BETWEEN 1 AND 8192),
    embedding bytea NOT NULL CHECK (octet_length(embedding)=dimension*4),
    embedding_i8 bytea NOT NULL CHECK (octet_length(embedding_i8)=dimension),
    embedding_i16 bytea NOT NULL CHECK (octet_length(embedding_i16)=dimension*2),
    sign_bits bytea NOT NULL CHECK (octet_length(sign_bits)=128),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX post_search_embeddings_model_idx ON c_posts.post_search_embeddings(embedding_model,dimension);

CREATE TABLE c_posts.post_search_vector_tasks (
    post_id uuid NOT NULL REFERENCES c_posts.posts(post_id) ON DELETE CASCADE,
    content_hash text NOT NULL CHECK (length(content_hash)=64),
    embedding_model text NOT NULL,
    dimension integer NOT NULL CHECK (dimension BETWEEN 1 AND 8192),
    format_version text NOT NULL,
    state text NOT NULL CHECK (state IN ('pending','processing','retry','dead')),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts>=0),
    available_at timestamptz NOT NULL DEFAULT now(),
    lease_owner text,
    lease_expires_at timestamptz,
    last_error text NOT NULL DEFAULT '' CHECK (length(last_error)<=512),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (post_id,content_hash,embedding_model,dimension)
);
CREATE INDEX post_search_vector_tasks_claim_idx ON c_posts.post_search_vector_tasks(state,available_at,post_id);
CREATE INDEX post_search_vector_tasks_lease_idx ON c_posts.post_search_vector_tasks(state,lease_expires_at);

CREATE TABLE c_posts.post_search_debug_audit (
    id bigserial PRIMARY KEY,
    actor_account_id uuid NOT NULL,
    query_sha256 text NOT NULL CHECK (length(query_sha256)=64),
    action text NOT NULL CHECK (action IN ('debug_search','set_rollout')),
    detail jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Canonical document text mirrors searchrelevance.CanonicalDocument:
-- NFC -> whitespace collapse/trim -> Unicode lower; tags normalized, sorted
-- with C collation and comma-joined; title\ntags\nbody truncated by code points.
CREATE FUNCTION c_posts.post_search_vector_text(title text, body text, tags text[], format_version text, max_code_points integer)
RETURNS text LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
SELECT left(
    lower(btrim(regexp_replace(normalize(coalesce(title,''), NFC), E'[[:space:]   -     　]+', ' ', 'g')) COLLATE pg_catalog."und-x-icu")
    || chr(10)
    || COALESCE((
        SELECT string_agg(t, ',' ORDER BY t COLLATE "C")
        FROM (
            SELECT lower(btrim(regexp_replace(normalize(x, NFC), E'[[:space:]   -     　]+', ' ', 'g')) COLLATE pg_catalog."und-x-icu") AS t
            FROM unnest(COALESCE(tags, ARRAY[]::text[])) x
        ) normalized_tags WHERE t <> ''
    ), '')
    || chr(10)
    || lower(btrim(regexp_replace(normalize(coalesce(body,''), NFC), E'[[:space:]   -     　]+', ' ', 'g')) COLLATE pg_catalog."und-x-icu"),
    max_code_points)
$$;

CREATE FUNCTION c_posts.post_search_content_hash(title text, body text, tags text[], format_version text, max_code_points integer)
RETURNS text LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
SELECT encode(sha256(convert_to(format_version || chr(31) || c_posts.post_search_vector_text(title,body,tags,format_version,max_code_points),'UTF8')),'hex')
$$;

-- Recompute one post's canonical state. Runs while the post row is locked so a
-- concurrent edit can never leave a stale hash or task behind.
CREATE FUNCTION c_posts.refresh_post_search_embedding_state(selected uuid) RETURNS void
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE
    settings record;
    source record;
    old_hash text;
    new_hash text;
    visible boolean;
    has_valid_embedding boolean;
    has_task boolean;
    changed boolean := false;
BEGIN
    SELECT * INTO settings FROM c_posts.post_search_vector_settings WHERE singleton FOR SHARE;
    IF NOT FOUND OR NOT settings.configured THEN RETURN; END IF;
    PERFORM 1 FROM c_posts.posts WHERE post_id=selected FOR NO KEY UPDATE;
    SELECT p.visibility,p.moderation_hidden,p.edited_title,p.edited_body,p.tags,
           x.title,x.body,x.erased_at
      INTO source
      FROM c_posts.posts p
      JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
      JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
     WHERE p.post_id=selected;
    IF NOT FOUND THEN
        DELETE FROM c_posts.post_search_embeddings WHERE post_id=selected;
        DELETE FROM c_posts.post_search_vector_tasks WHERE post_id=selected;
        DELETE FROM c_posts.post_search_embedding_state WHERE post_id=selected;
        -- ON DELETE CASCADE may already have removed state/embedding rows before
        -- this AFTER DELETE trigger runs. Always bump revision so a cached sign
        -- snapshot cannot retain the deleted post ID.
        PERFORM nextval('c_posts.post_search_index_revision_seq');
        RETURN;
    END IF;
    visible := source.visibility='PUBLISHED' AND NOT source.moderation_hidden AND source.erased_at IS NULL;
    IF NOT visible THEN
        IF EXISTS (SELECT 1 FROM c_posts.post_search_embedding_state WHERE post_id=selected)
           OR EXISTS (SELECT 1 FROM c_posts.post_search_embeddings WHERE post_id=selected)
           OR EXISTS (SELECT 1 FROM c_posts.post_search_vector_tasks WHERE post_id=selected) THEN
            DELETE FROM c_posts.post_search_embeddings WHERE post_id=selected;
            DELETE FROM c_posts.post_search_vector_tasks WHERE post_id=selected;
            DELETE FROM c_posts.post_search_embedding_state WHERE post_id=selected;
            PERFORM nextval('c_posts.post_search_index_revision_seq');
        END IF;
        RETURN;
    END IF;
    new_hash := c_posts.post_search_content_hash(
        COALESCE(source.edited_title,source.title),
        COALESCE(source.edited_body,source.body),
        source.tags,settings.format_version,settings.max_code_points);
    SELECT content_hash INTO old_hash FROM c_posts.post_search_embedding_state WHERE post_id=selected;
    IF old_hash IS DISTINCT FROM new_hash THEN
        changed := true;
        INSERT INTO c_posts.post_search_embedding_state(post_id,content_hash,format_version,updated_at)
        VALUES(selected,new_hash,settings.format_version,now())
        ON CONFLICT(post_id) DO UPDATE SET content_hash=EXCLUDED.content_hash,format_version=EXCLUDED.format_version,updated_at=now();
    ELSE
        UPDATE c_posts.post_search_embedding_state SET format_version=settings.format_version,updated_at=now()
         WHERE post_id=selected AND format_version<>settings.format_version;
    END IF;
    -- Remove vectors/tasks that no longer match the current content, model,
    -- dimension or format version. Old tasks must never write over new content.
    DELETE FROM c_posts.post_search_embeddings
     WHERE post_id=selected AND (content_hash<>new_hash OR embedding_model<>settings.embedding_model OR dimension<>settings.dimension);
    DELETE FROM c_posts.post_search_vector_tasks
     WHERE post_id=selected AND (content_hash<>new_hash OR embedding_model<>settings.embedding_model OR dimension<>settings.dimension OR format_version<>settings.format_version);
    SELECT EXISTS(SELECT 1 FROM c_posts.post_search_embeddings
      WHERE post_id=selected AND content_hash=new_hash AND embedding_model=settings.embedding_model AND dimension=settings.dimension) INTO has_valid_embedding;
    IF has_valid_embedding THEN
        DELETE FROM c_posts.post_search_vector_tasks WHERE post_id=selected;
        IF changed THEN PERFORM nextval('c_posts.post_search_index_revision_seq'); END IF;
        RETURN;
    END IF;
    SELECT EXISTS(SELECT 1 FROM c_posts.post_search_vector_tasks
      WHERE post_id=selected AND content_hash=new_hash AND embedding_model=settings.embedding_model AND dimension=settings.dimension) INTO has_task;
    IF NOT has_task THEN
        INSERT INTO c_posts.post_search_vector_tasks(post_id,content_hash,embedding_model,dimension,format_version,state,available_at)
        VALUES(selected,new_hash,settings.embedding_model,settings.dimension,settings.format_version,'pending',now());
    END IF;
    IF changed THEN PERFORM nextval('c_posts.post_search_index_revision_seq'); END IF;
END
$$;

CREATE FUNCTION c_posts.sync_post_search_embedding_state() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE selected uuid;
BEGIN
    IF TG_TABLE_NAME='posts' THEN
        IF TG_OP='DELETE' THEN selected := OLD.post_id;
        ELSE
            IF TG_OP='UPDATE' AND
               (NEW.visibility,NEW.moderation_hidden,NEW.published_attempt_version,NEW.edit_revision,
                NEW.edited_title,NEW.edited_body,NEW.tags)
               IS NOT DISTINCT FROM
               (OLD.visibility,OLD.moderation_hidden,OLD.published_attempt_version,OLD.edit_revision,
                OLD.edited_title,OLD.edited_body,OLD.tags)
            THEN RETURN NULL; END IF;
            selected := NEW.post_id;
        END IF;
    ELSE
        SELECT p.post_id INTO selected FROM c_posts.publication_tasks t
        JOIN c_posts.posts p ON p.post_id=t.post_id
        WHERE t.task_id=NEW.task_id AND p.published_attempt_version=NEW.version;
    END IF;
    IF selected IS NOT NULL THEN PERFORM c_posts.refresh_post_search_embedding_state(selected); END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER post_search_embedding_state_post AFTER INSERT OR DELETE OR UPDATE OF
    visibility,moderation_hidden,published_attempt_version,edit_revision,edited_title,edited_body,tags
    ON c_posts.posts FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_embedding_state();
CREATE TRIGGER post_search_embedding_state_content AFTER INSERT OR UPDATE OF title,body,erased_at
    ON c_posts.attempt_contents FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_embedding_state();

-- Explicit configuration change: invalidate every old vector/task and
-- re-enqueue visible posts. Normal startup calls this with unchanged values
-- and it is a no-op.
CREATE FUNCTION c_posts.configure_post_search_vectors(p_format_version text, p_embedding_model text, p_dimension integer, p_max_code_points integer)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE current record; selected record;
BEGIN
    IF p_format_version IS NULL OR length(p_format_version) NOT BETWEEN 1 AND 32
       OR p_embedding_model IS NULL OR length(p_embedding_model) NOT BETWEEN 1 AND 256
       OR p_dimension IS NULL OR p_dimension NOT BETWEEN 1 AND 8192
       OR p_max_code_points IS NULL OR p_max_code_points NOT BETWEEN 1 AND 100000 THEN
        RAISE EXCEPTION 'invalid search vector configuration';
    END IF;
    SELECT * INTO current FROM c_posts.post_search_vector_settings WHERE singleton FOR UPDATE;
    IF current.configured AND current.format_version=p_format_version AND current.embedding_model=p_embedding_model
       AND current.dimension=p_dimension AND current.max_code_points=p_max_code_points THEN
        RETURN false;
    END IF;
    UPDATE c_posts.post_search_vector_settings
       SET format_version=p_format_version,embedding_model=p_embedding_model,dimension=p_dimension,
           max_code_points=p_max_code_points,configured=true,updated_at=now()
     WHERE singleton;
    DELETE FROM c_posts.post_search_embeddings;
    DELETE FROM c_posts.post_search_vector_tasks;
    DELETE FROM c_posts.post_search_embedding_state;
    PERFORM nextval('c_posts.post_search_index_revision_seq');
    FOR selected IN SELECT p.post_id FROM c_posts.posts p
      WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden LOOP
        PERFORM c_posts.refresh_post_search_embedding_state(selected.post_id);
    END LOOP;
    RETURN true;
END
$$;

-- Atomic conditional vector write-back. The runtime never writes vectors
-- directly: it must present the exact task tuple, lease owner and attempt
-- token, and the post must still be visible with the current content hash.
CREATE FUNCTION c_posts.commit_post_search_embedding(
    p_post_id uuid, p_content_hash text, p_embedding_model text, p_dimension integer,
    p_format_version text, p_lease_owner text, p_attempts integer, p_embedding bytea, p_embedding_i8 bytea, p_embedding_i16 bytea, p_sign_bits bytea)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE settings record; state_hash text; source record;
BEGIN
    IF p_embedding IS NULL OR octet_length(p_embedding)<>p_dimension*4 THEN RETURN false; END IF;
    IF p_embedding_i8 IS NULL OR octet_length(p_embedding_i8)<>p_dimension OR p_embedding_i16 IS NULL OR octet_length(p_embedding_i16)<>p_dimension*2 OR p_sign_bits IS NULL OR octet_length(p_sign_bits)<>128 THEN RETURN false; END IF;
    SELECT * INTO settings FROM c_posts.post_search_vector_settings WHERE singleton FOR SHARE;
    IF NOT FOUND OR settings.format_version<>p_format_version OR settings.embedding_model<>p_embedding_model OR settings.dimension<>p_dimension THEN
        RETURN false;
    END IF;
    SELECT * INTO source FROM c_posts.posts p
      JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
      JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
     WHERE p.post_id=p_post_id FOR NO KEY UPDATE OF p;
    IF NOT FOUND OR source.visibility<>'PUBLISHED' OR source.moderation_hidden OR source.erased_at IS NOT NULL THEN
        RETURN false;
    END IF;
    SELECT content_hash INTO state_hash FROM c_posts.post_search_embedding_state WHERE post_id=p_post_id;
    IF NOT FOUND OR state_hash<>p_content_hash THEN RETURN false; END IF;
    IF NOT EXISTS(SELECT 1 FROM c_posts.post_search_vector_tasks
      WHERE post_id=p_post_id AND content_hash=p_content_hash AND embedding_model=p_embedding_model
        AND dimension=p_dimension AND format_version=p_format_version AND state='processing'
        AND lease_owner=p_lease_owner AND attempts=p_attempts) THEN
        RETURN false;
    END IF;
    INSERT INTO c_posts.post_search_embeddings(post_id,content_hash,embedding_model,dimension,embedding,embedding_i8,embedding_i16,sign_bits,updated_at)
    VALUES(p_post_id,p_content_hash,p_embedding_model,p_dimension,p_embedding,p_embedding_i8,p_embedding_i16,p_sign_bits,now())
    ON CONFLICT(post_id) DO UPDATE SET content_hash=EXCLUDED.content_hash,embedding_model=EXCLUDED.embedding_model,
        dimension=EXCLUDED.dimension,embedding=EXCLUDED.embedding,embedding_i8=EXCLUDED.embedding_i8,embedding_i16=EXCLUDED.embedding_i16,sign_bits=EXCLUDED.sign_bits,updated_at=now();
    DELETE FROM c_posts.post_search_vector_tasks
     WHERE post_id=p_post_id AND content_hash=p_content_hash AND embedding_model=p_embedding_model
       AND dimension=p_dimension AND lease_owner=p_lease_owner AND attempts=p_attempts;
    PERFORM nextval('c_posts.post_search_index_revision_seq');
    RETURN true;
END
$$;

REVOKE ALL ON c_posts.post_search_vector_settings,c_posts.post_search_embedding_state,
    c_posts.post_search_embeddings,c_posts.post_search_vector_tasks,c_posts.post_search_debug_audit
    FROM PUBLIC;
REVOKE ALL ON SEQUENCE c_posts.post_search_index_revision_seq FROM PUBLIC;
REVOKE ALL ON FUNCTION c_posts.post_search_vector_text(text,text,text[],text,integer),
    c_posts.post_search_content_hash(text,text,text[],text,integer),
    c_posts.refresh_post_search_embedding_state(uuid),c_posts.sync_post_search_embedding_state(),
    c_posts.configure_post_search_vectors(text,text,integer,integer),
    c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea)
    FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['hnuhole_c_runtime','hnuhole_c_recovery','hnuhole_business'] LOOP
        IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON c_posts.post_search_vector_settings,c_posts.post_search_embedding_state,c_posts.post_search_embeddings,c_posts.post_search_vector_tasks,c_posts.post_search_debug_audit FROM %I', role_name);
            EXECUTE format('REVOKE ALL ON SEQUENCE c_posts.post_search_index_revision_seq FROM %I', role_name);
            EXECUTE format('REVOKE ALL ON FUNCTION c_posts.post_search_vector_text(text,text,text[],text,integer),c_posts.post_search_content_hash(text,text,text[],text,integer),c_posts.refresh_post_search_embedding_state(uuid),c_posts.sync_post_search_embedding_state(),c_posts.configure_post_search_vectors(text,text,integer,integer),c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea) FROM %I', role_name);
        END IF;
    END LOOP;
END $$;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
        GRANT SELECT ON c_posts.post_search_vector_settings,c_posts.post_search_embedding_state,c_posts.post_search_embeddings TO hnuhole_c_runtime;
        GRANT SELECT,INSERT,DELETE ON c_posts.post_search_vector_tasks TO hnuhole_c_runtime;
        GRANT UPDATE(state,attempts,available_at,lease_owner,lease_expires_at,last_error,updated_at)
            ON c_posts.post_search_vector_tasks TO hnuhole_c_runtime;
        GRANT INSERT,SELECT ON c_posts.post_search_debug_audit TO hnuhole_c_runtime;
        GRANT USAGE,SELECT ON SEQUENCE c_posts.post_search_debug_audit_id_seq,c_posts.post_search_index_revision_seq TO hnuhole_c_runtime;
        GRANT EXECUTE ON FUNCTION c_posts.configure_post_search_vectors(text,text,integer,integer),
            c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea) TO hnuhole_c_runtime;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'disable search vector configuration; keep state until reviewed retirement'; END $$;
-- +goose StatementEnd
