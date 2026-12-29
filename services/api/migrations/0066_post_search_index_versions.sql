-- +goose Up
-- Phase-three model/index version evolution: dedicated versioned embedding
-- tables for shadow/active/inactive versions (the seeded "v1" version remains
-- the legacy phase-one/phase-two table pair for backward compatibility).
-- A single partial unique index guarantees at most one active version; every
-- search binds exactly that version and never mixes vector models/dimensions.
-- +goose StatementBegin
CREATE TABLE c_posts.post_search_index_versions (
    version text PRIMARY KEY CHECK (length(version) BETWEEN 1 AND 64 AND version ~ '^[A-Za-z0-9][A-Za-z0-9._-]*$'),
    embedding_model text NOT NULL CHECK (length(embedding_model) BETWEEN 1 AND 256),
    dimension integer NOT NULL CHECK (dimension BETWEEN 1 AND 8192),
    format_version text NOT NULL CHECK (length(format_version) BETWEEN 1 AND 32),
    max_code_points integer NOT NULL CHECK (max_code_points BETWEEN 1 AND 100000),
    description text NOT NULL DEFAULT '' CHECK (length(description)<=512),
    state text NOT NULL CHECK (state IN ('shadow','active','inactive','retired')),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision>0),
    created_by uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    activated_at timestamptz,
    retired_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX post_search_index_versions_single_active
    ON c_posts.post_search_index_versions((state)) WHERE state='active';

INSERT INTO c_posts.post_search_index_versions(version,embedding_model,dimension,format_version,max_code_points,description,state,created_by,activated_at)
SELECT 'v1', embedding_model, dimension, format_version, max_code_points,
       'legacy phase-one/phase-two active index', 'active', '00000000-0000-0000-0000-000000000000'::uuid, now()
FROM c_posts.post_search_vector_settings WHERE singleton;

CREATE SEQUENCE c_posts.post_search_versioned_index_revision_seq START WITH 2;

CREATE TABLE c_posts.post_search_versioned_embeddings (
    index_version text NOT NULL REFERENCES c_posts.post_search_index_versions(version) ON DELETE CASCADE,
    post_id uuid NOT NULL REFERENCES c_posts.posts(post_id) ON DELETE CASCADE,
    content_hash text NOT NULL CHECK (length(content_hash)=64),
    embedding_model text NOT NULL,
    dimension integer NOT NULL CHECK (dimension BETWEEN 1 AND 8192),
    embedding bytea NOT NULL CHECK (octet_length(embedding)=dimension*4),
    embedding_i8 bytea NOT NULL CHECK (octet_length(embedding_i8)=dimension),
    embedding_i16 bytea NOT NULL CHECK (octet_length(embedding_i16)=dimension*2),
    sign_bits bytea NOT NULL CHECK (octet_length(sign_bits)=128),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY(index_version, post_id)
);
CREATE INDEX post_search_versioned_embeddings_model_idx
    ON c_posts.post_search_versioned_embeddings(index_version, embedding_model, dimension);

CREATE TABLE c_posts.post_search_versioned_embedding_state (
    index_version text NOT NULL REFERENCES c_posts.post_search_index_versions(version) ON DELETE CASCADE,
    post_id uuid NOT NULL REFERENCES c_posts.posts(post_id) ON DELETE CASCADE,
    content_hash text NOT NULL CHECK (length(content_hash)=64),
    format_version text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY(index_version, post_id)
);

CREATE TABLE c_posts.post_search_versioned_vector_tasks (
    index_version text NOT NULL REFERENCES c_posts.post_search_index_versions(version) ON DELETE CASCADE,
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
    PRIMARY KEY (index_version, post_id, content_hash, embedding_model, dimension)
);
CREATE INDEX post_search_versioned_vector_tasks_claim_idx
    ON c_posts.post_search_versioned_vector_tasks(state, available_at, index_version, post_id);
CREATE INDEX post_search_versioned_vector_tasks_lease_idx
    ON c_posts.post_search_versioned_vector_tasks(state, lease_expires_at);

CREATE TABLE c_posts.post_search_versioned_backfill_state (
    index_version text PRIMARY KEY REFERENCES c_posts.post_search_index_versions(version) ON DELETE CASCADE,
    last_post_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
    ready boolean NOT NULL DEFAULT false,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE c_posts.post_search_index_evaluations (
    id bigserial PRIMARY KEY,
    index_version text NOT NULL REFERENCES c_posts.post_search_index_versions(version) ON DELETE CASCADE,
    baseline_version text NOT NULL,
    assets_version text NOT NULL,
    assets_manifest_sha256 text NOT NULL CHECK (length(assets_manifest_sha256)=64),
    config_sha256 text NOT NULL CHECK (length(config_sha256)=64),
    report jsonb NOT NULL,
    report_sha256 text NOT NULL CHECK (length(report_sha256)=64),
    passed boolean NOT NULL,
    created_by uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX post_search_index_evaluations_version_idx
    ON c_posts.post_search_index_evaluations(index_version, id DESC);

ALTER TABLE c_posts.post_search_debug_audit DROP CONSTRAINT post_search_debug_audit_action_check;
ALTER TABLE c_posts.post_search_debug_audit
    ADD CONSTRAINT post_search_debug_audit_action_check
    CHECK (action IN ('debug_search','set_rollout','set_experiment','dictionary_upsert','dictionary_publish',
        'feedback_view','insights_view','candidate_review','candidate_promote','export_eval',
        'comment_search_view','ocr_correct','ocr_reprocess','ocr_view','export_diagnostics',
        'index_status','index_register','index_backfill','index_shadow_eval','index_switch','index_rollback','index_cleanup','index_export','index_import'));

CREATE FUNCTION c_posts.refresh_post_search_versioned_embedding_for_version(p_version text, selected uuid) RETURNS void
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE v record; source record; visible boolean; old_hash text; new_hash text;
BEGIN
    SELECT * INTO v FROM c_posts.post_search_index_versions WHERE version=p_version AND state IN ('shadow','active','inactive') AND version<>'v1';
    IF NOT FOUND THEN RETURN; END IF;
    PERFORM 1 FROM c_posts.posts WHERE post_id=selected FOR NO KEY UPDATE;
    SELECT p.visibility,p.moderation_hidden,p.edited_title,p.edited_body,p.tags,x.title,x.body,x.erased_at
      INTO source
      FROM c_posts.posts p
      JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
      JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
     WHERE p.post_id=selected;
    IF NOT FOUND THEN
        DELETE FROM c_posts.post_search_versioned_embeddings WHERE index_version=p_version AND post_id=selected;
        DELETE FROM c_posts.post_search_versioned_embedding_state WHERE index_version=p_version AND post_id=selected;
        DELETE FROM c_posts.post_search_versioned_vector_tasks WHERE index_version=p_version AND post_id=selected;
        RETURN;
    END IF;
    visible := source.visibility='PUBLISHED' AND NOT source.moderation_hidden AND source.erased_at IS NULL;
    IF NOT visible THEN
        DELETE FROM c_posts.post_search_versioned_embeddings WHERE index_version=p_version AND post_id=selected;
        DELETE FROM c_posts.post_search_versioned_embedding_state WHERE index_version=p_version AND post_id=selected;
        DELETE FROM c_posts.post_search_versioned_vector_tasks WHERE index_version=p_version AND post_id=selected;
        RETURN;
    END IF;
    new_hash := c_posts.post_search_content_hash(
        COALESCE(source.edited_title,source.title), COALESCE(source.edited_body,source.body),
        source.tags, v.format_version, v.max_code_points);
    SELECT content_hash INTO old_hash FROM c_posts.post_search_versioned_embedding_state
     WHERE index_version=p_version AND post_id=selected;
    IF old_hash IS DISTINCT FROM new_hash THEN
        INSERT INTO c_posts.post_search_versioned_embedding_state(index_version,post_id,content_hash,format_version,updated_at)
        VALUES(p_version,selected,new_hash,v.format_version,now())
        ON CONFLICT(index_version,post_id) DO UPDATE SET content_hash=EXCLUDED.content_hash,format_version=EXCLUDED.format_version,updated_at=now();
    ELSE
        UPDATE c_posts.post_search_versioned_embedding_state SET format_version=v.format_version,updated_at=now()
         WHERE index_version=p_version AND post_id=selected AND format_version<>v.format_version;
    END IF;
    DELETE FROM c_posts.post_search_versioned_embeddings
     WHERE index_version=p_version AND post_id=selected
       AND (content_hash<>new_hash OR embedding_model<>v.embedding_model OR dimension<>v.dimension);
    DELETE FROM c_posts.post_search_versioned_vector_tasks
     WHERE index_version=p_version AND post_id=selected
       AND (content_hash<>new_hash OR embedding_model<>v.embedding_model OR dimension<>v.dimension OR format_version<>v.format_version);
    IF EXISTS(SELECT 1 FROM c_posts.post_search_versioned_embeddings
       WHERE index_version=p_version AND post_id=selected AND content_hash=new_hash
         AND embedding_model=v.embedding_model AND dimension=v.dimension) THEN
        DELETE FROM c_posts.post_search_versioned_vector_tasks WHERE index_version=p_version AND post_id=selected;
        RETURN;
    END IF;
    IF NOT EXISTS(SELECT 1 FROM c_posts.post_search_versioned_vector_tasks
       WHERE index_version=p_version AND post_id=selected AND content_hash=new_hash
         AND embedding_model=v.embedding_model AND dimension=v.dimension AND format_version=v.format_version) THEN
        INSERT INTO c_posts.post_search_versioned_vector_tasks(index_version,post_id,content_hash,embedding_model,dimension,format_version,state,available_at)
        VALUES(p_version,selected,new_hash,v.embedding_model,v.dimension,v.format_version,'pending',now());
    END IF;
END
$$;

CREATE FUNCTION c_posts.refresh_post_search_versioned_embedding_state(selected uuid) RETURNS void
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE v text;
BEGIN
    FOR v IN SELECT version FROM c_posts.post_search_index_versions WHERE version<>'v1' AND state IN ('shadow','active','inactive') LOOP
        PERFORM c_posts.refresh_post_search_versioned_embedding_for_version(v, selected);
    END LOOP;
END
$$;

CREATE FUNCTION c_posts.sync_post_search_versioned_embedding_state() RETURNS trigger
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
    IF selected IS NOT NULL THEN PERFORM c_posts.refresh_post_search_versioned_embedding_state(selected); END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER post_search_versioned_state_post AFTER INSERT OR DELETE OR UPDATE OF
    visibility,moderation_hidden,published_attempt_version,edit_revision,edited_title,edited_body,tags
    ON c_posts.posts FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_versioned_embedding_state();
CREATE TRIGGER post_search_versioned_state_content AFTER INSERT OR UPDATE OF title,body,erased_at
    ON c_posts.attempt_contents FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_versioned_embedding_state();

CREATE FUNCTION c_posts.register_post_search_index_version(
    p_version text, p_embedding_model text, p_dimension integer, p_format_version text,
    p_max_code_points integer, p_description text, p_actor uuid
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF p_version IS NULL OR p_version='v1' OR p_version !~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$'
       OR p_embedding_model IS NULL OR length(p_embedding_model) NOT BETWEEN 1 AND 256
       OR p_dimension IS NULL OR p_dimension NOT BETWEEN 1 AND 8192
       OR p_format_version IS NULL OR length(p_format_version) NOT BETWEEN 1 AND 32
       OR p_max_code_points IS NULL OR p_max_code_points NOT BETWEEN 1 AND 100000
       OR p_actor IS NULL THEN
        RETURN false;
    END IF;
    INSERT INTO c_posts.post_search_index_versions(version,embedding_model,dimension,format_version,max_code_points,description,state,created_by)
    VALUES(p_version,p_embedding_model,p_dimension,p_format_version,p_max_code_points,COALESCE(p_description,''),'shadow',p_actor)
    ON CONFLICT(version) DO NOTHING;
    IF NOT FOUND THEN RETURN false; END IF;
    INSERT INTO c_posts.post_search_versioned_backfill_state(index_version,last_post_id,ready,updated_at)
    VALUES(p_version,'00000000-0000-0000-0000-000000000000',NOT EXISTS(SELECT 1 FROM c_posts.posts),now())
    ON CONFLICT(index_version) DO NOTHING;
    RETURN true;
END
$$;

CREATE FUNCTION c_posts.backfill_post_search_versioned_embeddings(p_version text, batch_size integer)
RETURNS table(processed integer, ready boolean, last_post_id uuid)
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE last_id uuid; selected uuid; count_processed integer := 0; complete boolean;
BEGIN
    IF batch_size NOT BETWEEN 1 AND 10000 OR batch_size IS NULL THEN RAISE EXCEPTION 'invalid versioned backfill batch'; END IF;
    IF NOT EXISTS(SELECT 1 FROM c_posts.post_search_index_versions WHERE version=p_version AND version<>'v1' AND state IN ('shadow','active','inactive')) THEN
        RETURN QUERY SELECT 0, false, '00000000-0000-0000-0000-000000000000'::uuid;
        RETURN;
    END IF;
    INSERT INTO c_posts.post_search_versioned_backfill_state(index_version,last_post_id,ready,updated_at)
    VALUES(p_version,'00000000-0000-0000-0000-000000000000',false,now())
    ON CONFLICT(index_version) DO NOTHING;
    SELECT b.last_post_id INTO last_id FROM c_posts.post_search_versioned_backfill_state b
     WHERE b.index_version=p_version FOR UPDATE;
    FOR selected IN SELECT post_id FROM c_posts.posts WHERE post_id>last_id ORDER BY post_id LIMIT batch_size LOOP
        PERFORM c_posts.refresh_post_search_versioned_embedding_for_version(p_version, selected);
        last_id := selected;
        count_processed := count_processed+1;
    END LOOP;
    SELECT NOT EXISTS(SELECT 1 FROM c_posts.posts WHERE post_id>last_id) INTO complete;
    UPDATE c_posts.post_search_versioned_backfill_state
     SET last_post_id=last_id, ready=complete, updated_at=now()
     WHERE index_version=p_version;
    RETURN QUERY SELECT count_processed, complete, last_id;
END
$$;

CREATE FUNCTION c_posts.commit_post_search_versioned_embedding(
    p_version text, p_post_id uuid, p_content_hash text, p_embedding_model text, p_dimension integer,
    p_format_version text, p_lease_owner text, p_attempts integer,
    p_embedding bytea, p_embedding_i8 bytea, p_embedding_i16 bytea, p_sign_bits bytea
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE v record; source record; state_hash text;
BEGIN
    IF p_embedding IS NULL OR octet_length(p_embedding)<>p_dimension*4 THEN RETURN false; END IF;
    IF p_embedding_i8 IS NULL OR octet_length(p_embedding_i8)<>p_dimension
       OR p_embedding_i16 IS NULL OR octet_length(p_embedding_i16)<>p_dimension*2
       OR p_sign_bits IS NULL OR octet_length(p_sign_bits)<>128 THEN RETURN false; END IF;
    SELECT * INTO v FROM c_posts.post_search_index_versions
     WHERE version=p_version AND version<>'v1' AND state IN ('shadow','active','inactive');
    IF NOT FOUND OR v.embedding_model<>p_embedding_model OR v.dimension<>p_dimension OR v.format_version<>p_format_version THEN
        RETURN false;
    END IF;
    SELECT p.visibility,p.moderation_hidden,x.erased_at INTO source
      FROM c_posts.posts p
      JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
      JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
     WHERE p.post_id=p_post_id FOR NO KEY UPDATE OF p;
    IF NOT FOUND OR source.visibility<>'PUBLISHED' OR source.moderation_hidden OR source.erased_at IS NOT NULL THEN
        RETURN false;
    END IF;
    SELECT content_hash INTO state_hash FROM c_posts.post_search_versioned_embedding_state
     WHERE index_version=p_version AND post_id=p_post_id;
    IF NOT FOUND OR state_hash<>p_content_hash THEN RETURN false; END IF;
    IF NOT EXISTS(SELECT 1 FROM c_posts.post_search_versioned_vector_tasks
       WHERE index_version=p_version AND post_id=p_post_id AND content_hash=p_content_hash
         AND embedding_model=p_embedding_model AND dimension=p_dimension AND format_version=p_format_version
         AND state='processing' AND lease_owner=p_lease_owner AND attempts=p_attempts) THEN
        RETURN false;
    END IF;
    INSERT INTO c_posts.post_search_versioned_embeddings(index_version,post_id,content_hash,embedding_model,dimension,
        embedding,embedding_i8,embedding_i16,sign_bits,updated_at)
    VALUES(p_version,p_post_id,p_content_hash,p_embedding_model,p_dimension,p_embedding,p_embedding_i8,p_embedding_i16,p_sign_bits,now())
    ON CONFLICT(index_version,post_id) DO UPDATE SET content_hash=EXCLUDED.content_hash,
        embedding_model=EXCLUDED.embedding_model, dimension=EXCLUDED.dimension, embedding=EXCLUDED.embedding,
        embedding_i8=EXCLUDED.embedding_i8, embedding_i16=EXCLUDED.embedding_i16, sign_bits=EXCLUDED.sign_bits, updated_at=now();
    DELETE FROM c_posts.post_search_versioned_vector_tasks
     WHERE index_version=p_version AND post_id=p_post_id AND content_hash=p_content_hash
       AND embedding_model=p_embedding_model AND dimension=p_dimension AND format_version=p_format_version
       AND lease_owner=p_lease_owner AND attempts=p_attempts;
    UPDATE c_posts.post_search_index_versions
     SET revision=nextval('c_posts.post_search_versioned_index_revision_seq'), updated_at=now()
     WHERE version=p_version;
    RETURN true;
END
$$;

CREATE FUNCTION c_posts.switch_post_search_index_version(p_target text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE current_version text;
BEGIN
    PERFORM 1 FROM c_posts.post_search_index_versions ORDER BY version FOR UPDATE;
    SELECT version INTO current_version FROM c_posts.post_search_index_versions WHERE state='active';
    IF current_version IS NULL THEN RETURN false; END IF;
    IF current_version=p_target THEN RETURN true; END IF;
    IF NOT EXISTS(SELECT 1 FROM c_posts.post_search_index_versions WHERE version=p_target AND state IN ('shadow','inactive')) THEN
        RETURN false;
    END IF;
    UPDATE c_posts.post_search_index_versions SET state='inactive', updated_at=now() WHERE version=current_version;
    UPDATE c_posts.post_search_index_versions SET state='active', activated_at=now(), updated_at=now() WHERE version=p_target;
    RETURN true;
END
$$;

CREATE FUNCTION c_posts.retire_post_search_index_version(p_target text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE current_version text;
BEGIN
    PERFORM 1 FROM c_posts.post_search_index_versions ORDER BY version FOR UPDATE;
    IF p_target='v1' THEN RETURN false; END IF;
    SELECT version INTO current_version FROM c_posts.post_search_index_versions WHERE state='active';
    IF current_version=p_target THEN RETURN false; END IF;
    IF NOT EXISTS(SELECT 1 FROM c_posts.post_search_index_versions WHERE version=p_target AND state IN ('inactive','shadow')) THEN
        RETURN false;
    END IF;
    DELETE FROM c_posts.post_search_versioned_embeddings WHERE index_version=p_target;
    DELETE FROM c_posts.post_search_versioned_embedding_state WHERE index_version=p_target;
    DELETE FROM c_posts.post_search_versioned_vector_tasks WHERE index_version=p_target;
    DELETE FROM c_posts.post_search_versioned_backfill_state WHERE index_version=p_target;
    UPDATE c_posts.post_search_index_versions SET state='retired', retired_at=now(), updated_at=now() WHERE version=p_target;
    RETURN true;
END
$$;

CREATE FUNCTION c_posts.record_post_search_index_evaluation(
    p_version text, p_baseline text, p_assets_version text, p_assets_sha text, p_config_sha text,
    p_report jsonb, p_report_sha text, p_passed boolean, p_actor uuid
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF NOT EXISTS(SELECT 1 FROM c_posts.post_search_index_versions WHERE version=p_version)
       OR p_baseline IS NULL OR p_assets_version IS NULL
       OR length(p_assets_sha)<>64 OR length(p_config_sha)<>64 OR length(p_report_sha)<>64
       OR p_report IS NULL OR p_passed IS NULL OR p_actor IS NULL THEN
        RETURN false;
    END IF;
    INSERT INTO c_posts.post_search_index_evaluations(index_version,baseline_version,assets_version,
        assets_manifest_sha256,config_sha256,report,report_sha256,passed,created_by)
    VALUES(p_version,p_baseline,p_assets_version,p_assets_sha,p_config_sha,p_report,p_report_sha,p_passed,p_actor);
    RETURN true;
END
$$;

CREATE FUNCTION c_posts.import_post_search_versioned_embedding(
    p_version text, p_post_id uuid, p_content_hash text, p_embedding_model text, p_dimension integer,
    p_format_version text, p_embedding bytea, p_embedding_i8 bytea, p_embedding_i16 bytea, p_sign_bits bytea
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE v record; source record; expected_hash text;
BEGIN
    IF p_embedding IS NULL OR octet_length(p_embedding)<>p_dimension*4 THEN RETURN false; END IF;
    IF p_embedding_i8 IS NULL OR octet_length(p_embedding_i8)<>p_dimension
       OR p_embedding_i16 IS NULL OR octet_length(p_embedding_i16)<>p_dimension*2
       OR p_sign_bits IS NULL OR octet_length(p_sign_bits)<>128 THEN RETURN false; END IF;
    SELECT * INTO v FROM c_posts.post_search_index_versions
     WHERE version=p_version AND version<>'v1' AND state IN ('shadow','active','inactive');
    IF NOT FOUND OR v.embedding_model<>p_embedding_model OR v.dimension<>p_dimension OR v.format_version<>p_format_version THEN
        RETURN false;
    END IF;
    SELECT COALESCE(p.edited_title,x.title) AS title, COALESCE(p.edited_body,x.body) AS body, p.tags,
           p.visibility,p.moderation_hidden,x.erased_at
      INTO source
      FROM c_posts.posts p
      JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
      JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
     WHERE p.post_id=p_post_id;
    IF NOT FOUND OR source.visibility<>'PUBLISHED' OR source.moderation_hidden OR source.erased_at IS NOT NULL THEN
        RETURN false;
    END IF;
    expected_hash := c_posts.post_search_content_hash(source.title, source.body, source.tags, v.format_version, v.max_code_points);
    IF expected_hash<>p_content_hash THEN RETURN false; END IF;
    INSERT INTO c_posts.post_search_versioned_embedding_state(index_version,post_id,content_hash,format_version,updated_at)
    VALUES(p_version,p_post_id,p_content_hash,v.format_version,now())
    ON CONFLICT(index_version,post_id) DO UPDATE SET content_hash=EXCLUDED.content_hash,format_version=EXCLUDED.format_version,updated_at=now();
    INSERT INTO c_posts.post_search_versioned_embeddings(index_version,post_id,content_hash,embedding_model,dimension,
        embedding,embedding_i8,embedding_i16,sign_bits,updated_at)
    VALUES(p_version,p_post_id,p_content_hash,p_embedding_model,p_dimension,p_embedding,p_embedding_i8,p_embedding_i16,p_sign_bits,now())
    ON CONFLICT(index_version,post_id) DO UPDATE SET content_hash=EXCLUDED.content_hash,
        embedding_model=EXCLUDED.embedding_model, dimension=EXCLUDED.dimension, embedding=EXCLUDED.embedding,
        embedding_i8=EXCLUDED.embedding_i8, embedding_i16=EXCLUDED.embedding_i16, sign_bits=EXCLUDED.sign_bits, updated_at=now();
    DELETE FROM c_posts.post_search_versioned_vector_tasks WHERE index_version=p_version AND post_id=p_post_id;
    UPDATE c_posts.post_search_index_versions
     SET revision=nextval('c_posts.post_search_versioned_index_revision_seq'), updated_at=now()
     WHERE version=p_version;
    RETURN true;
END
$$;

REVOKE ALL ON c_posts.post_search_index_versions,c_posts.post_search_versioned_embeddings,
    c_posts.post_search_versioned_embedding_state,c_posts.post_search_versioned_vector_tasks,
    c_posts.post_search_versioned_backfill_state,c_posts.post_search_index_evaluations FROM PUBLIC;
REVOKE ALL ON SEQUENCE c_posts.post_search_versioned_index_revision_seq,c_posts.post_search_index_evaluations_id_seq FROM PUBLIC;
REVOKE ALL ON FUNCTION c_posts.refresh_post_search_versioned_embedding_for_version(text,uuid),
    c_posts.refresh_post_search_versioned_embedding_state(uuid),
    c_posts.sync_post_search_versioned_embedding_state(),
    c_posts.register_post_search_index_version(text,text,integer,text,integer,text,uuid),
    c_posts.backfill_post_search_versioned_embeddings(text,integer),
    c_posts.commit_post_search_versioned_embedding(text,uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea),
    c_posts.switch_post_search_index_version(text),
    c_posts.retire_post_search_index_version(text),
    c_posts.record_post_search_index_evaluation(text,text,text,text,text,jsonb,text,boolean,uuid),
    c_posts.import_post_search_versioned_embedding(text,uuid,text,text,integer,text,bytea,bytea,bytea,bytea) FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['hnuhole_c_runtime','hnuhole_c_recovery','hnuhole_business'] LOOP
        IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON c_posts.post_search_index_versions,c_posts.post_search_versioned_embeddings,c_posts.post_search_versioned_embedding_state,c_posts.post_search_versioned_vector_tasks,c_posts.post_search_versioned_backfill_state,c_posts.post_search_index_evaluations FROM %I', role_name);
            EXECUTE format('REVOKE ALL ON SEQUENCE c_posts.post_search_versioned_index_revision_seq,c_posts.post_search_index_evaluations_id_seq FROM %I', role_name);
            EXECUTE format('REVOKE ALL ON FUNCTION c_posts.refresh_post_search_versioned_embedding_for_version(text,uuid),c_posts.refresh_post_search_versioned_embedding_state(uuid),c_posts.sync_post_search_versioned_embedding_state(),c_posts.register_post_search_index_version(text,text,integer,text,integer,text,uuid),c_posts.backfill_post_search_versioned_embeddings(text,integer),c_posts.commit_post_search_versioned_embedding(text,uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea),c_posts.switch_post_search_index_version(text),c_posts.retire_post_search_index_version(text),c_posts.record_post_search_index_evaluation(text,text,text,text,text,jsonb,text,boolean,uuid),c_posts.import_post_search_versioned_embedding(text,uuid,text,text,integer,text,bytea,bytea,bytea,bytea) FROM %I', role_name);
        END IF;
    END LOOP;
END $$;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
        GRANT SELECT ON c_posts.post_search_index_versions,c_posts.post_search_versioned_embeddings,
            c_posts.post_search_versioned_embedding_state,c_posts.post_search_versioned_backfill_state,
            c_posts.post_search_index_evaluations TO hnuhole_c_runtime;
        GRANT SELECT,INSERT,DELETE ON c_posts.post_search_versioned_vector_tasks TO hnuhole_c_runtime;
        GRANT UPDATE(state,attempts,available_at,lease_owner,lease_expires_at,last_error,updated_at)
            ON c_posts.post_search_versioned_vector_tasks TO hnuhole_c_runtime;
        GRANT EXECUTE ON FUNCTION
            c_posts.register_post_search_index_version(text,text,integer,text,integer,text,uuid),
            c_posts.backfill_post_search_versioned_embeddings(text,integer),
            c_posts.commit_post_search_versioned_embedding(text,uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea),
            c_posts.switch_post_search_index_version(text),
            c_posts.retire_post_search_index_version(text),
            c_posts.record_post_search_index_evaluation(text,text,text,text,text,jsonb,text,boolean,uuid),
            c_posts.import_post_search_versioned_embedding(text,uuid,text,text,integer,text,bytea,bytea,bytea,bytea)
            TO hnuhole_c_runtime;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'disable phase-three index versioning; keep active/shadow versions until reviewed retirement'; END $$;
-- +goose StatementEnd
